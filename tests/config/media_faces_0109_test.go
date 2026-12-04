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

// SPEC §8.14.1 (spec 0.109.0): the media.faces keys, their defaults and their
// CONFIG_INVALID rules. Face detection is off by default.

func TestMediaFaces0109_Defaults(t *testing.T) {
	cfg := config.Default()
	if cfg.FacesEngine != "off" || cfg.FacesBaseURL != "" || cfg.FacesImageHeight != 720 ||
		cfg.FacesMinScore != 0.6 || cfg.FacesMinFacePX != 24 || cfg.FacesMaxFacesPerFrame != 32 ||
		cfg.FacesTimeout != 10*time.Minute || cfg.FacesTimeoutPerMediaSecond != 1.0 {
		t.Fatalf("defaults = %q %q %d %v %d %d %v %v", cfg.FacesEngine, cfg.FacesBaseURL, cfg.FacesImageHeight,
			cfg.FacesMinScore, cfg.FacesMinFacePX, cfg.FacesMaxFacesPerFrame, cfg.FacesTimeout, cfg.FacesTimeoutPerMediaSecond)
	}
	cfg.RootDir = t.TempDir()
	if err := cfg.Validate(); err != nil {
		t.Fatalf("the defaults must validate: %v", err)
	}
}

func TestMediaFaces0109_KeysLoad(t *testing.T) {
	keys := []string{"engine: serve", "base_url: http://127.0.0.1:8766", "image_height: 480", "min_score: 0.7",
		"min_face_px: 16", "max_faces_per_frame: 8", "timeout: 3m", "timeout_per_media_second: 0.5"}
	var nested, dotted, flat strings.Builder
	nested.WriteString("media:\n  faces:\n")
	for _, kv := range keys {
		nested.WriteString("    " + kv + "\n")
		dotted.WriteString("media.faces." + kv + "\n")
		flat.WriteString("media_faces_" + kv + "\n")
	}
	for name, body := range map[string]string{"nested": nested.String(), "dotted": dotted.String(), "underscore": flat.String()} {
		t.Run(name, func(t *testing.T) {
			cfg, err := onscreenLoad(t, "media.shots.detector: ffmpeg\n"+body)
			if err != nil {
				t.Fatalf("load: %v", err)
			}
			if cfg.FacesEngine != "serve" || cfg.FacesBaseURL != "http://127.0.0.1:8766" || cfg.FacesImageHeight != 480 ||
				cfg.FacesMinScore != 0.7 || cfg.FacesMinFacePX != 16 || cfg.FacesMaxFacesPerFrame != 8 ||
				cfg.FacesTimeout != 3*time.Minute || cfg.FacesTimeoutPerMediaSecond != 0.5 {
				t.Fatalf("loaded = %q %q %d %v %d %d %v %v", cfg.FacesEngine, cfg.FacesBaseURL, cfg.FacesImageHeight,
					cfg.FacesMinScore, cfg.FacesMinFacePX, cfg.FacesMaxFacesPerFrame, cfg.FacesTimeout, cfg.FacesTimeoutPerMediaSecond)
			}
		})
	}
}

func TestMediaFaces0109_ConfigInvalid(t *testing.T) {
	const serve = "media:\n  shots:\n    detector: ffmpeg\n  faces:\n    engine: serve\n"
	for _, tc := range []struct {
		name string
		want string
		body string
	}{
		{"unknown engine", "media.faces.engine", "media:\n  faces:\n    engine: insightface\n"},
		{"serve without shots", "media.shots.detector",
			"media:\n  faces:\n    engine: serve\n    base_url: http://127.0.0.1:8766\n"},
		{"serve with shots off", "media.shots.detector",
			"media:\n  shots:\n    detector: off\n  faces:\n    engine: serve\n    base_url: http://127.0.0.1:8766\n"},
		{"serve without a base_url", "media.faces.base_url", serve},
		{"serve with a relative base_url", "media.faces.base_url", serve + "    base_url: /faces\n"},
		{"serve with no host", "media.faces.base_url", serve + "    base_url: http:///faces\n"},
		{"serve with an ftp base_url", "media.faces.base_url", serve + "    base_url: ftp://host\n"},
		{"serve with user information", "media.faces.base_url", serve + "    base_url: http://user@host:8766\n"},
		{"image height below 64", "media.faces.image_height", "media:\n  faces:\n    image_height: 63\n"},
		{"min score below 0", "media.faces.min_score", "media:\n  faces:\n    min_score: -0.1\n"},
		{"min score above 1", "media.faces.min_score", "media:\n  faces:\n    min_score: 1.01\n"},
		{"non-finite min score", "media.faces.min_score", "media:\n  faces:\n    min_score: NaN\n"},
		{"min face px below 8", "media.faces.min_face_px", "media:\n  faces:\n    min_face_px: 7\n"},
		{"max faces below 1", "media.faces.max_faces_per_frame", "media:\n  faces:\n    max_faces_per_frame: 0\n"},
		{"negative timeout", "media.faces.timeout", "media:\n  faces:\n    timeout: -1s\n"},
		{"negative ratio", "media.faces.timeout_per_media_second",
			"media:\n  faces:\n    timeout_per_media_second: -1\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := onscreenLoad(t, "version: 1\n"+tc.body)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want an error naming %s", err, tc.want)
			}
		})
	}
}

// TestMediaFaces0109_ProgrammaticNonFinite: a config built in code gets the
// same finite-number rule as a file.
func TestMediaFaces0109_ProgrammaticNonFinite(t *testing.T) {
	for name, set := range map[string]func(*config.Config){
		"min_score nan":                func(c *config.Config) { c.FacesMinScore = math.NaN() },
		"min_score inf":                func(c *config.Config) { c.FacesMinScore = math.Inf(1) },
		"timeout_per_media_second inf": func(c *config.Config) { c.FacesTimeoutPerMediaSecond = math.Inf(1) },
		"timeout_per_media_second nan": func(c *config.Config) { c.FacesTimeoutPerMediaSecond = math.NaN() },
	} {
		cfg := config.Default()
		cfg.RootDir = t.TempDir()
		set(&cfg)
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "CONFIG_INVALID") {
			t.Fatalf("%s: err = %v, want CONFIG_INVALID", name, err)
		}
	}
}

// TestMediaFaces0109_BaseURLErrorsDoNotRepeatTheURL: the error of a bad
// base_url never repeats it (SPEC §8.14.1).
func TestMediaFaces0109_BaseURLErrorsDoNotRepeatTheURL(t *testing.T) {
	for _, raw := range []string{"http://user:hunter2@host:8766", "nothttp://hunter2", "http:user:hunter2@host"} {
		_, err := onscreenLoad(t, "media:\n  shots:\n    detector: ffmpeg\n  faces:\n    engine: serve\n    base_url: "+raw+"\n")
		if err == nil || !strings.Contains(err.Error(), "CONFIG_INVALID") {
			t.Fatalf("%s: err = %v, want CONFIG_INVALID", raw, err)
		}
		if strings.Contains(err.Error(), "hunter2") {
			t.Fatalf("the error repeats the URL: %v", err)
		}
	}
}

func TestMediaFaces0109_ValidConfigurations(t *testing.T) {
	for name, body := range map[string]string{
		"serve with shots": "media:\n  shots:\n    detector: serve\n    base_url: http://127.0.0.1:8766\n" +
			"  faces:\n    engine: serve\n    base_url: https://faces.internal:8443/api\n" +
			"    image_height: 64\n    min_score: 0\n    min_face_px: 8\n    max_faces_per_frame: 1\n    timeout: 0s\n",
		"min score 1":              "media:\n  faces:\n    min_score: 1\n",
		"off needs no shots":       "media:\n  faces:\n    engine: off\n",
		"off ignores the base_url": "media:\n  faces:\n    base_url: not a url\n",
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := onscreenLoad(t, "version: 1\n"+body); err != nil {
				t.Fatalf("load: %v", err)
			}
		})
	}
}

// TestMediaFaces0109_SnapshotRoundTrips: the snapshot writer's flat
// spellings load back. A token in the base_url query is not written.
func TestMediaFaces0109_SnapshotRoundTrips(t *testing.T) {
	cfg, err := onscreenLoad(t, "version: 1\nmedia.shots.detector: ffmpeg\n")
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	cfg.FacesEngine = "serve"
	cfg.FacesBaseURL = "http://127.0.0.1:8766/api?token=abc"
	cfg.FacesImageHeight = 540
	cfg.FacesMinScore = 0.75
	cfg.FacesMinFacePX = 12
	cfg.FacesMaxFacesPerFrame = 5
	cfg.FacesTimeout = 90 * time.Second
	cfg.FacesTimeoutPerMediaSecond = 0.25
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
	if got.FacesEngine != "serve" || got.FacesBaseURL != "http://127.0.0.1:8766/api" || got.FacesImageHeight != 540 ||
		got.FacesMinScore != 0.75 || got.FacesMinFacePX != 12 || got.FacesMaxFacesPerFrame != 5 ||
		got.FacesTimeout != 90*time.Second || got.FacesTimeoutPerMediaSecond != 0.25 {
		t.Fatalf("round trip = %q %q %d %v %d %d %v %v", got.FacesEngine, got.FacesBaseURL, got.FacesImageHeight,
			got.FacesMinScore, got.FacesMinFacePX, got.FacesMaxFacesPerFrame, got.FacesTimeout, got.FacesTimeoutPerMediaSecond)
	}
}
