package gemini

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/dirstral/dir2mcp/internal/model"
	"github.com/dirstral/dir2mcp/internal/providerhttp"
	"github.com/dirstral/dir2mcp/internal/usage"
)

var _ model.VisionGenerator = (*Client)(nil)

// GenerateWithImages implements model.VisionGenerator via the native
// models/{model}:generateContent surface (SPEC §8.1.10): one content with the
// prompt as a text part, then one inline data part for each image. An image is
// never sent by URL. An empty answer from a finished candidate is a valid
// answer.
func (c *Client) GenerateWithImages(ctx context.Context, prompt string, images []model.Image) (string, error) {
	if strings.TrimSpace(c.APIKey) == "" {
		return "", &model.ProviderError{Code: "GEMINI_AUTH", Message: "missing Gemini API key", Retryable: false}
	}
	visionModel := strings.TrimSpace(c.DefaultVisionModel)
	if visionModel == "" {
		return "", &model.ProviderError{Code: "GEMINI_FAILED", Message: "no vision model is set", Retryable: false}
	}
	if err := model.ValidateVisionRequest(prompt, images); err != nil {
		return "", &model.ProviderError{Code: "GEMINI_FAILED", Message: err.Error(), Retryable: false}
	}
	parts := make([]geminiPart, 0, len(images)+1)
	parts = append(parts, geminiPart{Text: prompt})
	for _, img := range images {
		parts = append(parts, geminiPart{InlineData: &geminiInlineData{
			MimeType: model.VisionMIME(img.MIME),
			Data:     base64.StdEncoding.EncodeToString(img.Data),
		}})
	}
	timeout := c.GenerationTimeout
	if timeout <= 0 {
		timeout = defaultGenerationTimeout
	}
	return retryAudio(ctx, c, func() (string, error) {
		text, err := c.visionOnce(ctx, visionModel, parts, timeout)
		if providerhttp.RefusesParam(err, "temperature") {
			// The same per-model fallback as Generate: decided on this
			// request's error, and the retry reads the flag when it builds
			// its body.
			c.temperatureRefused.Record(visionModel)
			text, err = c.visionOnce(ctx, visionModel, parts, timeout)
		}
		return text, err
	})
}

// visionOnce sends one vision request. It pins temperature to zero, as
// Generate does, so that a repeated derivation under the same identity does
// not sample, unless this model refused the parameter before.
func (c *Client) visionOnce(ctx context.Context, visionModel string, parts []geminiPart, timeout time.Duration) (string, error) {
	req := geminiGenerateRequest{Contents: []geminiContent{{Parts: parts}}}
	if !c.temperatureRefused.Refused(visionModel) {
		zero := 0.0
		req.GenerationConfig = &geminiGenerationConfig{Temperature: &zero}
	}
	body, err := json.Marshal(req)
	if err != nil {
		return "", &model.ProviderError{Code: "GEMINI_FAILED", Message: "failed to marshal vision request", Retryable: false, Cause: err}
	}
	resp, err := c.doNativeJSON(ctx, "/models/"+visionModel+":generateContent", body, timeout)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", httpError(resp)
	}
	raw, err := providerhttp.ReadLimitedJSONBody(resp, "GEMINI_FAILED")
	if err != nil {
		return "", err
	}
	var parsed geminiVisionResponse
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return "", &model.ProviderError{Code: "GEMINI_FAILED", Message: "failed to decode vision response", Retryable: false, StatusCode: resp.StatusCode, Cause: err}
	}
	if u, ok := parsed.tokenUsage(); ok {
		usage.Report(ctx, usage.StageGenerate, u)
	}
	// A response with no candidate, or a candidate with no content object,
	// holds no answer at all: malformed. An empty answer is valid only from a
	// candidate that finished (STOP); a safety block or a token limit with no
	// text is a provider error, not an empty answer.
	if len(parsed.Candidates) == 0 {
		return "", &model.ProviderError{Code: "GEMINI_FAILED", Message: "malformed vision response: no candidate", Retryable: false, StatusCode: resp.StatusCode}
	}
	if parsed.Candidates[0].Content == nil {
		return "", &model.ProviderError{Code: "GEMINI_FAILED", Message: "malformed vision response: the candidate has no content", Retryable: false, StatusCode: resp.StatusCode}
	}
	text := strings.TrimSpace(firstCandidateText(parsed.geminiGenerateResponse))
	if text == "" && !generationFinished(parsed.Candidates[0].FinishReason) {
		return "", &model.ProviderError{Code: "GEMINI_FAILED", Message: "vision generation did not finish: " + parsed.Candidates[0].FinishReason, Retryable: false, StatusCode: resp.StatusCode}
	}
	return text, nil
}

// geminiVisionResponse is the native generateContent response with its token
// accounting (usageMetadata), which the vision path reports as a generation.
type geminiVisionResponse struct {
	geminiGenerateResponse
	UsageMetadata struct {
		PromptTokenCount     int64 `json:"promptTokenCount"`
		CandidatesTokenCount int64 `json:"candidatesTokenCount"`
		TotalTokenCount      int64 `json:"totalTokenCount"`
	} `json:"usageMetadata"`
}

// tokenUsage returns ok=false when the response carried no counts, so callers
// keep the "unknown, not zero" distinction.
func (r geminiVisionResponse) tokenUsage() (usage.Usage, bool) {
	m := r.UsageMetadata
	if m.PromptTokenCount == 0 && m.CandidatesTokenCount == 0 && m.TotalTokenCount == 0 {
		return usage.Usage{}, false
	}
	total := m.TotalTokenCount
	if total == 0 {
		total = m.PromptTokenCount + m.CandidatesTokenCount
	}
	return usage.Usage{
		PromptTokens:     m.PromptTokenCount,
		CompletionTokens: m.CandidatesTokenCount,
		TotalTokens:      total,
		Reported:         true,
	}, true
}
