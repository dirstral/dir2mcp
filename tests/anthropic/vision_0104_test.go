package tests

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/dirstral/dir2mcp/internal/model"
)

// SPEC §8.1.10, kind anthropic: a text block, then base64 image blocks.
func TestGenerateWithImages0104_RequestShape(t *testing.T) {
	img := []byte{0x89, 0x50, 0x4e, 0x47}
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/messages" {
			t.Errorf("path = %s", r.URL.Path)
		}
		_ = json.NewDecoder(r.Body).Decode(&got)
		_ = json.NewEncoder(w).Encode(map[string]any{"content": []map[string]any{{"type": "text", "text": "a red car"}}})
	}))
	defer srv.Close()
	c := newClient(srv.URL)
	c.DefaultVisionModel = "claude-vision"
	out, err := c.GenerateWithImages(context.Background(), "describe", []model.Image{{MIME: "image/png", Data: img}})
	if err != nil || out != "a red car" {
		t.Fatalf("out = %q, err = %v", out, err)
	}
	if got["model"] != "claude-vision" {
		t.Errorf("model = %v", got["model"])
	}
	msgs := got["messages"].([]any)
	blocks := msgs[0].(map[string]any)["content"].([]any)
	if len(msgs) != 1 || len(blocks) != 2 {
		t.Fatalf("messages = %v", msgs)
	}
	if b := blocks[0].(map[string]any); b["type"] != "text" || b["text"] != "describe" {
		t.Errorf("block 0 = %v, want the prompt first", b)
	}
	b1 := blocks[1].(map[string]any)
	src := b1["source"].(map[string]any)
	if b1["type"] != "image" || src["type"] != "base64" || src["media_type"] != "image/png" || src["data"] != base64.StdEncoding.EncodeToString(img) {
		t.Errorf("block 1 = %v", b1)
	}
}

func TestGenerateWithImages0104_EmptyAnswerAndBounds(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{"content": []map[string]any{}})
	}))
	defer srv.Close()
	c := newClient(srv.URL)
	c.DefaultVisionModel = "claude-vision"
	if _, err := c.GenerateWithImages(context.Background(), "describe", []model.Image{{MIME: "image/webp", Data: []byte{1}}}); err == nil {
		t.Fatal("image/webp must be rejected")
	}
	if n := hits.Load(); n != 0 {
		t.Fatalf("a rejected request reached the server %d times", n)
	}
	out, err := c.GenerateWithImages(context.Background(), "describe", []model.Image{{MIME: "image/jpeg", Data: []byte{1}}})
	if err != nil || out != "" {
		t.Fatalf("out = %q, err = %v; want an empty answer and no error", out, err)
	}
	if _, err := c.Generate(context.Background(), "hi"); err == nil {
		t.Fatal("Generate with an empty answer must still fail")
	}
}

// A 200 body with no content array holds no answer: a provider error, not an
// empty answer. An explicit empty array stays a valid empty answer.
func TestGenerateWithImages0104_MissingContentIsMalformed(t *testing.T) {
	for _, body := range []string{`null`, `{}`, `{"content":null}`} {
		t.Run(body, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(body))
			}))
			defer srv.Close()
			c := newClient(srv.URL)
			c.DefaultVisionModel = "claude-vision"
			_, err := c.GenerateWithImages(context.Background(), "describe", []model.Image{{MIME: "image/png", Data: []byte{1}}})
			var pe *model.ProviderError
			if !errors.As(err, &pe) || pe.Code != "ANTHROPIC_FAILED" || pe.Retryable {
				t.Fatalf("err = %v, want a non-retryable ANTHROPIC_FAILED", err)
			}
		})
	}
}
