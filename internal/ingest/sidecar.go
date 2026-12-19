package ingest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"sort"
	"strings"
	"time"

	"github.com/dirstral/dir2mcp/internal/model"
	"github.com/dirstral/dir2mcp/internal/store"
	"github.com/dirstral/dir2mcp/internal/subtitle"
	"golang.org/x/text/language"
)

// sidecarExtensions are the subtitle sidecar formats recognised next to a media
// file (spec §8.6.4). They are checked case-insensitively.
var sidecarExtensions = []string{".vtt", ".srt", ".ttml"}

// sidecarSource is the meta_json source value recorded on a sidecar-derived
// transcript representation. Sidecar transcripts are authored, not
// model-derived, so they carry no STT provider/model derivation identity and are
// NOT invalidated by an STT model change (spec §8.6.7).
const sidecarSource = "sidecar"

// sttSource is the meta_json source value recorded on a machine-transcribed
// transcript representation (spec §5.2 `source: stt`). Unlike a sidecar it is
// model-derived, so it carries an STT provider/model derivation identity and IS
// re-derived when the active STT model changes (§8.6.7).
const sttSource = "stt"

// translationSource is the meta_json source value recorded on a transcript
// representation produced by translating another transcript (spec §8.6.2). It is
// model-derived (unlike a sidecar), so it carries its translate provider/model
// derivation identity and IS screened by the output quality gate.
const translationSource = "translation"

// translationSpanRuleSourceSpoken is the meta_json span_rule value of a
// chat-engine translation whose segments carry the spoken span of their source
// lines (SPEC §8.6.2).
const translationSpanRuleSourceSpoken = "source-spoken"

// language_source values for transcriptMeta.LanguageSource (SPEC §5.2/§8.8).
// They record which signal won the §8.8 precedence (configured > declared >
// detected) for a representation's effective language.
//
// The third precedence rank, "detected" (a best-effort auto-detector's result,
// langSourceDetected), is emitted for plain-text (raw_text) representations via
// the langdetect detector (SPEC §8.8). It is recorded only when neither a pin
// (configured) nor a source declaration (declared) is present. Transcript and
// OCR detection is a follow-up: their meta language doubles as part of the
// derivation identity (§8.6.7), so recording a detected language there without
// decoupling it from that identity would force spurious re-derivation.
const (
	// langSourceConfigured: the language was pinned by an operator (e.g.
	// media.language / a per-provider stt_language). It always wins (§8.8).
	langSourceConfigured = "configured"
	// langSourceDeclared: the language was asserted by the source itself (a
	// sidecar's language suffix §8.6.4, a track/document language tag).
	langSourceDeclared = "declared"
	// langSourceDetected: a best-effort auto-detector determined the language
	// (§8.8). Lowest precedence — recorded only when no pin/declaration exists.
	langSourceDetected = "detected"
)

// sidecarFile is a discovered subtitle sidecar for a media document: its corpus
// rel_path, the language tag parsed from the filename (empty when the sidecar is
// undifferentiated, e.g. "clip.vtt"), the lowercased extension, and the sidecar
// file's modification time used for the mtime freshness gate (§7.6).
type sidecarFile struct {
	RelPath   string
	Lang      string
	Ext       string
	MTimeUnix int64
}

// transcriptMeta is the meta_json shape persisted on a transcript
// representation (spec §5.2). For sidecar transcripts Source is "sidecar" and
// the STT provider/model fields are omitted (omitempty) so the representation
// carries no model derivation identity (§8.6.7).
type transcriptMeta struct {
	Source   string `json:"source,omitempty"`
	Language string `json:"language,omitempty"`
	// LanguageSource records how Language was obtained (SPEC §5.2/§8.8):
	// "configured" (an operator pin, e.g. media.language / per-provider
	// stt_language), "declared" (asserted by the source itself, e.g. a sidecar's
	// language suffix or track tag), or "detected" (an auto-detector's best-effort
	// result). Omitted (omitempty) when no language was recorded (unknown) or the
	// provenance is unspecified, so meta_json is unchanged for a transcript that
	// records no language. The recorded Language is the EFFECTIVE value resolved
	// by §8.8 precedence (configured > declared > detected); LanguageSource names
	// the signal that won.
	LanguageSource string `json:"language_source,omitempty"`
	// LanguageConfidence is a detector-reported confidence in [0,1] for an
	// auto-"detected" Language (SPEC §5.2/§8.8). Informational only — it MUST NOT
	// be re-applied as a filter at query time (§9.5). Omitted unless a detector
	// produced it; a pointer so a genuine 0.0 is distinguishable from "absent".
	LanguageConfidence *float64 `json:"language_confidence,omitempty"`
	// LanguageCovered records honest STT language coverage (SPEC §8.2.1, #566).
	// It is set ONLY to false, and ONLY when the selected STT model DECLARES a
	// non-empty coverage set (a profile's stt_languages) and the effective
	// transcript Language falls outside it — the "transcribed in a language this
	// model does not declare" signal. It is a pointer with omitempty so it is
	// absent (coverage unknown / no declaration / covered) rather than a
	// misleading false: absence MUST be read as "no coverage assertion", never as
	// "covered". Sidecar transcripts (authored, not model-derived) never set it.
	LanguageCovered *bool  `json:"language_covered,omitempty"`
	Timestamps      bool   `json:"timestamps"`
	Format          string `json:"format,omitempty"`

	// Words records the transcript's finest CAPTURED timing granularity (SPEC
	// §8.6.9): true iff at least one segment carries a populated extra_json.words
	// array (per-word timing, §8.6.1). Omitted (omitempty) when no segment carries
	// word timing, so a segment-only transcript's meta_json is unchanged. Per
	// §8.6.9 a consumer MUST treat absent/false as "segment granularity only" and
	// degrade gracefully — never error because word timing is missing. It is a
	// discovery hint (a consumer can tell word timing is available without
	// inspecting every span); it never changes chunking or citations (§8.6.9).
	Words bool `json:"words,omitempty"`

	// Provider / Model / ModelVersion record the STT derivation identity on a
	// machine-transcribed transcript (Source == "stt", spec §5.2/§8.6.7): the
	// resolved STT provider profile name, its model, and an optional model
	// version. They are the runtime analogue of the embed identity (§8.1.4) and
	// drive per-representation re-derivation when the active STT model changes.
	// Omitted (omitempty) on sidecar transcripts (Source == "sidecar"), which are
	// authored — not model-derived — and MUST NOT be invalidated by an STT model
	// change (§8.6.7).
	Provider     string `json:"provider,omitempty"`
	Model        string `json:"model,omitempty"`
	ModelVersion string `json:"model_version,omitempty"`

	// SourceLanguage / TranslateProvider / TranslateModel are recorded only on a
	// translated transcript (Source == "translation", spec §8.6.2/§5.2): the
	// language it was translated from plus the chat provider/model that produced
	// it. Omitted (omitempty) on STT and sidecar transcripts.
	SourceLanguage    string `json:"source_language,omitempty"`
	TranslateProvider string `json:"translate_provider,omitempty"`
	TranslateModel    string `json:"translate_model,omitempty"`
	// SpanRule records that a chat-engine translation's segments carry the
	// spoken span of their source lines (SPEC §8.6.2, "source-spoken"). A stored
	// translation without it carries the older next-start spans. Omitted on
	// every other transcript.
	SpanRule string `json:"span_rule,omitempty"`
	// TranslationIncomplete marks a whisper-engine translation whose windowed
	// decode lost at least one window (SPEC §8.6.2, 0.100.0). It is indexed for
	// the run but not cached, and the derivation pass does not count it as a
	// translation already present, so the next run translates again. Omitted on
	// every complete translation and on every other transcript.
	TranslationIncomplete bool `json:"translation_incomplete,omitempty"`

	// Diarized / DiarizeProvider / DiarizeModel / Speakers record speaker
	// attribution on a diarized transcript (Source any; spec §8.6.8/§5.2).
	// Diarized is true when the transcript carries per-segment speakers. A
	// model-derived diarization additionally records DiarizeProvider/DiarizeModel
	// (part of the derivation identity, §8.6.7); a sidecar that supplied <v>
	// voice tags is diarized WITHOUT a model, so those stay empty (omitempty).
	// Speakers is the distinct set of {id,label} present, for discovery. All
	// fields are omitted on a non-diarized transcript so meta_json is unchanged.
	Diarized        bool      `json:"diarized,omitempty"`
	DiarizeProvider string    `json:"diarize_provider,omitempty"`
	DiarizeModel    string    `json:"diarize_model,omitempty"`
	Speakers        []Speaker `json:"speakers,omitempty"`

	// Track / TrackLanguage / TrackLabel record which audio stream a transcript was
	// produced from in a multi-track container (SPEC §8.6.12). Track is the 0-based
	// AUDIO-relative stream index and is recorded ONLY for an ADDITIONAL track
	// (N ≥ 1): track 0 omits it (absence ⇒ track 0), so a legacy single-track
	// transcript's meta_json is byte-for-byte unchanged. omitempty on a plain int is
	// safe here because an additional track index is always ≥ 1, so a genuine value
	// is never suppressed. TrackLanguage (BCP-47) and TrackLabel (e.g. "commentary")
	// carry the container's declared per-stream language tag / title when present,
	// and are absent otherwise.
	Track         int    `json:"track,omitempty"`
	TrackLanguage string `json:"track_language,omitempty"`
	TrackLabel    string `json:"track_label,omitempty"`

	// Coverage records WHICH PART of the recording a WINDOWED decode actually
	// produced text for (SPEC §8.6.13, #961). A long recording is decoded in
	// several windows and merged; windows fail independently, so the merged
	// transcript can cover a fraction of the audio while looking exactly like a
	// complete one. It is recorded only for a decode of two or more windows, so a
	// single-request decode and a sidecar transcript leave it absent (omitempty)
	// and their meta_json is byte-for-byte unchanged. Per §5.2 absence MUST be read
	// as "no assertion", never as "complete".
	Coverage *TranscriptCoverage `json:"coverage,omitempty"`

	// LanguageScope and LanguageRoutes record the §8.2.2 decode contract a
	// window-scoped transcript was produced under: "window" and the canonical
	// rendering of media.stt.language_providers (sorted lang=profile pairs). Both
	// join the transcript's derivation identity (§8.6.7), because they change
	// which model decodes which audio and therefore the text; an item-scoped
	// transcript records neither, so its meta_json and identity are unchanged.
	LanguageScope  string `json:"language_scope,omitempty"`
	LanguageRoutes string `json:"language_routes,omitempty"`
	// LanguageIdentifier names the §8.2.3 identifier profile that resolved the
	// window languages, when one was bound (SPEC §8.2.3). Under item scope it
	// is recorded whenever an identifier is bound (SPEC §8.2.4).
	LanguageIdentifier string `json:"language_identifier,omitempty"`
	// Route names the STT provider profile that decoded an item-scoped
	// transcript when the §8.2.4 identifier resolved its language: the
	// language_providers candidate, or the default profile when no route
	// matched. RouteFallbackFrom names the candidate that failed before the
	// default profile decoded the item under media.stt.on_route_error: default.
	// Both are absent under window scope (coverage.languages carries the route
	// per range) and on a transcript the identifier gave no signal for.
	Route             string `json:"route,omitempty"`
	RouteFallbackFrom string `json:"route_fallback_from,omitempty"`
	// RouteFallbackAt and RouteFallbackBy are recorded only on a transcript
	// that holds a fallback result (SPEC §8.2.4, spec 0.82.0, dir2mcp #1122):
	// route_fallback_from under item scope, or a coverage.languages entry with
	// fallback_from under window scope. RouteFallbackAt is the RFC 3339 UTC
	// time of the last decode or retry that left a fallback record in place.
	// RouteFallbackBy is the "<profile>|<model>" of the default profile that
	// decoded the fallback text. One value of each per transcript, under both
	// scopes. Neither is part of the derivation identity.
	RouteFallbackAt string `json:"route_fallback_at,omitempty"`
	RouteFallbackBy string `json:"route_fallback_by,omitempty"`
	// RouteFallbackDropped lists the fallback windows a retry dropped under
	// on_route_error: fail. Their cached fallback text is kept (SPEC §8.2.4),
	// so this record keeps the transcript a fallback result for the
	// re-derivation gate: a repaired checkpoint then takes over, and a return
	// to default restores the cached text. Absent otherwise.
	RouteFallbackDropped []model.CoverageLanguage `json:"route_fallback_dropped,omitempty"`
	// RouteFallbackDroppedCached lists, one range per window, the dropped
	// windows whose fallback text the transcript cache still holds (a drop
	// under on_route_error: fail). A transcript with such a window is processed
	// on every run. A dropped window outside these ranges has no text left and
	// is retried when due.
	RouteFallbackDroppedCached []model.CoverageRange `json:"route_fallback_dropped_cached,omitempty"`
	// RouteFallbackSkipReason says why the last due route-fallback retry could
	// not run (a host problem, not a route failure). Absent when it ran.
	RouteFallbackSkipReason string `json:"route_fallback_skip_reason,omitempty"`
	// RedecodedWindows lists the windows of an item-scoped windowed decode
	// that the §8.6.13 low-confidence rule decoded again (spec 0.88.0), in
	// ascending start_ms order. RedecodeRule is "low-confidence" whenever the
	// rule ran, so "checked, none" differs from "not checked". Neither joins
	// the derivation identity (§8.6.7). Both are absent when the rule did not
	// run.
	RedecodedWindows []model.RedecodedWindow `json:"redecoded_windows,omitempty"`
	RedecodeRule     string                  `json:"redecode_rule,omitempty"`
}

// Speaker is one distinct speaker recorded in a diarized transcript's meta_json
// (spec §8.6.8): the stable per-transcript id (e.g. "S1") and an optional
// human-readable label. The per-segment attribution lives on the segment "time"
// span's extra_json.speaker (§5.4); this set is for discovery/listing.
type Speaker struct {
	ID    string `json:"id"`
	Label string `json:"label,omitempty"`
}

// distinctSpeakers returns the distinct speakers present across the transcript
// segments in first-appearance order (deterministic, matching the S-id
// allocation order in chunkSubtitleCuesFiltered), for the transcript meta_json
// speakers set (SPEC §8.6.8). Segments with no speaker contribute nothing, so an
// undiarized transcript yields an empty slice (and meta omits the field).
func distinctSpeakers(segments []chunkSegment) []Speaker {
	seen := make(map[string]struct{})
	var out []Speaker
	for _, seg := range segments {
		id := strings.TrimSpace(seg.Span.Speaker)
		if id == "" {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, Speaker{ID: id, Label: strings.TrimSpace(seg.Span.SpeakerLabel)})
	}
	return out
}

// setSidecarIndex records the stat of every discovered subtitle file, grouped by
// directory, so the transcript path can detect media siblings (sidecars) and
// gate ingestion on their freshness without an extra filesystem stat. It is set
// once per scan from the same walk that drives discovery, so it works for any
// CorpusFS backend. PathExcludes are honoured here so an operator who excludes
// e.g. "**/*.vtt" never has those files read or persisted as transcripts (the
// exclude contract).
//
// Grouping by directory is what keeps a lookup cheap on a large archive: both
// §8.6.4 binding shapes keep the media's directory (only the stem changes), so a
// sidecar can only ever sit in the media's own directory, and findSidecars
// walks that directory's entries instead of every file in the corpus. On an
// archive of 145k videos in 1.4M files the whole-corpus walk per video was
// hours of pure map iteration before the first transcription.
func (s *Service) setSidecarIndex(files []DiscoveredFile) {
	idx := buildSidecarIndex(files, s.cfg.PathExcludes)
	s.sidecarMu.Lock()
	s.sidecarIndex = idx
	s.sidecarMu.Unlock()
}

// buildSidecarIndex groups the subtitle files among files by directory
// (path.Dir of the rel_path; "." for the corpus root). Non-subtitle files are
// not indexed: nothing ever looks them up here.
func buildSidecarIndex(files []DiscoveredFile, excludes []string) map[string]map[string]sidecarStat {
	idx := make(map[string]map[string]sidecarStat)
	for _, f := range files {
		if !isSidecarExt(strings.ToLower(path.Ext(f.RelPath))) {
			continue
		}
		if matchesAnyPathExclude(f.RelPath, excludes) {
			continue
		}
		dir := path.Dir(f.RelPath)
		byDir, ok := idx[dir]
		if !ok {
			byDir = make(map[string]sidecarStat)
			idx[dir] = byDir
		}
		byDir[f.RelPath] = sidecarStat{MTimeUnix: f.MTimeUnix, SizeBytes: f.SizeBytes}
	}
	return idx
}

// sidecarsEnabled reports whether subtitle sidecar ingestion is active. It
// defaults to true (spec default media.sidecars.enabled: true) and is disabled
// only by an explicit opt-out.
func (s *Service) sidecarsEnabled() bool {
	return !s.cfg.MediaSidecarsDisabled
}

// mediaVariantsGrouped reports whether the operator declared that media files
// sharing a normalized name are renditions of ONE work (`media.variants.group`,
// spec §8.6.5). It is false by default. It reads the same resolved options that
// discovery uses (MediaVariantOptionsFromConfig), so grouping and sidecar
// binding can never disagree about the flag.
//
// findSidecars gates its normalized-base pass on this flag. The normalized base
// is §8.6.5's own concept, so binding by it needs §8.6.5's switch: without the
// declaration, "song.en.vtt" may belong to a different work than "song_128k.mp3"
// and binding it would silently give that media someone else's transcript AND
// suppress its STT.
func (s *Service) mediaVariantsGrouped() bool {
	return MediaVariantOptionsFromConfig(s.cfg).Group
}

// findSidecars returns the subtitle sidecars sitting next to the media document,
// resolved through the corpus FS so it works for any backend. A sidecar matches
// when its path is "<base>.<ext>" (undifferentiated) or "<base>.<lang>.<ext>"
// (per-language), for either of two candidate bases, in this precedence order:
//
//  1. the EXACT base, the media path without its extension. This is the only
//     base that ever bound, so every existing binding is unchanged.
//  2. the NORMALIZED variant base (§8.6.5 normalized name), the media path with
//     its rendition markers stripped. It binds a sidecar that sits on the bare
//     stem of a rendition-suffixed media file ("<sha>.ru.vtt" next to
//     "<sha>_1080p.mp4"), which §8.6.4 requires to be ingested as the transcript
//     instead of running STT (issue #876). This pass runs ONLY when the operator
//     set `media.variants.group: true` (§8.6.5), the declaration that files
//     sharing a normalized name are renditions of one work. It is off by
//     default, so a corpus that never opted in binds exactly as it did before.
//
// The two precedence rules in mergeSidecarCandidates keep pass 2 from
// overriding or duplicating pass 1. Results are sorted by (language, extension,
// rel_path) for deterministic selection. When the scan-built index is
// unavailable (e.g. a direct GenerateTranscriptRepresentation call in tests), it
// falls back to walking the corpus once.
func (s *Service) findSidecars(ctx context.Context, mediaRelPath string) []sidecarFile {
	index := s.sidecarCandidates(ctx, mediaRelPath)
	if len(index) == 0 {
		return nil
	}
	base := stripExt(mediaRelPath)
	// mediaExt is the media file's own extension token (e.g. "mp3"), lowercased
	// and without the leading dot. A sidecar whose single tail token equals it —
	// "clip.mp3.vtt" for media "clip.mp3" — is the media filename plus a subtitle
	// extension, not a language-tagged sidecar, so it must be rejected.
	mediaExt := strings.TrimPrefix(strings.ToLower(path.Ext(mediaRelPath)), ".")
	// The normalized candidate is opt-in: no `media.variants.group: true`, no
	// inference (§8.6.5). variantBase stays "" and the loop below runs the exact
	// pass alone, which is byte-for-byte the pre-#876 behaviour.
	variantBase := ""
	if s.mediaVariantsGrouped() {
		variantBase = variantSidecarBase(mediaRelPath, base)
	}
	var exact, variant []sidecarFile
	for relPath, st := range index {
		ext := strings.ToLower(path.Ext(relPath))
		if !isSidecarExt(ext) {
			continue
		}
		// §8.6.14: a subtitle file this pipeline wrote, unchanged since, is an
		// OWNED output, not an authored sidecar. Excluding it here is what keeps
		// write-back from changing the document's identity or suppressing STT.
		if s.isOwnedSidecar(ctx, relPath, st) {
			continue
		}
		// stem is the sidecar path without its subtitle extension.
		stem := strings.TrimSuffix(relPath, ext)
		if lang, ok := sidecarLangForBase(stem, base, mediaExt); ok {
			exact = append(exact, sidecarFile{RelPath: relPath, Lang: lang, Ext: ext, MTimeUnix: st.MTimeUnix})
			continue
		}
		if variantBase == "" {
			continue
		}
		// The normalized base is lower-cased (it is a §8.6.5 grouping key), so the
		// stem is lower-cased for this comparison only. The recorded language token
		// is therefore lower-case too, which §9.5 matches case-insensitively.
		if lang, ok := sidecarLangForBase(strings.ToLower(stem), variantBase, mediaExt); ok {
			variant = append(variant, sidecarFile{RelPath: relPath, Lang: lang, Ext: ext, MTimeUnix: st.MTimeUnix})
		}
	}
	out := mergeSidecarCandidates(exact, variant)
	sort.Slice(out, func(i, j int) bool {
		if out[i].Lang != out[j].Lang {
			return out[i].Lang < out[j].Lang
		}
		if out[i].Ext != out[j].Ext {
			return out[i].Ext < out[j].Ext
		}
		return out[i].RelPath < out[j].RelPath
	})
	return out
}

// sidecarLangForBase reports whether a sidecar stem (its path without the
// subtitle extension) binds to the given media base, and returns the language
// token it declares. tail is the remainder after the base; only the two
// documented §8.6.4 shapes bind:
//
//	"<base><ext>"        → tail == ""        (no language)
//	"<base>.<lang><ext>" → tail == ".<lang>" (single token, no extra dots)
//
// Anything else — an extra dotted segment ("clip.notes.en.vtt") or the media
// extension reused as the token ("clip.mp3.vtt") for media "clip.mp3" — is NOT
// this media's sidecar and is rejected, so it cannot wrongly suppress STT. Both
// candidate bases run through this one function, so every guard below applies to
// the normalized base exactly as it applies to the exact base.
func sidecarLangForBase(stem, base, mediaExt string) (string, bool) {
	if !strings.HasPrefix(stem, base) {
		return "", false
	}
	tail := strings.TrimPrefix(stem, base)
	switch {
	case tail == "":
		// undifferentiated sidecar, no language tag
		return "", true
	case strings.HasPrefix(tail, ".") && !strings.Contains(tail[1:], "."):
		lang := strings.TrimSpace(tail[1:])
		if lang == "" {
			return "", false
		}
		if mediaExt != "" && strings.EqualFold(lang, mediaExt) {
			// e.g. "clip.mp3.vtt" for media "clip.mp3": the token is the media's
			// own extension, not a language tag.
			return "", false
		}
		if !isKnownLanguageTag(lang) {
			// The single tail token is not a real language tag but a stray filename
			// fragment — "clip.HD.vtt" (token "HD"), "clip.2024.vtt" (token "2024"),
			// or a cross-media extension "clip.mp4.vtt" bound to "clip.mp3" (token
			// "mp4"). Binding such a token would record a bogus language
			// ("HD"/"2024"/"mp4") AND suppress real STT, so it is not this media's
			// sidecar and is rejected (issue #431 §8.6.4).
			return "", false
		}
		return lang, true
	default:
		return "", false
	}
}

// variantSidecarBase returns the second candidate sidecar base for a media path:
// its §8.6.5 normalized name (rendition markers stripped) without the extension.
// It returns "" when there is no usable second candidate, so the caller runs the
// exact pass alone.
func variantSidecarBase(mediaRelPath, exactBase string) string {
	// Only a media rendition has a rendition marker to strip; §8.6.5 grouping is
	// scoped to the same extension set.
	if !isMediaVariantFile(mediaRelPath) {
		return ""
	}
	normalized := stripExt(normalizeVariantName(mediaRelPath))
	// The stem collapsed entirely into rendition markers ("1080p.mp4"), leaving an
	// empty base or a bare directory. Such a base is a prefix of every sidecar in
	// the corpus (or in that directory), so it is refused rather than bound.
	if normalized == "" || strings.HasSuffix(normalized, "/") {
		return ""
	}
	// No marker was stripped: the normalized base differs from the exact base only
	// in case (normalizeVariantName lower-cases its key). The exact pass already
	// covers it, and a case-only second pass would bind a genuinely different
	// file's sidecar on a case-sensitive filesystem.
	if strings.EqualFold(normalized, exactBase) {
		return ""
	}
	return normalized
}

// mergeSidecarCandidates combines the exact-base and normalized-base matches
// under two precedence rules. Both exist to stop the inferred (normalized) base
// from overriding, or duplicating, what the exact base already states:
//
//  1. An exact-base sidecar WINS for its language: a normalized-base sidecar of
//     the same language is dropped. Without this, "<sha>_1080p.en.vtt" and
//     "<sha>.en.vtt" would both feed the "en" transcript and duplicate its cues.
//  2. An UNTAGGED normalized-base sidecar ("<sha>.ttml", no language token)
//     binds ONLY when no language-tagged sidecar binds to this media. The exact
//     base is an explicit statement of intent, but a normalized base is
//     inferred, so an untagged file found there declares neither which work nor
//     which language it belongs to. A TTML additionally carries its own xml:lang
//     internally, so binding it beside an authored "<sha>.ru.vtt" would silently
//     append a second copy of the same language's cues. When it is the only
//     candidate it still binds, so a lone untagged sidecar is never lost.
//
// Rule 2 applies to the normalized pass only; an exact-base untagged sidecar is
// unaffected. An operator who wants a TTML ingested next to per-language VTTs
// names it "<sha>.<lang>.ttml", which binds under rule 1.
func mergeSidecarCandidates(exact, variant []sidecarFile) []sidecarFile {
	if len(variant) == 0 {
		return exact
	}
	exactLangs := make(map[string]struct{}, len(exact))
	tagged := false
	for _, sc := range exact {
		exactLangs[strings.ToLower(sc.Lang)] = struct{}{}
		if sc.Lang != "" {
			tagged = true
		}
	}
	for _, sc := range variant {
		if sc.Lang != "" {
			tagged = true
		}
	}
	out := make([]sidecarFile, 0, len(exact)+len(variant))
	out = append(out, exact...)
	for _, sc := range variant {
		if _, ok := exactLangs[strings.ToLower(sc.Lang)]; ok {
			continue // rule 1: the exact base already supplies this language
		}
		if sc.Lang == "" && tagged {
			continue // rule 2: an untagged inferred sidecar yields to a tagged one
		}
		out = append(out, sc)
	}
	return out
}

// sidecarIndexOrWalk returns the scan-built sidecar index, falling back to a
// one-shot corpus walk when none was set (direct/standalone calls). The walk
// result is not cached so a standalone call always sees current mtimes.
func (s *Service) sidecarIndexOrWalk(ctx context.Context) map[string]map[string]sidecarStat {
	s.sidecarMu.RLock()
	idx := s.sidecarIndex
	s.sidecarMu.RUnlock()
	if idx != nil {
		return idx
	}
	files, err := s.corpusFS().Walk(ctx, s.cfg.RootDir, DiscoverOptionsFromConfig(s.cfg).corpusfsOptions())
	if err != nil {
		s.getLogger().Printf("sidecar walk for %s failed: %v", s.cfg.RootDir, err)
		return nil
	}
	// Honour PathExcludes here too so excluded files (e.g. "**/*.vtt") are
	// never used as sidecars on the standalone fallback path.
	return buildSidecarIndex(files, s.cfg.PathExcludes)
}

// sidecarCandidates returns the subtitle files in the media document's own
// directory — the only place a §8.6.4 sidecar can bind from — keyed by rel_path.
func (s *Service) sidecarCandidates(ctx context.Context, mediaRelPath string) map[string]sidecarStat {
	return s.sidecarIndexOrWalk(ctx)[path.Dir(mediaRelPath)]
}

// sidecarFingerprint returns a stable fingerprint of the media document's
// sidecars (their sorted rel_paths and mtimes). Folding it into the media
// document's content hash makes the incremental gate (§7.6) re-process the media
// whenever a sidecar is added, removed, or modified — even though the media
// bytes are unchanged. Returns "" when sidecars are disabled or the document is
// not a media type with any sidecar.
func (s *Service) sidecarFingerprint(ctx context.Context, relPath, docType string) string {
	if !s.sidecarsEnabled() || !isSidecarMediaType(docType) {
		return ""
	}
	sidecars := s.findSidecars(ctx, relPath)
	if len(sidecars) == 0 {
		return ""
	}
	parts := make([]string, 0, len(sidecars))
	for _, sc := range sidecars {
		parts = append(parts, fmt.Sprintf("%s@%d", sc.RelPath, sc.MTimeUnix))
	}
	return strings.Join(parts, "\n")
}

// ingestSidecarTranscripts ingests the media document's subtitle sidecars as its
// transcript representation(s), one representation per language, and reports
// whether any were ingested. When it returns true the caller MUST skip STT — an
// authored sidecar is authoritative over machine transcription (§8.6.4). Sidecar
// transcripts bypass the output quality gate: they are authored text, not
// model-derived output, so quarantining them as degenerate model output would be
// wrong (§8.6.6/§8.6.7). A parse failure for one sidecar is logged and skipped;
// remaining sidecars (and, if none parse, STT) still proceed.
func (s *Service) ingestSidecarTranscripts(ctx context.Context, doc model.Document) (bool, error) {
	written, err := s.ingestSidecarTranscriptSet(ctx, doc)
	return len(written) > 0, err
}

// ingestSidecarTranscriptSet is ingestSidecarTranscripts that returns the set of
// transcript rep_types it wrote, so the caller can retire the sidecar
// transcripts an earlier scan wrote that no sidecar yields now (SPEC §8.6.4,
// #1211). On an error the set holds the rep_types written before it.
func (s *Service) ingestSidecarTranscriptSet(ctx context.Context, doc model.Document) (map[string]struct{}, error) {
	if !s.sidecarsEnabled() || !isSidecarMediaType(doc.DocType) {
		return nil, nil
	}
	groups, err := s.collectSidecarCues(ctx, doc)
	if err != nil {
		return nil, err
	}
	if len(groups) == 0 {
		return nil, nil
	}
	langs := make([]string, 0, len(groups))
	for lang := range groups {
		langs = append(langs, lang)
	}
	sort.Strings(langs)

	// Build the cleaning options once for all languages; they are config-derived
	// and language-independent. They apply the configured media.subtitles.*
	// cleaning to the chunk text before embedding (issues #545, #765), the same
	// cleaning the export path applies to the sidecar. Off by default (inactive
	// options = no-op). The collapse-repeats run counter stays per language: each
	// applyCueCleaningToSegments call builds a fresh collapser, so one language's
	// trailing cue can never start a run in the next.
	cleanOpts := s.captionCleanOptions()

	// Chunk every language BEFORE persisting any of them, so the #681 secret screen
	// below sees the whole document's sidecar text at once. Screening per language
	// inside the persist loop would let a clean first language commit (and count a
	// representation) before a later language withheld the document and retired it
	// again, which would leave the run's representation counter describing a
	// representation that no longer exists.
	perLang := make(map[string][]chunkSegment, len(langs))
	var allText strings.Builder
	for _, lang := range langs {
		segments := s.sidecarSegments(groups[lang])
		segments = applyCueCleaningToSegments(segments, cleanOpts)
		// SPEC 8.6.1 transcript chunk window. An authored cue is an editorial
		// unit of a few seconds, so a sidecar transcript has the same retrieval
		// problem as an STT one and gets the same merge. The authored cue
		// boundaries are recorded on each merged span, so the export still
		// renders the sidecar's own cues (SPEC 8.6.3) and a round-trip through
		// dir2mcp does not re-cut a human's subtitles. A <v> voice tag already
		// sits on the span here, so a window never crosses a speaker change.
		segments = mergeTranscriptChunkWindows(segments, s.sidecarTranscriptWindow())
		if len(segments) == 0 {
			continue
		}
		perLang[lang] = segments
		if allText.Len() > 0 {
			allText.WriteByte('\n')
		}
		allText.WriteString(joinSegmentTexts(segments))
	}
	// #681: a sidecar becomes the media document's searchable transcript, so its
	// cue text is screened exactly like an STT transcript, over the cleaned strings
	// that are chunked and embedded. On a match the document is already withheld
	// and nothing below runs.
	if s.screenDerivedSecrets(ctx, doc, derivedKindSidecar, allText.String()) {
		return nil, nil
	}

	written := make(map[string]struct{}, len(perLang))
	for _, lang := range langs {
		segments, ok := perLang[lang]
		if !ok {
			continue
		}
		if err := s.persistSidecarTranscript(ctx, doc, lang, groups[lang], segments); err != nil {
			return written, err
		}
		s.addRepresentations(1)
		written[TranscriptRepType(strings.TrimSpace(lang))] = struct{}{}
	}
	return written, nil
}

// retireSidecarTranscripts applies SPEC §8.6.4 (#1211): a
// sidecar transcript lasts only as long as its sidecar. It runs when the scan
// derives the document's transcript again (a removed sidecar changes the
// content_hash, §7.6). Every live transcript an earlier scan ingested from a
// sidecar whose rep_type is not in written (the rep_types the sidecars of THIS
// scan produced) is retired with its chunks, and the summaries derived from it
// go with it (§8.6.7).
//
// Without it a removed sidecar's cues stayed searchable: the transcript was
// retired only under --force, and the no-speech retirement leaves sidecar
// transcripts alone on purpose (refusedTranscriptRep). A silent video whose
// hallucinated captions were removed was then recorded no_speech and still
// answered search with the deleted cues. A store without the list and retire
// capabilities keeps the earlier behavior.
//
// A forced STT reindex retires every sidecar and its summaries, even when
// ordinary sidecar discovery is disabled.
func (s *Service) retireSidecarTranscripts(ctx context.Context, doc model.Document, written map[string]struct{}, force bool) error {
	if (!force && !s.sidecarsEnabled()) || !isSidecarMediaType(doc.DocType) {
		return nil
	}
	lister, listOK := s.store.(activeRepresentationLister)
	retirer, retireOK := s.store.(representationRetirer)
	if !listOK || !retireOK {
		if force {
			return s.retireLegacySidecars(ctx, doc)
		}
		return nil
	}
	reps, err := lister.ActiveRepresentations(ctx, doc.RelPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			// A document with nothing stored yet has nothing to retire.
			return nil
		}
		return fmt.Errorf("list representations for %s: %w", doc.RelPath, err)
	}
	ids := obsoleteSidecarIDs(reps, written)
	if len(ids) == 0 {
		return nil
	}
	retired, err := retirer.SoftDeleteRepresentations(ctx, doc.RelPath, ids)
	if err != nil {
		return fmt.Errorf("retire %d sidecar representation(s) of %s: %w", len(ids), doc.RelPath, err)
	}
	s.getLogger().Printf("retired %d stale sidecar representation(s) of %s (SPEC §8.6.4)", retired, doc.RelPath)
	return nil
}

func obsoleteSidecarIDs(reps []store.RepresentationRow, written map[string]struct{}) []int64 {
	var ids []int64
	for _, rep := range reps {
		if _, kept := written[rep.RepType]; kept {
			continue
		}
		if isSidecarTranscriptRep(rep) {
			ids = append(ids, rep.RepID)
		}
	}
	return append(ids, summariesOfRepresentations(reps, ids)...)
}

// isSidecarTranscriptRep reports whether rep is a transcript ingested from a
// sidecar: a "transcript" or "transcript-<lang>" rep_type whose meta_json
// records source=sidecar. A meta that does not parse is not treated as one, so
// an STT transcript is never retired by this rule.
func isSidecarTranscriptRep(rep store.RepresentationRow) bool {
	if rep.RepType != RepTypeTranscript && !strings.HasPrefix(rep.RepType, RepTypeTranscript+"-") {
		return false
	}
	var meta transcriptMeta
	if err := json.Unmarshal([]byte(rep.MetaJSON), &meta); err != nil {
		return false
	}
	return strings.TrimSpace(meta.Source) == sidecarSource
}

// sidecarSegments turns one language's sorted sidecar cues into the transcript
// segments that the cue cleaning and the SPEC 8.6.1 chunk window receive.
//
// With the window active, each authored cue is its own segment, which is what
// SPEC 8.6.1 names a sidecar transcript segment. The window then bounds every
// chunk by media.transcript_chunk_sec and media.transcript_chunk_gap_sec. Before
// dir2mcp #1096 the cues were first packed to TranscriptChunkMaxChars, and the
// window, which only merges, could not split a packed chunk: in sparse speech
// one chunk spanned many minutes.
//
// With the window off (media.transcript_chunk_sec: 0) the cues are packed by
// characters exactly as before the window existed, so that setting keeps the
// spans it is documented to pin. Such a packed chunk records no cue boundaries,
// so subtitle export renders it as one cue, not as the authored cues.
func (s *Service) sidecarSegments(cues []subtitle.Cue) []chunkSegment {
	if s.transcriptWindow().active() {
		return subtitleCueSegments(cues, s.captionWordFilter())
	}
	return chunkSubtitleCuesFiltered(cues, s.captionWordFilter())
}

// sidecarTranscriptWindow is the SPEC 8.6.1 chunk window for a sidecar
// transcript: the configured window, with the character cap that the packer
// applied before the cues reached the window kept as an upper bound.
func (s *Service) sidecarTranscriptWindow() transcriptWindow {
	w := s.transcriptWindow()
	w.MaxChars = TranscriptChunkMaxChars
	return w
}

// collectSidecarCues parses every sidecar of the media document and groups the
// resulting cues by language. A per-language sidecar (clip.en.vtt) contributes
// to its own language; a bilingual TTML contributes to each xml:lang it carries.
// Each language's cues are sorted by start time for stable, deterministic spans.
func (s *Service) collectSidecarCues(ctx context.Context, doc model.Document) (map[string][]subtitle.Cue, error) {
	groups := map[string][]subtitle.Cue{}
	for _, sc := range s.findSidecars(ctx, doc.RelPath) {
		content, err := s.readSidecar(ctx, sc.RelPath)
		if err != nil {
			// A partial read cannot establish which languages disappeared.
			// Fail before writing any replacements and retry on the next scan.
			return nil, fmt.Errorf("read sidecar %s: %w", sc.RelPath, err)
		}
		for lang, cues := range parseSidecar(sc, content) {
			groups[lang] = append(groups[lang], cues...)
		}
	}
	for lang := range groups {
		cues := groups[lang]
		sort.SliceStable(cues, func(i, j int) bool {
			if cues[i].StartMS != cues[j].StartMS {
				return cues[i].StartMS < cues[j].StartMS
			}
			return cues[i].EndMS < cues[j].EndMS
		})
		groups[lang] = cues
	}
	return groups, nil
}

// parseSidecar parses one sidecar file into language-keyed cue sets. VTT/SRT
// carry a single (file-level) language taken from the filename; TTML may be
// bilingual and is split per xml:lang, with the filename language used as a
// fallback for any cues that declare none.
func parseSidecar(sc sidecarFile, content string) map[string][]subtitle.Cue {
	out := map[string][]subtitle.Cue{}
	switch sc.Ext {
	case ".ttml":
		groups, err := subtitle.ParseTTMLByLang(content)
		if err != nil {
			return out
		}
		for _, g := range groups {
			lang := g.Lang
			if lang == "" {
				lang = sc.Lang
			}
			out[lang] = append(out[lang], g.Cues...)
		}
	case ".srt":
		if cues, err := subtitle.ParseSRT(content); err == nil {
			out[sc.Lang] = cues
		}
	default: // .vtt
		if cues, err := subtitle.ParseVTT(content); err == nil {
			out[sc.Lang] = cues
		}
	}
	return out
}

// persistSidecarTranscript writes one language's sidecar cues as a transcript
// representation plus its time-spanned chunks. The chunks are inserted healthy
// (no quarantine decision) so they embed normally; sidecar text is never
// screened by the quality gate (§8.6.6/§8.6.7). meta_json records source=sidecar
// and the language so retrieval and re-derivation treat it as authored.
func (s *Service) persistSidecarTranscript(ctx context.Context, doc model.Document, lang string, cues []subtitle.Cue, segments []chunkSegment) error {
	// Normalize once so the recorded language and its provenance are derived from
	// the same value (no padded/non-canonical language stored alongside a trimmed
	// provenance decision).
	lang = strings.TrimSpace(lang)
	meta := transcriptMeta{Source: sidecarSource, Language: lang, Timestamps: true}
	// A sidecar's language is asserted by the source itself — the filename suffix
	// (clip.en.vtt §8.6.4) or a TTML xml:lang — so its provenance is "declared"
	// (SPEC §5.2/§8.8). An undifferentiated sidecar (clip.vtt) carries no language
	// tag: lang is empty (unknown), so we leave language_source unset rather than
	// asserting a declaration that was never made.
	if lang != "" {
		meta.LanguageSource = langSourceDeclared
	}
	// §8.6.9: declare word-level granularity when a cue carried per-word timing
	// (omitempty ⇒ a segment-only sidecar's meta_json is unchanged). Cue-based
	// sidecars are usually segment-only, so this is normally false/absent.
	meta.Words = segmentsHaveWordTiming(segments)
	// A sidecar that carried <v> voice tags yields speaker-attributed segments
	// (SPEC §8.6.8). Such a transcript is diarized WITHOUT a model, so it records
	// diarized:true and the speakers set but NO diarize_provider/model (mirrors
	// §8.6.7 for authored sources). A sidecar with no voice tags is unchanged.
	if speakers := distinctSpeakers(segments); len(speakers) > 0 {
		meta.Diarized = true
		meta.Speakers = speakers
	}
	metaJSON, err := json.Marshal(meta)
	if err != nil {
		return fmt.Errorf("marshal sidecar transcript meta: %w", err)
	}
	rep := model.Representation{
		DocID:       doc.DocID,
		RepType:     TranscriptRepType(lang),
		RepHash:     sidecarRepHash(lang, cues),
		MetaJSON:    string(metaJSON),
		CreatedUnix: time.Now().Unix(),
		Deleted:     false,
	}
	repID, err := s.repGen.store.UpsertRepresentation(ctx, rep)
	if err != nil {
		return fmt.Errorf("upsert sidecar transcript representation: %w", err)
	}
	// quarantineDecision{} = insert healthy chunks; sidecar text bypasses the gate.
	if err := s.repGen.upsertChunksForRepresentation(ctx, repID, "text", segments, quarantineDecision{}); err != nil {
		return fmt.Errorf("persist sidecar transcript chunks: %w", err)
	}
	return nil
}

// sidecarRepHash derives a stable rep_hash from the language and cue content so
// an unchanged sidecar dedups across re-ingests and a changed one produces a new
// representation identity.
func sidecarRepHash(lang string, cues []subtitle.Cue) string {
	var b strings.Builder
	b.WriteString(lang)
	b.WriteByte('\n')
	for _, c := range cues {
		// Fold the voice/speaker name into the hash so a sidecar edit that changes
		// ONLY a <v Name> tag (which is stripped from the cue text) still yields a
		// new representation identity and re-derives the attribution (SPEC §8.6.8).
		fmt.Fprintf(&b, "%d-%d:%s\t%s\n", c.StartMS, c.EndMS, c.Speaker, c.Text)
	}
	return computeRepHash([]byte(b.String()))
}

// readSidecar reads a sidecar file's bytes through the corpus FS and normalises
// them to valid UTF-8 with LF line endings.
//
// The read is bounded by the configured cap (#682). A sidecar is a corpus file
// like any other, so it is subject to the same cap, and it reaches this read
// through the sidecar index rather than through the document pipeline. An
// over-cap sidecar returns ErrFileTooLarge instead of a truncated cue list: half
// a subtitle file would be persisted as if it were the whole transcript.
func (s *Service) readSidecar(ctx context.Context, relPath string) (string, error) {
	raw, overCap, err := s.readSourceBytes(ctx, relPath)
	if err != nil {
		return "", err
	}
	if overCap {
		return "", s.sourceOverCapError(relPath)
	}
	return string(NormalizeUTF8(raw)), nil
}

// IngestSidecarTranscripts exposes sidecar transcript ingestion for tests. It
// returns whether any sidecar was ingested (true means STT should be skipped).
func (s *Service) IngestSidecarTranscripts(ctx context.Context, doc model.Document) (bool, error) {
	return s.ingestSidecarTranscripts(ctx, doc)
}

// isSidecarMediaType reports whether a sidecar transcript may stand in for STT
// on this doc type. Audio and video are the media types that carry transcripts
// (§8.6.4).
func isSidecarMediaType(docType string) bool {
	return docType == "audio" || docType == "video"
}

// isKnownLanguageTag reports whether token is a real BCP-47 language tag whose
// primary subtag is a registered ISO 639 language, not merely a syntactically
// well-formed string. It guards the sidecar language-suffix binding (§8.6.4): a
// dot-free tail token is only treated as a language tag when it actually names a
// language, so a stray filename fragment ("HD", "2024") or a cross-media
// extension token ("mp4" for a "clip.mp3" asset) is rejected rather than bound
// as a bogus-language transcript that also suppresses real STT (issue #431).
//
// Validation is on the PRIMARY subtag (matching the §9.5 primary-subtag
// contract), so region/script/variant-tagged sidecars still bind on their base
// language: "pt-BR", "zh-Hant", and "en-orig" all validate via base "pt"/"zh"/
// "en". The dependency on golang.org/x/text/language is confined to this ingest
// helper; model.LanguagePrimarySubtag/IsValidLanguageTag stay parser-free.
func isKnownLanguageTag(token string) bool {
	if !model.IsValidLanguageTag(token) {
		return false
	}
	// ParseBase validates the primary subtag against the ISO 639 registry: it
	// returns an error for a well-formed-but-unknown subtag ("hd") and for a
	// not-well-formed one ("mp4"/"2024"), while accepting real codes ("en", "ru",
	// "pt", "cmn", ...). The confidence is irrelevant; only the error matters.
	_, err := language.ParseBase(model.LanguagePrimarySubtag(token))
	return err == nil
}

// isSidecarExt reports whether ext (lowercased, with leading dot) is a
// recognised subtitle sidecar extension.
func isSidecarExt(ext string) bool {
	for _, e := range sidecarExtensions {
		if ext == e {
			return true
		}
	}
	return false
}

// stripExt removes the final extension from a path, preserving directories.
func stripExt(p string) string {
	return strings.TrimSuffix(p, path.Ext(p))
}
