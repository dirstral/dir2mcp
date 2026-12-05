// Package openai provides a direct-HTTP adapter for the OpenAI-compatible
// API surface (POST {base}/embeddings, POST {base}/chat/completions). It
// is the provider-agnostic "backbone" (SPEC 8.1.1): the same wire shape
// is served by OpenAI, OpenRouter, Groq, Together, Azure-style gateways,
// local Ollama/vLLM/LM Studio, and Mistral chat/embeddings — selected
// purely by BaseURL + model names.
//
// It mirrors internal/mistral and internal/cohere (BaseURL/APIKey/
// HTTPClient, bounded exponential retry, typed model.ProviderError) so
// callers can depend on model.Embedder / model.Generator without taking
// a hard dependency on this package.
//
// A custom (non-default) base_url is treated as a self-hosted / local
// OpenAI-compatible endpoint (Ollama/vLLM/LM Studio, SPEC §8.5) and MAY be
// credential-less: when no api_key is configured against such a base_url the
// client does NOT fail with OPENAI_AUTH and sends no Bearer header, mirroring
// the credential-optional whisper/omniembed/colbert self-hosted clients. A
// missing key against the public OpenAI cloud endpoint (the default base_url)
// is still a hard OPENAI_AUTH error.
//
// OpenAI embeddings are symmetric, so the model.EmbedRole is accepted
// and intentionally ignored (SPEC 8.1.5) — observable behavior MUST NOT
// differ by role for this provider.
package openai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"mime/multipart"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dirstral/dir2mcp/internal/model"
	"github.com/dirstral/dir2mcp/internal/providerhttp"
	"github.com/dirstral/dir2mcp/internal/usage"
)

const (
	defaultBaseURL           = "https://api.openai.com/v1"
	defaultRequestTimeout    = 30 * time.Second
	defaultGenerationTimeout = 120 * time.Second
	// defaultGenerationMaxTokens bounds a single /chat/completions
	// completion. Without a cap a misbehaving model (common with small,
	// self-hosted/CPU chat backends) can generate far past the requested
	// output — e.g. a subtitle-line translation that never stops — until the
	// generation timeout fires and the whole file fails with OPENAI_FAILED
	// (issue #500). A finite cap turns that unbounded runaway into a bounded
	// request. It matches the anthropic sibling's 4096 so it is generous enough
	// for RAG answer synthesis and annotate JSON (a tighter cap silently
	// truncated long answers and could corrupt annotate JSON → ANNOTATE_FAILED);
	// short-output callers pass a per-call cap via GenerateWithMaxTokens instead
	// of lowering this. An operator sets it per profile with chat_max_tokens
	// (SPEC §8.1.11), which reaches Client.GenerationMaxTokens.
	defaultGenerationMaxTokens = 4096
	defaultMaxRetries          = 3
	defaultInitialBackoff      = 250 * time.Millisecond
	defaultMaxBackoff          = 2 * time.Second
	defaultBatchSize           = 64

	// DefaultEmbedModel / DefaultChatModel / DefaultSTTModel /
	// DefaultTTSModel / DefaultTTSVoice are fallbacks used only when the
	// caller passes an empty value. The config resolver normally
	// supplies explicit models per profile.
	DefaultEmbedModel = "text-embedding-3-small"
	DefaultChatModel  = "gpt-4o-mini"
	DefaultSTTModel   = "whisper-1"
	DefaultTTSModel   = "tts-1"
	DefaultTTSVoice   = "alloy"
)

// Client is an OpenAI-compatible API adapter.
//
// Error codes (carried on *model.ProviderError):
//   - OPENAI_AUTH (non-retryable): missing key, 401/403
//   - OPENAI_RATE_LIMIT (retryable): 429
//   - OPENAI_FAILED (retryable for network/5xx, else non-retryable)
type Client struct {
	BaseURL           string
	APIKey            string
	HTTPClient        *http.Client
	MaxRetries        int
	InitialBackoff    time.Duration
	MaxBackoff        time.Duration
	BatchSize         int
	GenerationTimeout time.Duration
	// GenerationMaxTokens caps a single chat completion (max_tokens) that has
	// no per-call cap. <= 0 falls back to defaultGenerationMaxTokens; it is
	// never sent unbounded. See issue #500. It is the profile's
	// chat_max_tokens (SPEC §8.1.11).
	GenerationMaxTokens int
	// ReasoningEffort is the profile's chat_reasoning_effort (SPEC §8.1.11).
	// When non-empty, every chat completion sends it verbatim as
	// reasoning_effort, until the endpoint refuses the parameter by name for
	// the model and this value (see effortRefusals). Empty: the field is not
	// sent, so the request is unchanged.
	ReasoningEffort string
	// ReasoningTokens is the profile's chat_reasoning_tokens (SPEC §8.1.11):
	// an allowance for a reasoning model's hidden reasoning, added to the cap
	// of every completion, the per-call caps of GenerateWithMaxTokens
	// included. <= 0 adds nothing.
	ReasoningTokens int
	// ProfileName names the provider profile in the refusal warning and in
	// the budget error, so an operator knows which profile to change. Empty
	// is allowed (a client built outside the provider factory).
	ProfileName string
	// Warnf receives the one warning that a refused reasoning_effort gives.
	// nil logs with the standard logger.
	Warnf func(format string, args ...any)

	// capName remembers which spelling of the completion cap this endpoint
	// accepts (issue #958). Zero value is capModern, so a fresh client tries the
	// current OpenAI parameter first and only falls back when a server refuses
	// it by name. Atomic: one Client serves concurrent embed/generate workers.
	capName atomic.Int32
	// temperatureRefused remembers, per model, that the endpoint rejects the
	// temperature parameter by name. A fresh client sends temperature 0 on every
	// generation; after one refusal (providerhttp.RefusesParam) it drops the
	// field for that model for the rest of the client's life, so determinism is
	// kept wherever it is supported and one probe is spent per model. Keyed by
	// model, not client-wide: a later DefaultChatModel that accepts the
	// parameter is pinned again. Safe for concurrent workers.
	temperatureRefused providerhttp.RefusedParams
	// DefaultEmbedModel/DefaultChatModel/DefaultSTTModel/DefaultTTSModel/
	// DefaultTTSVoice are used when the corresponding call is made with
	// an empty value.
	DefaultEmbedModel string
	DefaultChatModel  string
	// DefaultVisionModel is the model for image input (SPEC §8.1.10). It has
	// no package default: a chat model is not assumed to read images.
	DefaultVisionModel string
	DefaultSTTModel    string
	DefaultTTSModel    string
	DefaultTTSVoice    string
}

// compile-time assertions that *Client implements the model contracts.
var (
	_ model.Embedder         = (*Client)(nil)
	_ model.Generator        = (*Client)(nil)
	_ model.BoundedGenerator = (*Client)(nil)
	_ model.Transcriber      = (*Client)(nil)
)

// NewClient constructs a client with safe default retry/timeout settings.
// An empty baseURL falls back to the public OpenAI endpoint; point it at
// any OpenAI-compatible base (OpenRouter, Groq, Azure, local) to reuse
// this adapter.
func NewClient(baseURL, apiKey string) *Client {
	baseURL = strings.TrimSpace(baseURL)
	apiKey = strings.TrimSpace(apiKey)
	if baseURL == "" {
		baseURL = defaultBaseURL
	}
	return &Client{
		BaseURL:             strings.TrimRight(baseURL, "/"),
		APIKey:              apiKey,
		HTTPClient:          providerhttp.NewClient(defaultRequestTimeout),
		MaxRetries:          defaultMaxRetries,
		InitialBackoff:      defaultInitialBackoff,
		MaxBackoff:          defaultMaxBackoff,
		BatchSize:           defaultBatchSize,
		GenerationTimeout:   defaultGenerationTimeout,
		GenerationMaxTokens: defaultGenerationMaxTokens,
		DefaultEmbedModel:   DefaultEmbedModel,
		DefaultChatModel:    DefaultChatModel,
		DefaultSTTModel:     DefaultSTTModel,
		DefaultTTSModel:     DefaultTTSModel,
		DefaultTTSVoice:     DefaultTTSVoice,
	}
}

// missingRequiredKey reports whether an empty api_key is a hard error for
// this client. A missing key is only fatal against the public OpenAI cloud
// endpoint (the default base_url, or an unset base that falls back to it); a
// custom base_url points at a self-hosted / local OpenAI-compatible endpoint
// on a trusted network, which is credential-less by design (SPEC §8.5) and is
// called with no Bearer header. When this returns false the caller proceeds
// credential-less rather than returning OPENAI_AUTH.
func (c *Client) missingRequiredKey() bool {
	if strings.TrimSpace(c.APIKey) != "" {
		return false
	}
	base := strings.TrimRight(strings.TrimSpace(c.BaseURL), "/")
	return base == "" || base == defaultBaseURL
}

// setAuthHeader sets the Bearer Authorization header only when an api_key is
// configured, so a credential-less local endpoint receives no auth header
// (mirrors the whisper/omniembed/colbert self-hosted clients).
func (c *Client) setAuthHeader(req *http.Request) {
	if key := strings.TrimSpace(c.APIKey); key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
}

type embedRequest struct {
	Model string   `json:"model"`
	Input []string `json:"input"`
}

type embedResponse struct {
	Data []struct {
		Index     int       `json:"index"`
		Embedding []float64 `json:"embedding"`
	} `json:"data"`
	Usage usage.OpenAIUsage `json:"usage"`
}

// Embed implements model.Embedder. OpenAI embeddings are symmetric, so
// the input role is accepted and ignored (SPEC 8.1.5). Inputs are sent
// in BatchSize-sized batches; each batch is retried with bounded
// exponential backoff, and vectors are reordered to match input order.
func (c *Client) Embed(ctx context.Context, modelName string, _ model.EmbedRole, inputs []string) ([][]float32, error) {
	if c.missingRequiredKey() {
		return nil, &model.ProviderError{Code: "OPENAI_AUTH", Message: "missing OpenAI API key", Retryable: false}
	}
	modelName = strings.TrimSpace(modelName)
	if modelName == "" {
		modelName = c.DefaultEmbedModel
		if modelName == "" {
			modelName = DefaultEmbedModel
		}
	}
	if len(inputs) == 0 {
		return [][]float32{}, nil
	}

	batchSize := c.BatchSize
	if batchSize <= 0 {
		batchSize = defaultBatchSize
	}

	out := make([][]float32, 0, len(inputs))
	for start := 0; start < len(inputs); start += batchSize {
		end := start + batchSize
		if end > len(inputs) {
			end = len(inputs)
		}
		vectors, err := c.embedBatchWithRetry(ctx, modelName, inputs[start:end])
		if err != nil {
			return nil, err
		}
		out = append(out, vectors...)
	}
	// Reject empty / non-finite / zero-norm vectors at the provider boundary
	// (issue #703) so they never reach an index.
	if err := model.ValidateEmbedVectors("OPENAI_FAILED", 0, out); err != nil {
		return nil, err
	}
	return out, nil
}

func (c *Client) embedBatchWithRetry(ctx context.Context, modelName string, inputs []string) ([][]float32, error) {
	maxRetries := c.MaxRetries
	if maxRetries < 0 {
		maxRetries = 0
	}
	var lastErr error
	for attempt := 0; attempt <= maxRetries; attempt++ {
		if attempt > 0 {
			if err := c.wait(ctx, c.backoffForAttempt(attempt-1)); err != nil {
				return nil, err
			}
		}
		vectors, err := c.embedBatch(ctx, modelName, inputs)
		if err == nil {
			return vectors, nil
		}
		lastErr = err
		var pErr *model.ProviderError
		if errors.As(err, &pErr) && !pErr.Retryable {
			return nil, err
		}
	}
	return nil, lastErr
}

func (c *Client) embedBatch(ctx context.Context, modelName string, inputs []string) ([][]float32, error) {
	body, err := json.Marshal(embedRequest{Model: modelName, Input: inputs})
	if err != nil {
		return nil, &model.ProviderError{Code: "OPENAI_FAILED", Message: "failed to marshal embedding request", Retryable: false, Cause: err}
	}
	resp, err := c.doJSON(ctx, "/embeddings", body, defaultRequestTimeout)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, httpError(resp)
	}

	raw, err := providerhttp.ReadLimitedJSONBody(resp, "OPENAI_FAILED")
	if err != nil {
		return nil, err
	}
	var parsed embedResponse
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, &model.ProviderError{Code: "OPENAI_FAILED", Message: "failed to decode embedding response", Retryable: false, StatusCode: resp.StatusCode, Cause: err}
	}
	if !parsed.Usage.Empty() {
		usage.Report(ctx, usage.StageEmbed, parsed.Usage.ToUsage())
	}
	if len(parsed.Data) != len(inputs) {
		return nil, &model.ProviderError{Code: "OPENAI_FAILED", Message: fmt.Sprintf("embedding response size mismatch: got %d vectors for %d inputs", len(parsed.Data), len(inputs)), Retryable: false, StatusCode: resp.StatusCode}
	}

	vectors := make([][]float32, len(inputs))
	seen := make([]bool, len(inputs))
	for _, item := range parsed.Data {
		if item.Index < 0 || item.Index >= len(inputs) {
			return nil, &model.ProviderError{Code: "OPENAI_FAILED", Message: fmt.Sprintf("embedding response contains out-of-range index %d", item.Index), Retryable: false, StatusCode: resp.StatusCode}
		}
		if seen[item.Index] {
			return nil, &model.ProviderError{Code: "OPENAI_FAILED", Message: fmt.Sprintf("embedding response contains duplicate index %d", item.Index), Retryable: false, StatusCode: resp.StatusCode}
		}
		vec := make([]float32, len(item.Embedding))
		for i, v := range item.Embedding {
			vec[i] = float32(v)
		}
		vectors[item.Index] = vec
		seen[item.Index] = true
	}
	for i := range seen {
		if !seen[i] {
			return nil, &model.ProviderError{Code: "OPENAI_FAILED", Message: fmt.Sprintf("embedding response missing index %d", i), Retryable: false, StatusCode: resp.StatusCode}
		}
	}
	return vectors, nil
}

// generateMessage is one chat message. Content is a string for a text prompt,
// or a []visionPart for a vision request (SPEC §8.1.10).
type generateMessage struct {
	Role    string `json:"role"`
	Content any    `json:"content"`
}

// generateRequest carries the completion cap under ONE of two names, because
// the two spellings do not overlap across the model generations (issue #958):
//
//   - `max_completion_tokens` is the current OpenAI spelling and the only one
//     GPT-5-era models accept. Measured 2026-09-11: gpt-5.6-sol, gpt-5.5 and
//     gpt-5.4-mini all answer `400 Unsupported parameter: 'max_tokens' is not
//     supported with this model` and accept `max_completion_tokens`.
//   - `max_tokens` is the legacy spelling. gpt-4o and gpt-4o-mini accept both,
//     but an OpenAI-COMPATIBLE server (this client also drives Mistral,
//     OpenRouter, Ollama and self-hosted llama.cpp/vLLM under `kind: openai`)
//     may know only this one.
//
// So the cap is sent under the modern name first and the legacy name is the
// fallback, chosen per request by generateOnce. Exactly one field is emitted:
// sending both is itself a 400 on some servers. The value is always > 0 after
// clamping (see generate), so the emitted field never carries a zero and every
// completion stays bounded (issue #500).
type generateRequest struct {
	Model               string            `json:"model"`
	Messages            []generateMessage `json:"messages"`
	MaxCompletionTokens int               `json:"max_completion_tokens,omitempty"`
	MaxTokens           int               `json:"max_tokens,omitempty"`
	// ReasoningEffort is sent only when the profile sets chat_reasoning_effort
	// (SPEC §8.1.11) and the endpoint has not refused it for the model. With
	// omitempty an unset effort leaves the body byte-for-byte as before.
	ReasoningEffort string `json:"reasoning_effort,omitempty"`
	// Temperature is pinned to 0 rather than left to the provider default so a
	// derived representation is REPRODUCIBLE: the same transcript translated
	// twice yields the same text. Left to the server, a local OpenAI-compatible
	// endpoint samples at its own default (ollama: 0.8), and on the pilot corpus
	// two runs of an unmodified archive disagreed on 96.7% of subtitle cues,
	// which makes a delivery impossible to reproduce and swamps any A/B
	// comparison in sampling noise. A pointer with omitempty because some hosted
	// reasoning models refuse the parameter outright; see temperatureRefused.
	Temperature *float64 `json:"temperature,omitempty"`
}

type generateResponse struct {
	Choices []struct {
		Message struct {
			Content json.RawMessage `json:"content"`
			// Reasoning and ReasoningContent are the fields in which an
			// OpenAI-compatible server returns a reasoning model's hidden
			// reasoning. They are read only to tell whether one is present,
			// for the budget error (SPEC §8.1.11); the text is never kept,
			// logged or returned.
			Reasoning        json.RawMessage `json:"reasoning"`
			ReasoningContent json.RawMessage `json:"reasoning_content"`
		} `json:"message"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage usage.OpenAIUsage `json:"usage"`
}

// completion is the decoded first choice of one chat completion.
type completion struct {
	// text is the trimmed answer text; it can be empty.
	text string
	// noContent reports a message whose content was null or missing, which
	// is not the same as an empty string: the caller decides what it means.
	noContent bool
	// finishReason is the choice's finish_reason ("stop", "length", ...).
	finishReason string
	// hasReasoning reports that the message carried a reasoning field.
	hasReasoning bool
	// capSent is the completion cap the request carried, the reasoning
	// allowance included.
	capSent int
}

// errNoContent is the error of a message with a null or missing content. It
// holds no answer, so it must not read as an empty one.
func errNoContent() error {
	return &model.ProviderError{Code: "OPENAI_FAILED", Message: "malformed generation response: the message has no content", Retryable: false, StatusCode: http.StatusOK}
}

// Generate implements model.Generator via {base}/chat/completions. It uses
// the client's generous default cap (GenerationMaxTokens, else
// defaultGenerationMaxTokens) so answer synthesis and annotation are not
// truncated.
func (c *Client) Generate(ctx context.Context, prompt string) (string, error) {
	return c.generate(ctx, prompt, 0)
}

// GenerateWithMaxTokens is like Generate but caps this single completion at
// maxTokens (max_tokens). A maxTokens <= 0 falls back to the client default,
// so it is safe to pass 0. It lets a caller with a known-short output (e.g. a
// single translated transcript line) request a tight bound WITHOUT lowering the
// generous default that ask/annotate rely on. It satisfies model.BoundedGenerator.
func (c *Client) GenerateWithMaxTokens(ctx context.Context, prompt string, maxTokens int) (string, error) {
	return c.generate(ctx, prompt, maxTokens)
}

func (c *Client) generate(ctx context.Context, prompt string, maxTokensOverride int) (string, error) {
	if c.missingRequiredKey() {
		return "", &model.ProviderError{Code: "OPENAI_AUTH", Message: "missing OpenAI API key", Retryable: false}
	}
	chatModel := strings.TrimSpace(c.DefaultChatModel)
	if chatModel == "" {
		chatModel = DefaultChatModel
	}
	out, err := c.complete(ctx, chatModel, prompt, maxTokensOverride)
	if err != nil {
		return "", err
	}
	if out.text != "" {
		return out.text, nil
	}
	switch {
	case out.finishReason == "length":
		return "", c.budgetExhaustedError(out)
	case out.noContent:
		return "", errNoContent()
	default:
		return "", &model.ProviderError{Code: "OPENAI_FAILED", Message: "generation response had empty content", Retryable: false, StatusCode: http.StatusOK}
	}
}

// budgetExhaustedError is the error of a completion that ran out of its cap
// before any answer text (SPEC §8.1.11): typically a reasoning model spent the
// whole cap on hidden reasoning. The code stays OPENAI_FAILED and it is not
// retryable, because the same request runs out again. The message names the
// cap that was sent and the two profile keys that fix it, and says whether the
// response carried reasoning. It never carries the reasoning text.
func (c *Client) budgetExhaustedError(out completion) error {
	why := ""
	if out.hasReasoning {
		why = "; the response carries reasoning, so the model spent the budget on reasoning"
	}
	where := "the chat provider profile"
	if name := strings.TrimSpace(c.ProfileName); name != "" {
		where = fmt.Sprintf("provider profile %q", name)
	}
	msg := fmt.Sprintf("generation response had empty content: the output budget of %d tokens ran out before any answer text (finish_reason=length)%s. "+
		"Set chat_reasoning_effort (a value that the server accepts, for example none or low) or chat_reasoning_tokens (an allowance added to every cap) on %s (SPEC §8.1.11)",
		out.capSent, why, where)
	return &model.ProviderError{Code: "OPENAI_FAILED", Message: msg, Retryable: false, StatusCode: http.StatusOK}
}

// withAllowance adds the reasoning allowance (SPEC §8.1.11) to a cap. The sum
// saturates at math.MaxInt32, the largest cap an OpenAI-compatible server is
// sure to parse, instead of overflowing.
func withAllowance(capTokens, allowance int) int {
	if allowance <= 0 {
		return capTokens
	}
	if capTokens > math.MaxInt32-allowance {
		return math.MaxInt32
	}
	return capTokens + allowance
}

// complete sends one user message with content (a prompt string or vision
// parts) to {base}/chat/completions, with the client's retries and the
// parameter fallbacks. It returns the decoded first choice, whose text can be
// empty: the caller decides if an empty answer is an error.
func (c *Client) complete(ctx context.Context, chatModel string, content any, maxTokensOverride int) (completion, error) {
	maxRetries := c.MaxRetries
	if maxRetries < 0 {
		maxRetries = 0
	}
	timeout := c.GenerationTimeout
	if timeout <= 0 {
		timeout = defaultGenerationTimeout
	}
	// Per-call override wins when positive; otherwise fall back to the client
	// default, then the package default. The value sent is always > 0. The
	// reasoning allowance is then added to whichever cap applies (SPEC
	// §8.1.11), so a per-call cap such as HyDE's also gets room to reason.
	maxTokens := maxTokensOverride
	if maxTokens <= 0 {
		maxTokens = c.GenerationMaxTokens
	}
	if maxTokens <= 0 {
		maxTokens = defaultGenerationMaxTokens
	}
	maxTokens = withAllowance(maxTokens, c.ReasoningTokens)

	var lastErr error
	for attempt := 0; attempt <= maxRetries; attempt++ {
		if attempt > 0 {
			if err := c.wait(ctx, c.backoffForAttempt(attempt-1)); err != nil {
				return completion{}, err
			}
		}
		out, err := c.generateOnce(ctx, chatModel, content, maxTokens, timeout)
		out, err = c.retryRefusedParams(ctx, chatModel, content, maxTokens, timeout, out, err)
		if err == nil {
			return out, nil
		}
		lastErr = err
		var pErr *model.ProviderError
		if errors.As(err, &pErr) && !pErr.Retryable {
			return completion{}, err
		}
	}
	return completion{}, lastErr
}

// retryRefusedParams turns a 400 that refuses one of the client's own request
// parameters BY NAME into one retry without it, remembering the refusal so
// each probe is spent once, not once per request. Three parameters can be
// refused: the modern completion-cap spelling (an OpenAI-compatible server
// that predates the rename, #958), the pinned temperature (some hosted
// reasoning models) and the profile's reasoning_effort (a server that does not
// know the field, SPEC §8.1.11). A server reports one refusal per response, in
// whichever order it validates, so the loop keeps applying fallbacks while the
// current error names a parameter whose fallback is still untried; an endpoint
// that refuses all of them gets an answer after one probe for each, whichever
// it rejects first. Each fallback runs at most once per call, so the loop
// always ends. Any other error, and the last retry's own error, pass through
// unchanged into the caller's retryability check.
func (c *Client) retryRefusedParams(ctx context.Context, chatModel string, content any, maxTokens int, timeout time.Duration, out completion, err error) (completion, error) {
	triedCap, triedTemperature, triedEffort := false, false, false
	for err != nil {
		switch {
		case !triedCap && unsupportedCapParam(err, capModern):
			triedCap = true
			c.capName.Store(int32(capLegacy))
			out, err = c.generateOnceWithCapName(ctx, chatModel, content, maxTokens, timeout, capLegacy)
		case !triedEffort && c.sendsReasoningEffort() && providerhttp.RefusesParam(err, "reasoning_effort"):
			// Decided on this request's error, as for temperature below. The
			// retry reads the refusal when it builds its body, so it goes out
			// without the field whoever recorded the refusal first.
			triedEffort = true
			c.recordEffortRefusal(chatModel)
			out, err = c.generateOnce(ctx, chatModel, content, maxTokens, timeout)
		case !triedTemperature && providerhttp.RefusesParam(err, "temperature"):
			// Decided on THIS request's error, not on the flag: a concurrent worker
			// can record the refusal between this request's send and this check, and
			// a flag-guarded branch would then skip the retry and surface the
			// rejection for a request that did carry the parameter. The retry reads
			// the flag when it builds its body, so it goes out without temperature
			// whoever stored the refusal first.
			triedTemperature = true
			c.temperatureRefused.Record(chatModel)
			out, err = c.generateOnce(ctx, chatModel, content, maxTokens, timeout)
		default:
			return out, err
		}
	}
	return out, err
}

// effortRefusals remembers, for the whole process, each endpoint, model and
// value for which a server refused reasoning_effort by name (SPEC §8.1.11). A
// server can refuse the field or only one value, so the value is part of the
// key: another profile with another value on the same endpoint and model still
// sends its own. It is process-wide, not per client, because some callers
// build a fresh client for each request (the annotate tool does), and the spec
// asks for one probe and one warning per endpoint, model and value, not one
// per request. The map value is unused.
var effortRefusals sync.Map

func effortRefusalKey(baseURL, chatModel, effort string) string {
	return strings.TrimRight(strings.TrimSpace(baseURL), "/") + "\x00" + strings.TrimSpace(chatModel) + "\x00" + effort
}

// sendsReasoningEffort reports whether the client is configured to send
// reasoning_effort at all.
func (c *Client) sendsReasoningEffort() bool {
	return c.ReasoningEffort != ""
}

// effortFor returns the reasoning_effort to send for chatModel: the configured
// value, or "" when none is configured or this endpoint refused that value for
// the model.
func (c *Client) effortFor(chatModel string) string {
	if !c.sendsReasoningEffort() {
		return ""
	}
	if _, refused := effortRefusals.Load(effortRefusalKey(c.BaseURL, chatModel, c.ReasoningEffort)); refused {
		return ""
	}
	return c.ReasoningEffort
}

// recordEffortRefusal remembers that the endpoint refused the configured
// reasoning_effort for chatModel. The first record for an endpoint, model and
// value logs the one warning; a later one, from a concurrent worker or another
// client, is silent. The warning names the profile, the parameter, the value
// and the model. It never carries the error body, because a server can echo
// request content in it.
func (c *Client) recordEffortRefusal(chatModel string) {
	if _, loaded := effortRefusals.LoadOrStore(effortRefusalKey(c.BaseURL, chatModel, c.ReasoningEffort), struct{}{}); loaded {
		return
	}
	warnf := c.Warnf
	if warnf == nil {
		warnf = log.Printf
	}
	profile := strings.TrimSpace(c.ProfileName)
	if profile == "" {
		profile = "(unnamed)"
	}
	warnf("warning: provider profile %q: the server refused the parameter reasoning_effort (value %q) for model %q; "+
		"chat completions with this value to this endpoint and model go without it for the rest of the run. "+
		"Check the chat_reasoning_effort values that the server accepts (SPEC §8.1.11)",
		profile, c.ReasoningEffort, chatModel)
}

func (c *Client) generateOnce(ctx context.Context, chatModel string, content any, maxTokens int, timeout time.Duration) (completion, error) {
	return c.generateOnceWithCapName(ctx, chatModel, content, maxTokens, timeout, c.completionCap())
}

// completionCap is the spelling this client uses now: the modern one until a
// server refuses it, then the legacy one for the rest of the client's life. It
// is atomic because one Client is shared by concurrent workers.
func (c *Client) completionCap() completionCapName {
	return completionCapName(c.capName.Load())
}

// completionCapName selects which spelling of the completion cap goes on the
// wire. See generateRequest for why there are two.
type completionCapName int

const (
	capModern completionCapName = iota // max_completion_tokens
	capLegacy                          // max_tokens
)

// unsupportedCapParam reports whether err is the provider refusing the cap
// parameter ITSELF, which is the one error worth retrying under the other
// spelling (#958, #959). The binding rule lives in providerhttp.RefusesParam and
// is shared with the temperature fallback and the other chat adapters.
func unsupportedCapParam(err error, sent completionCapName) bool {
	name := "max_completion_tokens"
	if sent == capLegacy {
		name = "max_tokens"
	}
	return providerhttp.RefusesParam(err, name)
}

func (c *Client) generateOnceWithCapName(ctx context.Context, chatModel string, content any, maxTokens int, timeout time.Duration, cap completionCapName) (completion, error) {
	req := generateRequest{
		Model:           chatModel,
		Messages:        []generateMessage{{Role: "user", Content: content}},
		ReasoningEffort: c.effortFor(chatModel),
	}
	if cap == capLegacy {
		req.MaxTokens = maxTokens
	} else {
		req.MaxCompletionTokens = maxTokens
	}
	if !c.temperatureRefused.Refused(chatModel) {
		zero := 0.0
		req.Temperature = &zero
	}
	body, err := json.Marshal(req)
	if err != nil {
		return completion{}, &model.ProviderError{Code: "OPENAI_FAILED", Message: "failed to marshal generation request", Retryable: false, Cause: err}
	}
	resp, err := c.doJSON(ctx, "/chat/completions", body, timeout)
	if err != nil {
		return completion{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return completion{}, httpError(resp)
	}

	raw, err := providerhttp.ReadLimitedJSONBody(resp, "OPENAI_FAILED")
	if err != nil {
		return completion{}, err
	}
	var parsed generateResponse
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return completion{}, &model.ProviderError{Code: "OPENAI_FAILED", Message: "failed to decode generation response", Retryable: false, StatusCode: resp.StatusCode, Cause: err}
	}
	if !parsed.Usage.Empty() {
		usage.Report(ctx, usage.StageGenerate, parsed.Usage.ToUsage())
	}
	if len(parsed.Choices) == 0 {
		return completion{}, &model.ProviderError{Code: "OPENAI_FAILED", Message: "generation response had no choices", Retryable: false, StatusCode: resp.StatusCode}
	}
	choice := parsed.Choices[0]
	out := completion{
		finishReason: strings.TrimSpace(choice.FinishReason),
		hasReasoning: rawHasValue(choice.Message.Reasoning) || rawHasValue(choice.Message.ReasoningContent),
		capSent:      maxTokens,
	}
	if rawContent := bytes.TrimSpace(choice.Message.Content); len(rawContent) == 0 || string(rawContent) == "null" {
		// Null or missing, not an empty string: an empty string is an empty
		// answer and goes through contentToText as before.
		out.noContent = true
		return out, nil
	}
	text, err := contentToText(choice.Message.Content)
	if err != nil {
		return completion{}, &model.ProviderError{Code: "OPENAI_FAILED", Message: "malformed generation response: " + err.Error(), Retryable: false, StatusCode: resp.StatusCode}
	}
	out.text = strings.TrimSpace(text)
	return out, nil
}

// rawHasValue reports whether a JSON field is present and not null or an
// empty string. It looks at the bytes only, so a reasoning field is detected
// without decoding its text.
func rawHasValue(raw json.RawMessage) bool {
	v := strings.TrimSpace(string(raw))
	return v != "" && v != "null" && v != `""`
}

// contentToText accepts either a plain string content or the OpenAI
// structured content array ([{"type":"text","text":"..."}]) and returns
// the concatenated text. A missing or null content, or a content of any
// other shape, is an error: it holds no answer, so it must not read as an
// empty one. (generateOnceWithCapName reports a null or missing content
// before it calls this, so the caller can tell it from a budget that ran out.)
func contentToText(raw json.RawMessage) (string, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return "", errors.New("the message has no content")
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s, nil
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &parts); err == nil {
		var b strings.Builder
		for _, p := range parts {
			if p.Type == "" || p.Type == "text" {
				b.WriteString(p.Text)
			}
		}
		return b.String(), nil
	}
	return "", errors.New("the message content is neither a string nor an array of parts")
}

type transcriptionResponse struct {
	Text string `json:"text"`
}

// Transcribe implements model.Transcriber via {base}/audio/transcriptions
// (OpenAI multipart Whisper / gpt-4o-transcribe). Endpoint-dependent per
// SPEC 8.1.2 ³: a compatible base lacking audio surfaces a provider
// error here, never CONFIG_INVALID.
func (c *Client) Transcribe(ctx context.Context, relPath string, data []byte) (string, error) {
	if c.missingRequiredKey() {
		return "", &model.ProviderError{Code: "OPENAI_AUTH", Message: "missing OpenAI API key", Retryable: false}
	}
	if len(data) == 0 {
		return "", &model.ProviderError{Code: "OPENAI_FAILED", Message: "transcription input is empty", Retryable: false}
	}
	sttModel := strings.TrimSpace(c.DefaultSTTModel)
	if sttModel == "" {
		sttModel = DefaultSTTModel
	}
	timeout := c.GenerationTimeout
	if timeout <= 0 {
		timeout = defaultGenerationTimeout
	}
	return retryAudio(ctx, c, func() (string, error) {
		return c.transcribeOnce(ctx, relPath, data, sttModel, timeout)
	})
}

func (c *Client) transcribeOnce(ctx context.Context, relPath string, data []byte, sttModel string, timeout time.Duration) (string, error) {
	name := strings.TrimSpace(filepath.Base(relPath))
	if name == "" || name == "." || name == string(filepath.Separator) {
		name = "audio.wav"
	}
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	ff, err := w.CreateFormFile("file", name)
	if err == nil {
		_, err = ff.Write(data)
	}
	if err == nil {
		err = w.WriteField("model", sttModel)
	}
	if err == nil {
		err = w.Close()
	}
	if err != nil {
		return "", &model.ProviderError{Code: "OPENAI_FAILED", Message: "failed to build transcription body", Retryable: false, Cause: err}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/audio/transcriptions", bytes.NewReader(buf.Bytes()))
	if err != nil {
		return "", &model.ProviderError{Code: "OPENAI_FAILED", Message: "failed to build transcription request", Retryable: false, Cause: err}
	}
	c.setAuthHeader(req)
	req.Header.Set("Content-Type", w.FormDataContentType())
	resp, err := providerhttp.WithTimeout(c.HTTPClient, timeout).Do(req)
	if err != nil {
		return "", &model.ProviderError{Code: "OPENAI_FAILED", Message: "transcription request failed", Retryable: true, Cause: err}
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", httpError(resp)
	}
	raw, err := providerhttp.ReadLimitedJSONBody(resp, "OPENAI_FAILED")
	if err != nil {
		return "", err
	}
	var parsed transcriptionResponse
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return "", &model.ProviderError{Code: "OPENAI_FAILED", Message: "failed to decode transcription response", Retryable: false, StatusCode: resp.StatusCode, Cause: err}
	}
	return strings.TrimSpace(parsed.Text), nil
}

type speechRequest struct {
	Model string `json:"model"`
	Input string `json:"input"`
	Voice string `json:"voice"`
}

// Synthesize implements the optional TTS surface (mcp.TTSSynthesizer
// shape) via {base}/audio/speech, returning raw audio bytes. TTS is
// fail-open per SPEC 8.3 — callers proceed without audio on error.
func (c *Client) Synthesize(ctx context.Context, text string) ([]byte, error) {
	if c.missingRequiredKey() {
		return nil, &model.ProviderError{Code: "OPENAI_AUTH", Message: "missing OpenAI API key", Retryable: false}
	}
	if strings.TrimSpace(text) == "" {
		return nil, &model.ProviderError{Code: "OPENAI_FAILED", Message: "tts input is empty", Retryable: false}
	}
	ttsModel := strings.TrimSpace(c.DefaultTTSModel)
	if ttsModel == "" {
		ttsModel = DefaultTTSModel
	}
	voice := strings.TrimSpace(c.DefaultTTSVoice)
	if voice == "" {
		voice = DefaultTTSVoice
	}
	timeout := c.GenerationTimeout
	if timeout <= 0 {
		timeout = defaultGenerationTimeout
	}
	body, err := json.Marshal(speechRequest{Model: ttsModel, Input: text, Voice: voice})
	if err != nil {
		return nil, &model.ProviderError{Code: "OPENAI_FAILED", Message: "failed to marshal tts request", Retryable: false, Cause: err}
	}
	return retryAudio(ctx, c, func() ([]byte, error) {
		resp, err := c.doJSON(ctx, "/audio/speech", body, timeout)
		if err != nil {
			return nil, err
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusOK {
			return nil, httpError(resp)
		}
		audio, rerr := providerhttp.ReadLimitedBody(resp, providerhttp.MaxAudioResponseBytes, "OPENAI_FAILED")
		if rerr != nil {
			return nil, rerr
		}
		if len(audio) == 0 {
			return nil, &model.ProviderError{Code: "OPENAI_FAILED", Message: "tts returned no audio", Retryable: false, StatusCode: resp.StatusCode}
		}
		return audio, nil
	})
}

// retryAudio runs op with the client's bounded exponential backoff,
// stopping early on a non-retryable *model.ProviderError (shared by
// Transcribe/Synthesize).
func retryAudio[T any](ctx context.Context, c *Client, op func() (T, error)) (T, error) {
	maxRetries := c.MaxRetries
	if maxRetries < 0 {
		maxRetries = 0
	}
	var zero T
	var lastErr error
	for attempt := 0; attempt <= maxRetries; attempt++ {
		if attempt > 0 {
			if err := c.wait(ctx, c.backoffForAttempt(attempt-1)); err != nil {
				return zero, err
			}
		}
		out, err := op()
		if err == nil {
			return out, nil
		}
		lastErr = err
		var pErr *model.ProviderError
		if errors.As(err, &pErr) && !pErr.Retryable {
			return zero, err
		}
	}
	return zero, lastErr
}

func (c *Client) doJSON(ctx context.Context, path string, body []byte, timeout time.Duration) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+path, bytes.NewReader(body))
	if err != nil {
		return nil, &model.ProviderError{Code: "OPENAI_FAILED", Message: "failed to build request", Retryable: false, Cause: err}
	}
	c.setAuthHeader(req)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	resp, err := providerhttp.WithTimeout(c.HTTPClient, timeout).Do(req)
	if err != nil {
		return nil, &model.ProviderError{Code: "OPENAI_FAILED", Message: "request failed", Retryable: true, Cause: err}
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
		return &model.ProviderError{Code: "OPENAI_AUTH", Message: msg, Retryable: false, StatusCode: resp.StatusCode}
	case resp.StatusCode == http.StatusTooManyRequests:
		return &model.ProviderError{Code: "OPENAI_RATE_LIMIT", Message: msg, Retryable: true, StatusCode: resp.StatusCode}
	case resp.StatusCode >= http.StatusInternalServerError:
		return &model.ProviderError{Code: "OPENAI_FAILED", Message: msg, Retryable: true, StatusCode: resp.StatusCode}
	default:
		return &model.ProviderError{Code: "OPENAI_FAILED", Message: msg, Retryable: false, StatusCode: resp.StatusCode}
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
