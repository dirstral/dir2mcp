package ingest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/dirstral/dir2mcp/internal/avutil"
	"github.com/dirstral/dir2mcp/internal/captions"
	"github.com/dirstral/dir2mcp/internal/model"
	"github.com/dirstral/dir2mcp/internal/provider"
	"github.com/dirstral/dir2mcp/internal/providerfactory"
	"github.com/dirstral/dir2mcp/internal/secretmatch"
	"github.com/dirstral/dir2mcp/internal/shots"
	"github.com/dirstral/dir2mcp/internal/store"
)

// manifestErrCaptionsFailed (SPEC §14.4) records a failed shot caption on the
// run manifest. It is never the document's error.
const manifestErrCaptionsFailed = "CAPTIONS_FAILED"

// captionsSource is the meta_json source of a caption representation (§5.2).
const captionsSource = "captions"

// CaptionWorkers is how many vision requests the captions pass has in flight
// at once. The provider's capacity is the real limit, so it is a small fixed
// number.
const CaptionWorkers = 4

// captionFrameTimeout bounds the decode of one keyframe.
const captionFrameTimeout = 2 * time.Minute

// errCaptionsStopped marks a shot that was not requested because the caption
// step stopped for the run. It is not a failure of the shot.
var errCaptionsStopped = errors.New("the caption step stopped for this run")

// captionStore is the optional store capability the captions pass needs
// (SPEC §5.7, §5.8). A store without it (a test double) has no captions and
// the pass is a no-op.
type captionStore interface {
	VideoShotStates(ctx context.Context) ([]store.VideoShotState, error)
	Shots(ctx context.Context, docID int64) ([]shots.Shot, error)
	ShotCaptions(ctx context.Context, docID int64, contentHash, identityHash string) ([]store.ShotCaption, error)
	PutShotCaption(ctx context.Context, c store.ShotCaption) error
	ActiveRepresentationState(ctx context.Context, docID int64, repType string) (repHash, metaJSON string, found bool, err error)
}

// captionSweepStore is the optional store capability that lists the active
// caption representations, so the media change rule of SPEC §8.11.4 can be
// applied at the end of each scan.
type captionSweepStore interface {
	ActiveRepresentationsOfType(ctx context.Context, repType string) ([]store.ActiveRepresentationOfType, error)
}

// SetCaptionVision overrides the vision binding of shot captions (tests). A
// nil generator turns captions off for this service. The profile gives the
// vision part of the caption identity.
func (s *Service) SetCaptionVision(gen model.VisionGenerator, p provider.Profile) {
	s.captionsMu.Lock()
	defer s.captionsMu.Unlock()
	s.captionVision, s.captionProfile, s.captionsDone = gen, p, true
}

// resolveCaptionVision builds the vision binding once (SPEC §8.11.1). A
// binding that is valid but off, because its profile has no credential, gets
// one warning and captions no shots for the whole run.
func (s *Service) resolveCaptionVision() (model.VisionGenerator, provider.Profile) {
	s.captionsMu.Lock()
	defer s.captionsMu.Unlock()
	if s.captionsDone {
		return s.captionVision, s.captionProfile
	}
	s.captionsDone = true
	p, ok, err := s.cfg.Providers().ResolveVision()
	switch {
	case err != nil:
		s.getLogger().Printf("warning: media.captions.enabled but the vision binding is not usable: %v; no shots are captioned (SPEC §8.11.1)", err)
	case !ok:
		s.getLogger().Printf("warning: media.captions.enabled but the model.vision provider has no credential; no shots are captioned in this run (SPEC §8.11.1)")
	default:
		gen, buildErr := providerfactory.Vision(p)
		if buildErr != nil {
			s.getLogger().Printf("warning: media.captions.enabled but the vision client cannot be built: %v; no shots are captioned (SPEC §8.11.1)", buildErr)
			break
		}
		s.captionVision, s.captionProfile = gen, p
	}
	return s.captionVision, s.captionProfile
}

// runCaptionsPassLogged runs the captions pass at the end of a scan. It is
// never fatal: a caption failure must not fail the scan that indexed the
// corpus. Only a cancelled context stops it early.
func (s *Service) runCaptionsPassLogged(ctx context.Context) {
	if err := s.runCaptionsPass(ctx); err != nil && ctx.Err() == nil {
		s.getLogger().Printf("warning: shot captions pass: %v", err)
	}
}

// runCaptionsPass captions the shots of every video with a current shot set
// (SPEC §8.11.2). Captioning is its own step: it reads only the shots and the
// stored answers, and it never causes the other representations of a
// document to be derived again.
func (s *Service) runCaptionsPass(ctx context.Context) error {
	// The media change rule applies also while captions are off (§8.11.5).
	s.retireStaleCaptions(ctx)
	if !s.cfg.CaptionsEnabled || s.repGen == nil {
		return nil
	}
	st, ok := s.store.(captionStore)
	if !ok {
		return nil
	}
	gen, profile := s.resolveCaptionVision()
	if gen == nil {
		return nil
	}
	run, err := s.newCaptionRun(st, gen, profile)
	if err != nil {
		return err
	}
	states, err := st.VideoShotStates(ctx)
	if err != nil {
		return fmt.Errorf("list video shot states: %w", err)
	}
	for _, state := range states {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !CaptionShotSetCurrent(state) {
			continue
		}
		if err := run.captionVideo(ctx, state); err != nil && ctx.Err() == nil {
			s.getLogger().Printf("warning: captions of %s: %s", state.RelPath, RedactSecretsInMessage(err.Error(), run.secrets))
		}
	}
	return ctx.Err()
}

// CaptionShotSetCurrent reports whether a video has a current shot set for
// captions (SPEC §8.11.2): a stored set whose content_hash equals the
// document's current content_hash. Earlier shots of changed media are not
// current. A document whose done marker is withheld waits.
func CaptionShotSetCurrent(state store.VideoShotState) bool {
	return state.ContentHash != "" && state.HasSet && state.SetContentHash == state.ContentHash
}

// captionRun is the state of one captions pass: the configuration it plans
// with and the stop rule of SPEC §8.11.6.
type captionRun struct {
	svc       *Service
	st        captionStore
	gen       model.VisionGenerator
	profile   provider.Profile
	identity  captions.Identity
	idHash    string
	prompt    string
	height    int
	maxImages int
	gapMS     int
	secrets   *secretmatch.Matcher
	frame     func(ctx context.Context, path string, atMS, height int) ([]byte, error)
	rule      captions.StopRule
}

// newCaptionRun resolves the caption identity of this pass (SPEC §8.11.5).
func (s *Service) newCaptionRun(st captionStore, gen model.VisionGenerator, profile provider.Profile) (*captionRun, error) {
	// Failure messages and answers pass the secret patterns before they reach
	// the log, the run manifest or the store.
	secrets, err := compileSecretMatcher(s.cfg)
	if err != nil {
		return nil, fmt.Errorf("compile secret patterns: %w", err)
	}
	prompt := captions.EffectivePrompt(s.cfg.CaptionsPrompt)
	height := max(s.cfg.CaptionsImageHeight, 1)
	maxImages := min(max(s.cfg.CaptionsMaxImages, 1), model.MaxVisionImages)
	identity := captions.NewIdentity(profile, prompt, height, maxImages, s.cfg.ShotsMaxKeyframeGapS)
	frame := s.CaptionFrameFunc
	if frame == nil {
		frame = avutil.ExtractFrameJPEG
	}
	return &captionRun{
		svc: s, st: st, gen: gen, profile: profile,
		identity: identity, idHash: identity.Hash(),
		prompt: prompt, height: height, maxImages: maxImages,
		gapMS:   int(math.Round(s.cfg.ShotsMaxKeyframeGapS * 1000)),
		secrets: secrets, frame: frame,
	}, nil
}

// shotKey identifies a shot by its time range, the key of a stored answer.
type shotKey struct{ startMS, endMS int }

// captionVideo requests the shots of one video that have no stored answer
// under the current identity, then writes the representation when every
// current shot has one (SPEC §8.11.4, §8.11.5).
func (r *captionRun) captionVideo(ctx context.Context, state store.VideoShotState) error {
	list, err := r.st.Shots(ctx, state.DocID)
	if err != nil {
		return fmt.Errorf("read shots: %w", err)
	}
	stored, err := r.st.ShotCaptions(ctx, state.DocID, state.ContentHash, r.idHash)
	if err != nil {
		return fmt.Errorf("read stored captions: %w", err)
	}
	answers := make(map[shotKey]string, len(stored))
	for _, c := range stored {
		answers[shotKey{c.StartMS, c.EndMS}] = c.Answer
	}
	if missing := missingCaptionShots(list, answers); len(missing) > 0 && !r.isStopped() {
		r.requestMissing(ctx, state, missing, answers)
	}
	if ctx.Err() != nil || len(missingCaptionShots(list, answers)) > 0 {
		// Until every shot has an answer, the earlier representation stays:
		// a video never shows captions of two identities at once.
		return nil
	}
	return r.svc.writeCaptionRepresentation(ctx, r, state, list, answers)
}

// missingCaptionShots returns the shots with no stored answer, in shot order.
func missingCaptionShots(list []shots.Shot, answers map[shotKey]string) []shots.Shot {
	var out []shots.Shot
	for _, sh := range list {
		if _, ok := answers[shotKey{sh.StartMS, sh.EndMS}]; !ok {
			out = append(out, sh)
		}
	}
	return out
}

// requestMissing localizes the media once and requests the missing shots in a
// bounded pool. The answers are stored on this goroutine: one writer, no
// concurrent SQLite transactions.
func (r *captionRun) requestMissing(ctx context.Context, state store.VideoShotState, missing []shots.Shot, answers map[shotKey]string) {
	localPath, cleanup, err := r.svc.corpusFS().Localize(ctx, state.RelPath)
	if err != nil {
		if ctx.Err() == nil {
			r.recordFailure(state, missing[0], fmt.Errorf("localize the media for %d shot(s): %w", len(missing), err))
		}
		return
	}
	defer cleanup()
	absPath, err := filepath.Abs(localPath)
	if err != nil {
		r.recordFailure(state, missing[0], fmt.Errorf("resolve the media path: %w", err))
		return
	}
	for o := range r.requestParallel(ctx, absPath, missing) {
		r.settle(ctx, state, o, answers)
	}
}

// captionOutcome is the result of one shot, carried from a worker to the
// single writer.
type captionOutcome struct {
	shot   shots.Shot
	answer string
	err    error
}

// requestParallel captions the shots with CaptionWorkers workers and streams
// the outcomes. A cancelled context or a stopped step keeps the workers from
// sending a new request; the channel closes when every started request has
// returned.
func (r *captionRun) requestParallel(ctx context.Context, absPath string, list []shots.Shot) <-chan captionOutcome {
	jobs := make(chan shots.Shot)
	out := make(chan captionOutcome)
	var wg sync.WaitGroup
	for range CaptionWorkers {
		wg.Go(func() {
			for sh := range jobs {
				if ctx.Err() != nil || r.isStopped() {
					out <- captionOutcome{shot: sh, err: errCaptionsStopped}
					continue
				}
				answer, err := r.captionShot(ctx, absPath, sh)
				r.observe(ctx, err)
				out <- captionOutcome{shot: sh, answer: answer, err: err}
			}
		})
	}
	go func() {
		defer close(jobs)
		for _, sh := range list {
			select {
			case jobs <- sh:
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

// captionShot decodes the selected keyframes of one shot and sends one vision
// request with the images and the prompt, unchanged (SPEC §8.11.3).
func (r *captionRun) captionShot(ctx context.Context, absPath string, sh shots.Shot) (string, error) {
	times := captions.SelectKeyframes(shots.Keyframes(sh, r.gapMS), r.maxImages)
	if len(times) == 0 {
		return "", fmt.Errorf("the shot has no keyframe")
	}
	images := make([]model.Image, 0, len(times))
	for _, t := range times {
		data, err := r.decodeFrame(ctx, absPath, t)
		if err != nil {
			return "", fmt.Errorf("decode the frame at %d ms: %w", t, err)
		}
		images = append(images, model.Image{MIME: "image/jpeg", Data: data})
	}
	// An image over the request bound fails the shot; the request is never
	// sent (SPEC §8.1.10).
	if err := model.ValidateVisionRequest(r.prompt, images); err != nil {
		return "", err
	}
	// The decode can take a while. Another worker can stop the step in that
	// time (a 401), or the daemon can stop: then no request is sent.
	if ctx.Err() != nil || r.isStopped() {
		return "", errCaptionsStopped
	}
	answer, err := r.gen.GenerateWithImages(ctx, r.prompt, images)
	if err != nil {
		return "", fmt.Errorf("vision request: %w", err)
	}
	return answer, nil
}

// decodeFrame decodes one keyframe under its own bound.
func (r *captionRun) decodeFrame(ctx context.Context, absPath string, atMS int) ([]byte, error) {
	frameCtx, cancel := context.WithTimeout(ctx, captionFrameTimeout)
	defer cancel()
	return r.frame(frameCtx, absPath, atMS, r.height)
}

// isStopped reports whether the caption step stopped for this run.
func (r *captionRun) isStopped() bool {
	return r.rule.Stopped()
}

// observe applies the stop rule to the result of one request and logs the
// cause once when the rule stops the step. A result after the daemon's own
// context ended says nothing about the provider.
func (r *captionRun) observe(ctx context.Context, err error) {
	if ctx.Err() != nil {
		return
	}
	if cause := r.rule.Observe(err); cause != nil {
		r.svc.getLogger().Printf("warning: shot captions stopped for the rest of this run: %s; the next scan requests the remaining shots (SPEC §8.11.6)",
			RedactSecretsInMessage(cause.Error(), r.secrets))
	}
}

// settle stores one outcome. A failure is soft (SPEC §8.11.6): a warning, the
// run's error count and a CAPTIONS_FAILED manifest record, and nothing is
// stored, so the next scan requests the shot again.
func (r *captionRun) settle(ctx context.Context, state store.VideoShotState, o captionOutcome, answers map[shotKey]string) {
	if errors.Is(o.err, errCaptionsStopped) {
		return
	}
	if o.err != nil {
		if ctx.Err() == nil {
			r.recordFailure(state, o.shot, o.err)
		}
		return
	}
	answer := o.answer
	// Captions are derived text: the answer is screened in full before it is
	// stored (SPEC §8.11.4), both as written and as decoded, because a JSON
	// escape can hide a secret from the raw text. A match stores an empty
	// answer, so the shot is not requested again, and the log never names the
	// match.
	if r.secrets.MatchString(answer) || answerHasSecret(answer, r.secrets) {
		r.svc.getLogger().Printf("warning: the caption of %s at shot %d ms matched a secret pattern; an empty answer is stored (SPEC §8.11.4)",
			state.RelPath, o.shot.StartMS)
		answer = ""
	}
	err := r.st.PutShotCaption(ctx, store.ShotCaption{
		DocID: state.DocID, StartMS: o.shot.StartMS, EndMS: o.shot.EndMS,
		ContentHash: state.ContentHash, IdentityHash: r.idHash,
		Answer: answer, CreatedUnix: time.Now().Unix(),
	})
	if err != nil {
		if ctx.Err() == nil {
			r.recordFailure(state, o.shot, fmt.Errorf("store the answer: %w", err))
		}
		return
	}
	answers[shotKey{o.shot.StartMS, o.shot.EndMS}] = answer
}

// recordFailure applies the soft-failure rules of SPEC §8.11.6 to one shot.
func (r *captionRun) recordFailure(state store.VideoShotState, sh shots.Shot, cause error) {
	message := RedactSecretsInMessage(cause.Error(), r.secrets)
	r.svc.getLogger().Printf("warning: the caption of %s at shot %d-%d ms failed: %s; the next scan requests it again (SPEC §8.11.6)",
		state.RelPath, sh.StartMS, sh.EndMS, message)
	r.svc.addErrors(1)
	r.svc.batch.recordStepFailure(state.RelPath, "captions", manifestErrCaptionsFailed, message)
}

// captionMeta is the meta_json of a caption representation (SPEC §5.2).
type captionMeta struct {
	Source          string  `json:"source"`
	Provider        string  `json:"provider"`
	BaseURL         string  `json:"base_url"`
	Model           string  `json:"model"`
	PromptSHA256    string  `json:"prompt_sha256"`
	ImageHeight     int     `json:"image_height"`
	MaxImages       int     `json:"max_images"`
	MaxKeyframeGapS float64 `json:"max_keyframe_gap_s"`
	ContentHash     string  `json:"content_hash"`
	Shots           int     `json:"shots"`
	Captioned       int     `json:"captioned"`
}

// writeCaptionRepresentation builds the caption representation of a video
// from its stored answers (SPEC §8.11.4). It writes the representation only
// when it differs from the active one. When no answer gives a chunk it writes
// nothing and retires an earlier caption representation.
func (s *Service) writeCaptionRepresentation(ctx context.Context, r *captionRun, state store.VideoShotState, list []shots.Shot, answers map[shotKey]string) error {
	segments, hashInput, withheld := captionSegments(list, answers, r.secrets)
	if withheld > 0 {
		s.getLogger().Printf("warning: %d caption(s) of %s matched a secret pattern and are left out (SPEC §8.11.4)", withheld, state.RelPath)
	}
	if len(segments) == 0 {
		return s.retireCaptions(ctx, state.RelPath, "no shot of the video gave a caption")
	}
	meta, err := json.Marshal(captionMeta{
		Source:          captionsSource,
		Provider:        strings.TrimSpace(r.profile.Name),
		BaseURL:         provider.NormalizeEmbedBaseURL(r.profile),
		Model:           strings.TrimSpace(r.profile.VisionModel),
		PromptSHA256:    r.identity.PromptSHA256,
		ImageHeight:     r.identity.ImageHeight,
		MaxImages:       r.identity.MaxImages,
		MaxKeyframeGapS: r.identity.MaxKeyframeGapS,
		ContentHash:     state.ContentHash,
		Shots:           len(list),
		Captioned:       len(segments),
	})
	if err != nil {
		return fmt.Errorf("marshal caption meta: %w", err)
	}
	repHash := computeRepHash([]byte(hashInput))
	prevHash, prevMeta, found, err := r.st.ActiveRepresentationState(ctx, state.DocID, RepTypeCaption)
	if err != nil {
		return fmt.Errorf("read the caption representation: %w", err)
	}
	if found && prevHash == repHash && prevMeta == string(meta) {
		return nil
	}
	rep := model.Representation{
		DocID:       state.DocID,
		RepType:     RepTypeCaption,
		RepHash:     repHash,
		MetaJSON:    string(meta),
		CreatedUnix: time.Now().Unix(),
	}
	// The representation and its chunks are written in one transaction, so a
	// change of identity replaces the captions of a video in one step.
	err = s.repGen.store.WithTx(ctx, func(tx model.RepresentationStore) error {
		repID, upsertErr := tx.UpsertRepresentation(ctx, rep)
		if upsertErr != nil {
			return fmt.Errorf("upsert caption representation: %w", upsertErr)
		}
		return s.repGen.upsertChunksForRepresentationWithStore(ctx, tx, repID, "text", segments, quarantineDecision{})
	})
	if err != nil {
		return err
	}
	s.addRepresentations(1)
	return nil
}

// captionSegments builds one chunk segment for each shot whose answer gives a
// caption, in shot order, and the rep_hash input: the time range, the text,
// the entities and the attributes of each chunk, every token length-prefixed
// so field boundaries stay (SPEC §8.11.4, the rules of §8.9.4).
//
// Every answer is screened again here, decoded, against the active secret
// patterns: a stored answer can predate a broader policy, and nothing that
// matches becomes chunk text. withheld counts the captions left out.
func captionSegments(list []shots.Shot, answers map[shotKey]string, secrets *secretmatch.Matcher) (segments []chunkSegment, hash string, withheld int) {
	var hashInput strings.Builder
	for _, sh := range list {
		answer := answers[shotKey{sh.StartMS, sh.EndMS}]
		c, ok := captions.ParseAnswer(answer)
		if !ok {
			continue
		}
		if secrets != nil && (secrets.MatchString(answer) || captionHasSecret(c, secrets)) {
			withheld++
			continue
		}
		entities := model.NormalizeEntityIDs(c.Entities)
		attrs := model.NormalizeAttributes(c.Attributes)
		segments = append(segments, chunkSegment{
			Text: c.Text,
			Span: model.Span{
				Kind: "time", StartMS: sh.StartMS, EndMS: sh.EndMS,
				Entities: entities, Attributes: attrs,
				Derivation: model.DerivationGenerated,
			},
		})
		writeCaptionHashLine(&hashInput, sh, c.Text, entities, attrs)
	}
	return segments, hashInput.String(), withheld
}

// answerHasSecret reports whether the decoded caption of an answer (its text,
// entities, attribute keys and values) matches a secret pattern.
func answerHasSecret(answer string, secrets *secretmatch.Matcher) bool {
	c, ok := captions.ParseAnswer(answer)
	return ok && captionHasSecret(c, secrets)
}

// captionHasSecret reports whether a parsed caption holds text that matches
// a secret pattern: a JSON escape in the answer is decoded by then.
func captionHasSecret(c captions.Caption, secrets *secretmatch.Matcher) bool {
	if secrets == nil {
		return false
	}
	if secrets.MatchString(c.Text) {
		return true
	}
	for _, e := range c.Entities {
		if secrets.MatchString(e) {
			return true
		}
	}
	for k, v := range c.Attributes {
		if secrets.MatchString(k) || secrets.MatchString(v) {
			return true
		}
	}
	return false
}

// writeCaptionHashLine appends the canonical line of one caption chunk.
func writeCaptionHashLine(b *strings.Builder, sh shots.Shot, text string, entities []string, attrs map[string]string) {
	fmt.Fprintf(b, "%d|%d|T%d:%s|E%d", sh.StartMS, sh.EndMS, len(text), text, len(entities))
	for _, e := range entities {
		fmt.Fprintf(b, "|%d:%s", len(e), e)
	}
	keys := sortedAttributeKeys(attrs)
	fmt.Fprintf(b, "|A%d", len(keys))
	for _, k := range keys {
		fmt.Fprintf(b, "|%d:%s=%d:%s", len(k), k, len(attrs[k]), attrs[k])
	}
	b.WriteByte('\n')
}

// retireCaptionsOnMediaChange retires the caption representation of a
// document whose content changed in this run (SPEC §8.11.4). It runs also
// while captions are off. A failure is a warning: the end-of-scan sweep tries
// again.
func (s *Service) retireCaptionsOnMediaChange(ctx context.Context, doc model.Document) {
	if !s.contentChangedThisDoc || s.archiveMemberThisDoc {
		return
	}
	if err := s.retireCaptions(ctx, doc.RelPath, "its media changed"); err != nil {
		s.getLogger().Printf("warning: retire the captions of %s: %v", doc.RelPath, err)
	}
}

// retireStaleCaptions applies the media change rule of SPEC §8.11.4 to every
// active caption representation: one whose recorded content_hash differs from
// the document's current content_hash describes content that is gone. A
// document whose done marker is withheld waits.
func (s *Service) retireStaleCaptions(ctx context.Context) {
	sweeper, ok := s.store.(captionSweepStore)
	if !ok {
		return
	}
	rows, err := sweeper.ActiveRepresentationsOfType(ctx, RepTypeCaption)
	if err != nil {
		if ctx.Err() == nil {
			s.getLogger().Printf("warning: list caption representations: %v", err)
		}
		return
	}
	for _, row := range rows {
		if row.ContentHash == "" || captionMetaContentHash(row.MetaJSON) == row.ContentHash {
			continue
		}
		if err := s.retireCaptions(ctx, row.RelPath, "its media changed"); err != nil && ctx.Err() == nil {
			s.getLogger().Printf("warning: retire the captions of %s: %v", row.RelPath, err)
		}
	}
}

// captionMetaContentHash reads the content_hash a caption representation
// records. A meta_json that does not decode gives "".
func captionMetaContentHash(metaJSON string) string {
	var meta struct {
		ContentHash string `json:"content_hash"`
	}
	if json.Unmarshal([]byte(metaJSON), &meta) != nil {
		return ""
	}
	return meta.ContentHash
}

// retireCaptions soft-deletes the active caption representation of a
// document, with its chunks and the summaries derived from it (§8.6.7). A
// store without the optional list/retire capability, or a document with no
// caption representation, has nothing to retire.
func (s *Service) retireCaptions(ctx context.Context, relPath, reason string) error {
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
		if rep.RepType == RepTypeCaption {
			ids = append(ids, rep.RepID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	ids = append(ids, summariesOfRepresentations(reps, ids)...)
	retired, err := retirer.SoftDeleteRepresentations(ctx, relPath, ids)
	if err != nil {
		return fmt.Errorf("retire captions: %w", err)
	}
	s.getLogger().Printf("captions of %s retired (%d representation(s)): %s (SPEC §8.11.4)", relPath, retired, reason)
	return nil
}

// CaptionSegmentsForTest exposes captionSegments to the tests/ tree: the
// chunk segments and the rep_hash input built from stored answers.
func CaptionSegmentsForTest(list []shots.Shot, answers map[[2]int]string) ([]ChunkSegment, string) {
	m := make(map[shotKey]string, len(answers))
	for k, v := range answers {
		m[shotKey{k[0], k[1]}] = v
	}
	segs, hashInput, _ := captionSegments(list, m, nil)
	out := make([]ChunkSegment, 0, len(segs))
	for _, seg := range segs {
		out = append(out, ChunkSegment(seg))
	}
	return out, hashInput
}
