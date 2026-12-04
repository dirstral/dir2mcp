package ingest

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/dirstral/dir2mcp/internal/config"
	"github.com/dirstral/dir2mcp/internal/faces"
	"github.com/dirstral/dir2mcp/internal/model"
	"github.com/dirstral/dir2mcp/internal/secretmatch"
	"github.com/dirstral/dir2mcp/internal/shots"
	"github.com/dirstral/dir2mcp/internal/store"
)

// manifestErrFacesFailed (SPEC §14.4) records a failed face detection
// request on the run manifest. It is never the document's error.
const manifestErrFacesFailed = "FACES_FAILED"

// FacesWorkers is how many /faces requests the face detection pass has in
// flight at once: the same small fixed number as the other served per-video
// steps (OnscreenTextWorkers).
const FacesWorkers = 4

// facesStore is the optional store capability the face detection pass needs
// (SPEC §5.7, §5.11). A store without it (a test double) has no faces and
// the pass is a no-op.
type facesStore interface {
	VideoShotStates(ctx context.Context) ([]store.VideoShotState, error)
	Shots(ctx context.Context, docID int64) ([]shots.Shot, error)
	FacesState(ctx context.Context, docID int64) (store.FacesRow, bool, error)
	FacesResponse(ctx context.Context, docID int64) ([]byte, error)
	PutFaces(ctx context.Context, row store.FacesRow, response []byte, values []faces.ShotValues) (bool, error)
	RebuildShotFaces(ctx context.Context, docID, createdUnix int64, rulesJSON string, values []faces.ShotValues) (bool, error)
	MarkFacesFailed(ctx context.Context, docID int64, nowUnix int64) error
}

// facesMediaChangeStore is the store capability of the media change rule of
// SPEC §8.14.6. It applies also while the engine is off.
type facesMediaChangeStore interface {
	DeleteShotFaces(ctx context.Context, docID int64) (int64, error)
	DeleteStaleShotFaces(ctx context.Context) (int64, error)
}

// facesServe reports whether the face detection step is on.
func facesServe(cfg config.Config) bool {
	return strings.EqualFold(strings.TrimSpace(cfg.FacesEngine), faces.EngineServe)
}

// runFacesPassLogged runs the face detection pass at the end of a scan. It is
// never fatal: a failure must not fail the scan that indexed the corpus.
// Only a cancelled context stops it early.
func (s *Service) runFacesPassLogged(ctx context.Context, force bool) {
	if err := s.runFacesPass(ctx, force); err != nil && ctx.Err() == nil {
		s.getLogger().Printf("warning: face detection pass: %v", err)
	}
}

// runFacesPass finds the faces on the keyframes of every video with a
// current shot set (SPEC §8.14.2). It is its own step: it reads only the
// shots and the stored responses, writes only media_faces and
// media_shot_faces, and never causes a representation of a document to be
// derived again.
func (s *Service) runFacesPass(ctx context.Context, force bool) error {
	// The media change rule applies also while the engine is off (§8.14.6).
	s.deleteStaleShotFaces(ctx)
	if !facesServe(s.cfg) {
		return nil
	}
	st, ok := s.store.(facesStore)
	if !ok {
		return nil
	}
	run, err := s.newFacesRun(st, force)
	if err != nil {
		return err
	}
	states, err := st.VideoShotStates(ctx)
	if err != nil {
		return fmt.Errorf("list video shot states: %w", err)
	}
	var todo []facesJob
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
	// The requests run in a bounded pool. The store writes stay on this
	// goroutine: one writer, no concurrent SQLite transactions.
	detect := func(job facesJob) facesOutcome {
		resp, err := run.detect(ctx, job)
		return facesOutcome{job: job, resp: resp, err: err}
	}
	for o := range requestInParallel(ctx, FacesWorkers, todo, detect) {
		run.settle(ctx, o)
	}
	return ctx.Err()
}

// facesRun is the state of one face detection pass: the configuration it
// plans with.
type facesRun struct {
	svc     *Service
	st      facesStore
	client  *faces.Client
	secrets *secretmatch.Matcher
	gapMS   int
	height  int
	rules   faces.Rules
	force   bool
}

// newFacesRun resolves the configuration of this pass.
func (s *Service) newFacesRun(st facesStore, force bool) (*facesRun, error) {
	// Failure messages pass the secret patterns before they reach the log or
	// the run manifest.
	secrets, err := compileSecretMatcher(s.cfg)
	if err != nil {
		return nil, fmt.Errorf("compile secret patterns: %w", err)
	}
	return &facesRun{
		svc: s, st: st, client: faces.NewClient(s.cfg.FacesBaseURL), secrets: secrets,
		gapMS: faces.GapMS(s.cfg.ShotsMaxKeyframeGapS), height: s.cfg.FacesImageHeight,
		rules: faces.Rules{
			MinScore: s.cfg.FacesMinScore, MinFacePX: s.cfg.FacesMinFacePX,
			MaxFacesPerFrame: s.cfg.FacesMaxFacesPerFrame,
		},
		force: force,
	}, nil
}

// facesJob is the plan for one video: its shots, its keyframe times, the
// request hash of the current shots and configuration, and its stored row.
type facesJob struct {
	state   store.VideoShotState
	list    []shots.Shot
	times   []int
	reqHash string
	row     store.FacesRow
	found   bool
	request bool
}

// plan reads the shots and the stored row of a video and decides whether to
// request it (SPEC §8.14.6).
func (r *facesRun) plan(ctx context.Context, state store.VideoShotState) (facesJob, error) {
	list, err := r.st.Shots(ctx, state.DocID)
	if err != nil {
		return facesJob{}, fmt.Errorf("read shots: %w", err)
	}
	row, found, err := r.st.FacesState(ctx, state.DocID)
	if err != nil {
		return facesJob{}, fmt.Errorf("read the stored response: %w", err)
	}
	times := faces.KeyframeTimes(list, r.gapMS)
	job := facesJob{
		state: state, list: list, times: times,
		reqHash: faces.RequestHash(r.height, list, times), row: row, found: found,
	}
	job.request = len(list) > 0 && NeedsFacesRequest(row, found, state.ContentHash, job.reqHash, r.force)
	return job, nil
}

// NeedsFacesRequest applies the request rules of SPEC §8.14.6: the daemon
// requests a video when it has no stored response, when the stored
// content_hash or request hash differs from the current one, when the last
// request failed, or when the scan is a forced reindex.
func NeedsFacesRequest(row store.FacesRow, found bool, contentHash, requestHash string, force bool) bool {
	return force || !found || !row.HasResponse || row.FailedUnix != 0 ||
		row.ContentHash != contentHash || row.RequestHash != requestHash
}

// storedCurrent reports whether the stored response of a job was read from
// the current content with the current request.
func (j facesJob) storedCurrent() bool {
	return j.found && j.row.HasResponse && j.row.ContentHash == j.state.ContentHash && j.row.RequestHash == j.reqHash
}

// warn logs a soft problem of one video that is not a request failure (a
// store read, a rebuild). The message passes the secret patterns.
func (r *facesRun) warn(ctx context.Context, state store.VideoShotState, err error) {
	if err == nil || ctx.Err() != nil {
		return
	}
	r.svc.getLogger().Printf("warning: faces of %s: %s", state.RelPath, RedactSecretsInMessage(err.Error(), r.secrets))
}

// facesOutcome is the result of one request, carried from a worker to the
// single writer.
type facesOutcome struct {
	job  facesJob
	resp faces.Response
	err  error
}

// detect localizes the media and sends one request for the video under the
// bound of SPEC §8.14.3.
func (r *facesRun) detect(ctx context.Context, job facesJob) (faces.Response, error) {
	localPath, cleanup, err := r.svc.corpusFS().Localize(ctx, job.state.RelPath)
	if err != nil {
		return faces.Response{}, fmt.Errorf("localize: %w", err)
	}
	defer cleanup()
	absPath, err := filepath.Abs(localPath)
	if err != nil {
		return faces.Response{}, fmt.Errorf("resolve media path: %w", err)
	}
	// An unknown duration leaves the floor alone (§8.14.3).
	duration := r.svc.recognizeMediaDuration(ctx, absPath)
	callCtx, cancel := context.WithTimeout(ctx, recognizeCallTimeout(
		r.svc.cfg.FacesTimeout, r.svc.cfg.FacesTimeoutPerMediaSecond, duration))
	defer cancel()
	return r.client.Detect(callCtx, absPath, job.times, r.height)
}

// values builds the per-shot values of a job from a stored normalized
// response, with the parse rules of SPEC §8.14.4 applied again (§8.14.6).
func (r *facesRun) values(job facesJob, stored []byte) ([]faces.ShotValues, error) {
	resp, err := faces.Normalize(stored, job.times)
	if err != nil {
		return nil, fmt.Errorf("parse the stored response: %w", err)
	}
	return faces.Values(job.list, r.gapMS, faces.Keep(resp, r.rules)), nil
}

// settle stores one outcome. A success writes the normalized response, its
// rules_json and all per-shot rows of the video in one transaction (SPEC
// §8.14.6). A failure is soft (§8.14.7): the stored response and the
// per-shot rows stay, and the next scan requests the video again.
func (r *facesRun) settle(ctx context.Context, o facesOutcome) {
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
	stored, err := o.resp.JSON()
	if err != nil {
		r.recordFailure(ctx, job.state, fmt.Errorf("encode the response: %w", err))
		return
	}
	values, err := r.values(job, stored)
	if err != nil {
		r.recordFailure(ctx, job.state, err)
		return
	}
	row := store.FacesRow{
		DocID: job.state.DocID, ContentHash: job.state.ContentHash, RequestHash: job.reqHash,
		EngineJSON: o.resp.Engine.JSON(), RulesJSON: r.rules.JSON(), CreatedUnix: time.Now().Unix(),
	}
	// A document that a delete tombstoned during the request, or whose content
	// changed during it, gets no row: the write is guarded by the active
	// document and its current content hash, and the next scan requests the
	// changed content.
	if _, err := r.st.PutFaces(ctx, row, stored, values); err != nil && ctx.Err() == nil {
		r.recordFailure(ctx, job.state, fmt.Errorf("store the response: %w", err))
	}
}

// recordFailure applies the soft-failure rules of SPEC §8.14.7.
func (r *facesRun) recordFailure(ctx context.Context, state store.VideoShotState, cause error) {
	message := RedactSecretsInMessage(cause.Error(), r.secrets)
	r.svc.getLogger().Printf("warning: face detection request failed for %s: %s; its stored response and per-shot rows stay, and the next scan requests it again (SPEC §8.14.7)",
		state.RelPath, message)
	r.svc.addErrors(1)
	r.svc.batch.recordStepFailure(state.RelPath, "faces", manifestErrFacesFailed, message)
	if err := r.st.MarkFacesFailed(ctx, state.DocID, time.Now().Unix()); err != nil && ctx.Err() == nil {
		r.svc.getLogger().Printf("warning: record face detection failure for %s: %v", state.RelPath, err)
	}
}

// rebuildIfStale rebuilds the per-shot rows from a current stored response
// when the rows are absent or were built with other parse rules (SPEC
// §8.14.6). The rows and rules_json are written in one transaction. It reads
// no response when the rows are current.
func (r *facesRun) rebuildIfStale(ctx context.Context, job facesJob) error {
	if !job.storedCurrent() {
		return nil
	}
	rulesJSON := r.rules.JSON()
	if job.row.ShotRows > 0 && job.row.RulesJSON == rulesJSON {
		return nil
	}
	stored, err := r.st.FacesResponse(ctx, job.state.DocID)
	if err != nil {
		return fmt.Errorf("read the stored response: %w", err)
	}
	values, err := r.values(job, stored)
	if err != nil {
		return err
	}
	if _, err := r.st.RebuildShotFaces(ctx, job.state.DocID, job.row.CreatedUnix, rulesJSON, values); err != nil {
		return fmt.Errorf("rebuild the per-shot faces: %w", err)
	}
	return nil
}

// deleteShotFacesOnMediaChange deletes the per-shot rows of a document whose
// content changed in this run (SPEC §8.14.6). It runs also while the engine
// is off. A failure is a warning: the end-of-scan sweep tries again.
func (s *Service) deleteShotFacesOnMediaChange(ctx context.Context, doc model.Document) {
	if !s.contentChangedThisDoc || s.archiveMemberThisDoc {
		return
	}
	st, ok := s.store.(facesMediaChangeStore)
	if !ok {
		return
	}
	n, err := st.DeleteShotFaces(ctx, doc.DocID)
	if err != nil {
		if ctx.Err() == nil {
			s.getLogger().Printf("warning: delete the per-shot faces of %s: %v", doc.RelPath, err)
		}
		return
	}
	if n > 0 {
		s.getLogger().Printf("per-shot faces of %s deleted (%d row(s)): its media changed (SPEC §8.14.6)", doc.RelPath, n)
	}
}

// deleteStaleShotFaces applies the media change rule of SPEC §8.14.6 to
// every video: the per-shot rows of a document whose current content_hash
// differs from the content_hash of its stored response describe content that
// is gone.
func (s *Service) deleteStaleShotFaces(ctx context.Context) {
	st, ok := s.store.(facesMediaChangeStore)
	if !ok {
		return
	}
	n, err := st.DeleteStaleShotFaces(ctx)
	if err != nil {
		if ctx.Err() == nil {
			s.getLogger().Printf("warning: delete the per-shot faces of changed media: %v", err)
		}
		return
	}
	if n > 0 {
		s.getLogger().Printf("per-shot faces of changed media deleted (%d row(s)) (SPEC §8.14.6)", n)
	}
}
