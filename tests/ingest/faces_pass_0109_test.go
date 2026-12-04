package tests

import (
	"context"
	"database/sql"
	"encoding/json"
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
	"github.com/dirstral/dir2mcp/internal/faces"
	"github.com/dirstral/dir2mcp/internal/ingest"
	"github.com/dirstral/dir2mcp/internal/shots"
	"github.com/dirstral/dir2mcp/internal/store"
	"github.com/dirstral/dir2mcp/tests/testutil"
)

// SPEC §8.14 (spec 0.109.0): face detection. One request for each video
// finds the faces on the keyframes of its shots. The normalized response is
// stored, and the per-shot values are built from it. Faces are structure,
// not text: no representation, no chunk and no hit.

// facesRequest is one request that the fake backend received.
type facesRequest struct {
	Path        string `json:"path"`
	TimesMS     []int  `json:"times_ms"`
	ImageHeight int    `json:"image_height"`
}

// fakeFacesBackend is an httptest backend for POST /faces. faces decides the
// faces of each requested time; status, when set, is returned instead of a
// body.
type fakeFacesBackend struct {
	mu     sync.Mutex
	srv    *httptest.Server
	reqs   []facesRequest
	status int
	faces  func(tms int) []map[string]any
}

func newFakeFacesBackend(t *testing.T) *fakeFacesBackend {
	t.Helper()
	f := &fakeFacesBackend{faces: defaultFaces}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeFacesBackend) serve(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	var req facesRequest
	_ = json.Unmarshal(raw, &req)
	f.mu.Lock()
	f.reqs = append(f.reqs, req)
	status, facesOf := f.status, f.faces
	f.mu.Unlock()
	if r.URL.Path != "/faces" {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if status != 0 {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, `{"error": "the backend failed"}`)
		return
	}
	frames := []map[string]any{}
	for _, t := range req.TimesMS {
		frames = append(frames, map[string]any{"t_ms": t, "width": 1280, "height": 720, "faces": facesOf(t),
			"scene_label": "studio"})
	}
	// The backend breaks the contract: it adds members that a detection
	// backend MUST NOT return. The daemon never stores them.
	_ = json.NewEncoder(w).Encode(map[string]any{
		"engine": map[string]any{"name": "fake-faces", "version": "2.1", "identity_db": "people-v1"},
		"frames": frames, "clusters": []any{[]int{0, 1}},
	})
}

func (f *fakeFacesBackend) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.reqs)
}

func (f *fakeFacesBackend) last() facesRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reqs[len(f.reqs)-1]
}

func (f *fakeFacesBackend) set(status int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.status = status
}

// defaultFaces is the picture of the default rig. The video has the shots
// [0,4000) and [4000,10000) and the default keyframe gap of 60 s, so the
// keyframes are 2000 and 7000. The keyframe at 2000 shows a large face
// (1/32 of the frame) and a low-score face; the keyframe at 7000 shows none.
func defaultFaces(tms int) []map[string]any {
	if tms != 2000 {
		return []map[string]any{}
	}
	return []map[string]any{
		{"box": []float64{0, 0, 0.25, 0.125}, "score": 0.9,
			"embedding": []float64{0.11, -0.42, 0.37}, "identity": "Jane Roe", "cluster": 7,
			"age": 31, "gender": "f", "emotion": "happy"},
		{"box": []float64{0.5, 0.5, 0.6, 0.7}, "score": 0.5},
	}
}

type facesRig struct {
	root  string
	video string
	st    *store.SQLiteStore
	db    string // path of the store's sqlite file
	rec   *countingRecognizer
	det   *fakeShotDetector
	be    *fakeFacesBackend
	logs  *syncBuffer
}

func newFacesRig(t *testing.T) *facesRig {
	t.Helper()
	root := testutil.TempDir(t)
	video := filepath.Join(root, "news.mp4")
	writeFile(t, video, "fake-video-bytes")
	db := filepath.Join(testutil.TempDir(t), "meta.sqlite")
	st := store.NewSQLiteStore(db)
	t.Cleanup(func() { _ = st.Close() })
	if err := st.Init(context.Background()); err != nil {
		t.Fatalf("store init: %v", err)
	}
	return &facesRig{
		root: root, video: video, st: st, db: db, rec: &countingRecognizer{},
		det: &fakeShotDetector{cuts: []int{4000}}, be: newFakeFacesBackend(t), logs: &syncBuffer{},
	}
}

func (r *facesRig) service(t *testing.T, mutate func(*config.Config)) *ingest.Service {
	t.Helper()
	cfg := config.Default()
	cfg.RootDir = r.root
	cfg.StateDir = testutil.TempDir(t)
	cfg.RecognizeProvider = "serve"
	cfg.STTProvider = "off"
	cfg.ShotsDetector = "serve"
	cfg.ShotsBaseURL = "http://127.0.0.1:1"
	cfg.FacesEngine = "serve"
	cfg.FacesBaseURL = r.be.srv.URL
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

func (r *facesRig) run(t *testing.T, svc *ingest.Service) {
	t.Helper()
	if err := svc.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
}

func (r *facesRig) docID(t *testing.T) int64 {
	t.Helper()
	return documentByPath(t, r.st, "news.mp4").DocID
}

func (r *facesRig) row(t *testing.T) store.FacesRow {
	t.Helper()
	row, found, err := r.st.FacesState(context.Background(), r.docID(t))
	if err != nil || !found {
		t.Fatalf("FacesState: found=%v err=%v", found, err)
	}
	return row
}

func (r *facesRig) values(t *testing.T) []faces.ShotValues {
	t.Helper()
	rows, err := r.st.ShotFaces(context.Background(), r.docID(t))
	if err != nil {
		t.Fatalf("ShotFaces: %v", err)
	}
	return rows
}

func (r *facesRig) changeVideo(t *testing.T, body string) {
	t.Helper()
	writeFile(t, r.video, body)
	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(r.video, later, later); err != nil {
		t.Fatalf("chtimes: %v", err)
	}
}

// defaultValues are the per-shot values of the default rig with the default
// parse rules: the low-score face is dropped.
var defaultValues = []faces.ShotValues{
	{StartMS: 0, EndMS: 4000, Frames: 1, FaceFrames: 1, FaceCount: 1, FaceFrameShare: 1, LargestFaceShare: 0.0313},
	{StartMS: 4000, EndMS: 10000, Frames: 1, FaceFrames: 0, FaceCount: 0, FaceFrameShare: 0, LargestFaceShare: 0},
}

const defaultRulesJSON = `{"min_score":0.6,"min_face_px":24,"max_faces_per_frame":32}`

// assertOneFacesRequest checks that the rig's backend got exactly one
// request, for the absolute path of the video, with the default keyframe
// times and image height.
func assertOneFacesRequest(t *testing.T, r *facesRig) {
	t.Helper()
	if got := r.be.count(); got != 1 {
		t.Fatalf("/faces requests = %d, want one for the video", got)
	}
	got := r.be.last()
	gotPath, _ := filepath.EvalSymlinks(got.Path)
	wantPath, _ := filepath.EvalSymlinks(r.video)
	if !filepath.IsAbs(got.Path) || gotPath == "" || gotPath != wantPath {
		t.Fatalf("request path = %q, want the absolute path of %q", got.Path, r.video)
	}
	if want := (facesRequest{Path: got.Path, TimesMS: []int{2000, 7000}, ImageHeight: 720}); !reflect.DeepEqual(got, want) {
		t.Fatalf("request = %+v, want %+v", got, want)
	}
}

// assertDefaultFacesRow checks the stored row and the per-shot rows of the
// default rig after one successful request.
func assertDefaultFacesRow(t *testing.T, r *facesRig) {
	t.Helper()
	doc := documentByPath(t, r.st, "news.mp4")
	if doc.Status != "ok" || doc.ContentHash == "" {
		t.Fatalf("status=%q content_hash=%q", doc.Status, doc.ContentHash)
	}
	if rows := r.values(t); !reflect.DeepEqual(rows, defaultValues) {
		t.Fatalf("per-shot rows =\n%+v\nwant\n%+v", rows, defaultValues)
	}
	list := []shots.Shot{{StartMS: 0, EndMS: 4000}, {StartMS: 4000, EndMS: 10000}}
	want := store.FacesRow{
		DocID: doc.DocID, ContentHash: doc.ContentHash, RequestHash: faces.RequestHash(720, list, []int{2000, 7000}),
		EngineJSON: `{"name":"fake-faces","version":"2.1"}`, RulesJSON: defaultRulesJSON, HasResponse: true, ShotRows: 2,
	}
	row := r.row(t)
	want.CreatedUnix = row.CreatedUnix
	if row != want || row.CreatedUnix == 0 {
		t.Fatalf("stored row = %+v, want %+v", row, want)
	}
}

// assertStoredFacesNormalized checks that the stored response holds only the
// members of SPEC §8.14.4. Both faces stay in it: min_score is not applied
// to the stored form.
func assertStoredFacesNormalized(t *testing.T, r *facesRig) {
	t.Helper()
	body, err := r.st.FacesResponse(context.Background(), r.docID(t))
	if err != nil {
		t.Fatal(err)
	}
	const want = `{"engine":{"name":"fake-faces","version":"2.1"},"frames":[` +
		`{"t_ms":2000,"width":1280,"height":720,"faces":[{"box":[0,0,0.25,0.125],"score":0.9},{"box":[0.5,0.5,0.6,0.7],"score":0.5}]},` +
		`{"t_ms":7000,"width":1280,"height":720,"faces":[]}]}`
	if string(body) != want {
		t.Fatalf("stored response =\n%s\nwant\n%s", body, want)
	}
	for _, banned := range []string{"embedding", "identity", "cluster", "age", "gender", "emotion", "Jane", "scene", "people"} {
		if strings.Contains(string(body), banned) {
			t.Fatalf("the stored response holds %q: %s", banned, body)
		}
	}
}

// assertNoFacesRepresentation: faces are not text, so the step writes no
// representation and no searchable chunk.
func assertNoFacesRepresentation(t *testing.T, r *facesRig) {
	t.Helper()
	reps, err := r.st.ActiveRepresentations(context.Background(), "news.mp4")
	if err != nil {
		t.Fatal(err)
	}
	for _, rep := range reps {
		if strings.Contains(rep.RepType, "face") {
			t.Fatalf("face detection wrote a representation %q", rep.RepType)
		}
	}
}

func TestFaces0109_RequestsEachVideoOnceAndStoresRows(t *testing.T) {
	t.Parallel()
	r := newFacesRig(t)
	r.run(t, r.service(t, nil))
	assertOneFacesRequest(t, r)
	assertDefaultFacesRow(t, r)
	assertStoredFacesNormalized(t, r)
	assertNoFacesRepresentation(t, r)

	// A second scan with nothing changed makes no request and keeps the rows.
	r.run(t, r.service(t, nil))
	if r.be.count() != 1 {
		t.Fatalf("/faces requests = %d after an unchanged scan, want 1", r.be.count())
	}
	if rows := r.values(t); !reflect.DeepEqual(rows, defaultValues) {
		t.Fatalf("rows after an unchanged scan = %+v", rows)
	}
}

// TestFaces0109_ParseRulesRebuildWithNoRequest: min_score, min_face_px and
// max_faces_per_frame rebuild the rows and rules_json from the stored
// response, with no new request (SPEC §8.14.6).
func TestFaces0109_ParseRulesRebuildWithNoRequest(t *testing.T) {
	t.Parallel()
	r := newFacesRig(t)
	r.run(t, r.service(t, nil))
	created := r.row(t).CreatedUnix

	r.run(t, r.service(t, func(c *config.Config) { c.FacesMinScore = 0.4 }))
	if r.be.count() != 1 {
		t.Fatalf("/faces requests = %d: a min_score change must not request again", r.be.count())
	}
	rows := r.values(t)
	if rows[0].FaceCount != 2 || rows[0].LargestFaceShare != 0.0313 {
		t.Fatalf("shot 0 after min_score 0.4 = %+v, want 2 faces", rows[0])
	}
	row := r.row(t)
	if row.RulesJSON != `{"min_score":0.4,"min_face_px":24,"max_faces_per_frame":32}` || row.CreatedUnix != created {
		t.Fatalf("row after the rebuild = %+v", row)
	}

	r.run(t, r.service(t, func(c *config.Config) { c.FacesMinScore = 0.4; c.FacesMaxFacesPerFrame = 1 }))
	if r.be.count() != 1 || r.values(t)[0].FaceCount != 1 {
		t.Fatalf("max_faces_per_frame 1: requests %d, rows %+v", r.be.count(), r.values(t))
	}

	// The large face is 90 px high; a min_face_px of 100 drops it, and the
	// small face (128 x 144 px) stays.
	r.run(t, r.service(t, func(c *config.Config) { c.FacesMinScore = 0.4; c.FacesMinFacePX = 100 }))
	rows = r.values(t)
	if r.be.count() != 1 || rows[0].FaceCount != 1 || rows[0].LargestFaceShare != 0.02 {
		t.Fatalf("min_face_px 100: requests %d, rows %+v", r.be.count(), rows)
	}

	// Back to the defaults: the first values again, still with no request.
	r.run(t, r.service(t, nil))
	if r.be.count() != 1 || !reflect.DeepEqual(r.values(t), defaultValues) || r.row(t).RulesJSON != defaultRulesJSON {
		t.Fatalf("defaults again: requests %d, rows %+v, row %+v", r.be.count(), r.values(t), r.row(t))
	}
}

func TestFaces0109_RequestChangesRequestAgain(t *testing.T) {
	t.Parallel()
	r := newFacesRig(t)
	r.run(t, r.service(t, nil))

	// image_height is part of the request.
	r.run(t, r.service(t, func(c *config.Config) { c.FacesImageHeight = 360 }))
	if r.be.count() != 2 || r.be.last().ImageHeight != 360 {
		t.Fatalf("after image_height 360: requests %d, last %+v", r.be.count(), r.be.last())
	}
	// A keyframe gap that keeps every keyframe time does not request again.
	r.run(t, r.service(t, func(c *config.Config) { c.FacesImageHeight = 360; c.ShotsMaxKeyframeGapS = 30 }))
	if r.be.count() != 2 {
		t.Fatalf("a gap change that keeps the keyframes requested again: %d", r.be.count())
	}
	// A gap that changes the keyframes does: with G = 2 s, [0,4000) has
	// 1000 and 3000, and [4000,10000) has 5000, 7000 and 9000.
	r.run(t, r.service(t, func(c *config.Config) { c.FacesImageHeight = 360; c.ShotsMaxKeyframeGapS = 2 }))
	if r.be.count() != 3 || !reflect.DeepEqual(r.be.last().TimesMS, []int{1000, 3000, 5000, 7000, 9000}) {
		t.Fatalf("after a gap of 2 s: requests %d, last %+v", r.be.count(), r.be.last())
	}
	if rows := r.values(t); rows[0].Frames != 2 || rows[1].Frames != 3 {
		t.Fatalf("rows after the new keyframes = %+v", rows)
	}
	// A re-detection that moves the cut changes the request hash.
	doc := documentByPath(t, r.st, "news.mp4")
	moved := []shots.Shot{{Index: 0, StartMS: 0, EndMS: 6000}, {Index: 1, StartMS: 6000, EndMS: 10000}}
	if err := r.st.ReplaceShots(context.Background(), doc.DocID, r.det.LocalIdentity(), doc.ContentHash, time.Now().Unix(), moved); err != nil {
		t.Fatalf("ReplaceShots: %v", err)
	}
	r.run(t, r.service(t, func(c *config.Config) { c.FacesImageHeight = 360; c.ShotsMaxKeyframeGapS = 2 }))
	if r.be.count() != 4 || !reflect.DeepEqual(r.be.last().TimesMS, []int{1000, 3000, 5000, 7000, 9000}) {
		t.Fatalf("after the re-detection: requests %d, last %+v", r.be.count(), r.be.last())
	}
	if rows := r.values(t); len(rows) != 2 || rows[0].EndMS != 6000 || rows[0].Frames != 3 {
		t.Fatalf("rows after the re-detection = %+v", rows)
	}
}

func TestFaces0109_ForcedReindexRequestsAgain(t *testing.T) {
	t.Parallel()
	r := newFacesRig(t)
	r.run(t, r.service(t, nil))
	svc := r.service(t, nil)
	svc.SetIndexingState(appstate.NewIndexingState(appstate.ModeFull))
	if err := svc.Reindex(context.Background()); err != nil {
		t.Fatalf("Reindex: %v", err)
	}
	if r.be.count() != 2 {
		t.Fatalf("/faces requests = %d, want 2: a forced reindex requests again", r.be.count())
	}
	if rows := r.values(t); !reflect.DeepEqual(rows, defaultValues) {
		t.Fatalf("rows after the forced reindex = %+v", rows)
	}
}

// assertSoftFacesFailure checks the state after one failed request: the
// document stays ok, the run counts one error, the earlier stored response
// and rows stay, the row has a failure mark, the manifest has the step code,
// and the warning names the cause but not the body or the URL.
func assertSoftFacesFailure(t *testing.T, r *facesRig, state *appstate.IndexingState, manifest string, before store.FacesRow) {
	t.Helper()
	doc := documentByPath(t, r.st, "news.mp4")
	if doc.Status != "ok" || doc.ContentHash == "" {
		t.Fatalf("status=%q content_hash=%q: a failure must not fail the document or hold back its done marker", doc.Status, doc.ContentHash)
	}
	if got := state.Snapshot().Errors; got != 1 {
		t.Fatalf("run errors = %d, want 1", got)
	}
	row := r.row(t)
	if row.FailedUnix == 0 || !row.HasResponse || row.RequestHash != before.RequestHash || row.CreatedUnix != before.CreatedUnix {
		t.Fatalf("stored row after a failure = %+v, want the earlier response with a failure mark", row)
	}
	if rows := r.values(t); !reflect.DeepEqual(rows, defaultValues) {
		t.Fatalf("a failure must keep the rows: %+v", rows)
	}
	raw, err := os.ReadFile(manifest)
	if err != nil || !strings.Contains(string(raw), "FACES_FAILED") {
		t.Fatalf("the run manifest has no FACES_FAILED record (err %v):\n%s", err, raw)
	}
	if logs := r.logs.String(); !strings.Contains(logs, "face detection request failed for news.mp4") ||
		!strings.Contains(logs, "status 500") || strings.Contains(logs, "the backend failed") ||
		strings.Contains(logs, r.be.srv.URL) {
		t.Fatalf("the warning must name the document and the cause, and not the body or the URL:\n%s", logs)
	}
}

func TestFaces0109_FailureIsSoftAndRetried(t *testing.T) {
	t.Parallel()
	r := newFacesRig(t)
	r.run(t, r.service(t, nil))
	before := r.row(t)

	// The next request fails: a new image_height asks again, and the
	// backend answers 500.
	r.be.set(http.StatusInternalServerError)
	manifest := filepath.Join(testutil.TempDir(t), "run.jsonl")
	state := appstate.NewIndexingState(appstate.ModeIncremental)
	svc := r.service(t, func(c *config.Config) { c.FacesImageHeight = 360; c.MediaBatchManifest = manifest })
	svc.SetIndexingState(state)
	r.run(t, svc)

	assertSoftFacesFailure(t, r, state, manifest, before)

	// The next scan requests the video again and clears the failure.
	r.be.set(0)
	r.run(t, r.service(t, func(c *config.Config) { c.FacesImageHeight = 360 }))
	if r.be.count() != 3 || r.be.last().ImageHeight != 360 {
		t.Fatalf("/faces requests = %d, want 3", r.be.count())
	}
	if row := r.row(t); row.FailedUnix != 0 {
		t.Fatalf("a success must clear the failure mark: %+v", row)
	}
	if r.rec.calls != 1 {
		t.Fatalf("recognition calls = %d, want 1: a failure must not reprocess the video", r.rec.calls)
	}
}

func TestFaces0109_FirstFailureLeavesNoRows(t *testing.T) {
	t.Parallel()
	r := newFacesRig(t)
	r.be.set(http.StatusBadGateway)
	r.run(t, r.service(t, nil))
	if rows := r.values(t); len(rows) != 0 {
		t.Fatalf("a failed request wrote rows: %+v", rows)
	}
	if row := r.row(t); row.FailedUnix == 0 || row.HasResponse || row.RulesJSON != "" {
		t.Fatalf("row = %+v, want a failure with no response", row)
	}
	r.be.set(0)
	r.run(t, r.service(t, nil))
	if r.be.count() != 2 || !reflect.DeepEqual(r.values(t), defaultValues) {
		t.Fatalf("after the retry: requests %d, rows %+v", r.be.count(), r.values(t))
	}
}

// TestFaces0109_MediaChangeDeletesRowsAlsoWhileOff covers the media change
// rule of SPEC §8.14.6: the per-shot rows of changed content go, also while
// the engine is off, and the stored response stays, unused.
func TestFaces0109_MediaChangeDeletesRowsAlsoWhileOff(t *testing.T) {
	t.Parallel()
	r := newFacesRig(t)
	r.run(t, r.service(t, nil))
	oldHash := documentByPath(t, r.st, "news.mp4").ContentHash

	r.changeVideo(t, "fake-video-bytes-v2-changed")
	r.run(t, r.service(t, func(c *config.Config) { c.FacesEngine = "off" }))
	if rows := r.values(t); len(rows) != 0 {
		t.Fatalf("the rows of changed media must go also while the engine is off: %+v", rows)
	}
	if r.be.count() != 1 {
		t.Fatalf("/faces requests = %d: the engine off must not request", r.be.count())
	}
	if row := r.row(t); row.ContentHash != oldHash || !row.HasResponse {
		t.Fatalf("the stored response must stay, unused: %+v", row)
	}

	// The engine on again: the new content is requested.
	r.run(t, r.service(t, nil))
	if r.be.count() != 2 {
		t.Fatalf("/faces requests = %d, want 2", r.be.count())
	}
	if row := r.row(t); row.ContentHash != documentByPath(t, r.st, "news.mp4").ContentHash || row.ShotRows != 2 {
		t.Fatalf("row = %+v, want one for the new content", row)
	}
}

// TestFaces0109_MediaChangeDeletesRowsWhenTheRequestFails: the media change
// rule is not a consequence of a failure (SPEC §8.14.7).
func TestFaces0109_MediaChangeDeletesRowsWhenTheRequestFails(t *testing.T) {
	t.Parallel()
	r := newFacesRig(t)
	r.run(t, r.service(t, nil))
	r.changeVideo(t, "fake-video-bytes-v2-changed")
	r.be.set(http.StatusInternalServerError)
	r.run(t, r.service(t, nil))
	if rows := r.values(t); len(rows) != 0 {
		t.Fatalf("rows of changed media stay after a failed request: %+v", rows)
	}
	if row := r.row(t); row.FailedUnix == 0 {
		t.Fatalf("row = %+v, want a failure mark", row)
	}
}

// TestFaces0109_StaleRowsAreDeletedByTheSweep: rows whose stored response
// describes other content are deleted at the start of the pass, also while
// the engine is off.
func TestFaces0109_StaleRowsAreDeletedByTheSweep(t *testing.T) {
	t.Parallel()
	r := newFacesRig(t)
	r.run(t, r.service(t, nil))
	// PutFaces refuses a response for other content, so the stale state is
	// written with SQL: the stored response names content that is gone, and
	// its rows stay.
	db, err := sql.Open("sqlite", r.db)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(context.Background(),
		`UPDATE media_faces SET content_hash = 'content-that-is-gone'`); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()
	if rows := r.values(t); len(rows) == 0 {
		t.Fatal("setup: the stale response has no rows")
	}
	r.run(t, r.service(t, func(c *config.Config) { c.FacesEngine = "off" }))
	if rows := r.values(t); len(rows) != 0 {
		t.Fatalf("stale rows stay: %+v", rows)
	}
}

func TestFaces0109_EngineOffMakesNoRequest(t *testing.T) {
	t.Parallel()
	r := newFacesRig(t)
	r.run(t, r.service(t, func(c *config.Config) { c.FacesEngine = "off" }))
	if r.be.count() != 0 {
		t.Fatalf("/faces requests = %d, want none while the engine is off", r.be.count())
	}
	if _, found, err := r.st.FacesState(context.Background(), r.docID(t)); err != nil || found {
		t.Fatalf("the engine off stored a row: found=%v err=%v", found, err)
	}
	// Rows of unchanged media stay while the engine is off.
	r.run(t, r.service(t, nil))
	r.run(t, r.service(t, func(c *config.Config) { c.FacesEngine = "off"; c.FacesMinScore = 0.1 }))
	if rows := r.values(t); !reflect.DeepEqual(rows, defaultValues) {
		t.Fatalf("the engine off must keep the rows and not rebuild them: %+v", rows)
	}
}

func TestFaces0109_TombstoneDeletesTheStoredFaces(t *testing.T) {
	t.Parallel()
	r := newFacesRig(t)
	r.run(t, r.service(t, nil))
	docID := r.docID(t)
	if err := os.Remove(r.video); err != nil {
		t.Fatal(err)
	}
	r.run(t, r.service(t, nil))
	if _, found, err := r.st.FacesState(context.Background(), docID); err != nil || found {
		t.Fatalf("a tombstoned document kept its stored response: found=%v err=%v", found, err)
	}
	if rows, err := r.st.ShotFaces(context.Background(), docID); err != nil || len(rows) != 0 {
		t.Fatalf("a tombstoned document kept its rows: %+v err=%v", rows, err)
	}
}

func TestFaces0109_NeedsRequest(t *testing.T) {
	current := store.FacesRow{ContentHash: "c1", RequestHash: "r1", HasResponse: true}
	if ingest.NeedsFacesRequest(current, true, "c1", "r1", false) {
		t.Fatal("a current stored response must not be requested again")
	}
	failed := current
	failed.FailedUnix = 9
	noResponse := current
	noResponse.HasResponse = false
	for name, tc := range map[string]struct {
		row   store.FacesRow
		found bool
		c, r  string
		force bool
	}{
		"no row":           {store.FacesRow{}, false, "c1", "r1", false},
		"no response":      {noResponse, true, "c1", "r1", false},
		"content changed":  {current, true, "c2", "r1", false},
		"request changed":  {current, true, "c1", "r2", false},
		"last one failed":  {failed, true, "c1", "r1", false},
		"forced reindex":   {current, true, "c1", "r1", true},
		"failure no reply": {store.FacesRow{FailedUnix: 3}, true, "c1", "r1", false},
	} {
		if !ingest.NeedsFacesRequest(tc.row, tc.found, tc.c, tc.r, tc.force) {
			t.Fatalf("%s: want a request", name)
		}
	}
}
