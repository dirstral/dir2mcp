package openai

import (
	"context"
	"encoding/base64"
	"strings"

	"github.com/dirstral/dir2mcp/internal/model"
)

var _ model.VisionGenerator = (*Client)(nil)

// visionPart is one OpenAI chat content part of a vision request (SPEC
// §8.1.10): the prompt as a text part, then one image_url part for each image
// with a data: URL. An image is never sent by a remote URL.
type visionPart struct {
	Type     string          `json:"type"`
	Text     string          `json:"text,omitempty"`
	ImageURL *visionImageURL `json:"image_url,omitempty"`
}

type visionImageURL struct {
	URL string `json:"url"`
}

// GenerateWithImages implements model.VisionGenerator via
// {base}/chat/completions with content parts. Vision under kind openai is
// endpoint- and model-dependent (SPEC 8.1.2 footnote 4): a server or model that
// does not read images answers with an error, which is returned as a provider
// error at first use. An empty answer is a valid answer.
func (c *Client) GenerateWithImages(ctx context.Context, prompt string, images []model.Image) (string, error) {
	if c.missingRequiredKey() {
		return "", &model.ProviderError{Code: "OPENAI_AUTH", Message: "missing OpenAI API key", Retryable: false}
	}
	visionModel := strings.TrimSpace(c.DefaultVisionModel)
	if visionModel == "" {
		return "", &model.ProviderError{Code: "OPENAI_FAILED", Message: "no vision model is set", Retryable: false}
	}
	if err := model.ValidateVisionRequest(prompt, images); err != nil {
		return "", &model.ProviderError{Code: "OPENAI_FAILED", Message: err.Error(), Retryable: false}
	}
	parts := make([]visionPart, 0, len(images)+1)
	parts = append(parts, visionPart{Type: "text", Text: prompt})
	for _, img := range images {
		url := "data:" + model.VisionMIME(img.MIME) + ";base64," + base64.StdEncoding.EncodeToString(img.Data)
		parts = append(parts, visionPart{Type: "image_url", ImageURL: &visionImageURL{URL: url}})
	}
	out, err := c.complete(ctx, visionModel, parts, 0)
	if err != nil {
		return "", err
	}
	if out.noContent {
		return "", errNoContent()
	}
	return out.text, nil
}
