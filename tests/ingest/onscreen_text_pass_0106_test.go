package tests

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dirstral/dir2mcp/internal/appstate"
	"github.com/dirstral/dir2mcp/internal/config"
	"github.com/dirstral/dir2mcp/internal/ingest"
	"github.com/dirstral/dir2mcp/internal/model"
	"github.com/dirstral/dir2mcp/internal/onscreen"
	"github.com/dirstral/dir2mcp/internal/shots"
	"github.com/dirstral/dir2mcp/internal/store"
	"github.com/dirstral/dir2mcp/tests/testutil"
)

// SPEC §8.12 (spec 0.106.0): shot on-screen text. One request for each video
// reads the text of its sampled frames. The response is stored, and the
// onscreen_text representation is built from it: one chunk for each shot
// with text and one chunk for the persistent text.

// ocrRequest is one request that the fake backend received.
type ocrRequest struct {
	Path        string `json:"path"`
	TimesMS     []int  `json:"times_ms"`
	ImageHeight int    `json:"image_height"`
}

// ocrLine is one line of a fake response.
type ocrLine struct {
	Text  string    `json:"text"`
	Box   []float64 `json:"box"`
	Score float64   `json:"score"`
	Role  string    `json:"role,omitempty"`
}

// fakeOCRBackend is an httptest backend for POST /ocr. lines decides the lines of
// each requested time; status, when set, is returned instead of a body.
type fakeOCRBackend struct {
	mu     sync.Mutex
	srv    *httptest.Server
	reqs   []ocrRequest
	status int
	lines  func(tms int) []ocrLine
}

func newFakeOCRBackend(t *testing.T) *fakeOCRBackend {
	t.Helper()
	f := &fakeOCRBackend{lines: defaultOCRLines}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeOCRBackend) serve(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	var req ocrRequest
	_ = json.Unmarshal(raw, &req)
	f.mu.Lock()
	f.reqs = append(f.reqs, req)
	status, lines := f.status, f.lines
	f.mu.Unlock()
	if r.URL.Path != "/ocr" {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if status != 0 {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, `{"error": "the backend failed"}`)
		return
	}
	type frame struct {
		TMS   int       `json:"t_ms"`
		Lines []ocrLine `json:"lines"`
	}
	resp := struct {
		Engine map[string]string `json:"engine"`
		Frames []frame           `json:"frames"`
	}{Engine: map[string]string{"name": "fake-ocr", "version": "1.2"}}
	for _, t := range req.TimesMS {
		resp.Frames = append(resp.Frames, frame{TMS: t, Lines: append([]ocrLine{}, lines(t)...)})
	}
	_ = json.NewEncoder(w).Encode(resp)
}

func (f *fakeOCRBackend) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.reqs)
}

func (f *fakeOCRBackend) last() ocrRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reqs[len(f.reqs)-1]
}

func (f *fakeOCRBackend) set(status int, lines func(int) []ocrLine) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.status = status
	if lines != nil {
		f.lines = lines
	}
}

var (
	ocrLogoBox  = []float64{0.85, 0.02, 0.98, 0.08}
	ocrLiveBox  = []float64{0.02, 0.02, 0.12, 0.08}
	ocrLowerBox = []float64{0.1, 0.8, 0.7, 0.88}
	ocrTopBox   = []float64{0.1, 0.3, 0.4, 0.35}
)

// defaultOCRLines is the screen of the default rig. The video has the shots
// [0,4000) and [4000,10000), so the sample times are 1000, 3000, 5000, 7000
// and 9000 (N = 5):
//
//   - "NEWS 24" stays at one place in every frame: persistent;
//   - "LIVE" stays at one place in 3 of 5 frames: persistent at share 0.5,
//     not at share 0.8;
//   - "Jane Roe" is the lower third of shot 0, in 2 frames;
//   - "Score 2-1" is in 2 frames of shot 1, and one of them has a low-score
//     line "blurry text".
//
// A text in 2 of 5 frames stays below 0.5 * 5, so it is a shot text.
func defaultOCRLines(tms int) []ocrLine {
	lines := []ocrLine{{Text: "NEWS 24", Box: ocrLogoBox, Score: 0.99, Role: "logo"}}
	if tms <= 5000 {
		lines = append(lines, ocrLine{Text: "LIVE", Box: ocrLiveBox, Score: 0.95, Role: "logo"})
	}
	switch tms {
	case 1000, 3000:
		lines = append(lines, ocrLine{Text: "  Jane   Roe ", Box: ocrLowerBox, Score: 0.9, Role: "lower_third"})
	case 5000:
		lines = append(lines, ocrLine{Text: "Score 2-1", Box: ocrTopBox, Score: 0.9, Role: "score"})
	case 7000:
		lines = append(lines,
			ocrLine{Text: "Score 2-1", Box: ocrTopBox, Score: 0.9, Role: "score"},
			ocrLine{Text: "blurry text", Box: []float64{0.5, 0.5, 0.6, 0.55}, Score: 0.5, Role: "score"})
	}
	return lines
}

type onscreenRig struct {
	root  string
	video string
	st    *store.SQLiteStore
	rec   *countingRecognizer
	det   *fakeShotDetector
	ocr   *fakeOCRBackend
	logs  *syncBuffer
}

func newOnscreenRig(t *testing.T) *onscreenRig {
	t.Helper()
	root := testutil.TempDir(t)
	video := filepath.Join(root, "news.mp4")
	writeFile(t, video, "fake-video-bytes")
	return &onscreenRig{
		root: root, video: video, st: newShotsStore(t), rec: &countingRecognizer{},
		det: &fakeShotDetector{cuts: []int{4000}}, ocr: newFakeOCRBackend(t), logs: &syncBuffer{},
	}
}

func (r *onscreenRig) service(t *testing.T, mutate func(*config.Config)) *ingest.Service {
	t.Helper()
	cfg := config.Default()
	cfg.RootDir = r.root
	cfg.StateDir = testutil.TempDir(t)
	cfg.RecognizeProvider = "serve"
	cfg.STTProvider = "off"
	cfg.ShotsDetector = "serve"
	cfg.ShotsBaseURL = "http://127.0.0.1:1"
	cfg.OnscreenTextEngine = "serve"
	cfg.OnscreenTextBaseURL = r.ocr.srv.URL
	if mutate != nil {
		mutate(&cfg)
	}
	svc := mustNewIngestService(t, cfg, r.st)
	svc.SetLogger(log.New(r.logs, "", 0))
	svc.SetRecognizer(r.rec)
	svc.ProbeDurationFunc = func(context.Context, string) (time.Duration, error) { return 10 * time.Second, nil }
	svc.SetShotDetector(r.det)
	return svc
}

func (r *onscreenRig) run(t *testing.T, svc *ingest.Service) {
	t.Helper()
	if err := svc.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
}

func (r *onscreenRig) changeVideo(t *testing.T, body string) {
	t.Helper()
	writeFile(t, r.video, body)
	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(r.video, later, later); err != nil {
		t.Fatalf("chtimes: %v", err)
	}
}

// rep returns the active onscreen_text representation's meta, or false.
func (r *onscreenRig) rep(t *testing.T) (map[string]any, bool) {
	t.Helper()
	reps, err := r.st.ActiveRepresentations(context.Background(), "news.mp4")
	if err != nil {
		t.Fatalf("ActiveRepresentations: %v", err)
	}
	for _, rep := range reps {
		if rep.RepType == ingest.RepTypeOnscreenText {
			var meta map[string]any
			if err := json.Unmarshal([]byte(rep.MetaJSON), &meta); err != nil {
				t.Fatalf("onscreen_text meta_json: %v", err)
			}
			return meta, true
		}
	}
	return nil, false
}

// hits returns the onscreen_text chunks that BM25 finds for query.
func (r *onscreenRig) hits(t *testing.T, query string) []model.SearchHit {
	t.Helper()
	hits, err := r.st.SearchBM25(context.Background(), query, 20, "")
	if err != nil {
		t.Fatalf("SearchBM25: %v", err)
	}
	var out []model.SearchHit
	for _, h := range hits {
		if h.RepType == ingest.RepTypeOnscreenText {
			out = append(out, h)
		}
	}
	return out
}

// onscreenChunk is the part of a hit that the tests compare.
type onscreenChunk struct {
	start, end int
	text       string
	attrs      map[string]string
}

// chunks returns every active onscreen_text chunk, keyed by its time range.
func (r *onscreenRig) chunks(t *testing.T) map[[2]int]onscreenChunk {
	t.Helper()
	out := map[[2]int]onscreenChunk{}
	for _, q := range []string{"NEWS", "Jane", "Score", "LIVE", "blurry"} {
		for _, h := range r.hits(t, q) {
			if h.Span.Kind != "time" || h.Span.Derivation != "" || h.Span.Event != "" ||
				len(h.Span.Entities) != 0 || len(h.Span.Sources) != 0 {
				t.Fatalf("span %+v: want an observed time span with no entities, event or sources", h.Span)
			}
			out[[2]int{h.Span.StartMS, h.Span.EndMS}] = onscreenChunk{
				start: h.Span.StartMS, end: h.Span.EndMS, text: h.Snippet, attrs: h.Span.Attributes,
			}
		}
	}
	return out
}

func (r *onscreenRig) row(t *testing.T) store.OnscreenTextRow {
	t.Helper()
	row, found, err := r.st.OnscreenTextState(context.Background(), documentByPath(t, r.st, "news.mp4").DocID)
	if err != nil || !found {
		t.Fatalf("OnscreenTextState: found=%v err=%v", found, err)
	}
	return row
}

// assertOneOCRRequest checks that the rig's backend got exactly one request,
// for the absolute path of the video, with the default sample times and
// image height. It returns that request.
func assertOneOCRRequest(t *testing.T, r *onscreenRig) ocrRequest {
	t.Helper()
	if got := r.ocr.count(); got != 1 {
		t.Fatalf("/ocr requests = %d, want one for the video", got)
	}
	// The path is absolute and names the video; the corpus root can be
	// reached through a symlink, so both sides are resolved.
	got := r.ocr.last()
	gotPath, _ := filepath.EvalSymlinks(got.Path)
	wantPath, _ := filepath.EvalSymlinks(r.video)
	if !filepath.IsAbs(got.Path) || gotPath == "" || gotPath != wantPath {
		t.Fatalf("request path = %q, want the absolute path of %q", got.Path, r.video)
	}
	want := ocrRequest{Path: got.Path, TimesMS: []int{1000, 3000, 5000, 7000, 9000}, ImageHeight: 720}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("request = %+v, want %+v", got, want)
	}
	return want
}

func TestOnscreenText0106_ReadsEachVideoOnceAndBuildsChunks(t *testing.T) {
	t.Parallel()
	r := newOnscreenRig(t)
	svc := r.service(t, nil)
	r.run(t, svc)

	want := assertOneOCRRequest(t, r)
	doc := documentByPath(t, r.st, "news.mp4")
	if doc.Status != "ok" || doc.ContentHash == "" {
		t.Fatalf("status=%q content_hash=%q", doc.Status, doc.ContentHash)
	}
	meta, ok := r.rep(t)
	if !ok {
		t.Fatal("no onscreen_text representation")
	}
	for k, v := range map[string]any{
		"source": "onscreen_text", "provider": "serve", "model": "fake-ocr", "model_version": "1.2",
		"interval_s": 2.0, "image_height": 720.0, "min_score": 0.6, "persistent_share": 0.5,
		"content_hash": doc.ContentHash, "shots": 2.0, "frames": 5.0, "chunks": 3.0,
	} {
		if meta[k] != v {
			t.Fatalf("meta_json[%s] = %v, want %v (meta %v)", k, meta[k], v, meta)
		}
	}
	wantChunks := map[[2]int]onscreenChunk{
		{0, 4000}:     {0, 4000, "Jane Roe", map[string]string{"role": "lower_third"}},
		{4000, 10000}: {4000, 10000, "Score 2-1", map[string]string{"role": "score"}},
		{0, 10000}:    {0, 10000, "LIVE\nNEWS 24", map[string]string{"role": "logo"}},
	}
	if got := r.chunks(t); !reflect.DeepEqual(got, wantChunks) {
		t.Fatalf("chunks = %+v,\nwant %+v", got, wantChunks)
	}
	row := r.row(t)
	if row.ContentHash != doc.ContentHash || row.RequestHash != onscreen.RequestHash(720, want.TimesMS) ||
		row.EngineJSON != `{"name":"fake-ocr","version":"1.2"}` || row.FailedUnix != 0 {
		t.Fatalf("stored row = %+v", row)
	}

	// A second scan with nothing changed makes no request and does not
	// reprocess the video.
	r.run(t, svc)
	if r.ocr.count() != 1 || r.rec.calls != 1 {
		t.Fatalf("an unchanged scan requested again: ocr %d, recognition %d", r.ocr.count(), r.rec.calls)
	}
}

func TestOnscreenText0106_ParseRulesRebuildWithNoRequest(t *testing.T) {
	t.Parallel()
	r := newOnscreenRig(t)
	r.run(t, r.service(t, nil))
	if r.ocr.count() != 1 {
		t.Fatalf("/ocr requests = %d, want 1", r.ocr.count())
	}

	// A lower min_score keeps the low-score line: shot 1 has two groups with
	// the same role, in reading order.
	r.run(t, r.service(t, func(c *config.Config) { c.OnscreenTextMinScore = 0.4 }))
	if r.ocr.count() != 1 {
		t.Fatalf("/ocr requests = %d: a min_score change must not request again", r.ocr.count())
	}
	if got := r.chunks(t)[[2]int{4000, 10000}]; got.text != "Score 2-1\nblurry text" || got.attrs["role"] != "score" {
		t.Fatalf("shot 1 chunk after min_score 0.4 = %+v", got)
	}
	if meta, _ := r.rep(t); meta["min_score"] != 0.4 {
		t.Fatalf("meta min_score = %v, want 0.4", meta["min_score"])
	}

	// A higher persistent_share makes LIVE (3 of 5 frames) a shot text.
	r.run(t, r.service(t, func(c *config.Config) { c.OnscreenTextPersistentShare = 0.8 }))
	if r.ocr.count() != 1 {
		t.Fatalf("/ocr requests = %d: a persistent_share change must not request again", r.ocr.count())
	}
	got := r.chunks(t)
	if got[[2]int{0, 10000}].text != "NEWS 24" || got[[2]int{0, 4000}].text != "LIVE\nJane Roe" ||
		got[[2]int{4000, 10000}].text != "LIVE\nScore 2-1" {
		t.Fatalf("chunks after persistent_share 0.8 = %+v", got)
	}
	// Shot 0 now has the roles logo and lower_third: no role attribute.
	if attrs := got[[2]int{0, 4000}].attrs; attrs != nil {
		t.Fatalf("shot 0 with mixed roles has attributes %v", attrs)
	}
}

func TestOnscreenText0106_RequestChangesRequestAgain(t *testing.T) {
	t.Parallel()
	r := newOnscreenRig(t)
	r.run(t, r.service(t, nil))

	// interval_s changes the sample times: with G = 4000, [0,4000) has one
	// frame at 2000 and [4000,10000) has two at 5500 and 8500.
	r.run(t, r.service(t, func(c *config.Config) { c.OnscreenTextIntervalS = 4.0 }))
	if r.ocr.count() != 2 || !reflect.DeepEqual(r.ocr.last().TimesMS, []int{2000, 5500, 8500}) {
		t.Fatalf("after interval_s 4.0: requests %d, last %+v", r.ocr.count(), r.ocr.last())
	}
	// image_height is part of the request.
	r.run(t, r.service(t, func(c *config.Config) { c.OnscreenTextIntervalS = 4.0; c.OnscreenTextImageHeight = 360 }))
	if r.ocr.count() != 3 || r.ocr.last().ImageHeight != 360 {
		t.Fatalf("after image_height 360: requests %d, last %+v", r.ocr.count(), r.ocr.last())
	}
	if meta, _ := r.rep(t); meta["image_height"] != 360.0 || meta["interval_s"] != 4.0 || meta["frames"] != 3.0 {
		t.Fatalf("meta after the new request = %v", meta)
	}
	// A re-detection that moves the cut to 6000 changes the sample times:
	// [0,6000) has 1500 and 4500, and [6000,10000) has 8000.
	// The scan is not forced. The store gets the shots of a new detection,
	// as the shots pass writes them, and the next scan sees new sample times.
	doc := documentByPath(t, r.st, "news.mp4")
	moved := []shots.Shot{{Index: 0, StartMS: 0, EndMS: 6000}, {Index: 1, StartMS: 6000, EndMS: 10000}}
	if err := r.st.ReplaceShots(context.Background(), doc.DocID, r.det.LocalIdentity(), doc.ContentHash, time.Now().Unix(), moved); err != nil {
		t.Fatalf("ReplaceShots: %v", err)
	}
	r.run(t, r.service(t, func(c *config.Config) { c.OnscreenTextIntervalS = 4.0; c.OnscreenTextImageHeight = 360 }))
	if r.ocr.count() != 4 || !reflect.DeepEqual(r.ocr.last().TimesMS, []int{1500, 4500, 8000}) {
		t.Fatalf("after the re-detection: requests %d, last %+v, want times [1500 4500 8000]", r.ocr.count(), r.ocr.last())
	}
	if r.det.calls != 1 {
		t.Fatalf("detector calls = %d, want 1: the scan must not be forced", r.det.calls)
	}
}

// TestOnscreenText0106_ForcedReindexRequestsAgain: a forced reindex requests
// every video again, also with an unchanged request.
func TestOnscreenText0106_ForcedReindexRequestsAgain(t *testing.T) {
	t.Parallel()
	r := newOnscreenRig(t)
	r.run(t, r.service(t, nil))
	svc := r.service(t, nil)
	svc.SetIndexingState(appstate.NewIndexingState(appstate.ModeFull))
	if err := svc.Reindex(context.Background()); err != nil {
		t.Fatalf("Reindex: %v", err)
	}
	if r.ocr.count() != 2 {
		t.Fatalf("/ocr requests = %d, want 2: a forced reindex requests again", r.ocr.count())
	}
	if _, ok := r.rep(t); !ok {
		t.Fatal("no onscreen_text representation after the forced reindex")
	}
}

// assertSoftOnscreenFailure checks the state after one failed request: the
// document stays ok, the run counts one error, the earlier representation
// and stored response stay, the row has a failure mark, the manifest has the
// step code, and the warning names the cause but not the body.
func assertSoftOnscreenFailure(t *testing.T, r *onscreenRig, state *appstate.IndexingState, manifest string) {
	t.Helper()
	doc := documentByPath(t, r.st, "news.mp4")
	if doc.Status != "ok" || doc.ContentHash == "" {
		t.Fatalf("status=%q content_hash=%q: a failure must not fail the document or hold back its done marker", doc.Status, doc.ContentHash)
	}
	if got := state.Snapshot().Errors; got != 1 {
		t.Fatalf("run errors = %d, want 1", got)
	}
	meta, ok := r.rep(t)
	if !ok || meta["interval_s"] != 2.0 {
		t.Fatalf("the earlier representation must stay: %v %v", meta, ok)
	}
	if hits := r.hits(t, "Jane"); len(hits) != 1 {
		t.Fatalf("Jane hits = %d, want 1: the earlier text stays searchable", len(hits))
	}
	row := r.row(t)
	if row.FailedUnix == 0 || !row.HasResponse || row.RequestHash != onscreen.RequestHash(720, []int{1000, 3000, 5000, 7000, 9000}) {
		t.Fatalf("stored row after a failure = %+v, want the earlier response with a failure mark", row)
	}
	raw, err := os.ReadFile(manifest)
	if err != nil || !strings.Contains(string(raw), "ONSCREEN_TEXT_FAILED") {
		t.Fatalf("the run manifest has no ONSCREEN_TEXT_FAILED record (err %v):\n%s", err, raw)
	}
	if logs := r.logs.String(); !strings.Contains(logs, "on-screen text request failed for news.mp4") ||
		!strings.Contains(logs, "status 500") || strings.Contains(logs, "the backend failed") {
		t.Fatalf("the warning must name the document and the cause, and not the body:\n%s", logs)
	}
}

func TestOnscreenText0106_FailureIsSoftAndRetried(t *testing.T) {
	t.Parallel()
	r := newOnscreenRig(t)
	r.run(t, r.service(t, nil))
	if _, ok := r.rep(t); !ok {
		t.Fatal("no onscreen_text representation")
	}

	// The next request fails: a new interval asks again, and the backend
	// answers 500.
	r.ocr.set(http.StatusInternalServerError, nil)
	manifest := filepath.Join(testutil.TempDir(t), "run.jsonl")
	state := appstate.NewIndexingState(appstate.ModeIncremental)
	svc := r.service(t, func(c *config.Config) { c.OnscreenTextIntervalS = 4.0; c.MediaBatchManifest = manifest })
	svc.SetIndexingState(state)
	r.run(t, svc)
	assertSoftOnscreenFailure(t, r, state, manifest)

	// The next scan requests the video again and replaces the text.
	r.ocr.set(0, nil)
	r.run(t, r.service(t, func(c *config.Config) { c.OnscreenTextIntervalS = 4.0 }))
	if r.ocr.count() != 3 {
		t.Fatalf("/ocr requests = %d, want 3", r.ocr.count())
	}
	if meta, _ := r.rep(t); meta["interval_s"] != 4.0 {
		t.Fatalf("meta after the retry = %v", meta)
	}
	if r.row(t).FailedUnix != 0 {
		t.Fatal("a success must clear the failure mark")
	}
	if r.rec.calls != 1 {
		t.Fatalf("recognition calls = %d, want 1: a failure must not reprocess the video", r.rec.calls)
	}
}

func TestOnscreenText0106_FirstFailureLeavesNoRepresentation(t *testing.T) {
	t.Parallel()
	r := newOnscreenRig(t)
	r.ocr.set(http.StatusBadGateway, nil)
	r.run(t, r.service(t, nil))
	if _, ok := r.rep(t); ok {
		t.Fatal("a failed request wrote a representation")
	}
	if doc := documentByPath(t, r.st, "news.mp4"); doc.Status != "ok" || doc.ContentHash == "" {
		t.Fatalf("status=%q content_hash=%q", doc.Status, doc.ContentHash)
	}
	if row := r.row(t); row.FailedUnix == 0 || row.HasResponse {
		t.Fatalf("row = %+v, want a failure with no response", row)
	}
	r.ocr.set(0, nil)
	r.run(t, r.service(t, nil))
	if r.ocr.count() != 2 {
		t.Fatalf("/ocr requests = %d, want 2", r.ocr.count())
	}
	if _, ok := r.rep(t); !ok {
		t.Fatal("no representation after the retry")
	}
}

func TestOnscreenText0106_MediaChangeRetiresAlsoWhileOff(t *testing.T) {
	t.Parallel()
	r := newOnscreenRig(t)
	r.run(t, r.service(t, nil))
	if _, ok := r.rep(t); !ok {
		t.Fatal("no onscreen_text representation")
	}
	oldHash := documentByPath(t, r.st, "news.mp4").ContentHash

	r.changeVideo(t, "fake-video-bytes-v2-changed")
	r.run(t, r.service(t, func(c *config.Config) { c.OnscreenTextEngine = "off" }))
	if _, ok := r.rep(t); ok {
		t.Fatal("the representation of changed media must be retired also while the engine is off")
	}
	if hits := r.hits(t, "Jane"); len(hits) != 0 {
		t.Fatalf("text of gone content is searchable: %d", len(hits))
	}
	if r.ocr.count() != 1 {
		t.Fatalf("/ocr requests = %d: the engine off must not request", r.ocr.count())
	}
	if row := r.row(t); row.ContentHash != oldHash || !row.HasResponse {
		t.Fatalf("the stored response must stay, unused: %+v", row)
	}

	// The engine on again: the new content is requested.
	r.run(t, r.service(t, nil))
	if r.ocr.count() != 2 {
		t.Fatalf("/ocr requests = %d, want 2", r.ocr.count())
	}
	meta, ok := r.rep(t)
	if !ok || meta["content_hash"] != documentByPath(t, r.st, "news.mp4").ContentHash {
		t.Fatalf("representation = %v, want one for the new content", meta)
	}
}

func TestOnscreenText0106_EngineOffMakesNoRequest(t *testing.T) {
	t.Parallel()
	r := newOnscreenRig(t)
	r.run(t, r.service(t, func(c *config.Config) { c.OnscreenTextEngine = "off" }))
	if r.ocr.count() != 0 {
		t.Fatalf("/ocr requests = %d with the engine off", r.ocr.count())
	}
	if _, ok := r.rep(t); ok {
		t.Fatal("a representation was written with the engine off")
	}
	if r.det.calls != 1 {
		t.Fatalf("shot detection calls = %d, want 1", r.det.calls)
	}
}

func TestOnscreenText0106_NoTextRetiresTheRepresentation(t *testing.T) {
	t.Parallel()
	r := newOnscreenRig(t)
	r.run(t, r.service(t, nil))
	if _, ok := r.rep(t); !ok {
		t.Fatal("no onscreen_text representation")
	}
	// Every line is below a min_score of 1: no chunk remains.
	r.run(t, r.service(t, func(c *config.Config) { c.OnscreenTextMinScore = 1 }))
	if _, ok := r.rep(t); ok {
		t.Fatal("a representation with no chunk must be retired")
	}
	if r.ocr.count() != 1 {
		t.Fatalf("/ocr requests = %d, want 1", r.ocr.count())
	}
	if !strings.Contains(r.logs.String(), "on-screen text of news.mp4 retired") {
		t.Fatalf("the retirement is not logged:\n%s", r.logs.String())
	}
}

func TestOnscreenText0106_SecretScreen(t *testing.T) {
	t.Parallel()
	r := newOnscreenRig(t)
	r.ocr.set(0, func(tms int) []ocrLine {
		lines := defaultOCRLines(tms)
		if tms >= 5000 {
			lines = append(lines, ocrLine{Text: "key sk_live_ONSCREENLEAK42", Box: []float64{0.1, 0.6, 0.5, 0.65}, Score: 0.9})
		}
		if tms == 1000 {
			// Each line alone is clean; the chunk text joins them.
			lines = append(lines,
				ocrLine{Text: "ALPHA", Box: []float64{0.1, 0.3, 0.2, 0.35}, Score: 0.9},
				ocrLine{Text: "BETA", Box: []float64{0.1, 0.4, 0.2, 0.45}, Score: 0.9})
		}
		return lines
	})
	r.run(t, r.service(t, func(c *config.Config) {
		c.SecretPatterns = append(c.SecretPatterns, `sk_live_[A-Z0-9]+`, `ALPHA\sBETA`)
	}))
	got := r.chunks(t)
	if got[[2]int{4000, 10000}].text != "Score 2-1" {
		t.Fatalf("shot 1 = %+v: the secret line must be dropped and the rest stay", got[[2]int{4000, 10000}])
	}
	if _, ok := got[[2]int{0, 4000}]; ok {
		t.Fatalf("shot 0 = %+v: a chunk whose text matches across lines must be dropped", got[[2]int{0, 4000}])
	}
	if got[[2]int{0, 10000}].text != "LIVE\nNEWS 24" {
		t.Fatalf("the persistent chunk = %+v, want it to stay", got[[2]int{0, 10000}])
	}
	logs := r.logs.String()
	if strings.Contains(logs, "ONSCREENLEAK") || strings.Contains(logs, "ALPHA") {
		t.Fatalf("the log names the match:\n%s", logs)
	}
	for _, want := range []string{
		"an on-screen text of news.mp4 first shown at 5000 ms matched a secret pattern",
		"the on-screen text chunk of news.mp4 at 0-4000 ms matched a secret pattern",
	} {
		if !strings.Contains(logs, want) {
			t.Fatalf("missing warning %q:\n%s", want, logs)
		}
	}
	if doc := documentByPath(t, r.st, "news.mp4"); doc.Status != "ok" {
		t.Fatalf("status = %q: a screened text does not withhold the document", doc.Status)
	}
}

// TestOnscreenText0106_SecretPolicyChangeRebuildsWithNoRequest: the screen
// runs when the representation is built, against the patterns in force, so a
// broader pattern set rebuilds from the stored response.
func TestOnscreenText0106_SecretPolicyChangeRebuildsWithNoRequest(t *testing.T) {
	t.Parallel()
	r := newOnscreenRig(t)
	r.run(t, r.service(t, nil))
	if hits := r.hits(t, "Jane"); len(hits) != 1 {
		t.Fatalf("before the policy: Jane hits = %d, want 1", len(hits))
	}
	r.run(t, r.service(t, func(c *config.Config) {
		c.SecretPatterns = append(c.SecretPatterns, `Jane\sRoe`)
	}))
	if hits := r.hits(t, "Jane"); len(hits) != 0 {
		t.Fatalf("after the policy: the stored text is still searchable: %+v", hits)
	}
	if hits := r.hits(t, "Score"); len(hits) != 1 {
		t.Fatalf("Score hits = %d, want 1", len(hits))
	}
	if r.ocr.count() != 1 {
		t.Fatalf("/ocr requests = %d, want 1: a policy change rebuilds from the stored response", r.ocr.count())
	}
}

func TestOnscreenText0106_TombstoneDeletesTheStoredResponse(t *testing.T) {
	t.Parallel()
	r := newOnscreenRig(t)
	r.run(t, r.service(t, nil))
	docID := documentByPath(t, r.st, "news.mp4").DocID
	if err := os.Remove(r.video); err != nil {
		t.Fatal(err)
	}
	r.run(t, r.service(t, nil))
	if _, found, err := r.st.OnscreenTextState(context.Background(), docID); err != nil || found {
		t.Fatalf("a tombstoned document kept its stored response: found=%v err=%v", found, err)
	}
}

func TestOnscreenText0106_NeedsRequest(t *testing.T) {
	current := store.OnscreenTextRow{ContentHash: "c1", RequestHash: "r1", HasResponse: true}
	if ingest.NeedsOnscreenTextRequest(current, true, "c1", "r1", false) {
		t.Fatal("a current stored response must not be requested again")
	}
	for name, tc := range map[string]struct {
		row   store.OnscreenTextRow
		found bool
		force bool
	}{
		"no row":          {current, false, false},
		"no response":     {store.OnscreenTextRow{FailedUnix: 1}, true, false},
		"content changed": {store.OnscreenTextRow{ContentHash: "c0", RequestHash: "r1", HasResponse: true}, true, false},
		"request changed": {store.OnscreenTextRow{ContentHash: "c1", RequestHash: "r0", HasResponse: true}, true, false},
		"last failed":     {store.OnscreenTextRow{ContentHash: "c1", RequestHash: "r1", HasResponse: true, FailedUnix: 1}, true, false},
		"forced reindex":  {current, true, true},
	} {
		if !ingest.NeedsOnscreenTextRequest(tc.row, tc.found, "c1", "r1", tc.force) {
			t.Fatalf("%s: the video must be requested", name)
		}
	}
}

func TestOnscreenText0106_RepHashKeepsFieldBoundaries(t *testing.T) {
	list := []shots.Shot{{Index: 0, StartMS: 0, EndMS: 4000}}
	frameBody := func(lines string) []byte {
		return []byte(fmt.Sprintf(`{"engine": {"name": "p", "version": "1"}, "frames": [{"t_ms": 2000, "lines": [%s]}]}`, lines))
	}
	a, hashA, err := ingest.OnscreenSegmentsForTest(frameBody(`{"text": "ab cd", "box": [0.1,0.1,0.2,0.2], "score": 0.9, "role": "r"}`),
		list, []int{2000}, 0.6, 0.5)
	if err != nil || len(a) != 1 {
		t.Fatalf("segments = %+v err %v", a, err)
	}
	_, hashB, _ := ingest.OnscreenSegmentsForTest(frameBody(`{"text": "ab cd", "box": [0.1,0.1,0.2,0.2], "score": 0.9, "role": "r2"}`),
		list, []int{2000}, 0.6, 0.5)
	_, hashC, _ := ingest.OnscreenSegmentsForTest(frameBody(`{"text": "ab cd", "box": [0.1,0.1,0.2,0.2], "score": 0.9}`),
		list, []int{2000}, 0.6, 0.5)
	if hashA == hashB || hashA == hashC || hashB == hashC {
		t.Fatalf("a different role must give a different rep_hash input: %q %q %q", hashA, hashB, hashC)
	}
	if a[0].Span.Derivation != "" || a[0].Span.Attributes["role"] != "r" || a[0].Text != "ab cd" {
		t.Fatalf("segment = %+v", a[0])
	}
}

// TestOnscreenText0106_NewShotsWithTheSameTimesRebuild: a re-detection can
// keep every sample time (so the request hash) and still move a shot
// boundary. The video is not requested again, and its chunks follow the new
// shots.
func TestOnscreenText0106_NewShotsWithTheSameTimesRebuild(t *testing.T) {
	t.Parallel()
	r := newOnscreenRig(t)
	r.run(t, r.service(t, nil))
	doc := documentByPath(t, r.st, "news.mp4")
	split := []shots.Shot{{Index: 0, StartMS: 0, EndMS: 2000}, {Index: 1, StartMS: 2000, EndMS: 4000}, {Index: 2, StartMS: 4000, EndMS: 10000}}
	if got := onscreen.SampleTimes(split, 2.0); !reflect.DeepEqual(got, []int{1000, 3000, 5000, 7000, 9000}) {
		t.Fatalf("the test needs the same sample times, got %v", got)
	}
	if err := r.st.ReplaceShots(context.Background(), doc.DocID, r.det.LocalIdentity(), doc.ContentHash, time.Now().Unix(), split); err != nil {
		t.Fatalf("ReplaceShots: %v", err)
	}
	r.run(t, r.service(t, nil))
	if r.ocr.count() != 1 {
		t.Fatalf("/ocr requests = %d, want 1: the request hash is unchanged", r.ocr.count())
	}
	got := r.chunks(t)
	if got[[2]int{0, 2000}].text != "Jane Roe" || got[[2]int{2000, 4000}].text != "Jane Roe" {
		t.Fatalf("chunks = %+v, want Jane Roe in [0,2000) and [2000,4000)", got)
	}
	if _, ok := got[[2]int{0, 4000}]; ok {
		t.Fatalf("the chunk of the earlier shot [0,4000) stays: %+v", got)
	}
	if meta, _ := r.rep(t); meta["shots"] != 3.0 || meta["chunks"] != 4.0 {
		t.Fatalf("meta = %v, want 3 shots and 4 chunks", meta)
	}
}

// TestOnscreenText0106_NewStoredResponseRebuilds covers a request that stores
// a new response and a build that does not follow (the representation write
// failed, or the daemon stopped). The hashes of the new response are current
// and it has no failure mark, so the next scan makes no request; it still
// builds from the newer response, because the representation records the
// created_unix of the response that it read.
func TestOnscreenText0106_NewStoredResponseRebuilds(t *testing.T) {
	t.Parallel()
	r := newOnscreenRig(t)
	r.run(t, r.service(t, nil))
	if r.ocr.count() != 1 {
		t.Fatalf("/ocr requests = %d, want 1", r.ocr.count())
	}

	row := r.row(t)
	row.DocID = documentByPath(t, r.st, "news.mp4").DocID
	row.CreatedUnix += 10
	body := `{"engine":` + row.EngineJSON + `,"frames":[{"t_ms":1000,"lines":[` +
		`{"text":"UPDATED HEADLINE","box":[0.1,0.7,0.6,0.8],"score":0.9}]}]}`
	if err := r.st.PutOnscreenText(context.Background(), row, []byte(body)); err != nil {
		t.Fatalf("PutOnscreenText: %v", err)
	}

	r.run(t, r.service(t, nil))
	if r.ocr.count() != 1 {
		t.Fatalf("/ocr requests = %d, want still 1: the stored response is current", r.ocr.count())
	}
	if hits := r.hits(t, "UPDATED"); len(hits) != 1 || hits[0].Span.StartMS != 0 || hits[0].Span.EndMS != 4000 {
		t.Fatalf("hits for the new stored text = %+v, want one chunk for the first shot [0, 4000)", hits)
	}
	if hits := r.hits(t, "Jane"); len(hits) != 0 {
		t.Fatalf("the text of the old response is still searchable: %+v", hits)
	}
}
