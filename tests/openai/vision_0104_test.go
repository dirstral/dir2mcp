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

// SPEC §8.1.10, kind openai: one user message whose content is a text part,
// then one image_url part per image with a data: URL, in that order.
func TestGenerateWithImages0104_RequestShape(t *testing.T) {
	img := []byte{0xff, 0xd8, 0xff, 0x01}
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/chat/completions" {
			t.Errorf("path = %s", r.URL.Path)
		}
		_ = json.NewDecoder(r.Body).Decode(&got)
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []map[string]any{{"message": map[string]any{"content": " a red car "}}}})
	}))
	defer srv.Close()
	c := newClient(srv.URL)
	c.DefaultChatModel = "chat-model"
	c.DefaultVisionModel = "qwen-vl"
	out, err := c.GenerateWithImages(context.Background(), "describe", []model.Image{{MIME: "IMAGE/JPEG", Data: img}, {MIME: "image/png", Data: []byte{1}}})
	if err != nil || out != "a red car" {
		t.Fatalf("out = %q, err = %v", out, err)
	}
	if got["model"] != "qwen-vl" {
		t.Errorf("model = %v, want the vision model", got["model"])
	}
	msgs := got["messages"].([]any)
	if len(msgs) != 1 {
		t.Fatalf("messages = %d, want 1 (no history)", len(msgs))
	}
	m := msgs[0].(map[string]any)
	parts := m["content"].([]any)
	if m["role"] != "user" || len(parts) != 3 {
		t.Fatalf("message = %v", m)
	}
	p0 := parts[0].(map[string]any)
	if p0["type"] != "text" || p0["text"] != "describe" {
		t.Errorf("part 0 = %v, want the prompt first", p0)
	}
	p1 := parts[1].(map[string]any)
	want := "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(img)
	if p1["type"] != "image_url" || p1["image_url"].(map[string]any)["url"] != want {
		t.Errorf("part 1 = %v, want an inline data URL", p1)
	}
	if got["temperature"] != float64(0) {
		t.Errorf("temperature = %v, want 0", got["temperature"])
	}
}

func TestGenerateWithImages0104_EmptyAnswerIsValid(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []map[string]any{{"message": map[string]any{"content": "  "}}}})
	}))
	defer srv.Close()
	c := newClient(srv.URL)
	c.DefaultVisionModel = "qwen-vl"
	out, err := c.GenerateWithImages(context.Background(), "read the text", []model.Image{{MIME: "image/png", Data: []byte{1}}})
	if err != nil || out != "" {
		t.Fatalf("out = %q, err = %v; want an empty answer and no error", out, err)
	}
	// The chat path keeps its rule: an empty chat answer is an error.
	if _, err := c.Generate(context.Background(), "hi"); err == nil {
		t.Fatal("Generate with an empty answer must still fail")
	}
}

func TestGenerateWithImages0104_RejectedBeforeSend(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()
	c := newClient(srv.URL)
	c.DefaultVisionModel = "qwen-vl"
	nine := make([]model.Image, 9)
	for i := range nine {
		nine[i] = model.Image{MIME: "image/png", Data: []byte{1}}
	}
	for name, imgs := range map[string][]model.Image{
		"nine images": nine,
		"gif":         {{MIME: "image/gif", Data: []byte{1}}},
		"no image":    nil,
	} {
		var pe *model.ProviderError
		_, err := c.GenerateWithImages(context.Background(), "describe", imgs)
		if !asProviderErr(err, &pe) || pe.Code != "OPENAI_FAILED" || pe.Retryable {
			t.Errorf("%s: err = %v, want non-retryable OPENAI_FAILED", name, err)
		}
	}
	c.DefaultVisionModel = ""
	if _, err := c.GenerateWithImages(context.Background(), "describe", []model.Image{{MIME: "image/png", Data: []byte{1}}}); err == nil {
		t.Error("no vision model must fail")
	}
	if n := hits.Load(); n != 0 {
		t.Fatalf("server hit %d times, want 0", n)
	}
}

// Footnote 4: a model that does not read images fails at first use as a
// provider error.
func TestGenerateWithImages0104_ModelRejectsImages(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"message":"this model does not support image input"}}`))
	}))
	defer srv.Close()
	c := newClient(srv.URL)
	c.DefaultVisionModel = "llama-text"
	var pe *model.ProviderError
	_, err := c.GenerateWithImages(context.Background(), "describe", []model.Image{{MIME: "image/png", Data: []byte{1}}})
	if !asProviderErr(err, &pe) || pe.Retryable {
		t.Fatalf("err = %v, want a non-retryable provider error", err)
	}
}

// A 200 body whose message has no content, a null content or a content of
// another shape holds no answer: a provider error, not an empty answer.
func TestGenerateWithImages0104_MalformedContent(t *testing.T) {
	for _, body := range []string{
		`{"choices":[{}]}`,
		`{"choices":[{"message":{}}]}`,
		`{"choices":[{"message":{"content":null}}]}`,
		`{"choices":[{"message":{"content":5}}]}`,
		`{"choices":[{"message":{"content":{"unexpected":true}}}]}`,
	} {
		t.Run(body, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(body))
			}))
			defer srv.Close()
			c := newClient(srv.URL)
			c.DefaultVisionModel = "qwen-vl"
			_, err := c.GenerateWithImages(context.Background(), "describe", []model.Image{{MIME: "image/png", Data: []byte{1}}})
			var pe *model.ProviderError
			if !errors.As(err, &pe) || pe.Code != "OPENAI_FAILED" || pe.Retryable {
				t.Fatalf("err = %v, want a non-retryable OPENAI_FAILED", err)
			}
		})
	}
}
