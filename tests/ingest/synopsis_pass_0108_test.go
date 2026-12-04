package tests

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dirstral/dir2mcp/internal/config"
	"github.com/dirstral/dir2mcp/internal/ingest"
	"github.com/dirstral/dir2mcp/internal/model"
	"github.com/dirstral/dir2mcp/internal/provider"
	"github.com/dirstral/dir2mcp/internal/store"
	"github.com/dirstral/dir2mcp/internal/synopsis"
	"github.com/dirstral/dir2mcp/tests/testutil"
)

// SPEC §8.13 (spec 0.108.0): media synopsis. The synopsis is its own step at
// the end of a scan. Each request's answer is stored under the synopsis
// identity and the input hash, so a request is never sent twice, and the
// representation is written only when every request of a document has an
// answer.

// fakeChat is a bounded Generator with no network. answer decides each
// call's result from the call number (from 1) and the request text.
type fakeChat struct {
	mu        sync.Mutex
	calls     int
	prompts   []string
	maxTokens []int
	answer    func(call int, prompt string) (string, error)
}

func (f *fakeChat) Generate(ctx context.Context, prompt string) (string, error) {
	return f.GenerateWithMaxTokens(ctx, prompt, 0)
}

func (f *fakeChat) GenerateWithMaxTokens(_ context.Context, prompt string, maxTokens int) (string, error) {
	f.mu.Lock()
	f.calls++
	call := f.calls
	f.prompts = append(f.prompts, prompt)
	f.maxTokens = append(f.maxTokens, maxTokens)
	answer := f.answer
	f.mu.Unlock()
	if answer == nil {
		return synopsisAnswer, nil
	}
	return answer(call, prompt)
}

func (f *fakeChat) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func (f *fakeChat) prompt(i int) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.prompts[i]
}

const synopsisAnswer = `{"header": "Evening news", "people": [
 {"name": "Alice Smith", "role": "anchor", "main": true},
 {"name": "Bob Jones", "main": false}, {"role": "no name"}],
 "topics": ["budget", "weather", 7],
 "segments": [{"t": "00:00:00", "text": "The budget vote."}, {"t": "00:00:20", "text": "The weather forecast."}],
 "description": "An evening news programme about the budget vote and the weather."}`

var synopsisProfile = provider.Profile{
	Name: "local-chat", Kind: provider.KindOpenAI, BaseURL: "http://127.0.0.1:8001/v1", ChatModel: "long-context",
}

type synopsisRig struct {
	root string
	st   *store.SQLiteStore
	gen  *fakeChat
	logs *syncBuffer
}

// newSynopsisRig writes one audio file with a sidecar transcript, so the
// scan makes a source transcript with no STT.
func newSynopsisRig(t *testing.T) *synopsisRig {
	t.Helper()
	root := testutil.TempDir(t)
	writeFile(t, filepath.Join(root, "talk.mp3"), "fake-audio")
	writeFile(t, filepath.Join(root, "talk.en.vtt"),
		"WEBVTT\n\n00:00:01.000 --> 00:00:05.000\nGood evening, the budget vote is tonight.\n\n00:00:21.000 --> 00:00:25.000\nNow the weather.\n")
	return &synopsisRig{root: root, st: newShotsStore(t), gen: &fakeChat{}, logs: &syncBuffer{}}
}

func (r *synopsisRig) service(t *testing.T, mutate func(*config.Config)) *ingest.Service {
	t.Helper()
	cfg := config.Default()
	cfg.RootDir = r.root
	cfg.StateDir = testutil.TempDir(t)
	cfg.STTProvider = "off"
	cfg.SynopsisEnabled = true
	if mutate != nil {
		mutate(&cfg)
	}
	svc := mustNewIngestService(t, cfg, r.st)
	svc.SetLogger(log.New(r.logs, "", 0))
	svc.ProbeDurationFunc = func(context.Context, string) (time.Duration, error) { return 60 * time.Second, nil }
	svc.SetSynopsisGenerator(r.gen, synopsisProfile)
	return svc
}

func (r *synopsisRig) run(t *testing.T, svc *ingest.Service) {
	t.Helper()
	if err := svc.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
}

// synopsisRep returns the active synopsis representation's meta, or false.
func (r *synopsisRig) synopsisRep(t *testing.T, relPath string) (map[string]any, bool) {
	t.Helper()
	reps, err := r.st.ActiveRepresentations(context.Background(), relPath)
	if err != nil {
		t.Fatalf("ActiveRepresentations: %v", err)
	}
	for _, rep := range reps {
		if rep.RepType == ingest.RepTypeSynopsis {
			var meta map[string]any
			if err := json.Unmarshal([]byte(rep.MetaJSON), &meta); err != nil {
				t.Fatalf("synopsis meta_json: %v", err)
			}
			return meta, true
		}
	}
	return nil, false
}

// synopsisHits returns the synopsis chunks that BM25 finds for query.
func (r *synopsisRig) synopsisHits(t *testing.T, query string) []model.SearchHit {
	t.Helper()
	hits, err := r.st.SearchBM25(context.Background(), query, 50, "")
	if err != nil {
		t.Fatalf("SearchBM25: %v", err)
	}
	var out []model.SearchHit
	for _, h := range hits {
		if h.RepType == ingest.RepTypeSynopsis {
			out = append(out, h)
		}
	}
	return out
}

const synopsisWantInput = "Language: en\n\nTranscript:\n[00:00:01] Good evening, the budget vote is tonight.\n[00:00:21] Now the weather."

func TestSynopsis0108_OneRequestWritesTheRepresentation(t *testing.T) {
	t.Parallel()
	r := newSynopsisRig(t)
	svc := r.service(t, nil)
	r.run(t, svc)

	if got := r.gen.count(); got != 1 {
		t.Fatalf("chat calls = %d, want 1", got)
	}
	req := r.gen.prompt(0)
	if !strings.HasPrefix(req, synopsis.DefaultPrompt+"\n\n") {
		t.Fatalf("request does not start with the default prompt and one empty line:\n%s", req)
	}
	input := strings.TrimPrefix(req, synopsis.DefaultPrompt+"\n\n")
	if input != synopsisWantInput {
		t.Fatalf("input = %q, want %q", input, synopsisWantInput)
	}
	if strings.Contains(input, "talk.mp3") {
		t.Fatalf("the input names the file: %q", input)
	}
	if r.gen.maxTokens[0] != config.DefaultSynopsisMaxOutputTokens {
		t.Fatalf("max tokens = %d, want %d", r.gen.maxTokens[0], config.DefaultSynopsisMaxOutputTokens)
	}

	meta, ok := r.synopsisRep(t, "talk.mp3")
	if !ok {
		t.Fatal("no synopsis representation")
	}
	doc := documentByPath(t, r.st, "talk.mp3")
	want := map[string]any{
		"source": "synopsis", "provider": "local-chat", "base_url": "http://127.0.0.1:8001/v1", "model": "long-context",
		"prompt_sha256": synopsis.SHA256Hex(synopsis.DefaultPrompt), "final_prompt_sha256": synopsis.SHA256Hex(synopsis.DefaultFinalPrompt),
		"max_input_chars": float64(200000), "max_output_tokens": float64(4096), "include_captions": false,
		"content_hash": doc.ContentHash, "input_sha256": synopsis.SHA256Hex(input), "parts": float64(1),
		"people": float64(2), "segments": float64(2), "topics": float64(2),
		"segments_dropped": float64(0), "items_dropped": float64(2), "unparsed": float64(0),
	}
	for k, v := range want {
		if fmt.Sprint(meta[k]) != fmt.Sprint(v) {
			t.Fatalf("meta[%s] = %v, want %v (meta %v)", k, meta[k], v, meta)
		}
	}
	if folds, ok := meta["name_folds"].([]any); !ok || len(folds) != 0 {
		t.Fatalf("name_folds = %v, want an empty list", meta["name_folds"])
	}
	assertSynopsisHits(t, r)

	// A second scan with nothing changed sends no request.
	r.run(t, svc)
	if got := r.gen.count(); got != 1 {
		t.Fatalf("chat calls after an unchanged scan = %d, want still 1", got)
	}
}

// assertSynopsisHits checks the chunks of the default answer: every span is
// generated with no sources; people have the whole media span, the event
// appears and a person id; segments have [t, next) spans.
func assertSynopsisHits(t *testing.T, r *synopsisRig) {
	t.Helper()
	hits := r.synopsisHits(t, "budget weather Alice Bob evening")
	if len(hits) != 5 {
		t.Fatalf("synopsis hits = %d, want 5 (description, 2 people, 2 segments): %+v", len(hits), hits)
	}
	byText := map[string]model.SearchHit{}
	for _, h := range hits {
		if h.Span.Derivation != model.DerivationGenerated || len(h.Span.Sources) != 0 {
			t.Fatalf("hit %q span = %+v, want derivation generated and no sources", h.Snippet, h.Span)
		}
		byText[h.Snippet] = h
	}
	alice := byText["Alice Smith, anchor"].Span
	wantAlice := model.Span{
		Kind: "time", StartMS: 0, EndMS: 60000, Event: "appears", Entities: []string{"alice smith"},
		Attributes: map[string]string{"display_name": "Alice Smith", "role": "anchor", "main": "true"},
		Derivation: model.DerivationGenerated,
	}
	if !annotationSpanEqual(alice, wantAlice) {
		t.Fatalf("Alice span = %+v, want %+v", alice, wantAlice)
	}
	bob := byText["Bob Jones"].Span
	if !reflect.DeepEqual(bob.Attributes, map[string]string{"display_name": "Bob Jones", "main": "false"}) {
		t.Fatalf("Bob span = %+v", bob)
	}
	weather := byText["The weather forecast."].Span
	if weather.Kind != "time" || weather.StartMS != 20000 || weather.EndMS != 60000 {
		t.Fatalf("weather segment span = %+v, want [20000, 60000)", weather)
	}
}

// annotationSpanEqual compares the annotation fields of two spans.
func annotationSpanEqual(got, want model.Span) bool {
	return got.Kind == want.Kind && got.StartMS == want.StartMS && got.EndMS == want.EndMS &&
		got.Event == want.Event && reflect.DeepEqual(got.Entities, want.Entities) &&
		reflect.DeepEqual(got.Attributes, want.Attributes) && got.Derivation == want.Derivation
}

func TestSynopsis0108_DisabledWritesNothingAndKeepsTheRepresentation(t *testing.T) {
	t.Parallel()
	r := newSynopsisRig(t)
	r.run(t, r.service(t, func(c *config.Config) { c.SynopsisEnabled = false }))
	if r.gen.count() != 0 {
		t.Fatalf("chat calls with the step off = %d, want 0", r.gen.count())
	}
	if _, ok := r.synopsisRep(t, "talk.mp3"); ok {
		t.Fatal("a synopsis was written with the step off")
	}
	r.run(t, r.service(t, nil))
	if _, ok := r.synopsisRep(t, "talk.mp3"); !ok {
		t.Fatal("no synopsis after the step was turned on")
	}
	// Turned off again: the representation stays searchable.
	r.run(t, r.service(t, func(c *config.Config) { c.SynopsisEnabled = false }))
	if _, ok := r.synopsisRep(t, "talk.mp3"); !ok {
		t.Fatal("turning the step off retired the synopsis")
	}
}

// plainChat is a Generator that cannot cap its answer.
type plainChat struct {
	mu    sync.Mutex
	calls int
}

func (p *plainChat) Generate(context.Context, string) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls++
	return synopsisAnswer, nil
}

// SPEC §8.13.4: the answer limit is media.synopsis.max_output_tokens. A chat
// client that cannot take that cap would send another one, so the step
// refuses it with one warning and sends no request.
func TestSynopsis0108_UnboundedClientIsRefused(t *testing.T) {
	t.Parallel()
	r := newSynopsisRig(t)
	svc := r.service(t, nil)
	plain := &plainChat{}
	svc.SetSynopsisGenerator(plain, synopsisProfile)
	r.run(t, svc)
	if plain.calls != 0 || r.gen.count() != 0 {
		t.Fatalf("chat calls = %d (plain) and %d (bounded), want 0: the binding is refused", plain.calls, r.gen.count())
	}
	if _, ok := r.synopsisRep(t, "talk.mp3"); ok {
		t.Fatal("a refused binding wrote a synopsis")
	}
	if !strings.Contains(r.logs.String(), "cannot set the answer limit (media.synopsis.max_output_tokens)") {
		t.Fatalf("the refusal is not logged:\n%s", r.logs.String())
	}
}

func TestSynopsis0108_FailureIsSoftAndRetriedNextScan(t *testing.T) {
	t.Parallel()
	r := newSynopsisRig(t)
	r.gen.answer = func(call int, _ string) (string, error) {
		if call == 1 {
			return "", &model.ProviderError{Code: "OPENAI_FAILED", Message: "upstream busy", StatusCode: 503}
		}
		return synopsisAnswer, nil
	}
	manifest := filepath.Join(testutil.TempDir(t), "run.jsonl")
	svc := r.service(t, func(c *config.Config) { c.MediaBatchManifest = manifest })
	r.run(t, svc)
	if _, ok := r.synopsisRep(t, "talk.mp3"); ok {
		t.Fatal("a failed request wrote a synopsis")
	}
	doc := documentByPath(t, r.st, "talk.mp3")
	if doc.Status != "ok" || doc.ContentHash == "" {
		t.Fatalf("status = %q content_hash = %q: a synopsis failure never fails the document or holds its done marker", doc.Status, doc.ContentHash)
	}
	if raw, err := os.ReadFile(manifest); err != nil || !strings.Contains(string(raw), "SYNOPSIS_FAILED") {
		t.Fatalf("the run manifest has no SYNOPSIS_FAILED record (err %v):\n%s", err, raw)
	}
	logs := r.logs.String()
	if !strings.Contains(logs, "the synopsis of talk.mp3 (whole document) failed") {
		t.Fatalf("the warning must name the document and the request:\n%s", logs)
	}
	r.run(t, svc)
	if r.gen.count() != 2 {
		t.Fatalf("chat calls = %d, want 2: the failed request is sent again", r.gen.count())
	}
	if _, ok := r.synopsisRep(t, "talk.mp3"); !ok {
		t.Fatal("no synopsis after the retry")
	}
}

func TestSynopsis0108_AuthFailureStopsTheStep(t *testing.T) {
	t.Parallel()
	r := newSynopsisRig(t)
	writeFile(t, filepath.Join(r.root, "second.mp3"), "fake-audio-2")
	writeFile(t, filepath.Join(r.root, "second.vtt"), "WEBVTT\n\n00:00:01.000 --> 00:00:03.000\nA second recording.\n")
	r.gen.answer = func(int, string) (string, error) {
		return "", &model.ProviderError{Code: "OPENAI_AUTH", Message: "bad key", StatusCode: 401}
	}
	r.run(t, r.service(t, nil))
	if r.gen.count() != 1 {
		t.Fatalf("chat calls = %d, want 1: a 401 stops the step for the run", r.gen.count())
	}
	if !strings.Contains(r.logs.String(), "the synopsis step stopped for the rest of this run") {
		t.Fatalf("the stop is not logged:\n%s", r.logs.String())
	}
}

func TestSynopsis0108_EmptyAndUnparsedAnswersAreStored(t *testing.T) {
	t.Parallel()
	r := newSynopsisRig(t)
	r.gen.answer = func(int, string) (string, error) {
		return "", &model.ProviderError{Code: "OPENAI_FAILED", Message: "generation response had empty content", StatusCode: 200}
	}
	svc := r.service(t, nil)
	r.run(t, svc)
	if strings.Contains(r.logs.String(), "failed") {
		t.Fatalf("an empty answer is not a failure:\n%s", r.logs.String())
	}
	if _, ok := r.synopsisRep(t, "talk.mp3"); ok {
		t.Fatal("an empty record wrote a synopsis")
	}
	r.run(t, svc)
	if r.gen.count() != 1 {
		t.Fatalf("chat calls = %d, want 1: the empty answer is stored", r.gen.count())
	}
}

func TestSynopsis0108_SecretAnswerIsStoredEmpty(t *testing.T) {
	t.Parallel()
	r := newSynopsisRig(t)
	r.gen.answer = func(int, string) (string, error) {
		return `{"header": "Key sk_live_SYNOPSISLEAK123456", "description": "x"}`, nil
	}
	svc := r.service(t, func(c *config.Config) {
		c.SecretPatterns = append(c.SecretPatterns, `sk_live_[A-Z0-9]+`)
	})
	r.run(t, svc)
	logs := r.logs.String()
	if strings.Contains(logs, "SYNOPSISLEAK") {
		t.Fatalf("the log names the match:\n%s", logs)
	}
	if !strings.Contains(logs, "synopsis answer of talk.mp3 (whole document) matched a secret pattern") {
		t.Fatalf("the warning must name the document and the request:\n%s", logs)
	}
	if _, ok := r.synopsisRep(t, "talk.mp3"); ok {
		t.Fatal("a screened answer wrote a synopsis")
	}
	r.run(t, svc)
	if r.gen.count() != 1 {
		t.Fatalf("chat calls = %d, want 1: the screened request is not sent again", r.gen.count())
	}
}

func TestSynopsis0108_NameFoldsRebuildWithoutARequest(t *testing.T) {
	t.Parallel()
	r := newSynopsisRig(t)
	r.run(t, r.service(t, nil))
	r.run(t, r.service(t, func(c *config.Config) { c.AnnotationsNameFolds = []string{"é=e"} }))
	if r.gen.count() != 1 {
		t.Fatalf("chat calls = %d, want 1: a fold change rebuilds from the stored answer", r.gen.count())
	}
	meta, ok := r.synopsisRep(t, "talk.mp3")
	if !ok {
		t.Fatal("no synopsis")
	}
	if folds, _ := meta["name_folds"].([]any); len(folds) != 1 {
		t.Fatalf("name_folds = %v, want the new fold", meta["name_folds"])
	}
}

func TestSynopsis0108_PromptChangeRequestsAgain(t *testing.T) {
	t.Parallel()
	r := newSynopsisRig(t)
	r.run(t, r.service(t, nil))
	prompt := "Summarize the recording as JSON."
	r.run(t, r.service(t, func(c *config.Config) { c.SynopsisPrompt = &prompt }))
	if r.gen.count() != 2 {
		t.Fatalf("chat calls = %d, want 2: a changed prompt is a changed identity", r.gen.count())
	}
	if !strings.HasPrefix(r.gen.prompt(1), prompt+"\n\n") {
		t.Fatalf("request = %q, want the configured prompt unchanged", r.gen.prompt(1))
	}
	meta, _ := r.synopsisRep(t, "talk.mp3")
	if meta["prompt_sha256"] != synopsis.SHA256Hex(prompt) {
		t.Fatalf("prompt_sha256 = %v", meta["prompt_sha256"])
	}
}

func TestSynopsis0108_MediaChangeRetiresAlsoWhileOff(t *testing.T) {
	t.Parallel()
	r := newSynopsisRig(t)
	r.run(t, r.service(t, nil))
	if _, ok := r.synopsisRep(t, "talk.mp3"); !ok {
		t.Fatal("no synopsis")
	}
	media := filepath.Join(r.root, "talk.mp3")
	writeFile(t, media, "changed-audio-bytes")
	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(media, later, later); err != nil {
		t.Fatalf("chtimes: %v", err)
	}
	r.run(t, r.service(t, func(c *config.Config) { c.SynopsisEnabled = false }))
	if _, ok := r.synopsisRep(t, "talk.mp3"); ok {
		t.Fatal("the synopsis of changed media is still active")
	}
	if hits := r.synopsisHits(t, "budget"); len(hits) != 0 {
		t.Fatalf("retired synopsis chunks are searchable: %+v", hits)
	}
}

func TestSynopsis0108_TombstoneDeletesStoredAnswers(t *testing.T) {
	t.Parallel()
	r := newSynopsisRig(t)
	r.run(t, r.service(t, nil))
	doc := documentByPath(t, r.st, "talk.mp3")
	meta, _ := r.synopsisRep(t, "talk.mp3")
	id := synopsis.NewIdentity(synopsisProfile, synopsis.DefaultPrompt, synopsis.DefaultFinalPrompt,
		config.DefaultSynopsisMaxInputChars, config.DefaultSynopsisMaxOutputTokens, false)
	stored, err := r.st.SynopsisAnswers(context.Background(), doc.DocID, doc.ContentHash, id.Hash(), fmt.Sprint(meta["input_sha256"]))
	if err != nil || len(stored) != 1 || stored[0].Answer != synopsisAnswer {
		t.Fatalf("stored answers = %+v, %v; want the one answer as returned", stored, err)
	}
	if err := os.Remove(filepath.Join(r.root, "talk.mp3")); err != nil {
		t.Fatalf("remove: %v", err)
	}
	r.run(t, r.service(t, nil))
	n, err := r.st.DeleteUnusedSynopsisAnswers(context.Background(), doc.DocID, "", "", "")
	if err != nil {
		t.Fatalf("DeleteUnusedSynopsisAnswers: %v", err)
	}
	if n != 0 {
		t.Fatalf("stored answers left after the tombstone = %d, want 0", n)
	}
}

// longVTT writes cues every 10 s with a long text, so the input is longer
// than the smallest max_input_chars and the document is split into parts.
func longVTT(cues int) string {
	var b strings.Builder
	b.WriteString("WEBVTT\n")
	for i := range cues {
		start := time.Duration(i*10) * time.Second
		end := start + 9*time.Second
		fmt.Fprintf(&b, "\n%s --> %s\nStory line %03d with enough words to fill the input of the synopsis request.\n",
			vttTime(start), vttTime(end), i)
	}
	return b.String()
}

func vttTime(d time.Duration) string {
	ms := d.Milliseconds()
	return fmt.Sprintf("%02d:%02d:%02d.%03d", ms/3600000, (ms/60000)%60, (ms/1000)%60, ms%1000)
}

func TestSynopsis0108_PartsAndFinalRequest(t *testing.T) {
	t.Parallel()
	r := newSynopsisRig(t)
	writeFile(t, filepath.Join(r.root, "talk.en.vtt"), longVTT(200))
	r.gen.answer = func(_ int, prompt string) (string, error) {
		if strings.HasPrefix(prompt, synopsis.DefaultFinalPrompt) {
			return `{"header": "Long recording", "description": "A long recording in parts.", "segments": [{"t": 1, "text": "ignored"}]}`, nil
		}
		// Each part names the start time of its Part line as a segment.
		i := strings.Index(prompt, "Part: ")
		line := prompt[i : i+strings.Index(prompt[i:], "\n")]
		var k, n int
		var from, to string
		if _, err := fmt.Sscanf(line, "Part: %d of %d, %s to %s", &k, &n, &from, &to); err != nil {
			return "", err
		}
		return fmt.Sprintf(`{"header": "ignored", "people": [{"name": "Alice Smith", "role": "host", "main": %t}], "topics": ["news"],
			"segments": [{"t": "%s", "text": "Part %d starts."}]}`, k == 1, from, k), nil
	}
	svc := r.service(t, func(c *config.Config) {
		c.SynopsisMaxInputChars = config.MinSynopsisMaxInputChars
	})
	svc.ProbeDurationFunc = func(context.Context, string) (time.Duration, error) { return 2000 * time.Second, nil }
	r.run(t, svc)

	calls := r.gen.count()
	if calls < 3 {
		t.Fatalf("chat calls = %d, want at least two parts and a final request", calls)
	}
	last := r.gen.prompt(calls - 1)
	if !strings.HasPrefix(last, synopsis.DefaultFinalPrompt+"\n\nSegments:\n[00:00:00] Part 1 starts.") {
		t.Fatalf("final request = %q", last[:min(len(last), 300)])
	}
	if !strings.Contains(last, "People:\nAlice Smith, host\n\nTopics:\nnews") {
		t.Fatalf("final request does not hold the merged people and topics: %q", last)
	}
	for i := range calls - 1 {
		p := r.gen.prompt(i)
		if len([]rune(strings.TrimPrefix(p, synopsis.DefaultPrompt+"\n\n"))) > config.MinSynopsisMaxInputChars {
			t.Fatalf("part %d input is longer than max_input_chars", i+1)
		}
	}
	meta, ok := r.synopsisRep(t, "talk.mp3")
	if !ok {
		t.Fatal("no synopsis")
	}
	if fmt.Sprint(meta["parts"]) != fmt.Sprint(calls-1) || fmt.Sprint(meta["people"]) != "1" {
		t.Fatalf("meta = %v", meta)
	}
	hits := r.synopsisHits(t, "recording parts")
	if len(hits) == 0 || hits[0].Span.Kind != "document" || hits[0].Span.Event != "description" {
		t.Fatalf("description hits = %+v", hits)
	}
	r.run(t, svc)
	if r.gen.count() != calls {
		t.Fatalf("chat calls after an unchanged scan = %d, want %d", r.gen.count(), calls)
	}
}
