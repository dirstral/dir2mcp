package tests

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/dirstral/dir2mcp/internal/editorial"
	"github.com/dirstral/dir2mcp/internal/model"
	"github.com/dirstral/dir2mcp/internal/provider"
	"github.com/dirstral/dir2mcp/internal/synopsis"
)

// Spec 0.108.0 (SPEC §8.13.3 to §8.13.7): the pure rules of the media
// synopsis. The input, the split, the answer reading, the merge, the final
// input bound and the mapping are deterministic.

func TestSynopsis0108_FormatTime(t *testing.T) {
	cases := map[int64]string{0: "00:00:00", 999: "00:00:00", 3725500: "01:02:05", 360000000: "100:00:00"}
	for ms, want := range cases {
		if got := synopsis.FormatTime(ms); got != want {
			t.Errorf("FormatTime(%d) = %q, want %q", ms, got, want)
		}
	}
}

func TestSynopsis0108_InputBlocks(t *testing.T) {
	var m synopsis.Material
	m.SetLanguage(" en ")
	m.AddTranscript(4200, "Good  evening.\nThe news.")
	m.AddTranscript(9000, "   ")
	m.AddOnscreen(10000, "BREAKING")
	m.AddOnscreen(11000, "BREAKING")
	m.AddOnscreen(12000, "Weather")
	m.AddCaption(12500, "A wide shot.")
	want := "Language: en\n\nTranscript:\n[00:00:04] Good evening. The news.\n\n" +
		"On-screen text:\n[00:00:10] BREAKING\n[00:00:12] Weather\n\nShot descriptions:\n[00:00:12] A wide shot."
	if got := m.Text(); got != want {
		t.Fatalf("input =\n%q\nwant\n%q", got, want)
	}
}

func TestSynopsis0108_InputLanguageAndEmptyBlocks(t *testing.T) {
	var m synopsis.Material
	m.SetLanguage(strings.Repeat("x", synopsis.MaxLanguageRunes+1))
	m.AddTranscript(0, "Hello.")
	if got := m.Text(); got != "Transcript:\n[00:00:00] Hello." {
		t.Fatalf("input = %q: a language over 64 code points and empty blocks are not written", got)
	}
}

func TestSynopsis0108_SplitWholeWhenItFits(t *testing.T) {
	var m synopsis.Material
	m.AddTranscript(0, "Short.")
	parts := m.Split(4000)
	if len(parts) != 1 || parts[0].Input != m.Text() || parts[0].Count != 1 {
		t.Fatalf("parts = %+v, want one part with the whole input", parts)
	}
}

func TestSynopsis0108_SplitIntoParts(t *testing.T) {
	var m synopsis.Material
	m.SetLanguage("en")
	for i := range 100 {
		m.AddTranscript(int64(i)*10000, fmt.Sprintf("Transcript line %03d %s", i, strings.Repeat("a", 60)))
		if i%10 == 0 {
			m.AddOnscreen(int64(i)*10000, fmt.Sprintf("Banner %d", i))
		}
	}
	const maxIn = 4000
	whole := m.Text()
	if utf8.RuneCountInString(whole) <= maxIn {
		t.Fatalf("test input too short: %d", utf8.RuneCountInString(whole))
	}
	parts := m.Split(maxIn)
	if len(parts) < 2 {
		t.Fatalf("parts = %d, want at least 2", len(parts))
	}
	lines := 0
	for k, p := range parts {
		checkPart(t, parts, k, maxIn)
		lines += strings.Count(p.Input, "] Transcript line")
	}
	if last := parts[len(parts)-1]; last.EndMS != 990000 || !last.Last() {
		t.Fatalf("last part ends at %d, want the time of its last line (990000)", last.EndMS)
	}
	// Every line is in exactly one part.
	if lines != 100 {
		t.Fatalf("transcript lines over all parts = %d, want 100", lines)
	}
}

// checkPart checks the bound, the first block and the end of part k.
func checkPart(t *testing.T, parts []synopsis.Part, k, maxIn int) {
	t.Helper()
	p := parts[k]
	if n := utf8.RuneCountInString(p.Input); n > maxIn {
		t.Fatalf("part %d is %d code points, over %d", k+1, n, maxIn)
	}
	head := fmt.Sprintf("Language: en\nPart: %d of %d, %s to %s\n\nTranscript:\n",
		k+1, len(parts), synopsis.FormatTime(p.StartMS), synopsis.FormatTime(p.EndMS))
	if !strings.HasPrefix(p.Input, head) {
		t.Fatalf("part %d starts %q, want %q", k+1, p.Input[:min(len(p.Input), 80)], head)
	}
	if k+1 < len(parts) && p.EndMS != parts[k+1].StartMS {
		t.Fatalf("part %d ends at %d, want the start of the next part %d", k+1, p.EndMS, parts[k+1].StartMS)
	}
	if !strings.Contains(p.Input, "\n\nOn-screen text:\n") {
		t.Fatalf("part %d has no on-screen block: the block order holds in each part", k+1)
	}
}

func TestSynopsis0108_SplitCutsALineThatAloneIsTooLong(t *testing.T) {
	var m synopsis.Material
	m.AddTranscript(0, strings.Repeat("b", 5000))
	m.AddTranscript(60000, "after")
	parts := m.Split(4000)
	if len(parts) != 2 {
		t.Fatalf("parts = %d, want 2", len(parts))
	}
	if n := utf8.RuneCountInString(parts[0].Input); n > 4000 {
		t.Fatalf("first part is %d code points, over 4000", n)
	}
	if !strings.Contains(parts[1].Input, "[00:01:00] after") {
		t.Fatalf("second part = %q", parts[1].Input)
	}
}

func TestSynopsis0108_ParseAnswer(t *testing.T) {
	yes := true
	cases := []struct {
		name   string
		answer string
		want   synopsis.Parsed
	}{
		{"empty", "  \n", synopsis.Parsed{}},
		{"not json", "I cannot help.", synopsis.Parsed{Unparsed: true}},
		{"array", "[1, 2]", synopsis.Parsed{Unparsed: true}},
		{"object in prose", "Here it is: {\"header\": \" News \", \"description\": 5} Done.",
			synopsis.Parsed{Record: synopsis.Record{Header: "News"}}},
		{"items", `{"topics": ["a", " a ", "", 3, "b"],
			"people": [{"name": "Ann", "role": " ", "main": true}, {"name": ""}, "x", {"name": "Bo", "main": "yes"}],
			"segments": [{"t": "00:01:00", "text": "One"}, {"t": 90, "text": "Two"}, {"t": "later", "text": "x"}, {"t": 5}]}`,
			synopsis.Parsed{Record: synopsis.Record{
				Topics:   []string{"a", "b"},
				People:   []synopsis.Person{{Name: "Ann", Main: &yes}, {Name: "Bo"}},
				Segments: []synopsis.Segment{{StartMS: 60000, Text: "One"}, {StartMS: 90000, Text: "Two"}},
			}, Dropped: 2 + 2 + 2}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := synopsis.ParseAnswer(c.answer); !reflect.DeepEqual(got, c.want) {
				t.Fatalf("ParseAnswer = %+v, want %+v", got, c.want)
			}
		})
	}
}

func TestSynopsis0108_MergeParts(t *testing.T) {
	yes, no := true, false
	parts := []synopsis.Part{
		{Index: 0, Count: 3, StartMS: 0, EndMS: 600000},
		{Index: 1, Count: 3, StartMS: 600000, EndMS: 600000}, // starts and ends at the same time
		{Index: 2, Count: 3, StartMS: 600000, EndMS: 900000},
	}
	records := []synopsis.Record{
		{Header: "ignored", People: []synopsis.Person{{Name: "Ann", Role: "host", Main: &no}},
			Topics:   []string{"budget"},
			Segments: []synopsis.Segment{{StartMS: 0, Text: "A"}, {StartMS: 700000, Text: "beyond the end"}}},
		{People: []synopsis.Person{{Name: " ann ", Role: "host"}, {Name: "Bo"}},
			Topics:   []string{"budget", "weather"},
			Segments: []synopsis.Segment{{StartMS: 650000, Text: "B kept at the start"}}},
		{People: []synopsis.Person{{Name: "ANN", Role: "editor", Main: &yes}},
			Segments: []synopsis.Segment{{StartMS: 100000, Text: "C clamped"}, {StartMS: 2000000, Text: "D last part"}}},
	}
	got := synopsis.Merge(records, parts, editorial.Folds{})
	want := synopsis.Record{
		People:   []synopsis.Person{{Name: "Ann", Role: "host; editor", Main: &yes}, {Name: "Bo"}},
		Topics:   []string{"budget", "weather"},
		Segments: []synopsis.Segment{{StartMS: 0, Text: "A"}, {StartMS: 600000, Text: "B kept at the start"}, {StartMS: 600000, Text: "C clamped"}, {StartMS: 2000000, Text: "D last part"}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Merge =\n%+v\nwant\n%+v", got, want)
	}
}

func TestSynopsis0108_FinalInput(t *testing.T) {
	merged := synopsis.Record{
		Segments: []synopsis.Segment{{StartMS: 0, Text: "Opening"}, {StartMS: 60000, Text: "Budget"}},
		People:   []synopsis.Person{{Name: "Ann", Role: "host"}, {Name: "Bo"}},
		Topics:   []string{"budget"},
	}
	want := "Segments:\n[00:00:00] Opening\n[00:01:00] Budget\n\nPeople:\nAnn, host\nBo\n\nTopics:\nbudget"
	if got := synopsis.FinalInput(merged, 4000); got != want {
		t.Fatalf("FinalInput =\n%q\nwant\n%q", got, want)
	}
}

func TestSynopsis0108_FinalInputThinning(t *testing.T) {
	var merged synopsis.Record
	for i := range 10 {
		merged.Segments = append(merged.Segments, synopsis.Segment{StartMS: int64(i) * 1000, Text: fmt.Sprintf("s%d", i)})
	}
	merged.People = []synopsis.Person{{Name: "Ann"}, {Name: "Bo"}}
	merged.Topics = []string{"t1", "t2"}
	full := synopsis.FinalInput(merged, 100000)
	line := len("[00:00:00] s0") + 1

	// Step 1: dropping 5 segment lines fits with m = 2 (0, 2, 4, 6, 8, 9).
	got := synopsis.FinalInput(merged, len(full)-4*line)
	if !strings.Contains(got, "[00:00:00] s0\n[00:00:02] s2\n[00:00:04] s4\n[00:00:06] s6\n[00:00:08] s8\n[00:00:09] s9\n") {
		t.Fatalf("step 1 with m = 2: %q", got)
	}
	// Step 1, no m fits: only the first and the last segment lines stay.
	got = synopsis.FinalInput(merged, len(full)-8*line)
	if !strings.HasPrefix(got, "Segments:\n[00:00:00] s0\n[00:00:09] s9\n\nPeople:\nAnn\nBo\n\nTopics:\nt1\nt2") {
		t.Fatalf("step 1 first and last: %q", got)
	}
	// Step 2: people lines go from the end, then topic lines.
	got = synopsis.FinalInput(merged, len(full)-8*line-len("Bo\n"))
	if got != "Segments:\n[00:00:00] s0\n[00:00:09] s9\n\nPeople:\nAnn\n\nTopics:\nt1\nt2" {
		t.Fatalf("step 2: %q", got)
	}
	// Step 3: the cut.
	got = synopsis.FinalInput(merged, 20)
	if got != "Segments:\n[00:00:00]" {
		t.Fatalf("step 3: %q", got)
	}
}

func TestSynopsis0108_BuildMapping(t *testing.T) {
	yes := true
	rec := synopsis.Record{
		Header: "News", Description: "About the news.", Topics: []string{"budget"},
		People:   []synopsis.Person{{Name: "Ann", Role: "host", Main: &yes}, {Name: "ann", Role: "editor"}, {Name: "Bo"}},
		Segments: []synopsis.Segment{{StartMS: 0, Text: "Opening"}, {StartMS: 30000, Text: "Budget"}, {StartMS: 90000, Text: "after the end"}},
	}
	built := synopsis.Build(rec, editorial.Duration{MS: 60000, Known: true}, editorial.Folds{})
	if built.SegmentsDropped != 1 || len(built.Segments) != 2 {
		t.Fatalf("segments = %+v dropped %d, want 2 and 1 dropped", built.Segments, built.SegmentsDropped)
	}
	if s := built.Segments[1]; s.StartMS != 30000 || s.EndMS != 60000 || len(s.Attributes) != 0 {
		t.Fatalf("segment = %+v, want [30000, 60000) and no provenance attribute", s)
	}
	if len(built.People) != 2 {
		t.Fatalf("people = %+v, want one per person id", built.People)
	}
	ann := built.People[0]
	wantAttrs := map[string]string{"display_name": "Ann", "role": "host; editor", "main": "true"}
	if ann.Text != "Ann, host; editor" || !reflect.DeepEqual(ann.Attributes, wantAttrs) || ann.EndMS != 60000 || ann.Event != "appears" {
		t.Fatalf("Ann = %+v", ann)
	}
	if bo := built.People[1]; !reflect.DeepEqual(bo.Attributes, map[string]string{"display_name": "Bo"}) {
		t.Fatalf("Bo = %+v: no role and no main when absent", bo)
	}
	if !strings.Contains(built.Description, "News") || !strings.Contains(built.Description, "About the news.") {
		t.Fatalf("description = %q", built.Description)
	}
	unknown := synopsis.Build(rec, editorial.Duration{}, editorial.Folds{})
	if p := unknown.People[0]; p.SpanKind != editorial.SpanDocument {
		t.Fatalf("person with unknown duration = %+v, want the document span", p)
	}
}

func TestSynopsis0108_IdentityCoversEveryField(t *testing.T) {
	p := provider.Profile{Name: "a", Kind: provider.KindOpenAI, BaseURL: "http://127.0.0.1:1/v1", ChatModel: "m"}
	base := synopsis.NewIdentity(p, "p", "f", 4000, 256, false)
	q := p
	q.ChatModel = "m2"
	r := p
	r.BaseURL = "http://127.0.0.1:2/v1"
	others := []synopsis.Identity{
		synopsis.NewIdentity(q, "p", "f", 4000, 256, false),
		synopsis.NewIdentity(r, "p", "f", 4000, 256, false),
		synopsis.NewIdentity(p, "p2", "f", 4000, 256, false),
		synopsis.NewIdentity(p, "p", "f2", 4000, 256, false),
		synopsis.NewIdentity(p, "p", "f", 4001, 256, false),
		synopsis.NewIdentity(p, "p", "f", 4000, 257, false),
		synopsis.NewIdentity(p, "p", "f", 4000, 256, true),
	}
	for i, o := range others {
		if o.Hash() == base.Hash() {
			t.Fatalf("identity %d has the same hash as the base", i)
		}
	}
	if base.Hash() != synopsis.NewIdentity(p, "p", "f", 4000, 256, false).Hash() {
		t.Fatal("the same identity gives another hash")
	}
}

func TestSynopsis0108_EffectivePrompts(t *testing.T) {
	if synopsis.EffectivePrompt(nil) != synopsis.DefaultPrompt || synopsis.EffectiveFinalPrompt(nil) != synopsis.DefaultFinalPrompt {
		t.Fatal("an unset prompt is the default prompt")
	}
	custom := "Write JSON."
	if synopsis.EffectivePrompt(&custom) != custom {
		t.Fatal("a set prompt is used unchanged")
	}
	if got := synopsis.RequestText("P", "I"); got != "P\n\nI" {
		t.Fatalf("RequestText = %q, want the prompt, one empty line and the input", got)
	}
}

func TestSynopsis0108_ErrorClasses(t *testing.T) {
	empty := &model.ProviderError{Code: "OPENAI_FAILED", Message: "generation response had empty content", StatusCode: 200}
	if !synopsis.IsEmptyAnswer(fmt.Errorf("chat: %w", empty)) {
		t.Fatal("an empty answer is not a failure")
	}
	if synopsis.IsEmptyAnswer(&model.ProviderError{Message: "boom", StatusCode: 500}) {
		t.Fatal("a 500 is a failure")
	}
	ue := &url.Error{Op: "Post", URL: "https://host/v1?key=SECRET", Err: errors.New("dial tcp: refused")}
	text, ok := synopsis.TransportFailureText(ue)
	if !ok || strings.Contains(text, "SECRET") || strings.Contains(text, "host") {
		t.Fatalf("transport text = %q, %v: no URL text", text, ok)
	}
	if text, _ := synopsis.TransportFailureText(&url.Error{Op: "Post", URL: "u", Err: context.DeadlineExceeded}); text != "chat request timed out" {
		t.Fatalf("timeout text = %q", text)
	}
	if _, ok := synopsis.TransportFailureText(&model.ProviderError{Message: "x", Cause: ue}); ok {
		t.Fatal("a provider error keeps its own text")
	}
}
