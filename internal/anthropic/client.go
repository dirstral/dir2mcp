// Package anthropic provides a direct-HTTP adapter for the Anthropic
// Messages API (POST {base}/v1/messages). It is chat-only: Anthropic
// exposes no embeddings/OCR/STT/TTS/rerank surface, so this package
// implements model.Generator and nothing else (SPEC 8.1.2).
//
// It mirrors internal/openai and internal/cohere (BaseURL/APIKey/
// HTTPClient, bounded exponential retry, typed model.ProviderError,
// per-call GenerationTimeout via a shallow-copy of HTTPClient) so
// callers can depend on model.Generator without taking a hard
// dependency on this package.
package anthropic

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/dirstral/dir2mcp/internal/model"
	"github.com/dirstral/dir2mcp/internal/providerhttp"
	"github.com/dirstral/dir2mcp/internal/usage"
)

const (
	defaultBaseURL           = "https://api.anthropic.com"
	defaultRequestTimeout    = 30 * time.Second
	defaultGenerationTimeout = 120 * time.Second
	defaultMaxRetries        = 3
	defaultInitialBackoff    = 250 * time.Millisecond
	defaultMaxBackoff        = 2 * time.Second
	defaultMaxTokens         = 4096

	// anthropicVersion is the required API version header value pinned
	// by Anthropic's Messages API.
	anthropicVersion = "2023-06-01"

	// DefaultChatModel is a fallback used only when the caller passes
	// an empty model name. The config resolver normally supplies an
	// explicit model per profile.
	DefaultChatModel = "claude-sonnet-4-6"
)

// Client is an Anthropic Messages API adapter.
//
// Error codes (carried on *model.ProviderError):
//   - ANTHROPIC_AUTH (non-retryable): missing key, 401/403
//   - ANTHROPIC_RATE_LIMIT (retryable): 429
//   - ANTHROPIC_FAILED (retryable for network/5xx, else non-retryable)
type Client struct {
	BaseURL           string
	APIKey            string
	HTTPClient        *http.Client
	MaxRetries        int
	InitialBackoff    time.Duration
	MaxBackoff        time.Duration
	GenerationTimeout time.Duration
	// DefaultChatModel is used when Generate is called and no model has
	// been configured on the client.
	DefaultChatModel string
	// DefaultVisionModel is the model for image input (SPEC §8.1.10). It has
	// no package default: a chat model is not assumed to read images.
	DefaultVisionModel string
	// temperatureRefused remembers, per model, that the endpoint rejects the
	// temperature parameter by name. A fresh client sends temperature 0 on every
	// generation; after one refusal (providerhttp.RefusesParam) it drops the
	// field for that model for the rest of the client's life, so determinism is
	// kept wherever it is supported and one probe is spent per model. Keyed by
	// model, not client-wide: a later DefaultChatModel that accepts the
	// parameter is pinned again. Safe for concurrent workers.
	temperatureRefused providerhttp.RefusedParams
}

// compile-time assertion that *Client implements model.Generator.
var _ model.Generator = (*Client)(nil)

// NewClient constructs a client with safe default retry/timeout settings.
// An empty baseURL falls back to the public Anthropic endpoint.
func NewClient(baseURL, apiKey string) *Client {
	baseURL = strings.TrimSpace(baseURL)
	apiKey = strings.TrimSpace(apiKey)
	if baseURL == "" {
		baseURL = defaultBaseURL
	}
	return &Client{
		BaseURL:           strings.TrimRight(baseURL, "/"),
		APIKey:            apiKey,
		HTTPClient:        providerhttp.NewClient(defaultRequestTimeout),
		MaxRetries:        defaultMaxRetries,
		InitialBackoff:    defaultInitialBackoff,
		MaxBackoff:        defaultMaxBackoff,
		GenerationTimeout: defaultGenerationTimeout,
		DefaultChatModel:  DefaultChatModel,
	}
}

// generateMessage is one Messages API message. Content is a string for a text
// prompt, or a []visionBlock for a vision request (SPEC §8.1.10).
type generateMessage struct {
	Role    string `json:"role"`
	Content any    `json:"content"`
}

type generateRequest struct {
	Model     string            `json:"model"`
	MaxTokens int               `json:"max_tokens"`
	Messages  []generateMessage `json:"messages"`
	// Temperature is pinned to 0 so a derived representation is REPRODUCIBLE:
	// the same transcript translated twice yields the same text (dir2mcp #996
	// for the OpenAI adapter; this adapter follows it). A pointer with omitempty:
	// an endpoint that refuses the parameter by name gets one retry without it,
	// remembered for the client's life (temperatureRefused).
	Temperature *float64 `json:"temperature,omitempty"`
}

type generateResponse struct {
	Content []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
	// Usage carries Anthropic's token accounting for the call
	// (usage.input_tokens / usage.output_tokens on every successful
	// Messages API response).
	Usage struct {
		InputTokens  int64 `json:"input_tokens"`
		OutputTokens int64 `json:"output_tokens"`
	} `json:"usage"`
}

// tokenUsage normalizes the Anthropic usage object into the shared Usage
// shape, returning ok=false when no counts were present so callers keep
// the "unknown, not zero" distinction (mirrors internal/cohere).
func (r generateResponse) tokenUsage() (usage.Usage, bool) {
	in := r.Usage.InputTokens
	out := r.Usage.OutputTokens
	if in == 0 && out == 0 {
		return usage.Usage{}, false
	}
	return usage.Usage{
		PromptTokens:     in,
		CompletionTokens: out,
		TotalTokens:      in + out,
		Reported:         true,
	}, true
}

// Generate implements model.Generator via {base}/v1/messages, with the
// client's default answer limit (max_tokens 4096).
func (c *Client) Generate(ctx context.Context, prompt string) (string, error) {
	return c.GenerateWithMaxTokens(ctx, prompt, 0)
}

// GenerateWithMaxTokens implements model.BoundedGenerator: it is Generate
// with max_tokens set to maxTokens for this call. A maxTokens <= 0 uses the
// client default, as Generate does.
func (c *Client) GenerateWithMaxTokens(ctx context.Context, prompt string, maxTokens int) (string, error) {
	if strings.TrimSpace(c.APIKey) == "" {
		return "", &model.ProviderError{Code: "ANTHROPIC_AUTH", Message: "missing Anthropic API key", Retryable: false}
	}
	chatModel := strings.TrimSpace(c.DefaultChatModel)
	if chatModel == "" {
		chatModel = DefaultChatModel
	}
	if maxTokens <= 0 {
		maxTokens = defaultMaxTokens
	}
	text, err := c.complete(ctx, chatModel, prompt, maxTokens)
	if err != nil {
		return "", err
	}
	if text == "" {
		return "", &model.ProviderError{Code: "ANTHROPIC_FAILED", Message: "generation response had empty content", Retryable: false, StatusCode: http.StatusOK}
	}
	return text, nil
}

// complete sends one user message with content (a prompt string or vision
// blocks) to {base}/v1/messages, with the client's retries and the temperature
// fallback. It returns the trimmed text of the answer, which can be empty: the
// caller decides if an empty answer is an error. maxTokens is the max_tokens
// of the request.
func (c *Client) complete(ctx context.Context, chatModel string, content any, maxTokens int) (string, error) {
	maxRetries := c.MaxRetries
	if maxRetries < 0 {
		maxRetries = 0
	}
	timeout := c.GenerationTimeout
	if timeout <= 0 {
		timeout = defaultGenerationTimeout
	}

	var lastErr error
	for attempt := 0; attempt <= maxRetries; attempt++ {
		if attempt > 0 {
			if err := c.wait(ctx, c.backoffForAttempt(attempt-1)); err != nil {
				return "", err
			}
		}
		text, err := c.generateOnce(ctx, chatModel, content, maxTokens, timeout)
		if providerhttp.RefusesParam(err, "temperature") {
			// Decided on THIS request's error, not on the flag: a concurrent
			// worker may have recorded the refusal while this request was in
			// flight, and this request still carried the parameter. The retry
			// reads the flag when it builds its body.
			c.temperatureRefused.Record(chatModel)
			text, err = c.generateOnce(ctx, chatModel, content, maxTokens, timeout)
		}
		if err == nil {
			return text, nil
		}
		lastErr = err
		var pErr *model.ProviderError
		if errors.As(err, &pErr) && !pErr.Retryable {
			return "", err
		}
	}
	return "", lastErr
}

func (c *Client) generateOnce(ctx context.Context, chatModel string, content any, maxTokens int, timeout time.Duration) (string, error) {
	req := generateRequest{
		Model:     chatModel,
		MaxTokens: maxTokens,
		Messages:  []generateMessage{{Role: "user", Content: content}},
	}
	if !c.temperatureRefused.Refused(chatModel) {
		zero := 0.0
		req.Temperature = &zero
	}
	body, err := json.Marshal(req)
	if err != nil {
		return "", &model.ProviderError{Code: "ANTHROPIC_FAILED", Message: "failed to marshal generation request", Retryable: false, Cause: err}
	}
	resp, err := c.doJSON(ctx, "/v1/messages", body, timeout)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", httpError(resp)
	}

	raw, err := providerhttp.ReadLimitedJSONBody(resp, "ANTHROPIC_FAILED")
	if err != nil {
		return "", err
	}
	var parsed generateResponse
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return "", &model.ProviderError{Code: "ANTHROPIC_FAILED", Message: "failed to decode generation response", Retryable: false, StatusCode: resp.StatusCode, Cause: err}
	}
	if u, ok := parsed.tokenUsage(); ok {
		usage.Report(ctx, usage.StageGenerate, u)
	}
	// A body of null or {}, or a null content, holds no answer at all:
	// malformed. Only a content array, empty or not, is an answer, so an empty
	// vision answer stays valid.
	if parsed.Content == nil {
		return "", &model.ProviderError{Code: "ANTHROPIC_FAILED", Message: "malformed generation response: no content array", Retryable: false, StatusCode: resp.StatusCode}
	}
	return strings.TrimSpace(contentToText(parsed)), nil
}

// contentToText concatenates the text parts of an Anthropic Messages
// response ([{"type":"text","text":"..."}]); non-text blocks are
// ignored.
func contentToText(parsed generateResponse) string {
	var b strings.Builder
	for _, p := range parsed.Content {
		if p.Type == "" || p.Type == "text" {
			b.WriteString(p.Text)
		}
	}
	return b.String()
}

func (c *Client) doJSON(ctx context.Context, path string, body []byte, timeout time.Duration) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+path, bytes.NewReader(body))
	if err != nil {
		return nil, &model.ProviderError{Code: "ANTHROPIC_FAILED", Message: "failed to build request", Retryable: false, Cause: err}
	}
	req.Header.Set("x-api-key", c.APIKey)
	req.Header.Set("anthropic-version", anthropicVersion)
	req.Header.Set("content-type", "application/json")

	resp, err := providerhttp.WithTimeout(c.HTTPClient, timeout).Do(req)
	if err != nil {
		return nil, &model.ProviderError{Code: "ANTHROPIC_FAILED", Message: "request failed", Retryable: true, Cause: err}
	}
	return resp, nil
}

func httpError(resp *http.Response) error {
	bodyBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	msg := strings.TrimSpace(string(bodyBytes))
	if msg == "" {
		msg = "upstream returned non-200 response"
	}
	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return &model.ProviderError{Code: "ANTHROPIC_AUTH", Message: msg, Retryable: false, StatusCode: resp.StatusCode}
	case resp.StatusCode == http.StatusTooManyRequests:
		return &model.ProviderError{Code: "ANTHROPIC_RATE_LIMIT", Message: msg, Retryable: true, StatusCode: resp.StatusCode}
	case resp.StatusCode >= http.StatusInternalServerError:
		return &model.ProviderError{Code: "ANTHROPIC_FAILED", Message: msg, Retryable: true, StatusCode: resp.StatusCode}
	default:
		return &model.ProviderError{Code: "ANTHROPIC_FAILED", Message: msg, Retryable: false, StatusCode: resp.StatusCode}
	}
}

func (c *Client) backoffForAttempt(attempt int) time.Duration {
	initial := c.InitialBackoff
	if initial <= 0 {
		initial = defaultInitialBackoff
	}
	maxBackoff := c.MaxBackoff
	if maxBackoff <= 0 {
		maxBackoff = defaultMaxBackoff
	}
	backoff := initial
	for i := 0; i < attempt; i++ {
		backoff *= 2
		if backoff >= maxBackoff {
			return maxBackoff
		}
	}
	return backoff
}

func (c *Client) wait(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
