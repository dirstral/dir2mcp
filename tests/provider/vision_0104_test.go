package tests

import (
	"testing"

	"github.com/dirstral/dir2mcp/internal/provider"
)

// SPEC 8.1.2 (spec 0.104.0): the vision column.
func TestVisionMatrix0104(t *testing.T) {
	want := map[provider.Kind]provider.Support{
		provider.KindOpenAI:     provider.EndpointDependent, // footnote 4
		provider.KindAnthropic:  provider.Supported,
		provider.KindGemini:     provider.Supported,
		provider.KindMistral:    provider.Unsupported,
		provider.KindCohere:     provider.Unsupported,
		provider.KindElevenLabs: provider.Unsupported,
		provider.KindTEI:        provider.Unsupported,
	}
	for k, w := range want {
		if got := provider.Can(k, provider.CapVision); got != w {
			t.Errorf("Can(%s, vision) = %v, want %v", k, got, w)
		}
	}
}

// SPEC §8.1.10: Select never auto-selects vision, also when an eligible
// vision-capable profile is first in precedence.
func TestVisionSelectNeverAuto0104(t *testing.T) {
	g := provider.Profile{Name: "gemini", Kind: provider.KindGemini, APIKey: "k", VisionModel: "m"}
	prec := []provider.Profile{g}
	byName := map[string]provider.Profile{"gemini": g}
	if _, err := provider.Select(prec, byName, provider.CapVision, "", false); err != provider.ErrNoProvider {
		t.Fatalf("auto vision err = %v, want ErrNoProvider", err)
	}
	if _, err := provider.Select(prec, byName, provider.CapVision, "", true); err != provider.ErrNoProvider {
		t.Fatalf("auto vision (required) err = %v, want ErrNoProvider", err)
	}
	p, err := provider.Select(prec, byName, provider.CapVision, "gemini", false)
	if err != nil || p.Name != "gemini" {
		t.Fatalf("explicit vision = %+v, %v", p, err)
	}
}

// SPEC §8.1.10: provider, normalized base_url and model are the provider part
// of the derivation identity of a vision output.
func TestVisionIdentity0104(t *testing.T) {
	base := provider.Profile{Name: "local-vl", Kind: provider.KindOpenAI, BaseURL: "http://127.0.0.1:8000/v1", VisionModel: "qwen-vl"}
	id := provider.VisionIdentity(base)

	cosmetic := base
	cosmetic.BaseURL = "HTTP://127.0.0.1:8000/v1/"
	if got := provider.VisionIdentity(cosmetic); got != id {
		t.Errorf("cosmetic base_url change: %q != %q", got, id)
	}
	// Not part of the identity: the key and the chat model.
	other := base
	other.APIKey, other.ChatModel = "secret", "llama"
	if got := provider.VisionIdentity(other); got != id {
		t.Errorf("key or chat model changed the identity: %q != %q", got, id)
	}
	for name, mut := range map[string]func(*provider.Profile){
		"model":    func(p *provider.Profile) { p.VisionModel = "qwen-vl-72b" },
		"endpoint": func(p *provider.Profile) { p.BaseURL = "http://10.0.0.5:8000/v1" },
		"provider": func(p *provider.Profile) { p.Name = "other-vl" },
	} {
		p := base
		mut(&p)
		if provider.VisionIdentity(p) == id {
			t.Errorf("%s change did not change the identity", name)
		}
	}
}
