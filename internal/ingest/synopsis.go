package ingest

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/dirstral/dir2mcp/internal/captions"
	"github.com/dirstral/dir2mcp/internal/editorial"
	"github.com/dirstral/dir2mcp/internal/langdetect"
	"github.com/dirstral/dir2mcp/internal/model"
	"github.com/dirstral/dir2mcp/internal/onscreen"
	"github.com/dirstral/dir2mcp/internal/provider"
	"github.com/dirstral/dir2mcp/internal/providerfactory"
	"github.com/dirstral/dir2mcp/internal/secretmatch"
	"github.com/dirstral/dir2mcp/internal/shots"
	"github.com/dirstral/dir2mcp/internal/store"
	"github.com/dirstral/dir2mcp/internal/subexport"
	"github.com/dirstral/dir2mcp/internal/synopsis"
)

// manifestErrSynopsisFailed (SPEC §14.4) records a failed synopsis request on
// the run manifest. It is never the document's error.
const manifestErrSynopsisFailed = "SYNOPSIS_FAILED"

// synopsisSource is the meta_json source of a synopsis representation (§5.2).
const synopsisSource = "synopsis"

// synopsisStore is the optional store capability the synopsis pass needs
// (SPEC §5.10, §8.13). A store without it (a test double) has no synopses and
// the pass is a no-op.
type synopsisStore interface {
	SynopsisDocuments(ctx context.Context) ([]store.SynopsisDocument, error)
	SourceTranscriptCandidates(ctx context.Context, docID int64) ([]store.RepresentationRef, error)
	ActiveRepresentationRef(ctx context.Context, docID int64, repType string) (repID int64, metaJSON string, found bool, err error)
	RepresentationChunks(ctx context.Context, repID int64) ([]store.RepresentationChunk, error)
	SynopsisAnswers(ctx context.Context, docID int64, contentHash, identityHash, inputHash string) ([]store.SynopsisAnswer, error)
	PutSynopsisAnswer(ctx context.Context, a store.SynopsisAnswer) (written bool, err error)
	DeleteUnusedSynopsisAnswers(ctx context.Context, docID int64, contentHash, identityHash, inputHash string) (int64, error)
	ActiveRepresentationState(ctx context.Context, docID int64, repType string) (repHash, metaJSON string, found bool, err error)
	Shots(ctx context.Context, docID int64) ([]shots.Shot, error)
	OnscreenTextState(ctx context.Context, docID int64) (store.OnscreenTextRow, bool, error)
	OnscreenTextResponse(ctx context.Context, docID int64) ([]byte, error)
}

// SetSynopsisGenerator overrides the synopsis binding (tests). A nil
// generator turns the synopsis off for this service. The profile gives the
// binding part of the synopsis identity; its ChatModel is the model. A
// generator that cannot cap its answer is refused, as a built one is.
func (s *Service) SetSynopsisGenerator(gen model.Generator, p provider.Profile) {
	s.synopsisMu.Lock()
	defer s.synopsisMu.Unlock()
	s.synopsisGen, s.synopsisProfile, s.synopsisDone = nil, p, true
	if gen != nil && s.refuseUnboundedSynopsis(gen, p) {
		return
	}
	s.synopsisGen = gen
}

// refuseUnboundedSynopsis reports whether gen cannot set the largest answer
// of a request. SPEC §8.13.4 sets it to media.synopsis.max_output_tokens, so
// a client that would send another limit is refused with one warning, and no
// synopsis is written in this run.
func (s *Service) refuseUnboundedSynopsis(gen model.Generator, p provider.Profile) bool {
	if _, ok := gen.(model.BoundedGenerator); ok {
		return false
	}
	s.getLogger().Printf("warning: media.synopsis.enabled but the chat client of kind %q cannot set the answer limit (media.synopsis.max_output_tokens); no synopsis is written (SPEC §8.13.4)", p.Kind)
	return true
}

// resolveSynopsisGenerator builds the synopsis binding once (SPEC §8.13.1).
// A binding that is valid but off, because its profile has no credential,
// gets one warning and writes no synopsis for the whole run.
func (s *Service) resolveSynopsisGenerator() (model.Generator, provider.Profile) {
	s.synopsisMu.Lock()
	defer s.synopsisMu.Unlock()
	if s.synopsisDone {
		return s.synopsisGen, s.synopsisProfile
	}
	s.synopsisDone = true
	p, ok, err := s.cfg.Providers().ResolveSynopsis()
	switch {
	case err != nil:
		s.getLogger().Printf("warning: media.synopsis.enabled but the synopsis binding is not usable: %v; no synopsis is written (SPEC §8.13.1)", err)
	case !ok:
		s.getLogger().Printf("warning: media.synopsis.enabled but the synopsis provider has no credential; no synopsis is written in this run (SPEC §8.13.1)")
	default:
		gen, buildErr := providerfactory.Generator(p)
		if buildErr != nil {
			s.getLogger().Printf("warning: media.synopsis.enabled but the synopsis client cannot be built: %v; no synopsis is written (SPEC §8.13.1)", buildErr)
			break
		}
		p.ChatModel = providerfactory.EffectiveChatModel(p)
		if s.refuseUnboundedSynopsis(gen, p) {
			break
		}
		s.synopsisGen, s.synopsisProfile = gen, p
	}
	return s.synopsisGen, s.synopsisProfile
}

// runSynopsisPassLogged runs the synopsis pass at the end of a scan. It is
// never fatal: a synopsis failure must not fail the scan that indexed the
// corpus. Only a cancelled context stops it early.
func (s *Service) runSynopsisPassLogged(ctx context.Context, force bool) {
	if err := s.runSynopsisPass(ctx, force); err != nil && ctx.Err() == nil {
		s.getLogger().Printf("warning: synopsis pass: %v", err)
	}
}

// runSynopsisPass writes the synopsis of every audio and video document with
// a source transcript (SPEC §8.13.2). The synopsis is its own step: it reads
// only the current representations and the stored answers, and it never
// causes the other representations of a document to be derived again. force
// (a forced reindex) writes every representation again from the stored
// answers, with no new request (§8.13.7).
func (s *Service) runSynopsisPass(ctx context.Context, force bool) error {
	// The media change rule applies also while the step is off (§8.13.6).
	s.retireStaleSynopses(ctx)
	if !s.cfg.SynopsisEnabled || s.repGen == nil {
		return nil
	}
	st, ok := s.store.(synopsisStore)
	if !ok {
		return nil
	}
	resolved, profile := s.resolveSynopsisGenerator()
	// Both setters refuse a generator that cannot cap its answer, so a
	// resolved generator is always bounded.
	gen, ok := resolved.(model.BoundedGenerator)
	if !ok {
		return nil
	}
	run, err := s.newSynopsisRun(st, gen, profile, force)
	if err != nil {
		return err
	}
	docs, err := st.SynopsisDocuments(ctx)
	if err != nil {
		return fmt.Errorf("list audio and video documents: %w", err)
	}
	for _, doc := range docs {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if doc.ContentHash == "" {
			continue // the done marker is withheld: the document waits
		}
		if err := run.summarize(ctx, doc); err != nil && ctx.Err() == nil {
			s.getLogger().Printf("warning: synopsis of %s: %s", doc.RelPath, RedactSecretsInMessage(err.Error(), run.secrets))
		}
	}
	return ctx.Err()
}

// synopsisRun is the state of one synopsis pass: the configuration it plans
// with and the stop rule of SPEC §8.13.8.
type synopsisRun struct {
	svc         *Service
	st          synopsisStore
	gen         model.BoundedGenerator
	profile     provider.Profile
	identity    synopsis.Identity
	idHash      string
	prompt      string
	finalPrompt string
	maxIn       int
	maxOut      int
	captions    bool
	folds       editorial.Folds
	secrets     *secretmatch.Matcher
	force       bool
	rule        captions.StopRule
}

// newSynopsisRun resolves the synopsis identity of this pass (SPEC §8.13.7).
func (s *Service) newSynopsisRun(st synopsisStore, gen model.BoundedGenerator, profile provider.Profile, force bool) (*synopsisRun, error) {
	// Failure messages and answers pass the secret patterns before they reach
	// the log, the run manifest or the store.
	secrets, err := compileSecretMatcher(s.cfg)
	if err != nil {
		return nil, fmt.Errorf("compile secret patterns: %w", err)
	}
	folds, err := editorial.ParseFolds(s.cfg.AnnotationsNameFolds)
	if err != nil {
		return nil, fmt.Errorf("annotations.name_folds: %w", err)
	}
	prompt := synopsis.EffectivePrompt(s.cfg.SynopsisPrompt)
	finalPrompt := synopsis.EffectiveFinalPrompt(s.cfg.SynopsisFinalPrompt)
	identity := synopsis.NewIdentity(profile, prompt, finalPrompt,
		s.cfg.SynopsisMaxInputChars, s.cfg.SynopsisMaxOutputTokens, s.cfg.SynopsisIncludeCaptions)
	return &synopsisRun{
		svc: s, st: st, gen: gen, profile: profile,
		identity: identity, idHash: identity.Hash(),
		prompt: prompt, finalPrompt: finalPrompt,
		maxIn: s.cfg.SynopsisMaxInputChars, maxOut: s.cfg.SynopsisMaxOutputTokens,
		captions: s.cfg.SynopsisIncludeCaptions,
		folds:    folds, secrets: secrets, force: force,
	}, nil
}

// synopsisPlan is the work on one document: its requests and the answers
// stored under the current key.
type synopsisPlan struct {
	doc       store.SynopsisDocument
	language  string
	inputHash string
	parts     []synopsis.Part
	answers   map[int]string
}

// requests is the number of requests of the document: 1 for one request,
// n + 1 for n parts (SPEC §8.13.5).
func (p *synopsisPlan) requests() int {
	if len(p.parts) == 1 {
		return 1
	}
	return len(p.parts) + 1
}

// complete reports whether every request has a stored answer.
func (p *synopsisPlan) complete() bool {
	for i := range p.requests() {
		if _, ok := p.answers[i]; !ok {
			return false
		}
	}
	return true
}

// requestLabel names a request in a log line: the whole document, a part or
// the final request (SPEC §8.13.6).
func (p *synopsisPlan) requestLabel(index int) string {
	switch {
	case len(p.parts) == 1:
		return "whole document"
	case index < len(p.parts):
		return fmt.Sprintf("part %d of %d", index+1, len(p.parts))
	}
	return "final request"
}

// summarize sends the requests of one document that have no stored answer,
// then writes the representation when every request has one (SPEC §8.13.6,
// §8.13.7).
func (r *synopsisRun) summarize(ctx context.Context, doc store.SynopsisDocument) error {
	material, ok, err := r.material(ctx, doc)
	if err != nil || !ok {
		return err
	}
	plan := &synopsisPlan{
		doc: doc, language: material.Language(),
		inputHash: synopsis.SHA256Hex(material.Text()),
		parts:     material.Split(r.maxIn),
	}
	if err := r.loadAnswers(ctx, plan); err != nil {
		return err
	}
	if !plan.complete() {
		if r.rule.Stopped() || !r.requestMissing(ctx, plan) {
			// Until every request has an answer, the earlier representation
			// stays: a document never shows a synopsis of two keys at once.
			return nil
		}
		// Read the answers back: the write is guarded by the active-document
		// check, so a document that a delete tombstoned during a request has
		// no answer and gets no representation.
		if err := r.loadAnswers(ctx, plan); err != nil || !plan.complete() {
			return err
		}
	}
	if err := r.svc.writeSynopsisRepresentation(ctx, r, plan); err != nil {
		return err
	}
	// Stored answers for an earlier identity, input or content are unused
	// (§8.13.7).
	if _, err := r.st.DeleteUnusedSynopsisAnswers(ctx, doc.DocID, doc.ContentHash, r.idHash, plan.inputHash); err != nil {
		return fmt.Errorf("delete unused answers: %w", err)
	}
	return nil
}

// loadAnswers reads the answers stored under the current key.
func (r *synopsisRun) loadAnswers(ctx context.Context, plan *synopsisPlan) error {
	stored, err := r.st.SynopsisAnswers(ctx, plan.doc.DocID, plan.doc.ContentHash, r.idHash, plan.inputHash)
	if err != nil {
		return fmt.Errorf("read stored answers: %w", err)
	}
	plan.answers = make(map[int]string, len(stored))
	for _, a := range stored {
		plan.answers[a.RequestIndex] = a.Answer
	}
	return nil
}

// material assembles the input material of a document (SPEC §8.13.3). ok is
// false when the document has no source transcript with a transcript line:
// the step does not run for it.
func (r *synopsisRun) material(ctx context.Context, doc store.SynopsisDocument) (*synopsis.Material, bool, error) {
	source, chunks, err := r.sourceTranscript(ctx, doc.DocID)
	if err != nil || source == nil {
		return nil, false, err
	}
	m := &synopsis.Material{}
	m.SetLanguage(subexport.RepLanguage(source.MetaJSON))
	for _, c := range chunks {
		if c.HasTime {
			m.AddTranscript(int64(c.StartMS), c.Text)
		}
	}
	if m.TranscriptLines() == 0 {
		return nil, false, nil
	}
	if err := r.addOnscreen(ctx, doc, m); err != nil {
		return nil, false, err
	}
	if r.captions {
		if err := r.addCaptions(ctx, doc.DocID, m); err != nil {
			return nil, false, err
		}
	}
	return m, true, nil
}

// sourceTranscript returns the source transcript of a document (SPEC
// §8.13.2): the transcript of the first audio track that is not a
// translation and has at least one chunk, with its chunks. The bare
// `transcript` comes first, then the language-suffixed ones in rep_id order.
func (r *synopsisRun) sourceTranscript(ctx context.Context, docID int64) (*store.RepresentationRef, []store.RepresentationChunk, error) {
	candidates, err := r.st.SourceTranscriptCandidates(ctx, docID)
	if err != nil {
		return nil, nil, fmt.Errorf("list transcripts: %w", err)
	}
	for i := range candidates {
		c := candidates[i]
		if subexport.RepIsTranslation(c.MetaJSON) {
			continue
		}
		chunks, err := r.st.RepresentationChunks(ctx, c.RepID)
		if err != nil {
			return nil, nil, fmt.Errorf("read transcript chunks: %w", err)
		}
		if len(chunks) > 0 {
			return &c, chunks, nil
		}
	}
	return nil, nil, nil
}

// addOnscreen adds the lines of the shot chunks of the active onscreen_text
// representation (SPEC §8.13.3). The persistent chunk is not input. When the
// step cannot tell the persistent chunk (onscreenPersistentChunk), the
// on-screen text is not input.
func (r *synopsisRun) addOnscreen(ctx context.Context, doc store.SynopsisDocument, m *synopsis.Material) error {
	chunks, metaJSON, err := r.activeChunks(ctx, doc.DocID, RepTypeOnscreenText)
	if err != nil || len(chunks) == 0 {
		return err
	}
	persistent, use, err := r.onscreenPersistentChunk(ctx, doc, chunks, metaJSON)
	if err != nil || !use {
		return err
	}
	for i, c := range chunks {
		if i == persistent || !c.HasTime {
			continue
		}
		for _, line := range strings.Split(c.Text, "\n") {
			m.AddOnscreen(int64(c.StartMS), line)
		}
	}
	return nil
}

// addCaptions adds one line for each chunk of the active caption
// representation (SPEC §8.13.3).
func (r *synopsisRun) addCaptions(ctx context.Context, docID int64, m *synopsis.Material) error {
	chunks, _, err := r.activeChunks(ctx, docID, RepTypeCaption)
	if err != nil {
		return err
	}
	for _, c := range chunks {
		if c.HasTime {
			m.AddCaption(int64(c.StartMS), c.Text)
		}
	}
	return nil
}

// activeChunks returns the chunks and the meta_json of the active
// representation of one type, or nothing when there is none.
func (r *synopsisRun) activeChunks(ctx context.Context, docID int64, repType string) ([]store.RepresentationChunk, string, error) {
	repID, metaJSON, found, err := r.st.ActiveRepresentationRef(ctx, docID, repType)
	if err != nil {
		return nil, "", fmt.Errorf("read the %s representation: %w", repType, err)
	}
	if !found {
		return nil, "", nil
	}
	chunks, err := r.st.RepresentationChunks(ctx, repID)
	if err != nil {
		return nil, "", fmt.Errorf("read the %s chunks: %w", repType, err)
	}
	return chunks, metaJSON, nil
}

// onscreenBuildMeta is the part of an onscreen_text meta_json (SPEC §5.2,
// §8.12.7) that tells how the representation was built.
type onscreenBuildMeta struct {
	ContentHash         string  `json:"content_hash"`
	Shots               int     `json:"shots"`
	Frames              int     `json:"frames"`
	IntervalS           float64 `json:"interval_s"`
	MinScore            float64 `json:"min_score"`
	PersistentShare     float64 `json:"persistent_share"`
	ShotsSHA256         string  `json:"shots_sha256"`
	ResponseCreatedUnix int64   `json:"response_created_unix"`
}

// onscreenPersistentChunk returns the index of the persistent chunk of an
// onscreen_text representation, or -1 (SPEC §8.12.6). use is false when the
// on-screen text must not be input: the meta does not decode, the
// representation was built from other content, or D is not known.
//
// Shot chunks have the span of their shot. The persistent chunk is last and
// has the span [0, D), where D is the end of the last shot (§8.10.4). The
// chunks are read with the shots that built the representation (its meta
// `shots`), not with the current shots: when a refresh fails, the earlier
// representation stays active, and the current shots can differ from the
// ones it was built with.
//
//   - With 2 or more shots, D is the end of the media, which is the same for
//     the same content: the end of the last current shot. No shot chunk can
//     have the span [0, D), so a last chunk with that span is persistent.
//   - With 1 shot, every chunk has the span [0, D). Two chunks are a shot
//     chunk and the persistent chunk. One chunk is persistent only when its
//     lines are persistent texts of the stored response that built the
//     representation (onscreenChunkIsPersistent).
func (r *synopsisRun) onscreenPersistentChunk(ctx context.Context, doc store.SynopsisDocument, chunks []store.RepresentationChunk, metaJSON string) (int, bool, error) {
	var meta onscreenBuildMeta
	if json.Unmarshal([]byte(metaJSON), &meta) != nil || meta.ContentHash != doc.ContentHash || meta.Shots < 1 {
		return -1, false, nil
	}
	n := len(chunks)
	last := chunks[n-1]
	if meta.Shots == 1 {
		if n >= 2 {
			return n - 1, true, nil
		}
		persistent, err := r.onscreenChunkIsPersistent(ctx, doc.DocID, last, meta)
		if err != nil || !persistent {
			return -1, err == nil, err
		}
		return n - 1, true, nil
	}
	list, err := r.st.Shots(ctx, doc.DocID)
	if err != nil {
		return -1, false, fmt.Errorf("read shots: %w", err)
	}
	if len(list) == 0 {
		return -1, false, nil
	}
	if last.HasTime && last.StartMS == 0 && last.EndMS == list[len(list)-1].EndMS {
		return n - 1, true, nil
	}
	return -1, true, nil
}

// onscreenChunkIsPersistent decides the one chunk of a representation that
// one shot built. Its span [0, D) is that shot. The step reads the stored
// response again with the parameters that the meta records (onscreen.Parse,
// then onscreen.PersistentTexts). The chunk is persistent when each of its
// lines is a persistent text. A shot chunk holds only texts that are not
// persistent, so one line decides, but every line is checked. The stored
// response must be the one that built the representation (the same
// created_unix, the same content), and the one shot and the sample times
// must agree with the meta. Otherwise the stored data cannot decide, and the
// chunk is read as shot text.
func (r *synopsisRun) onscreenChunkIsPersistent(ctx context.Context, docID int64, chunk store.RepresentationChunk, meta onscreenBuildMeta) (bool, error) {
	if !chunk.HasTime || chunk.StartMS != 0 || chunk.EndMS <= 0 {
		return false, nil
	}
	list := []shots.Shot{{Index: 0, StartMS: 0, EndMS: chunk.EndMS}}
	if shotRangesSHA256(list) != meta.ShotsSHA256 {
		return false, nil
	}
	row, found, err := r.st.OnscreenTextState(ctx, docID)
	if err != nil {
		return false, fmt.Errorf("read the stored on-screen text response: %w", err)
	}
	if !found || !row.HasResponse || row.CreatedUnix != meta.ResponseCreatedUnix || row.ContentHash != meta.ContentHash {
		return false, nil
	}
	times := onscreen.SampleTimes(list, meta.IntervalS)
	if len(times) != meta.Frames {
		return false, nil
	}
	body, err := r.st.OnscreenTextResponse(ctx, docID)
	if err != nil {
		return false, fmt.Errorf("read the stored on-screen text response: %w", err)
	}
	_, frames, err := onscreen.Parse(body, times, meta.MinScore)
	if err != nil {
		return false, nil
	}
	texts := onscreen.PersistentTexts(frames, len(times), meta.PersistentShare)
	lines := strings.Split(chunk.Text, "\n")
	for _, line := range lines {
		if !texts[line] {
			return false, nil
		}
	}
	return len(lines) > 0, nil
}

// requestMissing sends the requests of a document that have no stored
// answer, one at a time: the parts in order, then the final request when
// every part has an answer. It returns false when a request failed or the
// step stopped: then no later request of the document is sent in this scan
// (SPEC §8.13.8).
func (r *synopsisRun) requestMissing(ctx context.Context, plan *synopsisPlan) bool {
	for _, part := range plan.parts {
		if _, ok := plan.answers[part.Index]; ok {
			continue
		}
		if !r.request(ctx, plan, part.Index, r.prompt, part.Input) {
			return false
		}
	}
	final := len(plan.parts)
	if plan.requests() == 1 {
		return true
	}
	if _, ok := plan.answers[final]; ok {
		return true
	}
	merged, _ := r.mergeParts(plan)
	return r.request(ctx, plan, final, r.finalPrompt, synopsis.FinalInput(merged, r.maxIn))
}

// request sends one request and stores its answer. It returns false when the
// request failed, or was not sent because the step stopped or the daemon
// stops.
func (r *synopsisRun) request(ctx context.Context, plan *synopsisPlan, index int, prompt, input string) bool {
	if ctx.Err() != nil || r.rule.Stopped() {
		return false
	}
	answer, err := r.generate(ctx, synopsis.RequestText(prompt, input))
	if synopsis.IsEmptyAnswer(err) {
		answer, err = "", nil
	}
	r.observe(ctx, err)
	if err != nil {
		if ctx.Err() == nil {
			r.recordFailure(plan, index, err)
		}
		return false
	}
	// A synopsis is derived text: the answer is screened in full before it
	// is stored (SPEC §8.13.6), as written and as decoded, because a JSON
	// escape can hide a secret from the raw text. A match stores an empty
	// answer, so the request is not sent again, and the log never names the
	// match.
	if r.answerHasSecret(answer) {
		r.svc.getLogger().Printf("warning: the synopsis answer of %s (%s) matched a secret pattern; an empty answer is stored (SPEC §8.13.6)",
			plan.doc.RelPath, plan.requestLabel(index))
		answer = ""
	}
	written, err := r.st.PutSynopsisAnswer(ctx, store.SynopsisAnswer{
		DocID: plan.doc.DocID, ContentHash: plan.doc.ContentHash, IdentityHash: r.idHash,
		InputHash: plan.inputHash, RequestIndex: index, Parts: len(plan.parts),
		Answer: answer, CreatedUnix: time.Now().Unix(),
	})
	if err != nil {
		if ctx.Err() == nil {
			r.recordFailure(plan, index, fmt.Errorf("store the answer: %w", err))
		}
		return false
	}
	if !written {
		// A delete tombstoned the document during the request, so the store
		// kept no answer. This is not a provider failure: the step stops the
		// requests of this document and reports nothing.
		r.svc.getLogger().Printf("synopsis of %s: the document was removed during the request (%s); no later request is sent",
			plan.doc.RelPath, plan.requestLabel(index))
		return false
	}
	plan.answers[index] = answer
	return true
}

// generate sends one request: one user turn, with the largest answer set to
// media.synopsis.max_output_tokens (SPEC §8.13.4). The chat adapters ask for
// temperature 0 when the endpoint supports it.
func (r *synopsisRun) generate(ctx context.Context, text string) (string, error) {
	return r.gen.GenerateWithMaxTokens(ctx, text, r.maxOut)
}

// observe applies the stop rule to the result of one request and logs the
// cause once when the rule stops the step. A result after the daemon's own
// context ended says nothing about the provider.
func (r *synopsisRun) observe(ctx context.Context, err error) {
	if ctx.Err() != nil {
		return
	}
	if cause := r.rule.Observe(err); cause != nil {
		r.svc.getLogger().Printf("warning: the synopsis step stopped for the rest of this run: %s; the next scan sends the remaining requests (SPEC §8.13.8)",
			r.failureText(cause))
	}
}

// recordFailure applies the soft-failure rules of SPEC §8.13.8 to one
// request: a warning, the run's error count and a SYNOPSIS_FAILED manifest
// record. Nothing is stored, so the next scan sends the request again.
func (r *synopsisRun) recordFailure(plan *synopsisPlan, index int, cause error) {
	message := r.failureText(cause)
	r.svc.getLogger().Printf("warning: the synopsis of %s (%s) failed: %s; the next scan sends it again (SPEC §8.13.8)",
		plan.doc.RelPath, plan.requestLabel(index), message)
	r.svc.addErrors(1)
	r.svc.batch.recordStepFailure(plan.doc.RelPath, "synopsis", manifestErrSynopsisFailed, message)
}

// failureText is the text of a failure for the log and the run manifest. A
// transport error that is not a provider error can repeat the request URL,
// and a base_url can carry a token, so only its class is kept. Every text
// passes the secret patterns.
func (r *synopsisRun) failureText(err error) string {
	if text, ok := synopsis.TransportFailureText(err); ok {
		return text
	}
	return RedactSecretsInMessage(err.Error(), r.secrets)
}

// answerHasSecret reports whether an answer matches a secret pattern (SPEC
// §8.13.6: each answer is screened in full). It checks the answer as written,
// every string of its decoded JSON object (each key and each string value,
// also of members the parser ignores, with the JSON escapes decoded) and
// each text of the record.
func (r *synopsisRun) answerHasSecret(answer string) bool {
	if !r.secrets.Enabled() {
		return false
	}
	if r.secrets.MatchString(answer) {
		return true
	}
	for _, text := range synopsis.DecodedStrings(answer) {
		if r.secrets.MatchString(text) {
			return true
		}
	}
	for _, text := range synopsis.ParseAnswer(answer).Record.Texts() {
		if text != "" && r.secrets.MatchString(text) {
			return true
		}
	}
	return false
}

// synopsisCounts are the counts of SPEC §5.2 that the answers give.
type synopsisCounts struct {
	itemsDropped int
	unparsed     int
	withheld     int
}

// parse reads one stored answer. A stored answer can predate a broader
// secret policy, so it is screened again, and nothing that matches becomes
// chunk text: it gives an empty record.
func (r *synopsisRun) parse(answer string, counts *synopsisCounts) synopsis.Parsed {
	if r.answerHasSecret(answer) {
		counts.withheld++
		return synopsis.Parsed{}
	}
	parsed := synopsis.ParseAnswer(answer)
	if parsed.Unparsed {
		counts.unparsed++
	}
	return parsed
}

// mergeParts merges the records of the parts of a document (SPEC §8.13.5).
func (r *synopsisRun) mergeParts(plan *synopsisPlan) (synopsis.Record, synopsisCounts) {
	var counts synopsisCounts
	records := make([]synopsis.Record, 0, len(plan.parts))
	for _, part := range plan.parts {
		parsed := r.parse(plan.answers[part.Index], &counts)
		counts.itemsDropped += parsed.Dropped
		records = append(records, parsed.Record)
	}
	return synopsis.Merge(records, plan.parts, r.folds), counts
}

// documentRecord is the record of a document (SPEC §8.13.5): the record of
// its one answer, or the merged record of its parts with the header and the
// description of the final answer.
func (r *synopsisRun) documentRecord(plan *synopsisPlan) (synopsis.Record, synopsisCounts) {
	if plan.requests() == 1 {
		var counts synopsisCounts
		parsed := r.parse(plan.answers[0], &counts)
		counts.itemsDropped = parsed.Dropped
		return parsed.Record, counts
	}
	rec, counts := r.mergeParts(plan)
	// The final answer gives only the header and the description, but every
	// item it drops counts (SPEC §8.13.4): a dropped item of any answer is
	// counted in items_dropped.
	final := r.parse(plan.answers[len(plan.parts)], &counts)
	counts.itemsDropped += final.Dropped
	rec.Header, rec.Description = final.Record.Header, final.Record.Description
	return rec, counts
}

// synopsisMeta is the meta_json of a synopsis representation (SPEC §5.2).
type synopsisMeta struct {
	Source             string   `json:"source"`
	Provider           string   `json:"provider"`
	BaseURL            string   `json:"base_url"`
	Model              string   `json:"model"`
	PromptSHA256       string   `json:"prompt_sha256"`
	FinalPromptSHA256  string   `json:"final_prompt_sha256"`
	MaxInputChars      int      `json:"max_input_chars"`
	MaxOutputTokens    int      `json:"max_output_tokens"`
	IncludeCaptions    bool     `json:"include_captions"`
	ReasoningEffort    string   `json:"reasoning_effort,omitempty"` // SPEC §8.1.11, only when set
	ReasoningTokens    int      `json:"reasoning_tokens,omitempty"` // SPEC §8.1.11, only when above 0
	ContentHash        string   `json:"content_hash"`
	InputSHA256        string   `json:"input_sha256"`
	Parts              int      `json:"parts"`
	NameFolds          []string `json:"name_folds"`
	People             int      `json:"people"`
	Segments           int      `json:"segments"`
	Topics             int      `json:"topics"`
	SegmentsDropped    int      `json:"segments_dropped"`
	ItemsDropped       int      `json:"items_dropped"`
	Unparsed           int      `json:"unparsed"`
	Language           string   `json:"language,omitempty"`
	LanguageSource     string   `json:"language_source,omitempty"`
	LanguageConfidence float64  `json:"language_confidence,omitempty"`
}

// writeSynopsisRepresentation builds the synopsis representation of a
// document from its stored answers (SPEC §8.13.6). It writes the
// representation only when it differs from the active one, or on a forced
// reindex. When the record gives no chunk it writes nothing and retires an
// earlier synopsis representation.
func (s *Service) writeSynopsisRepresentation(ctx context.Context, r *synopsisRun, plan *synopsisPlan) error {
	rec, counts := r.documentRecord(plan)
	if counts.withheld > 0 {
		s.getLogger().Printf("warning: %d synopsis answer(s) of %s matched a secret pattern and are left out (SPEC §8.13.6)", counts.withheld, plan.doc.RelPath)
	}
	duration := s.editorialDuration(ctx, store.EditorialDocument{
		DocID: plan.doc.DocID, RelPath: plan.doc.RelPath, DocType: plan.doc.DocType,
		Status: "ok", ContentHash: plan.doc.ContentHash,
	})
	built := synopsis.Build(rec, duration, r.folds)
	segments, hashInput := synopsisChunkSegments(built)
	if len(segments) == 0 {
		return s.retireSynopsis(ctx, plan.doc.RelPath, "its record gives no chunk")
	}
	meta := r.meta(plan, rec, counts, built.SegmentsDropped)
	if s.repGen.langDetectEnabled {
		if tag, confidence, ok := langdetect.Detect(joinSegmentTexts(segments), langdetect.DefaultMinConfidence); ok {
			meta.Language, meta.LanguageSource, meta.LanguageConfidence = tag, langSourceDetected, confidence
		}
	}
	metaJSON, err := json.Marshal(meta)
	if err != nil {
		return fmt.Errorf("marshal synopsis meta: %w", err)
	}
	repHash := computeRepHash([]byte(hashInput))
	prevHash, prevMeta, found, err := r.st.ActiveRepresentationState(ctx, plan.doc.DocID, RepTypeSynopsis)
	if err != nil {
		return fmt.Errorf("read the synopsis representation: %w", err)
	}
	if found && !r.force && prevHash == repHash && prevMeta == string(metaJSON) {
		return nil
	}
	rep := model.Representation{
		DocID: plan.doc.DocID, RepType: RepTypeSynopsis, RepHash: repHash,
		MetaJSON: string(metaJSON), CreatedUnix: time.Now().Unix(),
	}
	// The representation and its chunks are written in one transaction, so a
	// change of prompt, model or input replaces the synopsis in one step.
	err = s.repGen.store.WithTx(ctx, func(tx model.RepresentationStore) error {
		repID, upsertErr := tx.UpsertRepresentation(ctx, rep)
		if upsertErr != nil {
			return fmt.Errorf("upsert synopsis representation: %w", upsertErr)
		}
		return s.repGen.upsertChunksForRepresentationWithStore(ctx, tx, repID, "text", segments, quarantineDecision{})
	})
	if err != nil {
		return err
	}
	s.addRepresentations(1)
	return nil
}

// meta builds the meta_json fields of a synopsis representation, without
// the language fields.
func (r *synopsisRun) meta(plan *synopsisPlan, rec synopsis.Record, counts synopsisCounts, segmentsDropped int) synopsisMeta {
	folds := r.folds.Entries()
	if folds == nil {
		folds = []string{}
	}
	return synopsisMeta{
		Source:            synopsisSource,
		Provider:          r.identity.Provider,
		BaseURL:           r.identity.BaseURL,
		Model:             r.identity.Model,
		PromptSHA256:      r.identity.PromptSHA256,
		FinalPromptSHA256: r.identity.FinalPromptSHA256,
		MaxInputChars:     r.identity.MaxInputChars,
		MaxOutputTokens:   r.identity.MaxOutputTokens,
		IncludeCaptions:   r.identity.IncludeCaptions,
		ReasoningEffort:   r.identity.ReasoningEffort,
		ReasoningTokens:   r.identity.ReasoningTokens,
		ContentHash:       plan.doc.ContentHash,
		InputSHA256:       plan.inputHash,
		Parts:             len(plan.parts),
		NameFolds:         folds,
		People:            len(rec.People),
		Segments:          len(rec.Segments),
		Topics:            len(rec.Topics),
		SegmentsDropped:   segmentsDropped,
		ItemsDropped:      counts.itemsDropped,
		Unparsed:          counts.unparsed,
	}
}

// synopsisChunkSegments turns the built record into chunk segments, in the
// chunk order of SPEC §8.13.6: the description chunks (cut by the §7.5 text
// rules, each with the document span and event `description`), then the
// people, then the segments. Every span carries derivation `generated` and
// no sources. It also returns the rep_hash input: the span kind, the time
// range, the text, the entities, the event and the attributes of each chunk,
// every token length-prefixed so field boundaries stay (the rules of §8.9.4).
func synopsisChunkSegments(built synopsis.Built) ([]chunkSegment, string) {
	var out []chunkSegment
	if built.Description != "" {
		for _, c := range chunkTextByChars(built.Description, effectiveTextChunkMaxChars, effectiveTextChunkOverlapChars, effectiveTextChunkMinChars) {
			if strings.TrimSpace(c.Text) == "" {
				continue
			}
			out = append(out, chunkSegment{Text: c.Text, Span: model.Span{
				Kind: editorial.SpanDocument, Event: editorial.EventDescription,
				Derivation: model.DerivationGenerated,
			}})
		}
	}
	for _, list := range [][]editorial.Annotation{built.People, built.Segments} {
		for _, a := range list {
			if strings.TrimSpace(a.Text) == "" {
				continue
			}
			out = append(out, chunkSegment{Text: a.Text, Span: model.Span{
				Kind: a.SpanKind, StartMS: int(a.StartMS), EndMS: int(a.EndMS),
				Entities: a.Entities, Event: a.Event, Attributes: a.Attributes,
				Derivation: model.DerivationGenerated,
			}})
		}
	}
	var hashInput strings.Builder
	for _, seg := range out {
		writeSynopsisHashLine(&hashInput, seg)
	}
	return out, hashInput.String()
}

// writeSynopsisHashLine appends the canonical line of one synopsis chunk.
func writeSynopsisHashLine(b *strings.Builder, seg chunkSegment) {
	sp := seg.Span
	fmt.Fprintf(b, "K%d:%s|%d|%d|T%d:%s|E%d", len(sp.Kind), sp.Kind, sp.StartMS, sp.EndMS, len(seg.Text), seg.Text, len(sp.Entities))
	for _, e := range sp.Entities {
		fmt.Fprintf(b, "|%d:%s", len(e), e)
	}
	fmt.Fprintf(b, "|V%d:%s", len(sp.Event), sp.Event)
	keys := sortedAttributeKeys(sp.Attributes)
	fmt.Fprintf(b, "|A%d", len(keys))
	for _, k := range keys {
		fmt.Fprintf(b, "|%d:%s=%d:%s", len(k), k, len(sp.Attributes[k]), sp.Attributes[k])
	}
	b.WriteByte('\n')
}

// retireSynopsisOnMediaChange retires the synopsis representation of a
// document whose content changed in this run (SPEC §8.13.6). It runs also
// while the step is off. A failure is a warning: the end-of-scan sweep tries
// again.
func (s *Service) retireSynopsisOnMediaChange(ctx context.Context, doc model.Document) {
	if !s.contentChangedThisDoc || s.archiveMemberThisDoc {
		return
	}
	if err := s.retireSynopsis(ctx, doc.RelPath, "its media changed"); err != nil {
		s.getLogger().Printf("warning: retire the synopsis of %s: %v", doc.RelPath, err)
	}
}

// retireStaleSynopses applies the media change rule of SPEC §8.13.6 to every
// active synopsis representation: one whose recorded content_hash differs
// from the document's current content_hash describes content that is gone.
// A document whose done marker is withheld waits.
func (s *Service) retireStaleSynopses(ctx context.Context) {
	sweeper, ok := s.store.(captionSweepStore)
	if !ok {
		return
	}
	rows, err := sweeper.ActiveRepresentationsOfType(ctx, RepTypeSynopsis)
	if err != nil {
		if ctx.Err() == nil {
			s.getLogger().Printf("warning: list synopsis representations: %v", err)
		}
		return
	}
	for _, row := range rows {
		if row.ContentHash == "" || captionMetaContentHash(row.MetaJSON) == row.ContentHash {
			continue
		}
		if err := s.retireExaminedSynopsis(ctx, row); err != nil && ctx.Err() == nil {
			s.getLogger().Printf("warning: retire the synopsis of %s: %v", row.RelPath, err)
		}
	}
}

// examinedRetirer is the optional store capability that retires one
// representation only while it is still the one a caller examined.
type examinedRetirer interface {
	RetireRepresentationIfUnchanged(ctx context.Context, repID int64, metaJSON string) (bool, error)
}

// retireExaminedSynopsis retires the stale synopsis representation that the
// sweep listed, and only that one. The scan lock is shared, so another scan
// can write a current synopsis for the same path after the list. That write
// changes the meta_json, and the store then keeps it. The summaries derived
// from the retired representation are retired with it (§8.6.7).
func (s *Service) retireExaminedSynopsis(ctx context.Context, row store.ActiveRepresentationOfType) error {
	retirer, ok := s.store.(examinedRetirer)
	if !ok {
		return nil
	}
	retired, err := retirer.RetireRepresentationIfUnchanged(ctx, row.RepID, row.MetaJSON)
	if err != nil || !retired {
		return err
	}
	s.getLogger().Printf("synopsis of %s retired: its media changed (SPEC §8.13.6)", row.RelPath)
	lister, listOK := s.store.(activeRepresentationLister)
	softDeleter, deleteOK := s.store.(representationRetirer)
	if !listOK || !deleteOK {
		return nil
	}
	reps, err := lister.ActiveRepresentations(ctx, row.RelPath)
	if err != nil {
		if isNotFoundError(err) {
			return nil
		}
		return fmt.Errorf("list representations: %w", err)
	}
	if ids := summariesOfRepresentations(reps, []int64{row.RepID}); len(ids) > 0 {
		if _, err := softDeleter.SoftDeleteRepresentations(ctx, row.RelPath, ids); err != nil {
			return fmt.Errorf("retire the summaries of the synopsis: %w", err)
		}
	}
	return nil
}

// retireSynopsis soft-deletes the active synopsis representation of a
// document, with its chunks and the summaries derived from it (§8.6.7). A
// store without the optional list/retire capability, or a document with no
// synopsis representation, has nothing to retire.
func (s *Service) retireSynopsis(ctx context.Context, relPath, reason string) error {
	lister, listOK := s.store.(activeRepresentationLister)
	retirer, retireOK := s.store.(representationRetirer)
	if !listOK || !retireOK {
		return nil
	}
	reps, err := lister.ActiveRepresentations(ctx, relPath)
	if err != nil {
		if isNotFoundError(err) {
			return nil
		}
		return fmt.Errorf("list representations: %w", err)
	}
	var ids []int64
	for _, rep := range reps {
		if rep.RepType == RepTypeSynopsis {
			ids = append(ids, rep.RepID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	ids = append(ids, summariesOfRepresentations(reps, ids)...)
	retired, err := retirer.SoftDeleteRepresentations(ctx, relPath, ids)
	if err != nil {
		return fmt.Errorf("retire synopsis: %w", err)
	}
	s.getLogger().Printf("synopsis of %s retired (%d representation(s)): %s (SPEC §8.13.6)", relPath, retired, reason)
	return nil
}
