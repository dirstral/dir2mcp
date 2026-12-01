package tests

import (
	"bytes"
	"strings"
	"testing"

	"github.com/dirstral/dir2mcp/internal/model"
)

// SPEC §8.1.10: the daemon sends image/jpeg or image/png only, at most 8 images
// of at most 4 MiB each after base64 encoding, and rejects a larger request
// before it sends it.
func TestValidateVisionRequest0104(t *testing.T) {
	jpg := model.Image{MIME: "image/jpeg", Data: []byte{0xff, 0xd8, 0xff}}
	// 3 raw bytes encode to 4; the largest raw size that fits is 3/4 of the bound.
	maxRaw := model.MaxVisionImageEncodedBytes / 4 * 3
	many := func(n int) []model.Image {
		out := make([]model.Image, n)
		for i := range out {
			out[i] = jpg
		}
		return out
	}
	cases := []struct {
		name   string
		prompt string
		images []model.Image
		want   string // "" = valid
	}{
		{"one jpeg", "describe", []model.Image{jpg}, ""},
		{"png with case and space", "describe", []model.Image{{MIME: " Image/PNG ", Data: []byte{1}}}, ""},
		{"eight images", "describe", many(8), ""},
		{"largest image", "describe", []model.Image{{MIME: "image/png", Data: bytes.Repeat([]byte{1}, maxRaw)}}, ""},
		{"no prompt", "  ", []model.Image{jpg}, "no prompt"},
		{"no image", "describe", nil, "no image"},
		{"nine images", "describe", many(9), "9 images"},
		{"gif", "describe", []model.Image{{MIME: "image/gif", Data: []byte{1}}}, "image/gif"},
		{"mime with parameter", "describe", []model.Image{{MIME: "image/jpeg; q=1", Data: []byte{1}}}, "type"},
		{"empty data", "describe", []model.Image{{MIME: "image/jpeg"}}, "empty"},
		{"one byte too large", "describe", []model.Image{{MIME: "image/png", Data: bytes.Repeat([]byte{1}, maxRaw+1)}}, "after encoding"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := model.ValidateVisionRequest(tc.prompt, tc.images)
			if tc.want == "" {
				if err != nil {
					t.Fatalf("err = %v, want valid", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want one containing %q", err, tc.want)
			}
		})
	}
}
