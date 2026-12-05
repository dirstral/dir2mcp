package tests

import (
	"testing"

	"github.com/dirstral/dir2mcp/internal/openai"
	"github.com/dirstral/dir2mcp/internal/provider"
	"github.com/dirstral/dir2mcp/internal/providerfactory"
)

// SPEC §8.1.11 (spec 0.110.0, dir2mcp #1207): a kind openai profile carries
// its chat request keys onto every chat client that the factory builds. Every
// chat caller (ask, HyDE, contextual, translation, synopsis, summaries,
// annotate) gets its client from providerfactory.Generator, so this one wiring
// covers them all.
func TestGenerator1207_ChatRequestKeysWired(t *testing.T) {
	gen, err := providerfactory.Generator(provider.Profile{
		Name: "thinker", Kind: provider.KindOpenAI, BaseURL: "http://127.0.0.1:1/v1", APIKey: "k",
		ChatModel: "reasoner", ChatReasoningEffort: "low", ChatMaxTokens: 8192, ChatReasoningTokens: 4096,
	})
	if err != nil {
		t.Fatalf("Generator: %v", err)
	}
	c, ok := gen.(*openai.Client)
	if !ok {
		t.Fatalf("Generator returned %T, want *openai.Client", gen)
	}
	if c.ProfileName != "thinker" || c.ReasoningEffort != "low" || c.GenerationMaxTokens != 8192 || c.ReasoningTokens != 4096 {
		t.Fatalf("client = profile %q effort %q max %d reasoning %d",
			c.ProfileName, c.ReasoningEffort, c.GenerationMaxTokens, c.ReasoningTokens)
	}
}

// A profile with no key builds the client of earlier versions: no effort, no
// allowance and the client's own default budget.
func TestGenerator1207_ZeroProfileUnchanged(t *testing.T) {
	gen, err := providerfactory.Generator(provider.Profile{Name: "p", Kind: provider.KindOpenAI, BaseURL: "http://127.0.0.1:1/v1", APIKey: "k"})
	if err != nil {
		t.Fatalf("Generator: %v", err)
	}
	c := gen.(*openai.Client)
	plain := openai.NewClient("http://127.0.0.1:1/v1", "k")
	if c.ReasoningEffort != "" || c.ReasoningTokens != 0 || c.GenerationMaxTokens != plain.GenerationMaxTokens {
		t.Fatalf("client = effort %q reasoning %d max %d; want no effort, no allowance and the default budget %d",
			c.ReasoningEffort, c.ReasoningTokens, c.GenerationMaxTokens, plain.GenerationMaxTokens)
	}
}
