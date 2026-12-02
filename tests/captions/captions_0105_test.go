package tests

import (
	"reflect"
	"testing"

	"github.com/dirstral/dir2mcp/internal/captions"
	"github.com/dirstral/dir2mcp/internal/provider"
)

// Spec 0.105.0 (SPEC §8.11.3, §8.11.5): the pure rules of shot captions. The
// image choice, the answer reading and the identity are deterministic, so the
// same configuration and answer always give the same chunk.

func TestCaptions0105_SelectKeyframes(t *testing.T) {
	k5 := []int{100, 200, 300, 400, 500}
	cases := []struct {
		name      string
		keyframes []int
		maxImages int
		want      []int
	}{
		{"one keyframe", []int{150}, 1, []int{150}},
		{"k equals M", []int{10, 20}, 2, []int{10, 20}},
		{"k below M keeps every keyframe", []int{10, 20, 30}, 8, []int{10, 20, 30}},
		// floor((0 + 0.5) * 5 / 1) = 2: the middle keyframe.
		{"default M=1 takes the middle", k5, 1, []int{300}},
		// floor(0.5*5/2)=1, floor(1.5*5/2)=3.
		{"M=2 of 5", k5, 2, []int{200, 400}},
		// floor(0.5*5/3)=0, floor(1.5*5/3)=2, floor(2.5*5/3)=4.
		{"M=3 of 5", k5, 3, []int{100, 300, 500}},
		// k=4, M=1: floor(2) = 2, the later of the two middle keyframes.
		{"M=1 of 4", []int{1, 2, 3, 4}, 1, []int{3}},
		// k=8, M=3: floor(0.5*8/3)=1, floor(1.5*8/3)=4, floor(2.5*8/3)=6.
		{"M=3 of 8", []int{0, 1, 2, 3, 4, 5, 6, 7}, 3, []int{1, 4, 6}},
		{"no keyframe", nil, 1, []int{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := captions.SelectKeyframes(tc.keyframes, tc.maxImages)
			if len(got) == 0 && len(tc.want) == 0 {
				return
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("SelectKeyframes(%v, %d) = %v, want %v", tc.keyframes, tc.maxImages, got, tc.want)
			}
		})
	}
}

func TestCaptions0105_ParseAnswer(t *testing.T) {
	cases := []struct {
		name   string
		answer string
		ok     bool
		want   captions.Caption
	}{
		{name: "empty", answer: "", ok: false},
		{name: "whitespace", answer: " \n\t ", ok: false},
		{name: "plain prose", answer: "  A man reads the news at a desk.  ", ok: true,
			want: captions.Caption{Text: "A man reads the news at a desk."}},
		{name: "structured", ok: true,
			answer: `{"caption": " A studio. ", "shot_type": "wide", "people_count": 2, "on_screen_text": true}`,
			want: captions.Caption{Text: "A studio.", Structured: true, Attributes: map[string]string{
				"shot_type": "wide", "people_count": "2", "on_screen_text": "true"}}},
		{name: "code fence around the object", ok: true,
			answer: "```json\n{\"caption\": \"A field.\", \"on_screen_text\": false}\n```",
			want:   captions.Caption{Text: "A field.", Structured: true, Attributes: map[string]string{"on_screen_text": "false"}}},
		{name: "number as written", ok: true,
			answer: `{"caption": "x", "a": 3, "b": 3.0, "c": -1e3}`,
			want:   captions.Caption{Text: "x", Structured: true, Attributes: map[string]string{"a": "3", "b": "3.0", "c": "-1e3"}}},
		{name: "entities trimmed, empties removed, first of repeats kept", ok: true,
			answer: `{"caption": "x", "entities": [" Alice Smith ", "", "Bob", "Alice Smith", "  "]}`,
			want:   captions.Caption{Text: "x", Structured: true, Entities: []string{"Alice Smith", "Bob"}}},
		{name: "other value types give nothing", ok: true,
			answer: `{"caption": "x", "tags": ["a"], "box": {"x": 1}, "none": null, "entities": "Alice"}`,
			want:   captions.Caption{Text: "x", Structured: true}},
		{name: "entities not all strings give nothing", ok: true,
			answer: `{"caption": "x", "entities": ["Alice", 3]}`,
			want:   captions.Caption{Text: "x", Structured: true}},
		{name: "empty attribute dropped, string trimmed", ok: true,
			answer: `{"caption": "x", "blank": "  ", "mood": " calm "}`,
			want:   captions.Caption{Text: "x", Structured: true, Attributes: map[string]string{"mood": "calm"}}},
		{name: "reserved prefix dropped", ok: true,
			answer: `{"caption": "x", "dir2mcp:score": "1", "ok": "y"}`,
			want:   captions.Caption{Text: "x", Structured: true, Attributes: map[string]string{"ok": "y"}}},
		{name: "structured with empty caption gives no chunk", answer: `{"caption": "  ", "shot_type": "wide"}`, ok: false},
		{name: "caption not a string is plain", ok: true,
			answer: `{"caption": 3}`,
			want:   captions.Caption{Text: `{"caption": 3}`}},
		{name: "object without caption is plain", ok: true,
			answer: `{"description": "a desk"}`,
			want:   captions.Caption{Text: `{"description": "a desk"}`}},
		{name: "invalid JSON is plain", ok: true,
			answer: `{"caption": "a desk"`,
			want:   captions.Caption{Text: `{"caption": "a desk"`}},
		{name: "an array around one object", ok: true,
			answer: `[{"caption": "x"}]`,
			// The text from the first { to the last } is an object.
			want: captions.Caption{Text: "x", Structured: true}},
		{name: "prose around an object", ok: true,
			answer: "Here is the JSON: {\"caption\": \"A road.\"} Done.",
			want:   captions.Caption{Text: "A road.", Structured: true}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := captions.ParseAnswer(tc.answer)
			if ok != tc.ok {
				t.Fatalf("ParseAnswer(%q) ok = %v, want %v (got %+v)", tc.answer, ok, tc.ok, got)
			}
			if !ok {
				return
			}
			if got.Text != tc.want.Text || got.Structured != tc.want.Structured ||
				!reflect.DeepEqual(nonNilStrings(got.Entities), nonNilStrings(tc.want.Entities)) ||
				!reflect.DeepEqual(nonNilMap(got.Attributes), nonNilMap(tc.want.Attributes)) {
				t.Fatalf("ParseAnswer(%q) = %+v, want %+v", tc.answer, got, tc.want)
			}
		})
	}
}

func TestCaptions0105_ParseAnswerIsDeterministic(t *testing.T) {
	answer := `{"caption": "x", "z": "1", "a": "2", "m": true, "entities": ["B", "A"]}`
	first, _ := captions.ParseAnswer(answer)
	for range 20 {
		got, _ := captions.ParseAnswer(answer)
		if !reflect.DeepEqual(got, first) {
			t.Fatalf("ParseAnswer is not deterministic: %+v vs %+v", got, first)
		}
	}
	if !reflect.DeepEqual(first.Entities, []string{"B", "A"}) {
		t.Fatalf("entities = %v, want the answer order", first.Entities)
	}
}

func TestCaptions0105_Identity(t *testing.T) {
	p := provider.Profile{Name: "local-vl", Kind: provider.KindOpenAI, BaseURL: "http://127.0.0.1:8000/v1", VisionModel: "qwen-vl"}
	base := captions.NewIdentity(p, captions.DefaultPrompt, 720, 1, 60)
	if base.Vision != provider.VisionIdentity(p) {
		t.Fatalf("vision = %q, want the vision identity %q", base.Vision, provider.VisionIdentity(p))
	}
	if base.PromptSHA256 != captions.PromptSHA256(captions.DefaultPrompt) || len(base.PromptSHA256) != 64 {
		t.Fatalf("prompt_sha256 = %q", base.PromptSHA256)
	}
	if again := captions.NewIdentity(p, captions.DefaultPrompt, 720, 1, 60); again.Hash() != base.Hash() || again.JSON() != base.JSON() {
		t.Fatal("equal identities must give equal JSON and hash")
	}
	other := p
	other.VisionModel = "qwen-vl-2"
	otherURL := p
	otherURL.BaseURL = "http://10.0.0.2:8000/v1"
	changes := map[string]captions.Identity{
		"model":        captions.NewIdentity(other, captions.DefaultPrompt, 720, 1, 60),
		"base_url":     captions.NewIdentity(otherURL, captions.DefaultPrompt, 720, 1, 60),
		"prompt":       captions.NewIdentity(p, captions.DefaultPrompt+" ", 720, 1, 60),
		"height":       captions.NewIdentity(p, captions.DefaultPrompt, 480, 1, 60),
		"max_images":   captions.NewIdentity(p, captions.DefaultPrompt, 720, 2, 60),
		"keyframe_gap": captions.NewIdentity(p, captions.DefaultPrompt, 720, 1, 30),
	}
	for name, id := range changes {
		if id.Hash() == base.Hash() {
			t.Fatalf("a change of %s must change the caption identity hash", name)
		}
	}
}

func TestCaptions0105_EffectivePrompt(t *testing.T) {
	if captions.EffectivePrompt(nil) != captions.DefaultPrompt {
		t.Fatal("an unset prompt must select the default prompt")
	}
	own := "Describe the shot in one sentence."
	if captions.EffectivePrompt(&own) != own {
		t.Fatal("a set prompt must be sent unchanged")
	}
}

func nonNilStrings(v []string) []string {
	if v == nil {
		return []string{}
	}
	return v
}

func nonNilMap(m map[string]string) map[string]string {
	if m == nil {
		return map[string]string{}
	}
	return m
}
