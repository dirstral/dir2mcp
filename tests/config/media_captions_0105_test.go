package tests

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dirstral/dir2mcp/internal/config"
	"gopkg.in/yaml.v3"
)

// SPEC §8.11.1 (spec 0.105.0): the media.captions keys, their defaults and
// their CONFIG_INVALID rules.

const captionsVisionYAML = "providers:\n  local-vl:\n    kind: openai\n    base_url: http://127.0.0.1:8000/v1\n" +
	"    vision_model: qwen-vl\nmodel:\n  vision:\n    provider: local-vl\n"

func TestMediaCaptions0105_Defaults(t *testing.T) {
	cfg := config.Default()
	if cfg.CaptionsEnabled || cfg.CaptionsPrompt != nil || cfg.CaptionsImageHeight != 720 || cfg.CaptionsMaxImages != 1 {
		t.Fatalf("defaults = enabled %v prompt %v height %d max_images %d",
			cfg.CaptionsEnabled, cfg.CaptionsPrompt, cfg.CaptionsImageHeight, cfg.CaptionsMaxImages)
	}
	cfg.RootDir = t.TempDir()
	if err := cfg.Validate(); err != nil {
		t.Fatalf("the defaults must validate: %v", err)
	}
}

// captionsLoad writes body and loads it; LoadFile validates, so a
// CONFIG_INVALID body returns its error here.
func captionsLoad(t *testing.T, body string) (config.Config, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), ".dir2mcp.yaml")
	writeFile(t, path, body)
	cfg, err := config.LoadFile(path)
	if err != nil {
		return cfg, err
	}
	cfg.RootDir = t.TempDir()
	return cfg, cfg.Validate()
}

func TestMediaCaptions0105_KeysLoad(t *testing.T) {
	clearVisionKeys(t)
	for _, tc := range []struct {
		name string
		body string
	}{
		{"nested", "media:\n  captions:\n    enabled: true\n    prompt: \"Describe the shot.\\nBe brief.\"\n" +
			"    image_height: 480\n    max_images: 3\n"},
		{"dotted", "media.captions.enabled: true\nmedia.captions.prompt: \"Describe the shot.\\nBe brief.\"\n" +
			"media.captions.image_height: 480\nmedia.captions.max_images: 3\n"},
		{"underscore", "media_captions_enabled: true\nmedia_captions_prompt: \"Describe the shot.\\nBe brief.\"\n" +
			"media_captions_image_height: 480\nmedia_captions_max_images: 3\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := captionsLoad(t, captionsVisionYAML+"media.shots.detector: ffmpeg\n"+tc.body)
			if err != nil {
				t.Fatalf("load: %v", err)
			}
			if !cfg.CaptionsEnabled || cfg.CaptionsPrompt == nil || *cfg.CaptionsPrompt != "Describe the shot.\nBe brief." ||
				cfg.CaptionsImageHeight != 480 || cfg.CaptionsMaxImages != 3 {
				t.Fatalf("loaded = enabled %v prompt %v height %d max_images %d",
					cfg.CaptionsEnabled, cfg.CaptionsPrompt, cfg.CaptionsImageHeight, cfg.CaptionsMaxImages)
			}
		})
	}
}

// TestMediaCaptions0105_UnsetAndEmptyPrompt: an unset prompt is the default
// prompt; a prompt that is set but empty or only whitespace is CONFIG_INVALID.
func TestMediaCaptions0105_UnsetAndEmptyPrompt(t *testing.T) {
	unset, err := captionsLoad(t, "media:\n  captions:\n    image_height: 720\n")
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if unset.CaptionsPrompt != nil {
		t.Fatalf("an unset prompt loaded as %q, want nil", *unset.CaptionsPrompt)
	}
	for _, body := range []string{
		"media:\n  captions:\n    prompt: \"\"\n",
		"media:\n  captions:\n    prompt: \"   \"\n",
		"media:\n  captions:\n    prompt:\n",
		"media.captions.prompt: ''\n",
	} {
		_, err := captionsLoad(t, body)
		if err == nil || !strings.Contains(err.Error(), "CONFIG_INVALID") || !strings.Contains(err.Error(), "media.captions.prompt") {
			t.Fatalf("%q: err = %v, want a CONFIG_INVALID naming media.captions.prompt", body, err)
		}
	}
}

func TestMediaCaptions0105_ConfigInvalid(t *testing.T) {
	clearVisionKeys(t)
	for _, tc := range []struct {
		name string
		want string
		body string
	}{
		{"enabled without shots", "media.shots.detector", captionsVisionYAML +
			"media:\n  captions:\n    enabled: true\n"},
		{"enabled without a vision provider", "model.vision.provider",
			"media:\n  shots:\n    detector: ffmpeg\n  captions:\n    enabled: true\n"},
		{"image height below 64", "media.captions.image_height",
			"media:\n  captions:\n    image_height: 63\n"},
		{"max images zero", "media.captions.max_images",
			"media:\n  captions:\n    max_images: 0\n"},
		{"max images above eight", "media.captions.max_images",
			"media:\n  captions:\n    max_images: 9\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := captionsLoad(t, "version: 1\n"+tc.body)
			if err == nil {
				t.Fatalf("expected CONFIG_INVALID naming %s", tc.want)
			}
			if !strings.Contains(err.Error(), "CONFIG_INVALID") || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want a CONFIG_INVALID naming %s", err, tc.want)
			}
		})
	}
}

func TestMediaCaptions0105_ValidConfigurations(t *testing.T) {
	clearVisionKeys(t)
	for _, tc := range []struct {
		name string
		body string
	}{
		{"enabled with shots and a local vision binding", captionsVisionYAML +
			"media:\n  shots:\n    detector: ffmpeg\n  captions:\n    enabled: true\n    max_images: 8\n    image_height: 64\n"},
		// A named profile with no credential is not a configuration error: the
		// captions pass logs one warning and captions nothing (SPEC §8.11.1).
		{"enabled with a vision binding that has no credential",
			"model:\n  vision:\n    provider: gemini\n    model: gemini-2.5-flash\n" +
				"media:\n  shots:\n    detector: ffmpeg\n  captions:\n    enabled: true\n"},
		{"disabled needs neither shots nor vision", "media:\n  captions:\n    enabled: false\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := captionsLoad(t, "version: 1\n"+tc.body); err != nil {
				t.Fatalf("load: %v", err)
			}
		})
	}
}

// TestMediaCaptions0105_SnapshotRoundTrips: the snapshot writer's flat
// spellings must load back. An unset prompt stays unset: writing it as an
// empty value would read back as a set, empty prompt and fail validation.
// The snapshot does not hold the provider and model blocks, so the test adds
// the vision binding back before it loads the file.
func TestMediaCaptions0105_SnapshotRoundTrips(t *testing.T) {
	clearVisionKeys(t)
	cfg, err := captionsLoad(t, "version: 1\n"+captionsVisionYAML+"media.shots.detector: ffmpeg\n")
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	cfg.CaptionsEnabled = true
	cfg.CaptionsImageHeight = 480
	cfg.CaptionsMaxImages = 2
	got, raw := captionsSaveAndLoad(t, cfg)
	if strings.Contains(raw, "media_captions_prompt") {
		t.Fatalf("an unset prompt was written:\n%s", raw)
	}
	if !got.CaptionsEnabled || got.CaptionsPrompt != nil || got.CaptionsImageHeight != 480 || got.CaptionsMaxImages != 2 {
		t.Fatalf("round trip = enabled %v prompt %v height %d max_images %d",
			got.CaptionsEnabled, got.CaptionsPrompt, got.CaptionsImageHeight, got.CaptionsMaxImages)
	}

	prompt := "Describe the shot.\nName the \"place\"."
	cfg.CaptionsPrompt = &prompt
	got, _ = captionsSaveAndLoad(t, cfg)
	if got.CaptionsPrompt == nil || *got.CaptionsPrompt != prompt {
		t.Fatalf("the prompt did not round-trip: %v", got.CaptionsPrompt)
	}
}

// captionsSaveAndLoad saves cfg, adds the vision binding back and loads the
// file. It returns the loaded config and the saved text.
func captionsSaveAndLoad(t *testing.T, cfg config.Config) (config.Config, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), ".dir2mcp.yaml")
	if err := config.SaveFile(path, cfg); err != nil {
		t.Fatalf("SaveFile: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, path, string(raw)+captionsVisionYAML)
	got, err := config.LoadFile(path)
	if err != nil {
		t.Fatalf("LoadFile: %v", err)
	}
	return got, string(raw)
}

// TestMediaCaptions0105_PromptRoundTripsAsValidYAML: a valid prompt can hold
// YAML syntax. The snapshot must quote it, so the file is valid YAML, and it
// must load back to the same prompt.
func TestMediaCaptions0105_PromptRoundTripsAsValidYAML(t *testing.T) {
	clearVisionKeys(t)
	cfg, err := captionsLoad(t, "version: 1\n"+captionsVisionYAML+"media.shots.detector: ffmpeg\n")
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	cfg.CaptionsEnabled = true
	for _, prompt := range []string{
		"Describe the shot: include visible text",
		"Describe the shot #1 and the next",
		`Say "wide" or 'close-up'`,
		`Use a backslash \ and a literal \n here`,
		"Line one.\nLine two: \"quoted\" # not a comment\n\tindented",
		"- a list marker",
		"{not: a map}",
		"ends with a colon:",
		"  edge spaces  ",
	} {
		p := prompt
		cfg.CaptionsPrompt = &p
		got, raw := captionsSaveAndLoad(t, cfg)
		if got.CaptionsPrompt == nil || *got.CaptionsPrompt != prompt {
			t.Fatalf("prompt %q loaded back as %v", prompt, got.CaptionsPrompt)
		}
		var doc map[string]any
		if err := yaml.Unmarshal([]byte(raw), &doc); err != nil {
			t.Fatalf("prompt %q: the snapshot is not valid YAML: %v", prompt, err)
		}
		if doc["media_captions_prompt"] != prompt {
			t.Fatalf("prompt %q: a YAML reader reads %q", prompt, doc["media_captions_prompt"])
		}
	}
}
