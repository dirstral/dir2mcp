package tests

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/dirstral/dir2mcp/internal/config"
	"github.com/dirstral/dir2mcp/internal/provider"
)

// Spec 0.104.0 (SPEC §8.1.10): vision is an explicit choice only. It is off
// until model.vision.provider names a profile, and it is never auto-selected,
// also when a key for a vision-capable kind is present.

func clearVisionKeys(t *testing.T) {
	t.Helper()
	for _, k := range []string{"MISTRAL_API_KEY", "OPENAI_API_KEY", "ANTHROPIC_API_KEY", "GEMINI_API_KEY", "OPENROUTER_API_KEY", "COHERE_API_KEY"} {
		t.Setenv(k, "")
	}
}

func TestVision0104_NeverAutoSelected(t *testing.T) {
	clearVisionKeys(t)
	t.Setenv("GEMINI_API_KEY", "gk")
	t.Setenv("ANTHROPIC_API_KEY", "ak")
	cfg := loadCfg(t, "version: 1\nproviders:\n  gemini:\n    vision_model: gemini-2.5-flash\n")
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	r := cfg.Providers()
	if _, ok, err := r.ResolveVision(); ok || err != nil {
		t.Fatalf("ResolveVision with no model.vision.provider: ok=%v err=%v, want off", ok, err)
	}
	if _, err := r.Resolve(provider.CapVision); err != provider.ErrNoProvider {
		t.Fatalf("Resolve(vision) err = %v, want ErrNoProvider", err)
	}
	if _, err := r.ResolveExplicit(provider.CapVision, "", false); err != provider.ErrNoProvider {
		t.Fatalf("ResolveExplicit(vision, \"\") err = %v, want ErrNoProvider", err)
	}
}

func TestVision0104_ExplicitBinding(t *testing.T) {
	clearVisionKeys(t)
	t.Setenv("GEMINI_API_KEY", "gk")
	cases := []struct {
		name, yaml, wantModel string
	}{
		{"binding model", "model:\n  vision:\n    provider: gemini\n    model: gemini-2.5-flash\n", "gemini-2.5-flash"},
		{"profile default", "providers:\n  gemini:\n    vision_model: gemini-2.5-pro\nmodel:\n  vision:\n    provider: gemini\n", "gemini-2.5-pro"},
		{"binding wins", "providers:\n  gemini:\n    vision_model: gemini-2.5-pro\nmodel:\n  vision:\n    provider: gemini\n    model: gemini-2.5-flash\n", "gemini-2.5-flash"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := loadCfg(t, "version: 1\n"+tc.yaml)
			if err := cfg.Validate(); err != nil {
				t.Fatalf("Validate: %v", err)
			}
			p, ok, err := cfg.Providers().ResolveVision()
			if err != nil || !ok {
				t.Fatalf("ResolveVision: ok=%v err=%v", ok, err)
			}
			if p.Name != "gemini" || p.Kind != provider.KindGemini || p.VisionModel != tc.wantModel {
				t.Fatalf("profile = %s/%s model %q, want gemini/gemini model %q", p.Name, p.Kind, p.VisionModel, tc.wantModel)
			}
		})
	}
}

func TestVision0104_CredentialLessLocalProfile(t *testing.T) {
	clearVisionKeys(t)
	cfg := loadCfg(t, "version: 1\nproviders:\n  local-vl:\n    kind: openai\n    base_url: http://127.0.0.1:8000/v1\n    vision_model: qwen-vl\nmodel:\n  vision:\n    provider: local-vl\n")
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	p, ok, err := cfg.Providers().ResolveVision()
	if err != nil || !ok || p.VisionModel != "qwen-vl" || p.BaseURL != "http://127.0.0.1:8000/v1" {
		t.Fatalf("ResolveVision = %+v ok=%v err=%v", p, ok, err)
	}
}

func TestVision0104_NoCredentialStaysOff(t *testing.T) {
	clearVisionKeys(t)
	cfg := loadCfg(t, "version: 1\nmodel:\n  vision:\n    provider: anthropic\n    model: claude-sonnet-4-6\n")
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate: %v (a named profile with no key is off, not invalid)", err)
	}
	if _, ok, err := cfg.Providers().ResolveVision(); ok || err != nil {
		t.Fatalf("ResolveVision: ok=%v err=%v, want off", ok, err)
	}
}

// The vision model rule is static (SPEC §8.1.10): a named profile with no
// known vision model is CONFIG_INVALID also when the profile has no credential.
func TestVision0104_NoModelIsInvalidWithoutCredential(t *testing.T) {
	clearVisionKeys(t)
	for _, prov := range []string{"gemini", "anthropic"} {
		t.Run(prov, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), ".dir2mcp.yaml")
			writeFile(t, path, "version: 1\nmodel:\n  vision:\n    provider: "+prov+"\n")
			_, err := config.LoadFile(path)
			if err == nil || !strings.Contains(err.Error(), "CONFIG_INVALID") || !strings.Contains(err.Error(), "no vision model") {
				t.Fatalf("err = %v, want CONFIG_INVALID about the vision model", err)
			}
		})
	}
}

func TestVision0104_ConfigInvalid(t *testing.T) {
	clearVisionKeys(t)
	t.Setenv("GEMINI_API_KEY", "gk")
	t.Setenv("COHERE_API_KEY", "ck")
	t.Setenv("MISTRAL_API_KEY", "mk")
	cases := []struct {
		name, yaml, want string
	}{
		{"no vision model", "model:\n  vision:\n    provider: gemini\n", "no vision model"},
		{"chat model is not a vision model", "providers:\n  gemini:\n    chat_model: gemini-2.5-flash\nmodel:\n  vision:\n    provider: gemini\n", "no vision model"},
		{"kind cannot read images", "model:\n  vision:\n    provider: cohere\n    model: command-a-vision\n", "cannot serve vision"},
		{"bespoke mistral kind", "model:\n  vision:\n    provider: mistral-ocr\n    model: pixtral\n", "cannot serve vision"},
		{"unknown profile", "model:\n  vision:\n    provider: nope\n    model: m\n", "no such provider profile"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), ".dir2mcp.yaml")
			writeFile(t, path, "version: 1\n"+tc.yaml)
			_, err := config.LoadFile(path)
			if err == nil || !strings.Contains(err.Error(), "CONFIG_INVALID") || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Validate err = %v, want CONFIG_INVALID containing %q", err, tc.want)
			}
		})
	}
}
