package tests

import (
	"testing"
)

// SPEC §5.2, §8.13.7 and §8.1.11 (spec 0.110.0, dir2mcp #1207): the synopsis
// meta_json records the binding profile's chat_reasoning_effort only when it
// is set and its chat_reasoning_tokens only when it is above 0. Each is part
// of the synopsis identity, so a change makes the next scan ask again.
// chat_max_tokens is not part of it.
func TestSynopsis1207_ReasoningEffortInMetaAndIdentity(t *testing.T) {
	t.Parallel()
	r := newSynopsisRig(t)
	svc := r.service(t, nil)
	r.run(t, svc)
	meta, ok := r.synopsisRep(t, "talk.mp3")
	if !ok {
		t.Fatal("no synopsis representation")
	}
	for _, k := range []string{"reasoning_effort", "reasoning_tokens"} {
		if _, has := meta[k]; has {
			t.Fatalf("meta_json must not carry %s when it is unset: %v", k, meta)
		}
	}

	// chat_max_tokens does not change the identity: no new request.
	budget := synopsisProfile
	budget.ChatMaxTokens = 8192
	svc.SetSynopsisGenerator(r.gen, budget)
	r.run(t, svc)
	if got := r.gen.count(); got != 1 {
		t.Fatalf("chat calls after a chat_max_tokens change = %d, want still 1", got)
	}

	// An allowance is a new identity: the next scan asks again.
	allowance := budget
	allowance.ChatReasoningTokens = 4096
	svc.SetSynopsisGenerator(r.gen, allowance)
	r.run(t, svc)
	if got := r.gen.count(); got != 2 {
		t.Fatalf("chat calls after an allowance change = %d, want 2", got)
	}

	// An effort is a new identity too, and meta_json records both keys.
	effort := allowance
	effort.ChatReasoningEffort = "low"
	svc.SetSynopsisGenerator(r.gen, effort)
	r.run(t, svc)
	if got := r.gen.count(); got != 3 {
		t.Fatalf("chat calls after an effort change = %d, want 3", got)
	}
	meta, ok = r.synopsisRep(t, "talk.mp3")
	if !ok {
		t.Fatal("no synopsis representation after the effort change")
	}
	if meta["reasoning_effort"] != "low" || meta["reasoning_tokens"] != float64(4096) {
		t.Fatalf("meta_json reasoning keys = %v, %v; want low, 4096 (meta %v)", meta["reasoning_effort"], meta["reasoning_tokens"], meta)
	}
}
