package tests

import (
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dirstral/dir2mcp/internal/config"
)

// SPEC §8.12.1 (spec 0.106.0): the media.onscreen_text keys, their defaults
// and their CONFIG_INVALID rules.

func TestMediaOnscreenText0106_Defaults(t *testing.T) {
	cfg := config.Default()
	if cfg.OnscreenTextEngine != "off" || cfg.OnscreenTextBaseURL != "" || cfg.OnscreenTextIntervalS != 2.0 ||
		cfg.OnscreenTextImageHeight != 720 || cfg.OnscreenTextMinScore != 0.6 || cfg.OnscreenTextPersistentShare != 0.5 ||
		cfg.OnscreenTextTimeout != 10*time.Minute || cfg.OnscreenTextTimeoutPerMediaSecond != 1.0 {
		t.Fatalf("defaults = %q %q %v %d %v %v %v %v", cfg.OnscreenTextEngine, cfg.OnscreenTextBaseURL,
			cfg.OnscreenTextIntervalS, cfg.OnscreenTextImageHeight, cfg.OnscreenTextMinScore,
			cfg.OnscreenTextPersistentShare, cfg.OnscreenTextTimeout, cfg.OnscreenTextTimeoutPerMediaSecond)
	}
	cfg.RootDir = t.TempDir()
	if err := cfg.Validate(); err != nil {
		t.Fatalf("the defaults must validate: %v", err)
	}
}

// onscreenLoad writes body and loads it; it returns the CONFIG_INVALID error
// of LoadFile or of Validate.
func onscreenLoad(t *testing.T, body string) (config.Config, error) {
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

func TestMediaOnscreenText0106_KeysLoad(t *testing.T) {
	keys := []string{"engine: serve", "base_url: http://127.0.0.1:8766", "interval_s: 1.5", "image_height: 480",
		"min_score: 0.7", "persistent_share: 0.4", "timeout: 3m", "timeout_per_media_second: 0.5"}
	var nested, dotted, flat strings.Builder
	nested.WriteString("media:\n  onscreen_text:\n")
	for _, kv := range keys {
		nested.WriteString("    " + kv + "\n")
		dotted.WriteString("media.onscreen_text." + kv + "\n")
		flat.WriteString("media_onscreen_text_" + kv + "\n")
	}
	for name, body := range map[string]string{"nested": nested.String(), "dotted": dotted.String(), "underscore": flat.String()} {
		t.Run(name, func(t *testing.T) {
			cfg, err := onscreenLoad(t, "media.shots.detector: ffmpeg\n"+body)
			if err != nil {
				t.Fatalf("load: %v", err)
			}
			if cfg.OnscreenTextEngine != "serve" || cfg.OnscreenTextBaseURL != "http://127.0.0.1:8766" ||
				cfg.OnscreenTextIntervalS != 1.5 || cfg.OnscreenTextImageHeight != 480 || cfg.OnscreenTextMinScore != 0.7 ||
				cfg.OnscreenTextPersistentShare != 0.4 || cfg.OnscreenTextTimeout != 3*time.Minute ||
				cfg.OnscreenTextTimeoutPerMediaSecond != 0.5 {
				t.Fatalf("loaded = %+v", cfg)
			}
		})
	}
}

func TestMediaOnscreenText0106_ConfigInvalid(t *testing.T) {
	const serve = "media:\n  shots:\n    detector: ffmpeg\n  onscreen_text:\n    engine: serve\n"
	for _, tc := range []struct {
		name string
		want string
		body string
	}{
		{"unknown engine", "media.onscreen_text.engine", "media:\n  onscreen_text:\n    engine: tesseract\n"},
		{"serve without shots", "media.shots.detector",
			"media:\n  onscreen_text:\n    engine: serve\n    base_url: http://127.0.0.1:8766\n"},
		{"serve without a base_url", "media.onscreen_text.base_url", serve},
		{"serve with a relative base_url", "media.onscreen_text.base_url", serve + "    base_url: /ocr\n"},
		{"serve with an ftp base_url", "media.onscreen_text.base_url", serve + "    base_url: ftp://host\n"},
		{"interval below 0.5", "media.onscreen_text.interval_s", "media:\n  onscreen_text:\n    interval_s: 0.4\n"},
		{"image height below 64", "media.onscreen_text.image_height", "media:\n  onscreen_text:\n    image_height: 63\n"},
		{"min score below 0", "media.onscreen_text.min_score", "media:\n  onscreen_text:\n    min_score: -0.1\n"},
		{"min score above 1", "media.onscreen_text.min_score", "media:\n  onscreen_text:\n    min_score: 1.01\n"},
		{"persistent share 0", "media.onscreen_text.persistent_share", "media:\n  onscreen_text:\n    persistent_share: 0\n"},
		{"persistent share above 1", "media.onscreen_text.persistent_share", "media:\n  onscreen_text:\n    persistent_share: 1.5\n"},
		{"non-finite interval", "media.onscreen_text.interval_s", "media:\n  onscreen_text:\n    interval_s: NaN\n"},
		{"negative timeout", "media.onscreen_text.timeout", "media:\n  onscreen_text:\n    timeout: -1s\n"},
		{"negative ratio", "media.onscreen_text.timeout_per_media_second",
			"media:\n  onscreen_text:\n    timeout_per_media_second: -1\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := onscreenLoad(t, "version: 1\n"+tc.body)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want an error naming %s", err, tc.want)
			}
		})
	}
}

// TestMediaOnscreenText0106_ProgrammaticNonFinite: a config built in code
// gets the same finite-number rule as a file.
func TestMediaOnscreenText0106_ProgrammaticNonFinite(t *testing.T) {
	for name, set := range map[string]func(*config.Config){
		"interval_s inf":       func(c *config.Config) { c.OnscreenTextIntervalS = math.Inf(1) },
		"min_score nan":        func(c *config.Config) { c.OnscreenTextMinScore = math.NaN() },
		"persistent_share nan": func(c *config.Config) { c.OnscreenTextPersistentShare = math.NaN() },
		// SaveFile would write +Inf, which LoadFile refuses.
		"timeout_per_media_second inf": func(c *config.Config) { c.OnscreenTextTimeoutPerMediaSecond = math.Inf(1) },
	} {
		cfg := config.Default()
		cfg.RootDir = t.TempDir()
		set(&cfg)
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "CONFIG_INVALID") {
			t.Fatalf("%s: err = %v, want CONFIG_INVALID", name, err)
		}
	}
}

// TestMediaOnscreenText0106_BaseURLErrorsDoNotRepeatTheURL: the error of a
// bad base_url never repeats it, so a credential in it stays out of logs.
func TestMediaOnscreenText0106_BaseURLErrorsDoNotRepeatTheURL(t *testing.T) {
	for _, raw := range []string{"http://user:hunter2@host:8766", "nothttp://hunter2"} {
		_, err := onscreenLoad(t, "media:\n  shots:\n    detector: ffmpeg\n  onscreen_text:\n    engine: serve\n    base_url: "+raw+"\n")
		if err == nil || !strings.Contains(err.Error(), "CONFIG_INVALID") {
			t.Fatalf("%s: err = %v, want CONFIG_INVALID", raw, err)
		}
		if strings.Contains(err.Error(), "hunter2") {
			t.Fatalf("the error repeats the URL: %v", err)
		}
	}
}

func TestMediaOnscreenText0106_ValidConfigurations(t *testing.T) {
	for name, body := range map[string]string{
		"serve with shots": "media:\n  shots:\n    detector: serve\n    base_url: http://127.0.0.1:8766\n" +
			"  onscreen_text:\n    engine: serve\n    base_url: https://ocr.internal:8443/api\n" +
			"    interval_s: 0.5\n    image_height: 64\n    min_score: 0\n    persistent_share: 1\n    timeout: 0s\n",
		"off needs no shots":       "media:\n  onscreen_text:\n    engine: off\n",
		"off ignores the base_url": "media:\n  onscreen_text:\n    base_url: not a url\n",
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := onscreenLoad(t, "version: 1\n"+body); err != nil {
				t.Fatalf("load: %v", err)
			}
		})
	}
}

// TestMediaOnscreenText0106_SnapshotRoundTrips: the snapshot writer's flat
// spellings load back. A token in the base_url query is not written.
func TestMediaOnscreenText0106_SnapshotRoundTrips(t *testing.T) {
	cfg, err := onscreenLoad(t, "version: 1\nmedia.shots.detector: ffmpeg\n")
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	cfg.OnscreenTextEngine = "serve"
	cfg.OnscreenTextBaseURL = "http://127.0.0.1:8766/api?token=abc"
	cfg.OnscreenTextIntervalS = 1.25
	cfg.OnscreenTextImageHeight = 540
	cfg.OnscreenTextMinScore = 0.75
	cfg.OnscreenTextPersistentShare = 0.3
	cfg.OnscreenTextTimeout = 90 * time.Second
	cfg.OnscreenTextTimeoutPerMediaSecond = 0.25
	path := filepath.Join(t.TempDir(), ".dir2mcp.yaml")
	if err := config.SaveFile(path, cfg); err != nil {
		t.Fatalf("SaveFile: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "token=abc") {
		t.Fatalf("the snapshot holds the base_url token:\n%s", raw)
	}
	got, err := config.LoadFile(path)
	if err != nil {
		t.Fatalf("LoadFile: %v", err)
	}
	if got.OnscreenTextEngine != "serve" || got.OnscreenTextBaseURL != "http://127.0.0.1:8766/api" ||
		got.OnscreenTextIntervalS != 1.25 || got.OnscreenTextImageHeight != 540 || got.OnscreenTextMinScore != 0.75 ||
		got.OnscreenTextPersistentShare != 0.3 || got.OnscreenTextTimeout != 90*time.Second ||
		got.OnscreenTextTimeoutPerMediaSecond != 0.25 {
		t.Fatalf("round trip = %+v", got)
	}
}

// TestMediaOnscreenText0106_SnapshotDropsSecretsOfAnInvalidBaseURL covers a
// base_url that validation accepts only because the engine is off: a relative
// URL with a token, a value that does not parse, an opaque URL and another
// scheme. Only an absolute http(s) URL with a host is persisted, so the
// snapshot never holds the token. The shots base_url uses the same rule.
func TestMediaOnscreenText0106_SnapshotDropsSecretsOfAnInvalidBaseURL(t *testing.T) {
	for _, tc := range []struct{ name, raw, want string }{
		{"relative with a query", "/ocr?token=example-secret#frag", ""},
		{"does not parse", "http://[::1%zz/ocr?token=example-secret", ""},
		{"opaque with credentials", "http:user:example-secret@host/ocr", ""},
		{"not http", "ftp://host/ocr?token=example-secret", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := onscreenLoad(t, "version: 1\n")
			if err != nil {
				t.Fatalf("load: %v", err)
			}
			cfg.OnscreenTextEngine = "off"
			cfg.OnscreenTextBaseURL = tc.raw
			cfg.ShotsBaseURL = tc.raw
			path := filepath.Join(t.TempDir(), ".dir2mcp.yaml")
			if err := config.SaveFile(path, cfg); err != nil {
				t.Fatalf("SaveFile: %v", err)
			}
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(raw), "example-secret") {
				t.Fatalf("the snapshot holds the token:\n%s", raw)
			}
			got, err := config.LoadFile(path)
			if err != nil {
				t.Fatalf("LoadFile: %v", err)
			}
			if got.OnscreenTextBaseURL != tc.want || got.ShotsBaseURL != tc.want {
				t.Fatalf("persisted base_url = %q (shots %q), want %q", got.OnscreenTextBaseURL, got.ShotsBaseURL, tc.want)
			}
		})
	}
}
