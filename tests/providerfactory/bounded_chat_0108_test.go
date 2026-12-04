package tests

import (
	"testing"

	"github.com/dirstral/dir2mcp/internal/model"
	"github.com/dirstral/dir2mcp/internal/provider"
	"github.com/dirstral/dir2mcp/internal/providerfactory"
)

// TestGenerator_0108_EveryChatKindIsBounded: SPEC §8.13.4 (spec 0.108.0)
// sets the largest answer of a synopsis request to
// media.synopsis.max_output_tokens. The synopsis step refuses a chat client
// that cannot take that cap, so every chat kind must build one that can.
func TestGenerator_0108_EveryChatKindIsBounded(t *testing.T) {
	for _, kind := range []provider.Kind{provider.KindOpenAI, provider.KindGemini, provider.KindCohere, provider.KindAnthropic} {
		gen, err := providerfactory.Generator(provider.Profile{Name: "p", Kind: kind, BaseURL: "http://127.0.0.1:1", APIKey: "k"})
		if err != nil {
			t.Fatalf("kind %s: Generator: %v", kind, err)
		}
		if _, ok := gen.(model.BoundedGenerator); !ok {
			t.Fatalf("kind %s: the chat client does not implement model.BoundedGenerator", kind)
		}
	}
}
