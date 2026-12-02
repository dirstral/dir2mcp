package tests

import (
	"testing"

	"github.com/dirstral/dir2mcp/internal/provider"
	"github.com/dirstral/dir2mcp/internal/providerfactory"
)

func TestVision0104(t *testing.T) {
	for _, k := range []provider.Kind{provider.KindOpenAI, provider.KindAnthropic, provider.KindGemini} {
		p := prof(k)
		p.VisionModel = "vm"
		if v, err := providerfactory.Vision(p); err != nil || v == nil {
			t.Errorf("Vision(%s) = %v, %v; want non-nil", k, v, err)
		}
	}
	for _, k := range []provider.Kind{provider.KindCohere, provider.KindMistral, provider.KindElevenLabs} {
		p := prof(k)
		p.VisionModel = "vm"
		if _, err := providerfactory.Vision(p); err == nil {
			t.Errorf("Vision(%s) must fail", k)
		}
	}
	// A chat model is not a vision model.
	p := prof(provider.KindGemini)
	p.ChatModel = "gemini-2.5-flash"
	if _, err := providerfactory.Vision(p); err == nil {
		t.Error("Vision with no vision model must fail")
	}
}
