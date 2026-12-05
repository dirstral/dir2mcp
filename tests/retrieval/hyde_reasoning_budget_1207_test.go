package tests

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/dirstral/dir2mcp/internal/provider"
	"github.com/dirstral/dir2mcp/internal/providerfactory"
)

// SPEC §8.1.11 (spec 0.110.0, dir2mcp #1207): HyDE caps its hypothetical
// answer at 256 tokens. A reasoning model spent all 256 on reasoning, so HyDE
// failed on every question. With chat_reasoning_tokens set on the chat
// profile, the HyDE request carries 256 plus the allowance and the effort,
// and the hypothetical answer steers the search again.
func TestHyDE1207_ReasoningAllowanceReachesTheHyDECall(t *testing.T) {
	var (
		mu     sync.Mutex
		caps   []int
		effort []any
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode request: %v", err)
		}
		mu.Lock()
		if v, ok := body["max_completion_tokens"].(float64); ok {
			caps = append(caps, int(v))
		}
		effort = append(effort, body["reasoning_effort"])
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"hyde-doc: a hypothetical answer","reasoning":"thinking"},"finish_reason":"stop"}]}`))
	}))
	t.Cleanup(srv.Close)

	gen, err := providerfactory.Generator(provider.Profile{
		Name: "thinker", Kind: provider.KindOpenAI, BaseURL: srv.URL + "/v1", APIKey: "k",
		ChatModel: "reasoner", ChatReasoningEffort: "low", ChatReasoningTokens: 4096,
	})
	if err != nil {
		t.Fatalf("Generator: %v", err)
	}
	svc := newHyDEService(t, gen)
	svc.SetHyDE(true, "fuse")
	if ids := hydeSearchIDs(t, svc); !containsID(ids, 2) {
		t.Fatalf("the hypothetical answer must steer the search to chunk 2, got %v", ids)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(caps) != 1 || caps[0] != 256+4096 {
		t.Fatalf("HyDE caps = %v, want one request with 4352 (256 plus the allowance)", caps)
	}
	if effort[0] != "low" {
		t.Fatalf("HyDE reasoning_effort = %#v, want \"low\"", effort[0])
	}
}
