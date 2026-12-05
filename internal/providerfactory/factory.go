// Package providerfactory constructs concrete model.* adapters from a
// resolved provider.Profile (SPEC 0.7.0 / Design 0001). It is the
// impl-side counterpart to the pure internal/provider resolver: the
// resolver decides *which* profile serves a capability (matrix +
// selection), this package builds the wire client for it.
//
// It is the single place that imports every adapter, keeping
// internal/provider dependency-free.
package providerfactory

import (
	"context"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/dirstral/dir2mcp/internal/anthropic"
	"github.com/dirstral/dir2mcp/internal/cohere"
	"github.com/dirstral/dir2mcp/internal/colbertrerank"
	"github.com/dirstral/dir2mcp/internal/elevenlabs"
	"github.com/dirstral/dir2mcp/internal/gemini"
	"github.com/dirstral/dir2mcp/internal/mistral"
	"github.com/dirstral/dir2mcp/internal/model"
	"github.com/dirstral/dir2mcp/internal/omniembed"
	"github.com/dirstral/dir2mcp/internal/openai"
	"github.com/dirstral/dir2mcp/internal/provider"
	"github.com/dirstral/dir2mcp/internal/tei"
	"github.com/dirstral/dir2mcp/internal/whisperapi"
)

// TTSSynthesizer is the optional text-to-speech surface (matches
// mcp.TTSSynthesizer; declared locally to keep this package free of an
// mcp import). TTS is fail-open per SPEC 8.3.
type TTSSynthesizer interface {
	Synthesize(ctx context.Context, text string) ([]byte, error)
}

func unsupported(p provider.Profile, cap provider.Capability) error {
	return fmt.Errorf("provider kind %q cannot serve %s", p.Kind, cap)
}

// validateEmbedDim enforces SPEC 8.1.6 on the requested output dimension.
// A negative dimension is always CONFIG_INVALID (it would otherwise form a
// distinct embed identity yet behave like "unset" at runtime, where checks
// use > 0). A positive (fixed) dimension is only honored by
// Matryoshka-capable kinds (Gemini today); requesting it on any other kind
// is CONFIG_INVALID rather than silently ignored.
func validateEmbedDim(p provider.Profile) error {
	if p.EmbedTextDim < 0 || p.EmbedCodeDim < 0 {
		return fmt.Errorf("CONFIG_INVALID: embed.text_dim/code_dim must be non-negative (got text=%d code=%d)", p.EmbedTextDim, p.EmbedCodeDim)
	}
	if p.Kind != provider.KindGemini && (p.EmbedTextDim > 0 || p.EmbedCodeDim > 0) {
		return fmt.Errorf("CONFIG_INVALID: embed provider kind %q does not support a fixed output dimension (embed.text_dim/code_dim); remove it or use a Matryoshka-capable provider (gemini)", p.Kind)
	}
	return nil
}

// geminiMultimodalEmbedModel is the Gemini model that serves multimodal
// embeddings (SPEC 8.1.7). The self-hosted OmniEmbed backend
// (KindOmniEmbed) serves an operator-chosen model name instead, so its
// model string is not pinned here.
const geminiMultimodalEmbedModel = "gemini-embedding-2"

// validateEmbedMultimodal enforces SPEC 8.1.7. The mode must be a known
// value; `augment`/`replace` map every modality into one shared vector
// space, so the ENTIRE binding — provider AND both the text and code model
// axes — must resolve to a multimodal-capable backend with a single shared
// model on both axes, else CONFIG_INVALID (mixing incomparable vectors in
// one index is forbidden, §8.1.4). Two backends are multimodal-capable:
// Gemini (pinned to geminiMultimodalEmbedModel) and the self-hosted
// OmniEmbed endpoint (dir2mcp#334, operator-chosen model name).
func validateEmbedMultimodal(p provider.Profile) error {
	mode := provider.NormalizeEmbedMultimodal(p.EmbedMultimodal)
	switch mode {
	case "off":
		return nil
	case "augment", "replace":
		return validateMultimodalBinding(p, mode)
	default:
		return fmt.Errorf("CONFIG_INVALID: embed.multimodal=%q is invalid (expected off, augment, or replace)", mode)
	}
}

// validateMultimodalBinding checks the single-shared-space constraint for an
// augment/replace binding. It is split out of validateEmbedMultimodal to keep
// cyclomatic complexity flat as more multimodal backends are added.
func validateMultimodalBinding(p provider.Profile, mode string) error {
	// Trim the model fields to match provider.EmbedIdentity (which trims),
	// so incidental whitespace isn't rejected when it is identity-equivalent.
	textModel := strings.TrimSpace(p.EmbedTextModel)
	codeModel := strings.TrimSpace(p.EmbedCodeModel)
	switch p.Kind {
	case provider.KindGemini:
		if textModel != geminiMultimodalEmbedModel || codeModel != geminiMultimodalEmbedModel {
			return fmt.Errorf("CONFIG_INVALID: embed.multimodal=%q on provider kind=gemini requires embed.text_model and embed.code_model both set to %q (got text_model=%q code_model=%q)",
				mode, geminiMultimodalEmbedModel, textModel, codeModel)
		}
		return nil
	case provider.KindOmniEmbed:
		// Self-hosted OmniEmbed serves one unified model whose name the
		// operator chooses; the only invariant is that BOTH axes embed with
		// the SAME non-empty model so the index never mixes vector spaces
		// (§8.1.4). An empty model is allowed only when both are empty (the
		// server's default model on both axes).
		if textModel != codeModel {
			return fmt.Errorf("CONFIG_INVALID: embed.multimodal=%q on provider kind=omniembed requires embed.text_model and embed.code_model to be the same model (got text_model=%q code_model=%q)",
				mode, textModel, codeModel)
		}
		return nil
	default:
		return fmt.Errorf("CONFIG_INVALID: embed.multimodal=%q requires a multimodal-capable provider (gemini or omniembed); got kind=%q",
			mode, p.Kind)
	}
}

// Embedder builds a model.Embedder for the profile (kinds: openai,
// cohere, gemini, omniembed). gemini and omniembed additionally satisfy
// model.MultimodalEmbedder (SPEC 8.1.7). The per-call model still comes
// from the caller; Default*Model is only a fallback for empty model names.
//
// The embedding output-dimension knob (EmbedTextDim/EmbedCodeDim, SPEC
// 8.1.6) is only honored by Gemini today; requesting it on any other
// kind is rejected as CONFIG_INVALID rather than silently ignored.
func Embedder(p provider.Profile) (model.Embedder, error) {
	// SPEC 8.1.6 dimension validation applies to every kind (negative is
	// always invalid; a fixed positive dim is Gemini-only).
	if err := validateEmbedDim(p); err != nil {
		return nil, err
	}
	// SPEC 8.1.7: validate the multimodal mode + its single-shared-space
	// constraint before building any adapter.
	if err := validateEmbedMultimodal(p); err != nil {
		return nil, err
	}
	// Trim the model fields before any adapter sees them, so what RUNS is what
	// the embed identity RECORDS.
	//
	// The branches below test `!= ""` while provider.EffectiveEmbedModels — the
	// single source the identity is built from — trims first. A whitespace-only
	// setting therefore passed straight through to the adapter as " " while the
	// identity recorded the kind's built-in default, so the corpus was fenced
	// against a vector space it was not actually using. Trimming here makes " "
	// behave as unset on both paths, which is the value the identity already
	// assumed.
	p.EmbedTextModel = strings.TrimSpace(p.EmbedTextModel)
	p.EmbedCodeModel = strings.TrimSpace(p.EmbedCodeModel)
	switch p.Kind {
	case provider.KindOpenAI:
		c := openai.NewClient(p.BaseURL, p.APIKey)
		if p.EmbedTextModel != "" {
			c.DefaultEmbedModel = p.EmbedTextModel
		}
		return c, nil
	case provider.KindGemini:
		c := gemini.NewClient(p.BaseURL, p.APIKey)
		if p.EmbedTextModel != "" {
			c.DefaultEmbedModel = p.EmbedTextModel
		}
		c.CodeEmbedModel = p.EmbedCodeModel
		c.EmbedTextDim = p.EmbedTextDim
		c.EmbedCodeDim = p.EmbedCodeDim
		return c, nil
	case provider.KindCohere:
		c := cohere.NewClient(p.BaseURL, p.APIKey)
		if p.EmbedTextModel != "" {
			c.DefaultEmbedModel = p.EmbedTextModel
		}
		return c, nil
	case provider.KindOmniEmbed:
		// Self-hosted unified multimodal embedder (dir2mcp#334). Returns a
		// model.MultimodalEmbedder so the embedding worker can embed media
		// chunks (SPEC 8.1.7) off-API. Credential-optional (private box).
		c := omniembed.NewClient(p.BaseURL, p.APIKey)
		if p.EmbedTextModel != "" {
			c.DefaultEmbedModel = p.EmbedTextModel
		}
		return c, nil
	case provider.KindTEI:
		// Self-hosted Hugging Face TEI on its native surface (dir2mcp#565).
		// Returns a model.TokenEmbedder so the embedding worker can run the
		// late-chunking pooling path (SPEC 8.1.9). Credential-optional.
		c := tei.NewClient(p.BaseURL, p.APIKey)
		if p.EmbedTextModel != "" {
			c.DefaultEmbedModel = p.EmbedTextModel
		}
		return c, nil
	case provider.KindMistral:
		// Mistral chat/embed run on the OpenAI-compatible backbone
		// (SPEC 8.1.1 re-expression); the bespoke mistral client keeps
		// only OCR/Voxtral. A `mistral` *profile* therefore uses
		// kind=openai for embed; reaching here means a kind:mistral
		// binding for embed, which the matrix forbids.
		return nil, unsupported(p, provider.CapEmbed)
	default:
		return nil, unsupported(p, provider.CapEmbed)
	}
}

// EffectiveEmbedModels returns the concrete text/code embed model ids an
// Embedder built from p (see Embedder) will actually send on the wire,
// resolving each empty profile field to the same adapter kind default the
// client applies internally. Built-in profiles like `openai`/`cohere`/`local`/
// `omniembed` ship WITHOUT an embed_text_model (SPEC 8.1.1), so their profile
// fields are empty and the adapter substitutes its own default
// (text-embedding-3-small for OpenAI, embed-v4.0 for Cohere, etc.).
//
// This is the single resolution point the CLI uses so the ingest embed worker
// and the query-side retrieval embedder are handed BYTE-IDENTICAL model ids
// (issue #440 F2). Previously each side passed the empty profile field and
// relied on the adapter default independently, while retrieval also carried a
// hardcoded "mistral-embed"/"codestral-embed" fallback — an ASYMMETRIC default
// that, if ever reached, embeds the query in a foreign vector space from the
// corpus and returns garbage hits. Resolving the concrete model here removes
// the asymmetry by construction and gives per-query metrics a truthful model
// label instead of an empty string.
//
// EmbedIdentity (SPEC 8.1.4) is derived from this SAME resolved value (issue
// #705): the identity must name the model that actually produced the vectors,
// so a raw blank field can no longer stand in for an adapter default. This
// function is now a thin alias for provider.EffectiveEmbedModels, kept because
// the CLI and this package's callers reach for it here; the resolution table
// lives in the provider package so the identity can consult it without
// depending on the HTTP clients.
func EffectiveEmbedModels(p provider.Profile) (text, code string) {
	return provider.EffectiveEmbedModels(p)
}

// Generator builds a model.Generator (kinds: openai, gemini, cohere,
// anthropic).
func Generator(p provider.Profile) (model.Generator, error) {
	switch p.Kind {
	case provider.KindOpenAI:
		c := openai.NewClient(p.BaseURL, p.APIKey)
		if p.ChatModel != "" {
			c.DefaultChatModel = p.ChatModel
		}
		applyChatRequestKeys(c, p)
		return c, nil
	case provider.KindGemini:
		c := gemini.NewClient(p.BaseURL, p.APIKey)
		if p.ChatModel != "" {
			c.DefaultChatModel = p.ChatModel
		}
		return c, nil
	case provider.KindCohere:
		c := cohere.NewClient(p.BaseURL, p.APIKey)
		if p.ChatModel != "" {
			c.DefaultChatModel = p.ChatModel
		}
		return c, nil
	case provider.KindAnthropic:
		c := anthropic.NewClient(p.BaseURL, p.APIKey)
		if p.ChatModel != "" {
			c.DefaultChatModel = p.ChatModel
		}
		return c, nil
	default:
		return nil, unsupported(p, provider.CapChat)
	}
}

// applyChatRequestKeys carries the chat request keys of a kind openai profile
// onto its chat client (SPEC §8.1.11): the reasoning effort, the default
// budget and the reasoning allowance, plus the profile name for the refusal
// warning and the budget error. A zero value leaves the client default, so a
// profile with no key builds a client that sends what it sent before.
func applyChatRequestKeys(c *openai.Client, p provider.Profile) {
	c.ProfileName = p.Name
	c.ReasoningEffort = p.ChatReasoningEffort
	if p.ChatMaxTokens > 0 {
		c.GenerationMaxTokens = p.ChatMaxTokens
	}
	if p.ChatReasoningTokens > 0 {
		c.ReasoningTokens = p.ChatReasoningTokens
	}
}

// EffectiveChatModel returns the chat model that a Generator built from p
// uses: the profile's chat_model, else the client default of its kind. A
// derived representation records this model, so a change of the client
// default is a change of identity.
func EffectiveChatModel(p provider.Profile) string {
	if m := strings.TrimSpace(p.ChatModel); m != "" {
		return m
	}
	switch p.Kind {
	case provider.KindOpenAI:
		return openai.DefaultChatModel
	case provider.KindGemini:
		return gemini.DefaultChatModel
	case provider.KindCohere:
		return cohere.DefaultChatModel
	case provider.KindAnthropic:
		return anthropic.DefaultChatModel
	}
	return ""
}

// Vision builds a model.VisionGenerator for image input (SPEC §8.1.10): kinds
// openai (endpoint- and model-dependent), anthropic and gemini. The profile must
// carry a vision model; config validation already rejects a vision binding with
// none, so an empty model here is a caller error.
func Vision(p provider.Profile) (model.VisionGenerator, error) {
	if strings.TrimSpace(p.VisionModel) == "" {
		return nil, fmt.Errorf("provider profile %q has no vision model", p.Name)
	}
	switch p.Kind {
	case provider.KindOpenAI:
		c := openai.NewClient(p.BaseURL, p.APIKey)
		c.DefaultVisionModel = p.VisionModel
		return c, nil
	case provider.KindAnthropic:
		c := anthropic.NewClient(p.BaseURL, p.APIKey)
		c.DefaultVisionModel = p.VisionModel
		return c, nil
	case provider.KindGemini:
		c := gemini.NewClient(p.BaseURL, p.APIKey)
		c.DefaultVisionModel = p.VisionModel
		return c, nil
	default:
		return nil, unsupported(p, provider.CapVision)
	}
}

// Extractor builds a model.DocumentExtractor for the OCR provider
// (same mistral client as OCR; ingest uses the DocumentExtractor
// interface). Docling is a local extractor, not a provider profile,
// and is selected by ingest independently of this.
func Extractor(p provider.Profile) (model.DocumentExtractor, error) {
	if p.Kind != provider.KindMistral {
		return nil, unsupported(p, provider.CapOCR)
	}
	c := mistral.NewClient(p.BaseURL, p.APIKey)
	if p.OCRModel != "" {
		c.DefaultOCRModel = p.OCRModel
	}
	return c, nil
}

// OCR builds a model.OCR. Only the bespoke `mistral` kind serves OCR
// (SPEC 8.1.2 — there is no OpenAI-compatible OCR endpoint).
func OCR(p provider.Profile) (model.OCR, error) {
	if p.Kind != provider.KindMistral {
		return nil, unsupported(p, provider.CapOCR)
	}
	c := mistral.NewClient(p.BaseURL, p.APIKey)
	if p.OCRModel != "" {
		c.DefaultOCRModel = p.OCRModel
	}
	return c, nil
}

// Transcriber builds a model.Transcriber for STT-capable kinds:
// `mistral` (Voxtral), `elevenlabs` (Scribe), `openai`
// (OpenAI-compatible /v1/audio/transcriptions; endpoint-dependent per
// SPEC 8.1.2 ³ — validated at first use), `gemini` (native
// generateContent with inline audio, SPEC 8.2), and `whisper`
// (self-hosted OpenAI-compatible STT, dir2mcp#240 — credential-optional).
func Transcriber(p provider.Profile) (model.Transcriber, error) {
	switch p.Kind {
	case provider.KindWhisper:
		c := whisperapi.NewClient(p.BaseURL, p.APIKey)
		if p.STTModel != "" {
			c.DefaultModel = p.STTModel
		}
		if lang := strings.TrimSpace(p.STTLanguage); lang != "" {
			c.DefaultLanguage = lang
		}
		c.VADFilter = p.STTVAD
		applyWhisperLimits(c, p)
		return c, nil
	case provider.KindMistral:
		c := mistral.NewClient(p.BaseURL, p.APIKey)
		if p.STTModel != "" {
			c.DefaultTranscribeModel = p.STTModel
		}
		if lang := strings.TrimSpace(p.STTLanguage); lang != "" {
			c.DefaultTranscribeLanguage = lang
		}
		return c, nil
	case provider.KindElevenLabs:
		return newElevenLabs(p), nil
	case provider.KindOpenAI:
		c := openai.NewClient(p.BaseURL, p.APIKey)
		if p.STTModel != "" {
			c.DefaultSTTModel = p.STTModel
		}
		return c, nil
	case provider.KindGemini:
		c := gemini.NewClient(p.BaseURL, p.APIKey)
		if p.STTModel != "" {
			c.DefaultSTTModel = p.STTModel
		}
		if lang := strings.TrimSpace(p.STTLanguage); lang != "" {
			c.DefaultSTTLanguage = lang
		}
		return c, nil
	default:
		return nil, unsupported(p, provider.CapSTT)
	}
}

// TranslateTranscriber builds a Transcriber that runs Whisper's native
// translate task (audio->English single pass) instead of transcription. It is
// only meaningful for kind:whisper — the only STT provider with a translate
// task — so any other kind is rejected. Used by the ingest translate path when
// media.translate.engine=whisper (config validation guarantees the STT provider
// is kind:whisper before this is reached). Language is intentionally NOT set:
// task=translate always targets English, and pinning the source language would
// only ever hurt auto-detection.
func TranslateTranscriber(p provider.Profile) (model.Transcriber, error) {
	if p.Kind != provider.KindWhisper {
		return nil, fmt.Errorf("provider kind %q cannot serve the Whisper translate task (audio->English single pass); it requires kind %q", p.Kind, provider.KindWhisper)
	}
	c := whisperapi.NewClient(p.BaseURL, p.APIKey)
	if p.STTModel != "" {
		c.DefaultModel = p.STTModel
	}
	c.VADFilter = p.STTVAD
	c.Task = whisperapi.TaskTranslate
	// Long-form media translate needs the same raised payload/timeout caps as the
	// normal STT path (dir2mcp#510/#511), so apply them here too.
	applyWhisperLimits(c, p)
	return c, nil
}

// applyWhisperLimits overrides the whisper client's built-in request caps from
// the resolved profile when set (>0). The default 50 MB payload is too small for
// long-form media, so an operator can raise it via media.stt.max_payload_mb
// (dir2mcp#510). media.stt.request_timeout_sec (dir2mcp#511) sets the request
// timeout outright: it wins over the timeout the client derives from the audio
// duration of each request (dir2mcp#962), up or down. A zero value leaves the
// derived timeout in place.
func applyWhisperLimits(c *whisperapi.Client, p provider.Profile) {
	if p.STTMaxPayloadMB > 0 {
		c.MaxPayloadBytes = mbToBytes(p.STTMaxPayloadMB)
	}
	if p.STTRequestTimeoutSec > 0 && c.HTTPClient != nil {
		timeout := secToDuration(p.STTRequestTimeoutSec)
		c.HTTPClient.Timeout = timeout
		// Record that the operator chose this number, so the duration-derived
		// timeout (dir2mcp#962) does not overrule it in either direction.
		c.RequestTimeout = timeout
	}
}

// mbToBytes converts a megabyte count to bytes, clamping to math.MaxInt
// instead of silently wrapping to a negative/smaller value when the
// multiplication would overflow int (32-bit builds or very large configs).
func mbToBytes(mb int) int {
	const bytesPerMB = 1024 * 1024
	if mb > math.MaxInt/bytesPerMB {
		return math.MaxInt
	}
	return mb * bytesPerMB
}

// secToDuration converts a second count to a time.Duration, clamping to the
// maximum representable duration (math.MaxInt64 ns) instead of wrapping to a
// small/negative value when the nanosecond multiplication would overflow int64.
func secToDuration(sec int) time.Duration {
	if int64(sec) > math.MaxInt64/int64(time.Second) {
		return time.Duration(math.MaxInt64)
	}
	return time.Duration(sec) * time.Second
}

// newElevenLabs builds an ElevenLabs client carrying the profile's
// voice / STT model / language / base URL (shared by Transcriber+TTS).
func newElevenLabs(p provider.Profile) *elevenlabs.Client {
	c := elevenlabs.NewClient(p.APIKey, p.TTSVoice)
	if p.BaseURL != "" {
		c.BaseURL = strings.TrimRight(strings.TrimSpace(p.BaseURL), "/")
	}
	if p.STTModel != "" {
		c.TranscribeModel = p.STTModel
	}
	if p.STTLanguage != "" {
		c.TranscribeLanguageCode = p.STTLanguage
	}
	return c
}

// TTS builds a TTSSynthesizer for TTS-capable kinds: `elevenlabs`,
// `openai`, `gemini` (SPEC 8.1.2). openai TTS is endpoint-dependent.
func TTS(p provider.Profile) (TTSSynthesizer, error) {
	switch p.Kind {
	case provider.KindElevenLabs:
		return newElevenLabs(p), nil
	case provider.KindOpenAI:
		c := openai.NewClient(p.BaseURL, p.APIKey)
		if p.TTSModel != "" {
			c.DefaultTTSModel = p.TTSModel
		}
		if p.TTSVoice != "" {
			c.DefaultTTSVoice = p.TTSVoice
		}
		return c, nil
	case provider.KindGemini:
		c := gemini.NewClient(p.BaseURL, p.APIKey)
		if p.TTSModel != "" {
			c.DefaultTTSModel = p.TTSModel
		}
		if p.TTSVoice != "" {
			c.DefaultTTSVoice = p.TTSVoice
		}
		return c, nil
	default:
		return nil, unsupported(p, provider.CapTTS)
	}
}

// Reranker builds a model.Reranker for rerank-capable kinds: `cohere`
// (hosted cross-encoder, SPEC 8.1.2) and `colbert` (self-hosted
// late-interaction / multi-vector endpoint, dir2mcp#337). The colbert
// client is credential-optional (a self-hosted box on a private network),
// mirroring the whisper STT path.
func Reranker(p provider.Profile) (model.Reranker, error) {
	switch p.Kind {
	case provider.KindCohere:
		c := cohere.NewClient(p.BaseURL, p.APIKey)
		if p.RerankModel != "" {
			c.DefaultModel = p.RerankModel
		}
		return c, nil
	case provider.KindColBERT:
		c := colbertrerank.NewClient(p.BaseURL, p.APIKey)
		if p.RerankModel != "" {
			c.DefaultModel = p.RerankModel
		}
		return c, nil
	default:
		return nil, unsupported(p, provider.CapRerank)
	}
}
