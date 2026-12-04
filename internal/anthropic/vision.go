package anthropic

import (
	"context"
	"encoding/base64"
	"strings"

	"github.com/dirstral/dir2mcp/internal/model"
)

var _ model.VisionGenerator = (*Client)(nil)

// visionBlock is one Messages API content block of a vision request (SPEC
// §8.1.10): the prompt as a text block, then one base64 image block for each
// image. An image is never sent by URL.
type visionBlock struct {
	Type   string             `json:"type"`
	Text   string             `json:"text,omitempty"`
	Source *visionImageSource `json:"source,omitempty"`
}

type visionImageSource struct {
	Type      string `json:"type"`
	MediaType string `json:"media_type"`
	Data      string `json:"data"`
}

// GenerateWithImages implements model.VisionGenerator via {base}/v1/messages
// with image content blocks after the text block. An empty answer is a valid
// answer.
func (c *Client) GenerateWithImages(ctx context.Context, prompt string, images []model.Image) (string, error) {
	if strings.TrimSpace(c.APIKey) == "" {
		return "", &model.ProviderError{Code: "ANTHROPIC_AUTH", Message: "missing Anthropic API key", Retryable: false}
	}
	visionModel := strings.TrimSpace(c.DefaultVisionModel)
	if visionModel == "" {
		return "", &model.ProviderError{Code: "ANTHROPIC_FAILED", Message: "no vision model is set", Retryable: false}
	}
	if err := model.ValidateVisionRequest(prompt, images); err != nil {
		return "", &model.ProviderError{Code: "ANTHROPIC_FAILED", Message: err.Error(), Retryable: false}
	}
	blocks := make([]visionBlock, 0, len(images)+1)
	blocks = append(blocks, visionBlock{Type: "text", Text: prompt})
	for _, img := range images {
		blocks = append(blocks, visionBlock{Type: "image", Source: &visionImageSource{
			Type:      "base64",
			MediaType: model.VisionMIME(img.MIME),
			Data:      base64.StdEncoding.EncodeToString(img.Data),
		}})
	}
	return c.complete(ctx, visionModel, blocks, defaultMaxTokens)
}
