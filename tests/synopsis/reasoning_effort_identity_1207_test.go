package tests

import (
	"strings"
	"testing"

	"github.com/dirstral/dir2mcp/internal/provider"
	"github.com/dirstral/dir2mcp/internal/synopsis"
)

// SPEC §8.13.7 and §8.1.11 (spec 0.110.0, dir2mcp #1207): the synopsis
// identity carries the binding profile's chat_reasoning_effort only when it is
// set, and its chat_reasoning_tokens only when it is above 0. With neither,
// the canonical JSON (and so the hash that keys the stored answers) is the
// JSON of earlier versions. chat_max_tokens never enters it.
func TestSynopsisIdentity1207_ReasoningEffort(t *testing.T) {
	p := provider.Profile{Name: "thinker", BaseURL: "http://127.0.0.1:8000/v1", Kind: provider.KindOpenAI, ChatModel: "reasoner"}
	unset := synopsis.NewIdentity(p, "prompt", "final", 100000, 4096, false)
	if strings.Contains(unset.JSON(), "reasoning_") {
		t.Fatalf("unset keys must not appear in the identity JSON: %s", unset.JSON())
	}

	p.ChatMaxTokens = 8192
	if budget := synopsis.NewIdentity(p, "prompt", "final", 100000, 4096, false); budget.Hash() != unset.Hash() {
		t.Fatalf("chat_max_tokens must not change the synopsis identity: %s", budget.JSON())
	}

	p.ChatReasoningTokens = 4096
	allowance := synopsis.NewIdentity(p, "prompt", "final", 100000, 4096, false)
	if !strings.Contains(allowance.JSON(), `"reasoning_tokens":4096`) || allowance.Hash() == unset.Hash() {
		t.Fatalf("a non-zero allowance must join the identity: %s", allowance.JSON())
	}

	p.ChatReasoningEffort = " low "
	set := synopsis.NewIdentity(p, "prompt", "final", 100000, 4096, false)
	if !strings.Contains(set.JSON(), `"reasoning_effort":"low"`) {
		t.Fatalf("a set effort must appear trimmed in the identity JSON: %s", set.JSON())
	}
	if set.Hash() == unset.Hash() || set.Hash() == allowance.Hash() {
		t.Fatal("an effort must change the synopsis identity hash")
	}
}
