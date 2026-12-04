package tests

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dirstral/dir2mcp/internal/config"
)

// SPEC §8.13.1 (spec 0.108.0): the media.synopsis keys, the model.synopsis
// binding, their defaults and their CONFIG_INVALID rules.

const synopsisChatYAML = "providers:\n  long-ctx:\n    kind: openai\n    base_url: http://127.0.0.1:8001/v1\n" +
	"    chat_model: long-model\n"

func TestMediaSynopsis0108_Defaults(t *testing.T) {
	cfg := config.Default()
	if cfg.SynopsisEnabled || cfg.SynopsisPrompt != nil || cfg.SynopsisFinalPrompt != nil ||
		cfg.SynopsisMaxInputChars != 200000 || cfg.SynopsisMaxOutputTokens != 4096 || cfg.SynopsisIncludeCaptions {
		t.Fatalf("defaults = %v %v %v %d %d %v", cfg.SynopsisEnabled, cfg.SynopsisPrompt, cfg.SynopsisFinalPrompt,
			cfg.SynopsisMaxInputChars, cfg.SynopsisMaxOutputTokens, cfg.SynopsisIncludeCaptions)
	}
	cfg.RootDir = t.TempDir()
	if err := cfg.Validate(); err != nil {
		t.Fatalf("the defaults must validate: %v", err)
	}
}

func TestMediaSynopsis0108_KeysLoad(t *testing.T) {
	clearVisionKeys(t)
	for _, tc := range []struct {
		name string
		body string
	}{
		{"nested", "media:\n  synopsis:\n    enabled: true\n    prompt: \"Notes.\\nJSON.\"\n    final_prompt: Final.\n" +
			"    max_input_chars: 50000\n    max_output_tokens: 1024\n    include_captions: true\n"},
		{"dotted", "media.synopsis.enabled: true\nmedia.synopsis.prompt: \"Notes.\\nJSON.\"\nmedia.synopsis.final_prompt: Final.\n" +
			"media.synopsis.max_input_chars: 50000\nmedia.synopsis.max_output_tokens: 1024\nmedia.synopsis.include_captions: true\n"},
		{"underscore", "media_synopsis_enabled: true\nmedia_synopsis_prompt: \"Notes.\\nJSON.\"\nmedia_synopsis_final_prompt: Final.\n" +
			"media_synopsis_max_input_chars: 50000\nmedia_synopsis_max_output_tokens: 1024\nmedia_synopsis_include_captions: true\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := captionsLoad(t, synopsisChatYAML+"model:\n  synopsis:\n    provider: long-ctx\n"+tc.body)
			if err != nil {
				t.Fatalf("load: %v", err)
			}
			if !cfg.SynopsisEnabled || cfg.SynopsisPrompt == nil || *cfg.SynopsisPrompt != "Notes.\nJSON." ||
				cfg.SynopsisFinalPrompt == nil || *cfg.SynopsisFinalPrompt != "Final." ||
				cfg.SynopsisMaxInputChars != 50000 || cfg.SynopsisMaxOutputTokens != 1024 || !cfg.SynopsisIncludeCaptions {
				t.Fatalf("loaded = %+v", cfg)
			}
		})
	}
}

func TestMediaSynopsis0108_Binding(t *testing.T) {
	clearVisionKeys(t)
	// Unset model.synopsis.provider: the chat binding, its provider and its
	// model.
	cfg := loadCfg(t, "version: 1\n"+synopsisChatYAML+"model:\n  chat:\n    provider: long-ctx\n    model: chat-small\n")
	p, ok, err := cfg.Providers().ResolveSynopsis()
	if err != nil || !ok || p.Name != "long-ctx" || p.ChatModel != "chat-small" {
		t.Fatalf("chat binding: %+v %v %v", p, ok, err)
	}
	// Set: that profile and model.synopsis.model, else its chat_model.
	cfg = loadCfg(t, "version: 1\n"+synopsisChatYAML+
		"model:\n  chat:\n    provider: long-ctx\n    model: chat-small\n  synopsis:\n    provider: long-ctx\n")
	if p, ok, err = cfg.Providers().ResolveSynopsis(); err != nil || !ok || p.ChatModel != "long-model" {
		t.Fatalf("set provider: %+v %v %v", p, ok, err)
	}
	cfg = loadCfg(t, "version: 1\n"+synopsisChatYAML+"model:\n  synopsis:\n    provider: long-ctx\n    model: other-model\n")
	if p, ok, err = cfg.Providers().ResolveSynopsis(); err != nil || !ok || p.ChatModel != "other-model" {
		t.Fatalf("set provider and model: %+v %v %v", p, ok, err)
	}
}

func TestMediaSynopsis0108_ConfigInvalid(t *testing.T) {
	clearVisionKeys(t)
	for _, tc := range []struct {
		name string
		want string
		body string
	}{
		{"enabled with no chat provider", "media.synopsis.enabled", "media:\n  synopsis:\n    enabled: true\n"},
		{"provider names no profile", "model.synopsis.provider \"nope\"", "model:\n  synopsis:\n    provider: nope\n"},
		{"provider kind cannot chat", "model.synopsis.provider \"elevenlabs\"", "model:\n  synopsis:\n    provider: elevenlabs\n"},
		{"provider with no model", "no synopsis model", "model:\n  synopsis:\n    provider: openai\n"},
		{"empty prompt", "media.synopsis.prompt", "media:\n  synopsis:\n    prompt: \"  \"\n"},
		{"empty final prompt", "media.synopsis.final_prompt", "media.synopsis.final_prompt: ''\n"},
		{"max input chars below 4000", "media.synopsis.max_input_chars", "media:\n  synopsis:\n    max_input_chars: 3999\n"},
		{"max output tokens below 256", "media.synopsis.max_output_tokens", "media:\n  synopsis:\n    max_output_tokens: 255\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := captionsLoad(t, "version: 1\n"+tc.body)
			if err == nil || !strings.Contains(err.Error(), "CONFIG_INVALID") || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want a CONFIG_INVALID naming %s", err, tc.want)
			}
		})
	}
}

func TestMediaSynopsis0108_ValidConfigurations(t *testing.T) {
	clearVisionKeys(t)
	for _, tc := range []struct {
		name string
		body string
	}{
		{"enabled with a local synopsis binding", synopsisChatYAML +
			"model:\n  synopsis:\n    provider: long-ctx\nmedia:\n  synopsis:\n    enabled: true\n    max_input_chars: 4000\n    max_output_tokens: 256\n"},
		// A named profile with no credential is a binding that is valid but
		// off: the pass logs one warning and writes no synopsis.
		{"enabled with a synopsis binding that has no credential",
			"model:\n  synopsis:\n    provider: gemini\nmedia:\n  synopsis:\n    enabled: true\n"},
		{"enabled with a chat binding that has no credential",
			"model:\n  chat:\n    provider: gemini\nmedia:\n  synopsis:\n    enabled: true\n"},
		{"disabled needs no provider", "media:\n  synopsis:\n    enabled: false\n"},
		// With model.synopsis.provider unset, the synopsis binding is the
		// chat binding. While the step is off, a chat binding that names a
		// missing profile is not a synopsis error.
		{"disabled with a chat binding to a missing profile",
			"model:\n  chat:\n    provider: no-such-profile\nmedia:\n  synopsis:\n    enabled: false\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := captionsLoad(t, "version: 1\n"+tc.body); err != nil {
				t.Fatalf("load: %v", err)
			}
		})
	}
	t.Run("enabled with an auto-selected chat profile", func(t *testing.T) {
		t.Setenv("OPENAI_API_KEY", "sk-test")
		if _, err := captionsLoad(t, "version: 1\nmedia:\n  synopsis:\n    enabled: true\n"); err != nil {
			t.Fatalf("load: %v", err)
		}
	})
}

// TestMediaSynopsis0108_SnapshotRoundTrips: the snapshot writer's flat
// spellings must load back, and an unset prompt stays unset.
func TestMediaSynopsis0108_SnapshotRoundTrips(t *testing.T) {
	clearVisionKeys(t)
	cfg := config.Default()
	cfg.RootDir = t.TempDir()
	cfg.SynopsisMaxInputChars = 8000
	cfg.SynopsisMaxOutputTokens = 512
	cfg.SynopsisIncludeCaptions = true
	got, raw := synopsisSaveAndLoad(t, cfg)
	if strings.Contains(raw, "media_synopsis_prompt") || strings.Contains(raw, "media_synopsis_final_prompt") {
		t.Fatalf("an unset prompt was written:\n%s", raw)
	}
	if got.SynopsisEnabled || got.SynopsisPrompt != nil || got.SynopsisMaxInputChars != 8000 ||
		got.SynopsisMaxOutputTokens != 512 || !got.SynopsisIncludeCaptions {
		t.Fatalf("round trip = %+v", got)
	}
	prompt, final := "Write \"notes\": JSON.\nNo prose.", "Final # not a comment"
	cfg.SynopsisPrompt, cfg.SynopsisFinalPrompt = &prompt, &final
	got, _ = synopsisSaveAndLoad(t, cfg)
	if got.SynopsisPrompt == nil || *got.SynopsisPrompt != prompt || got.SynopsisFinalPrompt == nil || *got.SynopsisFinalPrompt != final {
		t.Fatalf("the prompts did not round-trip: %v %v", got.SynopsisPrompt, got.SynopsisFinalPrompt)
	}
}

// synopsisSaveAndLoad saves cfg and loads the file. It returns the loaded
// config and the saved text.
func synopsisSaveAndLoad(t *testing.T, cfg config.Config) (config.Config, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), ".dir2mcp.yaml")
	if err := config.SaveFile(path, cfg); err != nil {
		t.Fatalf("SaveFile: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	got, err := config.LoadFile(path)
	if err != nil {
		t.Fatalf("LoadFile: %v", err)
	}
	return got, string(raw)
}
