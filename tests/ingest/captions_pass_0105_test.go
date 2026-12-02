package tests

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dirstral/dir2mcp/internal/captions"
	"github.com/dirstral/dir2mcp/internal/config"
	"github.com/dirstral/dir2mcp/internal/ingest"
	"github.com/dirstral/dir2mcp/internal/model"
	"github.com/dirstral/dir2mcp/internal/provider"
	"github.com/dirstral/dir2mcp/internal/shots"
	"github.com/dirstral/dir2mcp/internal/store"
	"github.com/dirstral/dir2mcp/tests/testutil"
)

// SPEC §8.11 (spec 0.105.0): shot captions. Captioning is its own step after
// shot detection. Each shot's answer is stored under the caption identity, so
// an answer is never requested twice, and the caption representation is
// written only when every current shot has an answer.

// fakeVision is a VisionGenerator with no network. answer decides each
// call's result from the call number (from 1) and the request.
type fakeVision struct {
	mu      sync.Mutex
	calls   int
	prompts []string
	images  []int
	answer  func(call int, images []model.Image) (string, error)
}

func (f *fakeVision) GenerateWithImages(_ context.Context, prompt string, images []model.Image) (string, error) {
	f.mu.Lock()
	f.calls++
	call := f.calls
	f.prompts = append(f.prompts, prompt)
	f.images = append(f.images, len(images))
	answer := f.answer
	f.mu.Unlock()
	if answer == nil {
		return fmt.Sprintf(`{"caption": "A shot from frame %s.", "shot_type": "wide", "people_count": 2, "entities": ["Alice Smith"]}`,
			strings.TrimPrefix(string(images[0].Data), "jpeg@")), nil
	}
	return answer(call, images)
}

func (f *fakeVision) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

var captionsProfile = provider.Profile{
	Name: "local-vl", Kind: provider.KindOpenAI, BaseURL: "http://127.0.0.1:8000/v1", VisionModel: "qwen-vl",
}

type captionsRig struct {
	root  string
	video string
	st    *store.SQLiteStore
	rec   *countingRecognizer
	det   *fakeShotDetector
	vis   *fakeVision
	logs  *syncBuffer
}

// newCaptionsRig indexes nothing yet: it writes one fake video whose shots
// the fake detector cuts at 4 s, so a 10 s video has two shots.
func newCaptionsRig(t *testing.T, cuts ...int) *captionsRig {
	t.Helper()
	root := testutil.TempDir(t)
	video := filepath.Join(root, "news.mp4")
	writeFile(t, video, "fake-video-bytes")
	if len(cuts) == 0 {
		cuts = []int{4000}
	}
	return &captionsRig{
		root: root, video: video, st: newShotsStore(t), rec: &countingRecognizer{},
		det: &fakeShotDetector{cuts: cuts}, vis: &fakeVision{}, logs: &syncBuffer{},
	}
}

type captionsOpts struct {
	disabled bool
	prompt   *string
	maxImg   int
	gapS     float64
	mutate   func(*config.Config)
}

func (r *captionsRig) service(t *testing.T, o captionsOpts) *ingest.Service {
	t.Helper()
	cfg := config.Default()
	cfg.RootDir = r.root
	cfg.StateDir = testutil.TempDir(t)
	cfg.RecognizeProvider = "serve"
	cfg.STTProvider = "off"
	cfg.CaptionsEnabled = !o.disabled
	cfg.CaptionsPrompt = o.prompt
	if o.maxImg > 0 {
		cfg.CaptionsMaxImages = o.maxImg
	}
	if o.gapS > 0 {
		cfg.ShotsMaxKeyframeGapS = o.gapS
	}
	if o.mutate != nil {
		o.mutate(&cfg)
	}
	svc := mustNewIngestService(t, cfg, r.st)
	svc.SetLogger(log.New(r.logs, "", 0))
	svc.SetRecognizer(r.rec)
	svc.ProbeDurationFunc = func(context.Context, string) (time.Duration, error) { return 10 * time.Second, nil }
	svc.SetShotDetector(r.det)
	svc.SetCaptionVision(r.vis, captionsProfile)
	svc.CaptionFrameFunc = func(_ context.Context, _ string, atMS, height int) ([]byte, error) {
		if height != cfg.CaptionsImageHeight {
			return nil, fmt.Errorf("frame height %d, want %d", height, cfg.CaptionsImageHeight)
		}
		return []byte(fmt.Sprintf("jpeg@%d", atMS)), nil
	}
	return svc
}

func (r *captionsRig) run(t *testing.T, svc *ingest.Service) {
	t.Helper()
	if err := svc.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
}

// changeVideo rewrites the video with new bytes and a new mtime, so the
// size/mtime fast path sees a change.
func (r *captionsRig) changeVideo(t *testing.T, body string) {
	t.Helper()
	writeFile(t, r.video, body)
	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(r.video, later, later); err != nil {
		t.Fatalf("chtimes: %v", err)
	}
}

// captionRep returns the active caption representation's meta, or false.
func (r *captionsRig) captionRep(t *testing.T) (map[string]any, bool) {
	t.Helper()
	reps, err := r.st.ActiveRepresentations(context.Background(), "news.mp4")
	if err != nil {
		t.Fatalf("ActiveRepresentations: %v", err)
	}
	for _, rep := range reps {
		if rep.RepType == ingest.RepTypeCaption {
			var meta map[string]any
			if err := json.Unmarshal([]byte(rep.MetaJSON), &meta); err != nil {
				t.Fatalf("caption meta_json: %v", err)
			}
			return meta, true
		}
	}
	return nil, false
}

// assertRepPrompt checks that the active caption representation was made
// with prompt.
func (r *captionsRig) assertRepPrompt(t *testing.T, prompt, why string) {
	t.Helper()
	meta, ok := r.captionRep(t)
	if !ok || meta["prompt_sha256"] != captions.PromptSHA256(prompt) {
		t.Fatalf("%s: %v", why, meta)
	}
}

// captionHits returns the caption chunks that BM25 finds for query.
func (r *captionsRig) captionHits(t *testing.T, query string) []model.SearchHit {
	t.Helper()
	hits, err := r.st.SearchBM25(context.Background(), query, 20, "")
	if err != nil {
		t.Fatalf("SearchBM25: %v", err)
	}
	var out []model.SearchHit
	for _, h := range hits {
		if h.RepType == ingest.RepTypeCaption {
			out = append(out, h)
		}
	}
	return out
}

func (r *captionsRig) storedAnswers(t *testing.T, prompt string, contentHash string) []store.ShotCaption {
	t.Helper()
	return r.storedAnswersOf(t, documentByPath(t, r.st, "news.mp4").DocID, prompt, contentHash)
}

func (r *captionsRig) storedAnswersOf(t *testing.T, docID int64, prompt string, contentHash string) []store.ShotCaption {
	t.Helper()
	id := captions.NewIdentity(captionsProfile, prompt, config.DefaultCaptionsImageHeight, 1, config.DefaultShotsMaxKeyframeGapS)
	got, err := r.st.ShotCaptions(context.Background(), docID, contentHash, id.Hash())
	if err != nil {
		t.Fatalf("ShotCaptions: %v", err)
	}
	return got
}

func TestCaptions0105_CaptionsEveryShotAndReusesAnswers(t *testing.T) {
	t.Parallel()
	r := newCaptionsRig(t)
	svc := r.service(t, captionsOpts{})
	r.run(t, svc)

	if got := r.vis.count(); got != 2 {
		t.Fatalf("vision calls = %d, want one per shot (2)", got)
	}
	for i, p := range r.vis.prompts {
		if p != captions.DefaultPrompt {
			t.Fatalf("request %d prompt = %q, want the default prompt unchanged", i, p)
		}
	}
	meta, ok := r.captionRep(t)
	if !ok {
		t.Fatal("no caption representation after every shot was captioned")
	}
	doc := documentByPath(t, r.st, "news.mp4")
	wantMeta := map[string]any{
		"source": "captions", "provider": "local-vl", "model": "qwen-vl",
		"base_url": "http://127.0.0.1:8000/v1", "prompt_sha256": captions.PromptSHA256(captions.DefaultPrompt),
		"image_height": float64(720), "max_images": float64(1), "max_keyframe_gap_s": float64(60),
		"content_hash": doc.ContentHash, "shots": float64(2), "captioned": float64(2),
	}
	if !reflect.DeepEqual(meta, wantMeta) {
		t.Fatalf("caption meta_json = %v, want %v", meta, wantMeta)
	}
	assertCaptionHits(t, r.captionHits(t, "shot frame"))

	// A second scan with nothing changed makes no request.
	r.run(t, svc)
	if got := r.vis.count(); got != 2 {
		t.Fatalf("vision calls after an unchanged scan = %d, want still 2", got)
	}
	if r.rec.calls != 1 {
		t.Fatalf("recognition calls = %d, want 1: captions must not reprocess the video", r.rec.calls)
	}
}

// assertCaptionHits checks the two caption chunks of the default rig: a
// generated time span with the answer's entities and attributes, no event and
// no sources, and the caption of the shot's middle keyframe.
func assertCaptionHits(t *testing.T, hits []model.SearchHit) {
	t.Helper()
	if len(hits) != 2 {
		t.Fatalf("caption hits = %d, want 2", len(hits))
	}
	// The middle keyframe of [0,4000) is 2000; of [4000,10000) is 7000. Each
	// hit must match one unused shot range, so a duplicate or a wrong range
	// fails.
	wantText := map[[2]int]string{
		{0, 4000}:     "A shot from frame 2000",
		{4000, 10000}: "A shot from frame 7000",
	}
	for _, h := range hits {
		sp := h.Span
		got := model.Span{Kind: sp.Kind, Derivation: sp.Derivation, Event: sp.Event,
			Sources: sp.Sources, Entities: sp.Entities, Attributes: sp.Attributes}
		want := model.Span{Kind: "time", Derivation: model.DerivationGenerated,
			Entities: []string{"Alice Smith"}, Attributes: map[string]string{"shot_type": "wide", "people_count": "2"}}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("caption span = %+v, want %+v", got, want)
		}
		key := [2]int{sp.StartMS, sp.EndMS}
		text, ok := wantText[key]
		if !ok {
			t.Fatalf("hit [%d,%d) is not an expected shot, or it is a duplicate", sp.StartMS, sp.EndMS)
		}
		delete(wantText, key)
		if !strings.Contains(h.Snippet, text) {
			t.Fatalf("hit [%d,%d) snippet = %q, want %q", sp.StartMS, sp.EndMS, h.Snippet, text)
		}
	}
	if len(wantText) != 0 {
		t.Fatalf("no hit for the shots %v", wantText)
	}
}

func TestCaptions0105_MaxImagesSelectsKeyframes(t *testing.T) {
	t.Parallel()
	// A 1 s keyframe gap gives 4 keyframes to [0,4000) and 6 to [4000,10000).
	r := newCaptionsRig(t)
	svc := r.service(t, captionsOpts{maxImg: 3, gapS: 1})
	r.run(t, svc)
	if got := r.vis.count(); got != 2 {
		t.Fatalf("vision calls = %d, want 2", got)
	}
	for i, n := range r.vis.images {
		if n != 3 {
			t.Fatalf("request %d sent %d images, want max_images=3", i, n)
		}
	}
}

func TestCaptions0105_FailedShotIsRetriedAloneAndRepWaits(t *testing.T) {
	t.Parallel()
	r := newCaptionsRig(t)
	manifest := filepath.Join(testutil.TempDir(t), "run.jsonl")
	r.vis.answer = func(call int, images []model.Image) (string, error) {
		if string(images[0].Data) == "jpeg@7000" && call <= 2 {
			return "", &model.ProviderError{Code: "OPENAI_FAILED", Message: "upstream 502", StatusCode: 502}
		}
		return "A presenter at a desk.", nil
	}
	svc := r.service(t, captionsOpts{mutate: func(c *config.Config) { c.MediaBatchManifest = manifest }})
	r.run(t, svc)

	doc := documentByPath(t, r.st, "news.mp4")
	if doc.Status != "ok" || doc.ContentHash == "" {
		t.Fatalf("status=%q content_hash=%q: a caption failure must not fail the document", doc.Status, doc.ContentHash)
	}
	if _, ok := r.captionRep(t); ok {
		t.Fatal("a caption representation was written while a shot has no answer")
	}
	if got := r.storedAnswers(t, captions.DefaultPrompt, doc.ContentHash); len(got) != 1 || got[0].StartMS != 0 {
		t.Fatalf("stored answers = %+v, want only the shot that succeeded", got)
	}
	raw, err := os.ReadFile(manifest)
	if err != nil {
		t.Fatalf("read manifest: %v", err)
	}
	if !strings.Contains(string(raw), "CAPTIONS_FAILED") {
		t.Fatalf("the run manifest has no CAPTIONS_FAILED record:\n%s", raw)
	}
	logs := r.logs.String()
	if !strings.Contains(logs, "news.mp4 at shot 4000-10000 ms failed") {
		t.Fatalf("the warning must name the document and the shot:\n%s", logs)
	}

	r.run(t, svc)
	if got := r.vis.count(); got != 3 {
		t.Fatalf("vision calls = %d, want 3: only the failed shot is requested again", got)
	}
	if _, ok := r.captionRep(t); !ok {
		t.Fatal("no caption representation once every shot has an answer")
	}
	if r.rec.calls != 1 {
		t.Fatalf("recognition calls = %d, want 1", r.rec.calls)
	}
}

func TestCaptions0105_IdentityChangeReplacesInOneStep(t *testing.T) {
	t.Parallel()
	r := newCaptionsRig(t)
	r.run(t, r.service(t, captionsOpts{}))
	if r.vis.count() != 2 {
		t.Fatalf("vision calls = %d, want 2", r.vis.count())
	}

	// A new prompt is a new caption identity: every shot is requested again.
	// The second shot fails once, so the earlier representation must stay
	// until the new captions are complete.
	prompt := "Describe the shot in one sentence."
	var failOnce sync.Once
	r.vis.answer = func(_ int, images []model.Image) (string, error) {
		failed := false
		if string(images[0].Data) == "jpeg@7000" {
			failOnce.Do(func() { failed = true })
		}
		if failed {
			return "", &model.ProviderError{Code: "OPENAI_FAILED", Message: "upstream 500", StatusCode: 500}
		}
		return "New caption " + string(images[0].Data), nil
	}
	svc := r.service(t, captionsOpts{prompt: &prompt})
	r.run(t, svc)
	if r.vis.count() != 4 {
		t.Fatalf("vision calls = %d, want 4: a changed identity captions every shot again", r.vis.count())
	}
	r.assertRepPrompt(t, captions.DefaultPrompt, "the earlier representation must stay until the new captions are complete")
	if hits := r.captionHits(t, "New caption"); len(hits) != 0 {
		t.Fatalf("captions of two identities are mixed: %d new hits", len(hits))
	}

	r.run(t, svc)
	if r.vis.count() != 5 {
		t.Fatalf("vision calls = %d, want 5: only the failed shot", r.vis.count())
	}
	r.assertRepPrompt(t, prompt, "the representation was not replaced")
	if hits := r.captionHits(t, "shot frame"); len(hits) != 0 {
		t.Fatalf("old captions are still searchable: %d", len(hits))
	}
	if hits := r.captionHits(t, "New caption"); len(hits) != 2 {
		t.Fatalf("new caption hits = %d, want 2", len(hits))
	}

	// Back to the default prompt: its stored answers are still keyed, so no
	// request is sent and the representation is rebuilt from them.
	r.run(t, r.service(t, captionsOpts{}))
	if r.vis.count() != 5 {
		t.Fatalf("vision calls = %d, want 5: stored answers are reused", r.vis.count())
	}
	r.assertRepPrompt(t, captions.DefaultPrompt, "the representation was not rebuilt from the stored answers")
}

func TestCaptions0105_EmptyAnswersAreStoredAndRetireTheRep(t *testing.T) {
	t.Parallel()
	r := newCaptionsRig(t)
	r.run(t, r.service(t, captionsOpts{}))
	if _, ok := r.captionRep(t); !ok {
		t.Fatal("no caption representation")
	}

	// A new identity whose answers give no chunk: one empty, one structured
	// with an empty caption. The earlier representation is retired.
	prompt := "Only answer when a vehicle is visible."
	r.vis.answer = func(_ int, images []model.Image) (string, error) {
		if string(images[0].Data) == "jpeg@2000" {
			return "   ", nil
		}
		return `{"caption": "", "shot_type": "wide"}`, nil
	}
	svc := r.service(t, captionsOpts{prompt: &prompt})
	r.run(t, svc)
	if r.vis.count() != 4 {
		t.Fatalf("vision calls = %d, want 4", r.vis.count())
	}
	if _, ok := r.captionRep(t); ok {
		t.Fatal("the earlier caption representation must be retired when no answer gives a chunk")
	}
	r.run(t, svc)
	if r.vis.count() != 4 {
		t.Fatalf("vision calls = %d, want 4: an empty answer is a valid answer and is not requested again", r.vis.count())
	}
}

// A JSON escape (_ is "_") hides the secret from the raw answer; the
// decoded caption still matches, so the answer is stored empty.
func TestCaptions0105_SecretScreenDecodesEscapes(t *testing.T) {
	t.Parallel()
	r := newCaptionsRig(t)
	r.vis.answer = func(_ int, images []model.Image) (string, error) {
		if string(images[0].Data) == "jpeg@2000" {
			// Short and lowercase, so no default pattern catches the raw form.
			// The JSON escape is built here (a backslash, then u005f), so the
			// raw answer holds no underscore between zq, tok and the value.
			esc := `\` + "u005f"
			return `{"caption":"A terminal shows zq` + esc + `tok` + esc + `q9q9q9."}`, nil
		}
		return "A wide shot of a street.", nil
	}
	svc := r.service(t, captionsOpts{mutate: func(c *config.Config) {
		c.SecretPatterns = append(c.SecretPatterns, `zq_tok_[a-z0-9]{6}`)
	}})
	r.run(t, svc)
	doc := documentByPath(t, r.st, "news.mp4")
	answers := r.storedAnswers(t, captions.DefaultPrompt, doc.ContentHash)
	if len(answers) != 2 {
		t.Fatalf("stored answers = %+v, want 2", answers)
	}
	for _, a := range answers {
		if a.StartMS == 0 && a.Answer != "" {
			t.Fatalf("an escaped secret must be stored empty, got %q", a.Answer)
		}
	}
	if hits := r.captionHits(t, "terminal"); len(hits) != 0 {
		t.Fatalf("the escaped secret is searchable: %+v", hits)
	}
}

// An answer stored before a broader secret policy is screened again when the
// representation is built: it never becomes chunk text, and it is not
// requested again.
func TestCaptions0105_StoredAnswersMeetTheActivePolicy(t *testing.T) {
	t.Parallel()
	r := newCaptionsRig(t)
	r.vis.answer = func(_ int, images []model.Image) (string, error) {
		if string(images[0].Data) == "jpeg@2000" {
			return "A terminal shows tok_ABCDEF1234567890.", nil
		}
		return "A wide shot of a street.", nil
	}
	r.run(t, r.service(t, captionsOpts{}))
	if hits := r.captionHits(t, "terminal"); len(hits) != 1 {
		t.Fatalf("before the policy: terminal hits = %d, want 1", len(hits))
	}
	calls := r.vis.count()
	r.run(t, r.service(t, captionsOpts{mutate: func(c *config.Config) {
		c.SecretPatterns = append(c.SecretPatterns, `tok_[A-Z0-9]{16}`)
	}}))
	if hits := r.captionHits(t, "terminal"); len(hits) != 0 {
		t.Fatalf("after the policy: the stored caption is still searchable: %+v", hits)
	}
	if hits := r.captionHits(t, "street"); len(hits) != 1 {
		t.Fatalf("street hits = %d, want 1", len(hits))
	}
	if r.vis.count() != calls {
		t.Fatalf("vision calls = %d, want %d: stored answers are not requested again", r.vis.count(), calls)
	}
	if strings.Contains(r.logs.String(), "ABCDEF1234567890") {
		t.Fatalf("the log names the match:\n%s", r.logs.String())
	}
}

func TestCaptions0105_SecretScreen(t *testing.T) {
	t.Parallel()
	r := newCaptionsRig(t)
	r.vis.answer = func(_ int, images []model.Image) (string, error) {
		if string(images[0].Data) == "jpeg@2000" {
			return "A screen shows the key sk_live_CAPTIONLEAK1234567890 in a terminal.", nil
		}
		return "A wide shot of a street.", nil
	}
	svc := r.service(t, captionsOpts{mutate: func(c *config.Config) {
		c.SecretPatterns = append(c.SecretPatterns, `sk_live_[A-Z0-9]+`)
	}})
	r.run(t, svc)

	doc := documentByPath(t, r.st, "news.mp4")
	answers := r.storedAnswers(t, captions.DefaultPrompt, doc.ContentHash)
	if len(answers) != 2 {
		t.Fatalf("stored answers = %+v, want 2", answers)
	}
	for _, a := range answers {
		if strings.Contains(a.Answer, "CAPTIONLEAK") {
			t.Fatalf("a secret reached the store: %+v", a)
		}
		if a.StartMS == 0 && a.Answer != "" {
			t.Fatalf("a screened answer must be stored empty, got %q", a.Answer)
		}
	}
	if hits := r.captionHits(t, "terminal"); len(hits) != 0 {
		t.Fatalf("the screened caption is searchable: %+v", hits)
	}
	if hits := r.captionHits(t, "street"); len(hits) != 1 {
		t.Fatalf("street hits = %d, want 1", len(hits))
	}
	logs := r.logs.String()
	if strings.Contains(logs, "CAPTIONLEAK") {
		t.Fatalf("the log names the match:\n%s", logs)
	}
	if !strings.Contains(logs, "news.mp4 at shot 0 ms matched a secret pattern") {
		t.Fatalf("the warning must name the document and the shot:\n%s", logs)
	}
	if doc.Status != "ok" {
		t.Fatalf("status = %q, want ok: a screened caption does not withhold the document", doc.Status)
	}
	r.run(t, svc)
	if r.vis.count() != 2 {
		t.Fatalf("vision calls = %d, want 2: the screened shot is not requested again", r.vis.count())
	}
}

// TestCaptions0105_NoRequestAfterAnotherWorkerStopped: a worker that is
// still decoding frames when another worker gets a 401 must not send its
// request once the decode ends.
func TestCaptions0105_NoRequestAfterAnotherWorkerStopped(t *testing.T) {
	t.Parallel()
	r := newCaptionsRig(t)
	var sent sync.Map
	r.vis.answer = func(_ int, images []model.Image) (string, error) {
		sent.Store(string(images[0].Data), true)
		return "", &model.ProviderError{Code: "OPENAI_FAILED", Message: "invalid api key", StatusCode: 401}
	}
	svc := r.service(t, captionsOpts{})
	waitErr := make(chan error, 1)
	svc.CaptionFrameFunc = func(ctx context.Context, _ string, atMS, _ int) ([]byte, error) {
		if atMS == 7000 {
			// Hold the second shot's decode until the 401 of the first
			// shot stopped the step: the stop is logged after it is set.
			waitErr <- waitForLog(ctx, r.logs, "shot captions stopped for the rest of this run")
		}
		return []byte(fmt.Sprintf("jpeg@%d", atMS)), nil
	}
	r.run(t, svc)
	// When the second worker starts after the stop, it never decodes; that
	// is also a correct outcome.
	select {
	case err := <-waitErr:
		if err != nil {
			t.Fatalf("the 401 was never observed: %v\n%s", err, r.logs.String())
		}
	default:
	}
	if _, ok := sent.Load("jpeg@7000"); ok || r.vis.count() != 1 {
		t.Fatalf("vision calls = %d (second shot sent: %v), want only the first shot's request", r.vis.count(), ok)
	}
	if strings.Contains(r.logs.String(), "at shot 4000-10000 ms failed") {
		t.Fatalf("a shot that was not requested is reported as a failure:\n%s", r.logs.String())
	}
}

// waitForLog waits until logs holds want, or until ctx ends or 10 s pass.
func waitForLog(ctx context.Context, logs *syncBuffer, want string) error {
	deadline := time.Now().Add(10 * time.Second)
	for !strings.Contains(logs.String(), want) {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if time.Now().After(deadline) {
			return errors.New("timed out")
		}
		time.Sleep(5 * time.Millisecond)
	}
	return nil
}

func TestCaptions0105_UnauthorizedStopsAtOnce(t *testing.T) {
	t.Parallel()
	cuts := make([]int, 0, 19)
	for i := 1; i < 20; i++ {
		cuts = append(cuts, i*500)
	}
	r := newCaptionsRig(t, cuts...)
	r.vis.answer = func(int, []model.Image) (string, error) {
		return "", &model.ProviderError{Code: "OPENAI_FAILED", Message: "invalid api key", StatusCode: 401}
	}
	svc := r.service(t, captionsOpts{})
	r.run(t, svc)
	if got := r.vis.count(); got < 1 || got > ingest.CaptionWorkers {
		t.Fatalf("vision calls = %d, want at most the requests already in flight (%d)", got, ingest.CaptionWorkers)
	}
	if n := strings.Count(r.logs.String(), "shot captions stopped for the rest of this run"); n != 1 {
		t.Fatalf("the stop is logged %d times, want once:\n%s", n, r.logs.String())
	}
	doc := documentByPath(t, r.st, "news.mp4")
	if doc.Status != "ok" {
		t.Fatalf("status = %q, want ok", doc.Status)
	}

	// The next scan tries again: the stop holds for one run only.
	r.vis.answer = nil
	before := r.vis.count()
	r.run(t, svc)
	if got := r.vis.count() - before; got != 20 {
		t.Fatalf("vision calls in the next scan = %d, want 20", got)
	}
	if _, ok := r.captionRep(t); !ok {
		t.Fatal("no caption representation after the retry")
	}
}

var captionBadRequest = &model.ProviderError{Code: "OPENAI_FAILED", Message: "bad request", StatusCode: 400}

func TestCaptions0105_StopRuleStopsAtOnce(t *testing.T) {
	for _, err := range []error{
		&model.ProviderError{Code: "OPENAI_FAILED", StatusCode: 401},
		&model.ProviderError{Code: "GEMINI_FAILED", StatusCode: 403},
		fmt.Errorf("vision request: %w", &model.ProviderError{Code: "OPENAI_FAILED", StatusCode: 404}),
		&model.ProviderError{Code: "ANTHROPIC_AUTH", Message: "missing Anthropic API key"},
	} {
		var rule captions.StopRule
		if rule.Observe(err) == nil || !rule.Stopped() {
			t.Fatalf("%v must stop the step at once", err)
		}
		if rule.Observe(err) != nil {
			t.Fatal("a stopped rule reports its cause once")
		}
	}
}

// observeBadRequests feeds n 400 failures to the rule and fails the test when
// one of them stops the step.
func observeBadRequests(t *testing.T, rule *captions.StopRule, n int) {
	t.Helper()
	for i := 1; i <= n; i++ {
		if rule.Observe(captionBadRequest) != nil || rule.Stopped() {
			t.Fatalf("400 number %d stopped the step", i)
		}
	}
}

// specBadRequestStopAfter is the number of 400 failures in a row that SPEC
// §8.11.6 names. It is written here as a literal, not read from the code
// under test, so a change of the constant fails these tests.
const specBadRequestStopAfter = 10

func TestCaptions0105_StopRuleNeedsTenBadRequestsInARow(t *testing.T) {
	var rule captions.StopRule
	observeBadRequests(t, &rule, specBadRequestStopAfter-1)
	if rule.Observe(captionBadRequest) == nil || !rule.Stopped() {
		t.Fatal("the tenth 400 in a row must stop the step")
	}
}

func TestCaptions0105_StopRuleSuccessResetsTheCount(t *testing.T) {
	var rule captions.StopRule
	for range 3 {
		observeBadRequests(t, &rule, specBadRequestStopAfter-1)
		if rule.Observe(nil) != nil {
			t.Fatal("a success stopped the step")
		}
	}
	if rule.Stopped() {
		t.Fatal("nine 400s and a success, repeated, must not stop the step")
	}
}

func TestCaptions0105_StopRuleOtherErrorBreaksTheRow(t *testing.T) {
	var rule captions.StopRule
	observeBadRequests(t, &rule, specBadRequestStopAfter-1)
	if rule.Observe(&model.ProviderError{Code: "OPENAI_FAILED", StatusCode: 500}) != nil {
		t.Fatal("a 500 stopped the step")
	}
	observeBadRequests(t, &rule, 1)
	if rule.Stopped() {
		t.Fatal("a 500 between the 400s must break the row")
	}
}

func TestCaptions0105_StopRuleIgnoresFailuresBeforeTheRequest(t *testing.T) {
	var rule captions.StopRule
	observeBadRequests(t, &rule, specBadRequestStopAfter-1)
	if rule.Observe(errors.New("decode the frame at 2000 ms: ffmpeg failed")) != nil || rule.Stopped() {
		t.Fatal("a decode failure stopped the step")
	}
	if rule.Observe(captionBadRequest) == nil {
		t.Fatal("a decode failure must not break the row of 400s")
	}
}

func TestCaptions0105_StopRuleIgnoresErrorsWithNoStatus(t *testing.T) {
	var rule captions.StopRule
	observeBadRequests(t, &rule, specBadRequestStopAfter-1)
	// The adapter refused the request before it was sent, and a transport
	// error got no answer: neither is a provider answer.
	for _, err := range []error{
		&model.ProviderError{Code: "OPENAI_FAILED", Message: "vision image 0 is too large"},
		&model.ProviderError{Code: "OPENAI_FAILED", Message: "connection reset", Retryable: true},
	} {
		if rule.Observe(err) != nil || rule.Stopped() {
			t.Fatalf("%v stopped the step", err)
		}
	}
	if rule.Observe(captionBadRequest) == nil {
		t.Fatal("an error with no status must not break the row of 400s")
	}
	var auth captions.StopRule
	if auth.Observe(&model.ProviderError{Code: "GEMINI_AUTH", Message: "missing Gemini API key"}) == nil {
		t.Fatal("an auth error with no status must still stop the step at once")
	}
}

func TestCaptions0105_BadRequestsStopAfterTen(t *testing.T) {
	t.Parallel()
	// Twenty shots of 500 ms: the shortest shot that min_shot_s keeps.
	cuts := make([]int, 0, 19)
	for i := 1; i < 20; i++ {
		cuts = append(cuts, i*500)
	}
	r := newCaptionsRig(t, cuts...)
	r.vis.answer = func(int, []model.Image) (string, error) {
		return "", &model.ProviderError{Code: "OPENAI_FAILED", Message: "model does not read images", StatusCode: 400}
	}
	r.run(t, r.service(t, captionsOpts{}))
	got := r.vis.count()
	if got < specBadRequestStopAfter || got > specBadRequestStopAfter+ingest.CaptionWorkers-1 {
		t.Fatalf("vision calls = %d, want %d plus at most the requests in flight", got, specBadRequestStopAfter)
	}
	if !strings.Contains(r.logs.String(), "requests in a row failed with status 400") {
		t.Fatalf("the stop cause is not logged:\n%s", r.logs.String())
	}

	// A single 400 between successes is a failure of that shot alone.
	r2 := newCaptionsRig(t, cuts...)
	r2.vis.answer = func(call int, _ []model.Image) (string, error) {
		if call%2 == 0 {
			return "", &model.ProviderError{Code: "OPENAI_FAILED", Message: "too many tokens", StatusCode: 400}
		}
		return "A wide shot.", nil
	}
	r2.run(t, r2.service(t, captionsOpts{}))
	if got := r2.vis.count(); got != 20 {
		t.Fatalf("vision calls = %d, want 20: single 400s must not stop the step\n%s", got, r2.logs.String())
	}
}

func TestCaptions0105_MediaChangeRetiresAlsoWithCaptionsOff(t *testing.T) {
	t.Parallel()
	r := newCaptionsRig(t)
	r.run(t, r.service(t, captionsOpts{}))
	if _, ok := r.captionRep(t); !ok {
		t.Fatal("no caption representation")
	}
	oldHash := documentByPath(t, r.st, "news.mp4").ContentHash

	r.changeVideo(t, "fake-video-bytes-v2-changed")
	r.run(t, r.service(t, captionsOpts{disabled: true}))
	if _, ok := r.captionRep(t); ok {
		t.Fatal("a caption representation of changed media must be retired also while captions are off")
	}
	if hits := r.captionHits(t, "shot frame"); len(hits) != 0 {
		t.Fatalf("captions of gone content are searchable: %d", len(hits))
	}
	if got := r.storedAnswers(t, captions.DefaultPrompt, oldHash); len(got) != 2 {
		t.Fatalf("stored answers of the earlier content = %d, want 2 kept (unused)", len(got))
	}
	if r.vis.count() != 2 {
		t.Fatalf("vision calls = %d: captions off must not request", r.vis.count())
	}
}

func TestCaptions0105_EarlierShotsOfChangedMediaAreNotUsed(t *testing.T) {
	t.Parallel()
	r := newCaptionsRig(t)
	r.run(t, r.service(t, captionsOpts{}))
	if r.vis.count() != 2 {
		t.Fatalf("vision calls = %d, want 2", r.vis.count())
	}

	// The media changes and its shot detection fails: the earlier shots stay,
	// but they describe content that is gone, so they are not captioned.
	r.changeVideo(t, "fake-video-bytes-v2-changed")
	r.det.mu.Lock()
	r.det.fail = r.det.calls + 1
	r.det.mu.Unlock()
	svc := r.service(t, captionsOpts{})
	r.run(t, svc)
	if r.vis.count() != 2 {
		t.Fatalf("vision calls = %d, want 2: earlier shots of changed media are not current", r.vis.count())
	}
	if _, ok := r.captionRep(t); ok {
		t.Fatal("the caption representation of the earlier content must be retired")
	}

	// The next scan detects the new content and captions it.
	r.run(t, svc)
	if r.vis.count() != 4 {
		t.Fatalf("vision calls = %d, want 4 after a detection on the new content", r.vis.count())
	}
	meta, ok := r.captionRep(t)
	if !ok || meta["content_hash"] != documentByPath(t, r.st, "news.mp4").ContentHash {
		t.Fatalf("caption representation = %v, want one for the new content", meta)
	}
}

func TestCaptions0105_CaptionShotSetCurrent(t *testing.T) {
	current := store.VideoShotState{ContentHash: "c1", HasSet: true, SetContentHash: "c1"}
	if !ingest.CaptionShotSetCurrent(current) {
		t.Fatal("a set on the current content is current")
	}
	failed := current
	failed.FailedUnix = 1
	if !ingest.CaptionShotSetCurrent(failed) {
		t.Fatal("a failed detection on unchanged media keeps the earlier shots current")
	}
	for name, change := range map[string]func(*store.VideoShotState){
		"no set":           func(s *store.VideoShotState) { s.HasSet = false },
		"content changed":  func(s *store.VideoShotState) { s.ContentHash = "c2" },
		"marker withheld":  func(s *store.VideoShotState) { s.ContentHash = "" },
		"failure, no shot": func(s *store.VideoShotState) { s.SetContentHash = ""; s.FailedUnix = 1 },
	} {
		st := current
		change(&st)
		if ingest.CaptionShotSetCurrent(st) {
			t.Fatalf("%s: the shot set must not be current", name)
		}
	}
}

func TestCaptions0105_TombstoneDeletesStoredAnswers(t *testing.T) {
	t.Parallel()
	r := newCaptionsRig(t)
	r.run(t, r.service(t, captionsOpts{}))
	doc := documentByPath(t, r.st, "news.mp4")
	hash := doc.ContentHash
	if got := r.storedAnswers(t, captions.DefaultPrompt, hash); len(got) != 2 {
		t.Fatalf("stored answers = %d, want 2", len(got))
	}
	if err := os.Remove(r.video); err != nil {
		t.Fatal(err)
	}
	r.run(t, r.service(t, captionsOpts{}))
	if got := r.storedAnswersOf(t, doc.DocID, captions.DefaultPrompt, hash); len(got) != 0 {
		t.Fatalf("a tombstoned document kept %d stored answers", len(got))
	}
}

func TestCaptions0105_NoCredentialWarnsOnceAndCaptionsNothing(t *testing.T) {
	for _, k := range []string{"GEMINI_API_KEY", "OPENAI_API_KEY", "ANTHROPIC_API_KEY"} {
		t.Setenv(k, "")
	}
	r := newCaptionsRig(t)
	cfgPath := filepath.Join(testutil.TempDir(t), ".dir2mcp.yaml")
	writeFile(t, cfgPath, "version: 1\nmodel:\n  vision:\n    provider: gemini\n    model: gemini-2.5-flash\n"+
		"media:\n  shots:\n    detector: serve\n    base_url: http://127.0.0.1:1\n  captions:\n    enabled: true\n")
	cfg, err := config.LoadFile(cfgPath)
	if err != nil {
		t.Fatalf("LoadFile: %v", err)
	}
	cfg.RootDir = r.root
	cfg.StateDir = testutil.TempDir(t)
	cfg.RecognizeProvider = "serve"
	cfg.STTProvider = "off"
	svc := mustNewIngestService(t, cfg, r.st)
	svc.SetLogger(log.New(r.logs, "", 0))
	svc.SetRecognizer(r.rec)
	svc.ProbeDurationFunc = func(context.Context, string) (time.Duration, error) { return 10 * time.Second, nil }
	svc.SetShotDetector(r.det)
	r.run(t, svc)
	r.run(t, svc)
	if n := strings.Count(r.logs.String(), "has no credential; no shots are captioned"); n != 1 {
		t.Fatalf("the no-credential warning is logged %d times, want once:\n%s", n, r.logs.String())
	}
	if _, ok := r.captionRep(t); ok {
		t.Fatal("captions were written with no vision credential")
	}
	if doc := documentByPath(t, r.st, "news.mp4"); doc.Status != "ok" {
		t.Fatalf("status = %q, want ok", doc.Status)
	}
}

func TestCaptions0105_RepHashKeepsFieldBoundaries(t *testing.T) {
	list := []shots.Shot{{Index: 0, StartMS: 0, EndMS: 4000}}
	a := map[[2]int]string{{0, 4000}: `{"caption": "x", "entities": ["a|b"]}`}
	b := map[[2]int]string{{0, 4000}: `{"caption": "x", "entities": ["a", "b"]}`}
	c := map[[2]int]string{{0, 4000}: `{"caption": "x", "k": "v=1"}`}
	d := map[[2]int]string{{0, 4000}: `{"caption": "x", "k=v": "1"}`}
	inputs := map[string]bool{}
	for _, answers := range []map[[2]int]string{a, b, c, d} {
		segs, hashInput := ingest.CaptionSegmentsForTest(list, answers)
		if len(segs) != 1 {
			t.Fatalf("segments = %d, want 1", len(segs))
		}
		if inputs[hashInput] {
			t.Fatalf("two different attributions give the same rep_hash input %q", hashInput)
		}
		inputs[hashInput] = true
	}
	// The order of attributes in the answer does not change the hash.
	_, h1 := ingest.CaptionSegmentsForTest(list, map[[2]int]string{{0, 4000}: `{"caption": "x", "a": "1", "b": "2"}`})
	_, h2 := ingest.CaptionSegmentsForTest(list, map[[2]int]string{{0, 4000}: `{"b": "2", "caption": "x", "a": "1"}`})
	if h1 != h2 {
		t.Fatalf("attribute order changed the rep_hash input: %q vs %q", h1, h2)
	}
}
