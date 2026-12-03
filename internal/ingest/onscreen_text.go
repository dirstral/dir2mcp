package ingest

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/dirstral/dir2mcp/internal/config"
	"github.com/dirstral/dir2mcp/internal/model"
	"github.com/dirstral/dir2mcp/internal/onscreen"
	"github.com/dirstral/dir2mcp/internal/secretmatch"
	"github.com/dirstral/dir2mcp/internal/shots"
	"github.com/dirstral/dir2mcp/internal/store"
)

// manifestErrOnscreenTextFailed (SPEC §14.4) records a failed on-screen text
// request on the run manifest. It is never the document's error.
const manifestErrOnscreenTextFailed = "ONSCREEN_TEXT_FAILED"

// onscreenTextSource is the meta_json source of an onscreen_text
// representation (§5.2).
const onscreenTextSource = "onscreen_text"

// OnscreenTextWorkers is how many /ocr requests the on-screen text pass has
// in flight at once. The backend decodes in parallel and takes turns only for
// the model, as the served shot detector does, so it is the same small fixed
// number as ServeShotWorkers.
const OnscreenTextWorkers = 4

// onscreenTextStore is the optional store capability the on-screen text pass
// needs (SPEC §5.7, §5.9). A store without it (a test double) has no
// on-screen text and the pass is a no-op.
type onscreenTextStore interface {
	VideoShotStates(ctx context.Context) ([]store.VideoShotState, error)
	Shots(ctx context.Context, docID int64) ([]shots.Shot, error)
	OnscreenTextState(ctx context.Context, docID int64) (store.OnscreenTextRow, bool, error)
	OnscreenTextResponse(ctx context.Context, docID int64) ([]byte, error)
	PutOnscreenText(ctx context.Context, row store.OnscreenTextRow, response []byte) error
	MarkOnscreenTextFailed(ctx context.Context, docID int64, nowUnix int64) error
	ActiveRepresentationState(ctx context.Context, docID int64, repType string) (repHash, metaJSON string, found bool, err error)
}

// onscreenTextServe reports whether the on-screen text step is on.
func onscreenTextServe(cfg config.Config) bool {
	return strings.EqualFold(strings.TrimSpace(cfg.OnscreenTextEngine), onscreen.EngineServe)
}

// runOnscreenTextPassLogged runs the on-screen text pass at the end of a
// scan. It is never fatal: a failure must not fail the scan that indexed the
// corpus. Only a cancelled context stops it early.
func (s *Service) runOnscreenTextPassLogged(ctx context.Context, force bool) {
	if err := s.runOnscreenTextPass(ctx, force); err != nil && ctx.Err() == nil {
		s.getLogger().Printf("warning: on-screen text pass: %v", err)
	}
}

// runOnscreenTextPass reads the on-screen text of every video with a current
// shot set (SPEC §8.12.2). It is its own step: it reads only the shots and
// the stored responses, and it never causes the other representations of a
// document to be derived again.
func (s *Service) runOnscreenTextPass(ctx context.Context, force bool) error {
	// The media change rule applies also while the engine is off (§8.12.7).
	s.retireStaleOnscreenText(ctx)
	if !onscreenTextServe(s.cfg) || s.repGen == nil {
		return nil
	}
	st, ok := s.store.(onscreenTextStore)
	if !ok {
		return nil
	}
	run, err := s.newOnscreenRun(st, force)
	if err != nil {
		return err
	}
	states, err := st.VideoShotStates(ctx)
	if err != nil {
		return fmt.Errorf("list video shot states: %w", err)
	}
	var todo []onscreenJob
	for _, state := range states {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !CaptionShotSetCurrent(state) {
			continue
		}
		job, err := run.plan(ctx, state)
		if err != nil {
			run.warn(ctx, state, err)
			continue
		}
		if job.request {
			todo = append(todo, job)
			continue
		}
		run.warn(ctx, state, run.rebuildIfStale(ctx, job))
	}
	// The requests run in a bounded pool. The store writes and the builds
	// stay on this goroutine: one writer, no concurrent SQLite transactions.
	for o := range run.requestParallel(ctx, todo) {
		run.settle(ctx, o)
	}
	return ctx.Err()
}

// onscreenRun is the state of one on-screen text pass: the configuration it
// plans with.
type onscreenRun struct {
	svc       *Service
	st        onscreenTextStore
	client    *onscreen.Client
	secrets   *secretmatch.Matcher
	policy    string // the identity of the effective secret policy (§7.2)
	intervalS float64
	height    int
	minScore  float64
	share     float64
	force     bool
}

// newOnscreenRun resolves the configuration of this pass.
func (s *Service) newOnscreenRun(st onscreenTextStore, force bool) (*onscreenRun, error) {
	// Failure messages and line texts pass the secret patterns before they
	// reach the log, the run manifest or a chunk.
	secrets, err := compileSecretMatcher(s.cfg)
	if err != nil {
		return nil, fmt.Errorf("compile secret patterns: %w", err)
	}
	return &onscreenRun{
		svc: s, st: st, client: onscreen.NewClient(s.cfg.OnscreenTextBaseURL),
		secrets: secrets, policy: secrets.Policy().Identity(),
		intervalS: s.cfg.OnscreenTextIntervalS, height: s.cfg.OnscreenTextImageHeight,
		minScore: s.cfg.OnscreenTextMinScore, share: s.cfg.OnscreenTextPersistentShare,
		force: force,
	}, nil
}

// onscreenJob is the plan for one video: its shots, its sample times, the
// request hash of the current shots and configuration, and its stored row.
type onscreenJob struct {
	state   store.VideoShotState
	list    []shots.Shot
	times   []int
	reqHash string
	row     store.OnscreenTextRow
	found   bool
	request bool
}

// plan reads the shots and the stored row of a video and decides whether to
// request it (SPEC §8.12.7).
func (r *onscreenRun) plan(ctx context.Context, state store.VideoShotState) (onscreenJob, error) {
	list, err := r.st.Shots(ctx, state.DocID)
	if err != nil {
		return onscreenJob{}, fmt.Errorf("read shots: %w", err)
	}
	row, found, err := r.st.OnscreenTextState(ctx, state.DocID)
	if err != nil {
		return onscreenJob{}, fmt.Errorf("read the stored response: %w", err)
	}
	times := onscreen.SampleTimes(list, r.intervalS)
	job := onscreenJob{
		state: state, list: list, times: times,
		reqHash: onscreen.RequestHash(r.height, times), row: row, found: found,
	}
	job.request = len(list) > 0 && NeedsOnscreenTextRequest(row, found, state.ContentHash, job.reqHash, r.force)
	return job, nil
}

// NeedsOnscreenTextRequest applies the request rules of SPEC §8.12.7: the
// daemon requests a video when it has no stored response, when the stored
// content_hash or request hash differs from the current one, when the last
// request failed, or when the scan is a forced reindex.
func NeedsOnscreenTextRequest(row store.OnscreenTextRow, found bool, contentHash, requestHash string, force bool) bool {
	return force || !found || !row.HasResponse || row.FailedUnix != 0 ||
		row.ContentHash != contentHash || row.RequestHash != requestHash
}

// storedCurrent reports whether the stored response of a job was read from
// the current content with the current request.
func (j onscreenJob) storedCurrent() bool {
	return j.found && j.row.HasResponse && j.row.ContentHash == j.state.ContentHash && j.row.RequestHash == j.reqHash
}

// warn logs a soft problem of one video that is not a request failure (a
// store read, a build). The message passes the secret patterns.
func (r *onscreenRun) warn(ctx context.Context, state store.VideoShotState, err error) {
	if err == nil || ctx.Err() != nil {
		return
	}
	r.svc.getLogger().Printf("warning: on-screen text of %s: %s", state.RelPath, RedactSecretsInMessage(err.Error(), r.secrets))
}

// onscreenOutcome is the result of one request, carried from a worker to the
// single writer.
type onscreenOutcome struct {
	job  onscreenJob
	resp onscreen.Response
	err  error
}

// requestParallel requests the videos with OnscreenTextWorkers workers and
// streams the outcomes. A cancelled context stops the workers from starting a
// new video; the channel closes when every started request has returned.
func (r *onscreenRun) requestParallel(ctx context.Context, todo []onscreenJob) <-chan onscreenOutcome {
	jobs := make(chan onscreenJob)
	out := make(chan onscreenOutcome)
	var wg sync.WaitGroup
	for range OnscreenTextWorkers {
		wg.Go(func() {
			for job := range jobs {
				resp, err := r.request(ctx, job)
				out <- onscreenOutcome{job: job, resp: resp, err: err}
			}
		})
	}
	go func() {
		defer close(jobs)
		for _, job := range todo {
			select {
			case jobs <- job:
			case <-ctx.Done():
				return
			}
		}
	}()
	go func() {
		wg.Wait()
		close(out)
	}()
	return out
}

// request localizes the media and sends one request for the video under the
// bound of SPEC §8.12.4.
func (r *onscreenRun) request(ctx context.Context, job onscreenJob) (onscreen.Response, error) {
	localPath, cleanup, err := r.svc.corpusFS().Localize(ctx, job.state.RelPath)
	if err != nil {
		return onscreen.Response{}, fmt.Errorf("localize: %w", err)
	}
	defer cleanup()
	absPath, err := filepath.Abs(localPath)
	if err != nil {
		return onscreen.Response{}, fmt.Errorf("resolve media path: %w", err)
	}
	// An unknown duration leaves the floor alone (§8.12.4).
	duration := r.svc.recognizeMediaDuration(ctx, absPath)
	callCtx, cancel := context.WithTimeout(ctx, recognizeCallTimeout(
		r.svc.cfg.OnscreenTextTimeout, r.svc.cfg.OnscreenTextTimeoutPerMediaSecond, duration))
	defer cancel()
	return r.client.Read(callCtx, absPath, job.times, r.height)
}

// settle stores one outcome and builds the representation from it. A failure
// is soft (SPEC §8.12.8): the stored response and the representation stay,
// and the next scan requests the video again.
func (r *onscreenRun) settle(ctx context.Context, o onscreenOutcome) {
	job := o.job
	if o.err != nil {
		if ctx.Err() != nil {
			return // the daemon stops; this says nothing about the document
		}
		r.recordFailure(ctx, job.state, o.err)
		// The stored response stays. When it is still current (only the
		// failure mark or a forced reindex asked again), the parse rules can
		// still rebuild from it.
		r.warn(ctx, job.state, r.rebuildIfStale(ctx, job))
		return
	}
	row := store.OnscreenTextRow{
		DocID: job.state.DocID, ContentHash: job.state.ContentHash, RequestHash: job.reqHash,
		EngineJSON: o.resp.Engine.JSON(), HasResponse: true, CreatedUnix: time.Now().Unix(),
	}
	if err := r.st.PutOnscreenText(ctx, row, o.resp.Body); err != nil {
		if ctx.Err() == nil {
			r.recordFailure(ctx, job.state, fmt.Errorf("store the response: %w", err))
		}
		return
	}
	// The write is guarded by the active-document check: a document that a
	// delete tombstoned during the request has no row, and gets no
	// representation either.
	stored, found, err := r.st.OnscreenTextState(ctx, job.state.DocID)
	if err != nil || !found || stored.RequestHash != job.reqHash {
		r.warn(ctx, job.state, err)
		return
	}
	job.row, job.found = stored, true
	r.warn(ctx, job.state, r.build(ctx, job, o.resp.Body))
}

// recordFailure applies the soft-failure rules of SPEC §8.12.8.
func (r *onscreenRun) recordFailure(ctx context.Context, state store.VideoShotState, cause error) {
	message := RedactSecretsInMessage(cause.Error(), r.secrets)
	r.svc.getLogger().Printf("warning: on-screen text request failed for %s: %s; its stored response and representation stay, and the next scan requests it again (SPEC §8.12.8)",
		state.RelPath, message)
	r.svc.addErrors(1)
	r.svc.batch.recordStepFailure(state.RelPath, "onscreen_text", manifestErrOnscreenTextFailed, message)
	if err := r.st.MarkOnscreenTextFailed(ctx, state.DocID, time.Now().Unix()); err != nil && ctx.Err() == nil {
		r.svc.getLogger().Printf("warning: record on-screen text failure for %s: %v", state.RelPath, err)
	}
}

// onscreenMeta is the meta_json of an onscreen_text representation (SPEC
// §5.2). ShotsSHA256, SecretPolicy and ResponseCreatedUnix are not in the
// spec list: they let the daemon find, when it plans the step, a
// re-detection that keeps the sample times but moves a shot boundary, a
// change of the effective secret pattern set (§8.12.6), and a stored
// response that no build has used yet, without reading the stored response.
// The last one matters when a request stores a new response and the build
// that follows fails: the next scan sees the newer response and builds again.
type onscreenMeta struct {
	Source          string  `json:"source"`
	Provider        string  `json:"provider"`
	Model           string  `json:"model"`
	ModelVersion    string  `json:"model_version"`
	IntervalS       float64 `json:"interval_s"`
	ImageHeight     int     `json:"image_height"`
	MinScore        float64 `json:"min_score"`
	PersistentShare float64 `json:"persistent_share"`
	ContentHash     string  `json:"content_hash"`
	Shots           int     `json:"shots"`
	Frames          int     `json:"frames"`
	Chunks          int     `json:"chunks"`
	ShotsSHA256     string  `json:"shots_sha256"`
	SecretPolicy    string  `json:"secret_policy"`
	// ResponseCreatedUnix is the created_unix of the stored response the
	// build read (§5.9). Each successful request replaces it.
	ResponseCreatedUnix int64 `json:"response_created_unix"`
}

// meta returns the meta_json a build of job with engine records, with no
// chunk count.
func (r *onscreenRun) meta(job onscreenJob, engine onscreen.Engine) onscreenMeta {
	return onscreenMeta{
		Source: onscreenTextSource, Provider: onscreen.EngineServe,
		Model: engine.Name, ModelVersion: engine.Version,
		IntervalS: r.intervalS, ImageHeight: r.height,
		MinScore: r.minScore, PersistentShare: r.share,
		ContentHash: job.state.ContentHash, Shots: len(job.list), Frames: len(job.times),
		ShotsSHA256: shotRangesSHA256(job.list), SecretPolicy: r.policy,
		ResponseCreatedUnix: job.row.CreatedUnix,
	}
}

// shotRangesSHA256 fingerprints the time ranges of the shots.
func shotRangesSHA256(list []shots.Shot) string {
	var b strings.Builder
	for _, sh := range list {
		fmt.Fprintf(&b, "%d-%d;", sh.StartMS, sh.EndMS)
	}
	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:])
}

// rebuildIfStale rebuilds the representation from a current stored response
// when the representation is absent or was built with other parse rules,
// shots or secret patterns (SPEC §8.12.7). It reads no response when the
// active representation is current.
func (r *onscreenRun) rebuildIfStale(ctx context.Context, job onscreenJob) error {
	if !job.storedCurrent() {
		return nil
	}
	want := r.meta(job, onscreen.ParseEngine(job.row.EngineJSON))
	_, prevMeta, found, err := r.st.ActiveRepresentationState(ctx, job.state.DocID, RepTypeOnscreenText)
	if err != nil {
		return fmt.Errorf("read the onscreen_text representation: %w", err)
	}
	if found && sameOnscreenBuild(prevMeta, want) {
		return nil
	}
	body, err := r.st.OnscreenTextResponse(ctx, job.state.DocID)
	if err != nil {
		return fmt.Errorf("read the stored response: %w", err)
	}
	return r.build(ctx, job, body)
}

// sameOnscreenBuild reports whether an active representation's meta_json
// records the same build inputs as want. The chunk count is an output, not
// an input, so it is not compared.
func sameOnscreenBuild(prevMeta string, want onscreenMeta) bool {
	var prev onscreenMeta
	if json.Unmarshal([]byte(prevMeta), &prev) != nil {
		return false
	}
	prev.Chunks = 0
	want.Chunks = 0
	return prev == want
}

// build makes the representation of a video from a response body with the
// rules of SPEC §8.12.4 to §8.12.6. It writes the representation only when it
// differs from the active one. When no chunk remains it writes nothing and
// retires an earlier onscreen_text representation.
func (r *onscreenRun) build(ctx context.Context, job onscreenJob, body []byte) error {
	engine, frames, err := onscreen.Parse(body, job.times, r.minScore)
	if err != nil {
		return fmt.Errorf("parse the stored response: %w", err)
	}
	frames = r.screenLines(job.state, frames)
	chunks := onscreen.BuildChunks(frames, job.list, len(job.times), r.share)
	segments, hashInput := r.segments(job.state, chunks)
	if len(segments) == 0 {
		return r.svc.retireOnscreenText(ctx, job.state.RelPath, "no on-screen text remains")
	}
	meta := r.meta(job, engine)
	meta.Chunks = len(segments)
	metaJSON, err := json.Marshal(meta)
	if err != nil {
		return fmt.Errorf("marshal onscreen_text meta: %w", err)
	}
	return r.svc.writeOnscreenTextRepresentation(ctx, r.st, job.state.DocID, computeRepHash([]byte(hashInput)), string(metaJSON), segments)
}

// screenLines applies the line screen of SPEC §8.12.6: a normalized text that
// matches a secret pattern is dropped from every group, and the rest of the
// video stays. The warning names the document and the time of the first
// frame that shows the text, never the match.
func (r *onscreenRun) screenLines(state store.VideoShotState, frames []onscreen.Frame) []onscreen.Frame {
	if !r.secrets.Enabled() {
		return frames
	}
	kept, dropped := onscreen.DropTexts(frames, r.secrets.MatchString)
	firstTimes := make([]int, 0, len(dropped))
	for _, t := range dropped {
		firstTimes = append(firstTimes, t)
	}
	sort.Ints(firstTimes)
	for _, t := range firstTimes {
		r.svc.getLogger().Printf("warning: an on-screen text of %s first shown at %d ms matched a secret pattern; it is left out (SPEC §8.12.6)",
			state.RelPath, t)
	}
	return kept
}

// segments turns the chunks into chunk segments and the rep_hash input: the
// time range, the text and the attributes of each chunk, in chunk order, with
// every token length-prefixed so field boundaries stay (SPEC §8.12.6, the
// rules of §8.9.4). A chunk whose full text still matches a secret pattern (a
// match that crosses two lines) is dropped with a warning that names its
// time range.
func (r *onscreenRun) segments(state store.VideoShotState, chunks []onscreen.Chunk) ([]chunkSegment, string) {
	var hashInput strings.Builder
	segments := make([]chunkSegment, 0, len(chunks))
	for _, c := range chunks {
		text := c.Text()
		if r.secrets.MatchString(text) {
			r.svc.getLogger().Printf("warning: the on-screen text chunk of %s at %d-%d ms matched a secret pattern; it is left out (SPEC §8.12.6)",
				state.RelPath, c.StartMS, c.EndMS)
			continue
		}
		span := model.Span{Kind: "time", StartMS: c.StartMS, EndMS: c.EndMS}
		if role, ok := c.Role(); ok {
			span.Attributes = map[string]string{"role": role}
		}
		segments = append(segments, chunkSegment{Text: text, Span: span})
		writeOnscreenHashLine(&hashInput, c.StartMS, c.EndMS, text, span.Attributes)
	}
	return segments, hashInput.String()
}

// writeOnscreenHashLine appends the canonical line of one chunk.
func writeOnscreenHashLine(b *strings.Builder, startMS, endMS int, text string, attrs map[string]string) {
	fmt.Fprintf(b, "%d|%d|T%d:%s", startMS, endMS, len(text), text)
	keys := sortedAttributeKeys(attrs)
	fmt.Fprintf(b, "|A%d", len(keys))
	for _, k := range keys {
		fmt.Fprintf(b, "|%d:%s=%d:%s", len(k), k, len(attrs[k]), attrs[k])
	}
	b.WriteByte('\n')
}

// writeOnscreenTextRepresentation writes the representation and its chunks
// in one transaction, unless the active one has the same rep_hash and
// meta_json.
func (s *Service) writeOnscreenTextRepresentation(ctx context.Context, st onscreenTextStore, docID int64, repHash, metaJSON string, segments []chunkSegment) error {
	prevHash, prevMeta, found, err := st.ActiveRepresentationState(ctx, docID, RepTypeOnscreenText)
	if err != nil {
		return fmt.Errorf("read the onscreen_text representation: %w", err)
	}
	if found && prevHash == repHash && prevMeta == metaJSON {
		return nil
	}
	rep := model.Representation{
		DocID: docID, RepType: RepTypeOnscreenText, RepHash: repHash,
		MetaJSON: metaJSON, CreatedUnix: time.Now().Unix(),
	}
	err = s.repGen.store.WithTx(ctx, func(tx model.RepresentationStore) error {
		repID, upsertErr := tx.UpsertRepresentation(ctx, rep)
		if upsertErr != nil {
			return fmt.Errorf("upsert onscreen_text representation: %w", upsertErr)
		}
		return s.repGen.upsertChunksForRepresentationWithStore(ctx, tx, repID, "text", segments, quarantineDecision{})
	})
	if err != nil {
		return err
	}
	s.addRepresentations(1)
	return nil
}

// retireOnscreenTextOnMediaChange retires the onscreen_text representation
// of a document whose content changed in this run (SPEC §8.12.6). It runs
// also while the engine is off. A failure is a warning: the end-of-scan sweep
// tries again.
func (s *Service) retireOnscreenTextOnMediaChange(ctx context.Context, doc model.Document) {
	if !s.contentChangedThisDoc || s.archiveMemberThisDoc {
		return
	}
	if err := s.retireOnscreenText(ctx, doc.RelPath, "its media changed"); err != nil {
		s.getLogger().Printf("warning: retire the on-screen text of %s: %v", doc.RelPath, err)
	}
}

// retireStaleOnscreenText applies the media change rule of SPEC §8.12.6 to
// every active onscreen_text representation: one whose recorded content_hash
// differs from the document's current content_hash describes content that is
// gone. A document whose done marker is withheld waits.
func (s *Service) retireStaleOnscreenText(ctx context.Context) {
	sweeper, ok := s.store.(captionSweepStore)
	if !ok {
		return
	}
	rows, err := sweeper.ActiveRepresentationsOfType(ctx, RepTypeOnscreenText)
	if err != nil {
		if ctx.Err() == nil {
			s.getLogger().Printf("warning: list onscreen_text representations: %v", err)
		}
		return
	}
	for _, row := range rows {
		if row.ContentHash == "" || captionMetaContentHash(row.MetaJSON) == row.ContentHash {
			continue
		}
		if err := s.retireOnscreenText(ctx, row.RelPath, "its media changed"); err != nil && ctx.Err() == nil {
			s.getLogger().Printf("warning: retire the on-screen text of %s: %v", row.RelPath, err)
		}
	}
}

// retireOnscreenText soft-deletes the active onscreen_text representation of
// a document, with its chunks and the summaries derived from it (§8.6.7). A
// store without the optional list/retire capability, or a document with no
// onscreen_text representation, has nothing to retire.
func (s *Service) retireOnscreenText(ctx context.Context, relPath, reason string) error {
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
		if rep.RepType == RepTypeOnscreenText {
			ids = append(ids, rep.RepID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	ids = append(ids, summariesOfRepresentations(reps, ids)...)
	retired, err := retirer.SoftDeleteRepresentations(ctx, relPath, ids)
	if err != nil {
		return fmt.Errorf("retire onscreen_text: %w", err)
	}
	s.getLogger().Printf("on-screen text of %s retired (%d representation(s)): %s (SPEC §8.12.6)", relPath, retired, reason)
	return nil
}

// OnscreenSegmentsForTest exposes the build of SPEC §8.12.4 to §8.12.6 to the
// tests/ tree: the chunk segments and the rep_hash input built from a
// response body with no secret patterns.
func OnscreenSegmentsForTest(body []byte, list []shots.Shot, times []int, minScore, share float64) ([]ChunkSegment, string, error) {
	_, frames, err := onscreen.Parse(body, times, minScore)
	if err != nil {
		return nil, "", err
	}
	r := &onscreenRun{svc: &Service{}}
	segs, hashInput := r.segments(store.VideoShotState{}, onscreen.BuildChunks(frames, list, len(times), share))
	out := make([]ChunkSegment, 0, len(segs))
	for _, seg := range segs {
		out = append(out, ChunkSegment(seg))
	}
	return out, hashInput, nil
}
