package tests

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/dirstral/dir2mcp/internal/model"
)

// SPEC §8.13.4 (spec 0.108.0): the synopsis step sets the largest answer of
// each request to media.synopsis.max_output_tokens. The Cohere adapter
// implements model.BoundedGenerator, so the cap reaches the request body.
// Generate keeps its old body: no max_tokens, so the endpoint default applies.

// maxTokensRecorder is a fake chat endpoint that records the max_tokens of
// each request, or -1 when the request has none.
type maxTokensRecorder struct {
	mu   sync.Mutex
	seen []int
}

func (r *maxTokensRecorder) server(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			t.Errorf("decode request: %v", err)
		}
		got := -1
		if v, ok := body["max_tokens"].(float64); ok {
			got = int(v)
		}
		r.mu.Lock()
		r.seen = append(r.seen, got)
		r.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"message":{"content":[{"type":"text","text":"an answer"}]}}`))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func (r *maxTokensRecorder) last(t *testing.T) int {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.seen) == 0 {
		t.Fatal("the endpoint got no request")
	}
	return r.seen[len(r.seen)-1]
}

func TestGenerateWithMaxTokens_0108_SendsTheCap(t *testing.T) {
	rec := &maxTokensRecorder{}
	var gen model.Generator = newClient(rec.server(t).URL)
	bounded, ok := gen.(model.BoundedGenerator)
	if !ok {
		t.Fatal("the client does not implement model.BoundedGenerator")
	}
	if _, err := bounded.GenerateWithMaxTokens(context.Background(), "summarize this", 777); err != nil {
		t.Fatalf("GenerateWithMaxTokens: %v", err)
	}
	if got := rec.last(t); got != 777 {
		t.Fatalf("max_tokens = %d, want 777", got)
	}
}

func TestGenerateWithMaxTokens_0108_NoCapIsGenerate(t *testing.T) {
	rec := &maxTokensRecorder{}
	c := newClient(rec.server(t).URL)
	if _, err := c.Generate(context.Background(), "answer this"); err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if got := rec.last(t); got != -1 {
		t.Fatalf("Generate max_tokens = %d, want -1", got)
	}
	if _, err := c.GenerateWithMaxTokens(context.Background(), "answer this", 0); err != nil {
		t.Fatalf("GenerateWithMaxTokens: %v", err)
	}
	if got := rec.last(t); got != -1 {
		t.Fatalf("GenerateWithMaxTokens(0) max_tokens = %d, want -1 (the Generate body)", got)
	}
}
