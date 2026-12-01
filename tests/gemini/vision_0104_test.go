package tests

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/dirstral/dir2mcp/internal/model"
)

// SPEC §8.1.10, kind gemini: native generateContent, a text part, then inline
// data parts.
func TestGenerateWithImages0104_RequestShape(t *testing.T) {
	img := []byte{0xff, 0xd8, 0xff}
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/models/gemini-vl:generateContent" {
			t.Errorf("path = %s", r.URL.Path)
		}
		if r.Header.Get("x-goog-api-key") != "test-key" || r.URL.RawQuery != "" {
			t.Errorf("the key must go in the header only")
		}
		_ = json.NewDecoder(r.Body).Decode(&got)
		_, _ = w.Write([]byte(`{"candidates":[{"content":{"parts":[{"text":"a red car"}]},"finishReason":"STOP"}]}`))
	}))
	defer srv.Close()
	c := newClient(srv.URL)
	c.DefaultVisionModel = "gemini-vl"
	out, err := c.GenerateWithImages(context.Background(), "describe", []model.Image{{MIME: "image/jpeg", Data: img}})
	if err != nil || out != "a red car" {
		t.Fatalf("out = %q, err = %v", out, err)
	}
	contents := got["contents"].([]any)
	parts := contents[0].(map[string]any)["parts"].([]any)
	if len(contents) != 1 || len(parts) != 2 {
		t.Fatalf("contents = %v", contents)
	}
	if parts[0].(map[string]any)["text"] != "describe" {
		t.Errorf("part 0 = %v, want the prompt first", parts[0])
	}
	inline := parts[1].(map[string]any)["inlineData"].(map[string]any)
	if inline["mimeType"] != "image/jpeg" || inline["data"] != base64.StdEncoding.EncodeToString(img) {
		t.Errorf("part 1 = %v", parts[1])
	}
}

func TestGenerateWithImages0104_Answers(t *testing.T) {
	cases := map[string]struct {
		body    string
		want    string
		wantErr bool
	}{
		"empty finished answer is valid": {`{"candidates":[{"content":{"parts":[{"text":" "}]},"finishReason":"STOP"}]}`, "", false},
		"no parts, finished":             {`{"candidates":[{"content":{"role":"model"},"finishReason":"STOP"}]}`, "", false},
		"safety block with no text":      {`{"candidates":[{"content":{"parts":[]},"finishReason":"SAFETY"}]}`, "", true},
		"no candidate":                   {`{"candidates":[]}`, "", true},
		"candidate with no content":      {`{"candidates":[{"finishReason":"STOP"}]}`, "", true},
		"not json":                       {`<html>`, "", true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()
			c := newClient(srv.URL)
			c.DefaultVisionModel = "gemini-vl"
			out, err := c.GenerateWithImages(context.Background(), "describe", []model.Image{{MIME: "image/png", Data: []byte{1}}})
			if tc.wantErr {
				var pe *model.ProviderError
				if !asProviderErr(err, &pe) || pe.Code != "GEMINI_FAILED" {
					t.Fatalf("err = %v, want GEMINI_FAILED", err)
				}
				return
			}
			if err != nil || out != tc.want {
				t.Fatalf("out = %q, err = %v", out, err)
			}
		})
	}
}

func TestGenerateWithImages0104_RejectedBeforeSend(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { hits.Add(1) }))
	defer srv.Close()
	c := newClient(srv.URL)
	c.DefaultVisionModel = "gemini-vl"
	big := make([]byte, model.MaxVisionImageEncodedBytes)
	if _, err := c.GenerateWithImages(context.Background(), "describe", []model.Image{{MIME: "image/png", Data: big}}); err == nil {
		t.Fatal("an image over the bound must be rejected")
	}
	if n := hits.Load(); n != 0 {
		t.Fatalf("a rejected request reached the server %d times", n)
	}
}
