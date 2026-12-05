package tests

import (
	"strings"
	"testing"

	"github.com/dirstral/dir2mcp/internal/config"
	"github.com/dirstral/dir2mcp/internal/provider"
)

// SPEC §8.1.11 (spec 0.110.0, dir2mcp #1207): the chat request keys of a kind
// openai profile (chat_reasoning_effort, chat_max_tokens,
// chat_reasoning_tokens), how they load and merge, and their CONFIG_INVALID
// rules.

// thinkerYAML is a user profile for a reasoning model behind an
// OpenAI-compatible endpoint, with the given chat request keys.
func thinkerYAML(keys string) string {
	return "providers:\n  thinker:\n    kind: openai\n    base_url: http://127.0.0.1:8000/v1\n" +
		"    chat_model: reasoner\n" + keys
}

func chatKeysProfile(t *testing.T, cfg config.Config, name string) provider.Profile {
	t.Helper()
	p, ok := cfg.Providers().ByName()[name]
	if !ok {
		t.Fatalf("profile %q not resolved", name)
	}
	return p
}

func TestChatRequestKeys1207_Load(t *testing.T) {
	clearVisionKeys(t)
	cfg, err := captionsLoad(t, thinkerYAML(
		"    chat_reasoning_effort: low\n    chat_max_tokens: 8192\n    chat_reasoning_tokens: 4096\n"))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	p := chatKeysProfile(t, cfg, "thinker")
	if p.ChatReasoningEffort != "low" || p.ChatMaxTokens != 8192 || p.ChatReasoningTokens != 4096 {
		t.Fatalf("profile = effort %q max %d reasoning %d", p.ChatReasoningEffort, p.ChatMaxTokens, p.ChatReasoningTokens)
	}
}

// With no key set, every profile carries the zero values, so a request is the
// request of earlier versions.
func TestChatRequestKeys1207_AbsentIsZero(t *testing.T) {
	clearVisionKeys(t)
	cfg, err := captionsLoad(t, thinkerYAML(""))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	for name, p := range cfg.Providers().ByName() {
		if p.ChatReasoningEffort != "" || p.ChatMaxTokens != 0 || p.ChatReasoningTokens != 0 {
			t.Fatalf("profile %q has chat request keys with none set: %+v", name, p)
		}
	}
}

// A YAML integer effort is its decimal string; a YAML null is the same as an
// absent key.
func TestChatRequestKeys1207_EffortScalarForms(t *testing.T) {
	clearVisionKeys(t)
	for _, tc := range []struct {
		name, value, want string
	}{
		{"integer", "50", "50"},
		{"quoted integer", `"50"`, "50"},
		{"hex integer", "0x32", "50"},
		{"null", "null", ""},
		{"tilde", "~", ""},
		{"word with dash", "x-high_2", "x-high_2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := captionsLoad(t, thinkerYAML("    chat_reasoning_effort: "+tc.value+"\n"))
			if err != nil {
				t.Fatalf("load: %v", err)
			}
			if got := chatKeysProfile(t, cfg, "thinker").ChatReasoningEffort; got != tc.want {
				t.Fatalf("effort = %q, want %q", got, tc.want)
			}
		})
	}
}

// A user entry for a built-in profile merges per key: the chat request keys
// are added, and the built-in's kind, base_url and chat_model stay.
func TestChatRequestKeys1207_MergeOverBuiltin(t *testing.T) {
	clearVisionKeys(t)
	cfg, err := captionsLoad(t, "providers:\n  mistral:\n    chat_reasoning_effort: none\n    chat_reasoning_tokens: 512\n")
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	p := chatKeysProfile(t, cfg, "mistral")
	if p.ChatReasoningEffort != "none" || p.ChatReasoningTokens != 512 || p.ChatMaxTokens != 0 {
		t.Fatalf("merged keys = effort %q reasoning %d max %d", p.ChatReasoningEffort, p.ChatReasoningTokens, p.ChatMaxTokens)
	}
	if p.Kind != provider.KindOpenAI || p.ChatModel != "mistral-small-2506" || !strings.Contains(p.BaseURL, "mistral.ai") {
		t.Fatalf("the built-in fields must stay: kind %q chat_model %q base_url %q", p.Kind, p.ChatModel, p.BaseURL)
	}
}

func TestChatRequestKeys1207_Invalid(t *testing.T) {
	clearVisionKeys(t)
	for _, tc := range []struct {
		name string
		body string
		want []string
	}{
		{"kind not openai", "providers:\n  anthropic:\n    chat_reasoning_effort: low\n",
			[]string{`"anthropic"`, "chat_reasoning_effort", "kind openai only"}},
		{"kind not openai (budget key)", "providers:\n  gem:\n    kind: gemini\n    chat_max_tokens: 100\n",
			[]string{`"gem"`, "chat_max_tokens", `"gemini"`}},
		{"empty effort", thinkerYAML("    chat_reasoning_effort: \"\"\n"),
			[]string{`"thinker"`, "chat_reasoning_effort", "empty"}},
		{"blank effort", thinkerYAML("    chat_reasoning_effort: \"  \"\n"),
			[]string{`"thinker"`, "chat_reasoning_effort", "empty"}},
		{"effort with a space", thinkerYAML("    chat_reasoning_effort: very low\n"),
			[]string{`"thinker"`, "chat_reasoning_effort", "not a token"}},
		{"effort too long", thinkerYAML("    chat_reasoning_effort: " + strings.Repeat("a", 33) + "\n"),
			[]string{`"thinker"`, "chat_reasoning_effort", "not a token"}},
		{"effort list", thinkerYAML("    chat_reasoning_effort: [low]\n"),
			[]string{`"thinker"`, "chat_reasoning_effort", "string or an integer"}},
		{"effort map", thinkerYAML("    chat_reasoning_effort: {type: disabled}\n"),
			[]string{`"thinker"`, "chat_reasoning_effort", "string or an integer"}},
		{"effort bool", thinkerYAML("    chat_reasoning_effort: false\n"),
			[]string{`"thinker"`, "chat_reasoning_effort", "bool"}},
		{"effort float", thinkerYAML("    chat_reasoning_effort: 0.5\n"),
			[]string{`"thinker"`, "chat_reasoning_effort", "float"}},
		{"max tokens zero", thinkerYAML("    chat_max_tokens: 0\n"),
			[]string{`"thinker"`, "chat_max_tokens", "at least 1"}},
		{"max tokens negative", thinkerYAML("    chat_max_tokens: -5\n"),
			[]string{`"thinker"`, "chat_max_tokens", "at least 1"}},
		{"reasoning tokens negative", thinkerYAML("    chat_reasoning_tokens: -1\n"),
			[]string{`"thinker"`, "chat_reasoning_tokens", "negative"}},
		// A token count is a YAML integer. Decoded straight into an int, yaml.v3
		// truncated a float (-0.5 became 0 and passed the negative check), and a
		// list or a bool failed the load with a decode error that named neither
		// the profile nor the key.
		{"max tokens fraction", thinkerYAML("    chat_max_tokens: 1.5\n"),
			[]string{`"thinker"`, "chat_max_tokens", "integer", "float"}},
		{"reasoning tokens negative fraction", thinkerYAML("    chat_reasoning_tokens: -0.5\n"),
			[]string{`"thinker"`, "chat_reasoning_tokens", "integer", "float"}},
		{"max tokens list", thinkerYAML("    chat_max_tokens: [8192]\n"),
			[]string{`"thinker"`, "chat_max_tokens", "integer", "seq"}},
		{"reasoning tokens bool", thinkerYAML("    chat_reasoning_tokens: false\n"),
			[]string{`"thinker"`, "chat_reasoning_tokens", "integer", "bool"}},
		{"max tokens quoted", thinkerYAML("    chat_max_tokens: \"4096\"\n"),
			[]string{`"thinker"`, "chat_max_tokens", "integer", "str"}},
		{"reasoning tokens out of range", thinkerYAML("    chat_reasoning_tokens: 18446744073709551615\n"),
			[]string{`"thinker"`, "chat_reasoning_tokens", "out of range"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := captionsLoad(t, tc.body)
			if err == nil {
				t.Fatalf("want CONFIG_INVALID, got nil")
			}
			if !strings.Contains(err.Error(), "CONFIG_INVALID") {
				t.Fatalf("err = %v, want CONFIG_INVALID", err)
			}
			for _, w := range tc.want {
				if !strings.Contains(err.Error(), w) {
					t.Fatalf("err = %v, want it to contain %q", err, w)
				}
			}
		})
	}
}

// chat_reasoning_tokens 0 is valid (no allowance), and so is a profile that
// sets only the allowance.
func TestChatRequestKeys1207_ZeroAllowanceValid(t *testing.T) {
	clearVisionKeys(t)
	if _, err := captionsLoad(t, thinkerYAML("    chat_reasoning_tokens: 0\n")); err != nil {
		t.Fatalf("chat_reasoning_tokens 0 must be valid: %v", err)
	}
}

// The integer edges stay valid: a cap of 1 and an allowance of 0. A YAML null
// is the same as an absent key, and a hex integer is its value.
func TestChatRequestKeys1207_TokenCountScalarForms(t *testing.T) {
	clearVisionKeys(t)
	for _, tc := range []struct {
		name, keys         string
		wantMax, wantAllow int
	}{
		{"cap of one", "    chat_max_tokens: 1\n", 1, 0},
		{"allowance of zero", "    chat_reasoning_tokens: 0\n", 0, 0},
		{"null cap", "    chat_max_tokens: null\n", 0, 0},
		{"tilde allowance", "    chat_reasoning_tokens: ~\n", 0, 0},
		{"hex allowance", "    chat_reasoning_tokens: 0x400\n", 0, 1024},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := captionsLoad(t, thinkerYAML(tc.keys))
			if err != nil {
				t.Fatalf("load: %v", err)
			}
			p := chatKeysProfile(t, cfg, "thinker")
			if p.ChatMaxTokens != tc.wantMax || p.ChatReasoningTokens != tc.wantAllow {
				t.Fatalf("max %d allowance %d, want %d and %d", p.ChatMaxTokens, p.ChatReasoningTokens, tc.wantMax, tc.wantAllow)
			}
		})
	}
}

// The contextual binding follows the chat_reasoning_effort and the
// chat_reasoning_tokens of the generator's profile (SPEC §8.1.4): each changes
// the ctx token. chat_max_tokens does not, and neither does an allowance of 0.
func TestChatRequestKeys1207_ContextualBindingFollowsTheKeys(t *testing.T) {
	t.Setenv("MISTRAL_API_KEY", "mk")
	const on = "retrieval:\n  contextual:\n    enabled: true\n"
	bind := func(keys string) config.ContextualBinding {
		t.Helper()
		b := loadCfg(t, on+"providers:\n  mistral:\n"+keys).ContextualBinding()
		if !b.Active {
			t.Fatalf("binding with %q must be active", keys)
		}
		return b
	}
	plain := loadCfg(t, on).ContextualBinding()
	if !plain.Active {
		t.Fatal("the plain binding must be active")
	}
	for _, tc := range []struct {
		keys   string
		change bool
	}{
		{"    chat_reasoning_effort: low\n", true},
		{"    chat_reasoning_tokens: 4096\n", true},
		{"    chat_reasoning_tokens: 0\n", false},
		{"    chat_max_tokens: 8192\n", false},
	} {
		if got := bind(tc.keys).Identity != plain.Identity; got != tc.change {
			t.Fatalf("%q: identity changed = %v, want %v", tc.keys, got, tc.change)
		}
	}
}
