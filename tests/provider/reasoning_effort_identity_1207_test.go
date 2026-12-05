package tests

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"

	"github.com/dirstral/dir2mcp/internal/provider"
)

// SPEC §8.1.4 and §8.1.11 (spec 0.110.0, dir2mcp #1207): the reasoning effort
// and the reasoning allowance of the contextual generator's profile enter the
// ctx:<hash> identity, the effort only when it is set and the allowance only
// when it is above 0. With neither, the token is byte-for-byte the token of
// earlier versions, so no corpus re-embeds on upgrade. The default budget
// (chat_max_tokens) never enters it.

func effortSpec(effort string) provider.ContextualSpec {
	return provider.ContextualSpec{
		Profile:         provider.Profile{Name: "thinker", BaseURL: "http://127.0.0.1:8000/v1", Kind: provider.KindOpenAI},
		Model:           "reasoner",
		MaxTokens:       128,
		PromptVersion:   "v1",
		Prompt:          "situate this chunk",
		ReasoningEffort: effort,
	}
}

func TestContextualIdentity1207_UnsetEffortKeepsTheToken(t *testing.T) {
	// The token of earlier versions, computed by hand from the six fields.
	fields := []string{"thinker", "http://127.0.0.1:8000/v1", "reasoner", "128", "v1", "situate this chunk"}
	sum := sha256.Sum256([]byte(strings.Join(fields, "\x00")))
	want := "ctx:" + hex.EncodeToString(sum[:])
	for _, effort := range []string{"", "   "} {
		if got := provider.ContextualIdentity(effortSpec(effort)); got != want {
			t.Fatalf("effort %q: identity = %q, want the earlier token %q", effort, got, want)
		}
	}
	// A zero (or, defensively, negative) allowance adds no field either.
	for _, tokens := range []int{0, -1} {
		spec := effortSpec("")
		spec.ReasoningTokens = tokens
		if got := provider.ContextualIdentity(spec); got != want {
			t.Fatalf("allowance %d: identity = %q, want the earlier token %q", tokens, got, want)
		}
	}
}

// The allowance changes the cap that is sent, so a non-zero allowance gives
// its own token, also next to an effort, and the fields are tagged: an
// effort-only token is not an allowance-only token.
func TestContextualIdentity1207_AllowanceChangesTheToken(t *testing.T) {
	withTokens := func(effort string, tokens int) string {
		spec := effortSpec(effort)
		spec.ReasoningTokens = tokens
		return provider.ContextualIdentity(spec)
	}
	unset := withTokens("", 0)
	seen := map[string]string{"unset": unset}
	for name, id := range map[string]string{
		"tokens 4096":         withTokens("", 4096),
		"tokens 512":          withTokens("", 512),
		"low":                 withTokens("low", 0),
		"low and tokens 4096": withTokens("low", 4096),
	} {
		for other, prev := range seen {
			if id == prev {
				t.Fatalf("%s and %s give the same token %q", name, other, id)
			}
		}
		seen[name] = id
	}
	// The hand-built form pins the field order and the tags.
	fields := []string{"thinker", "http://127.0.0.1:8000/v1", "reasoner", "128", "v1", "situate this chunk",
		"reasoning_effort=low", "reasoning_tokens=4096"}
	sum := sha256.Sum256([]byte(strings.Join(fields, "\x00")))
	if want := "ctx:" + hex.EncodeToString(sum[:]); withTokens("low", 4096) != want {
		t.Fatalf("identity = %q, want %q (effort, then allowance)", withTokens("low", 4096), want)
	}
}

func TestContextualIdentity1207_EffortChangesTheToken(t *testing.T) {
	unset := provider.ContextualIdentity(effortSpec(""))
	low := provider.ContextualIdentity(effortSpec("low"))
	none := provider.ContextualIdentity(effortSpec("none"))
	if low == unset || none == unset || low == none {
		t.Fatalf("each effort must give its own token: unset %q low %q none %q", unset, low, none)
	}
	if padded := provider.ContextualIdentity(effortSpec(" low ")); padded != low {
		t.Fatalf("the effort is trimmed: %q != %q", padded, low)
	}
	// The profile fields are not read: the binding passes the effort and the
	// allowance in the spec, and chat_max_tokens never enters the token.
	spec := effortSpec("low")
	spec.Profile.ChatMaxTokens = 8192
	spec.Profile.ChatReasoningTokens = 4096
	if got := provider.ContextualIdentity(spec); got != low {
		t.Fatalf("the profile's budget fields must not enter the identity directly: %q != %q", got, low)
	}
}
