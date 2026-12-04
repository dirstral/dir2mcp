package tests

import (
	"context"
	"reflect"
	"testing"

	"github.com/dirstral/dir2mcp/internal/faces"
	"github.com/dirstral/dir2mcp/internal/store"
)

// SPEC §5.11 and §8.14.6 (spec 0.109.0): media_faces holds one stored
// normalized response for each video that the daemon requested, and
// media_shot_faces one row for each shot. A new response, its rules_json and
// all per-shot rows of the video are written in ONE transaction.

func facesRowOf(t *testing.T, st *store.SQLiteStore, docID int64) store.FacesRow {
	t.Helper()
	row, found, err := st.FacesState(context.Background(), docID)
	if err != nil || !found {
		t.Fatalf("FacesState: found=%v err=%v", found, err)
	}
	return row
}

func shotFacesOf(t *testing.T, st *store.SQLiteStore, docID int64) []faces.ShotValues {
	t.Helper()
	rows, err := st.ShotFaces(context.Background(), docID)
	if err != nil {
		t.Fatalf("ShotFaces: %v", err)
	}
	return rows
}

func facesResponseOf(t *testing.T, st *store.SQLiteStore, docID int64) string {
	t.Helper()
	body, err := st.FacesResponse(context.Background(), docID)
	if err != nil {
		t.Fatalf("FacesResponse: %v", err)
	}
	return string(body)
}

var (
	oldValues = []faces.ShotValues{
		{StartMS: 0, EndMS: 4000, Frames: 1, FaceFrames: 1, FaceCount: 2, FaceFrameShare: 1, LargestFaceShare: 0.0313},
		{StartMS: 4000, EndMS: 10000, Frames: 1, FaceFrames: 0, FaceCount: 0},
	}
	newValues = []faces.ShotValues{
		{StartMS: 0, EndMS: 5000, Frames: 2, FaceFrames: 1, FaceCount: 1, FaceFrameShare: 0.5, LargestFaceShare: 0.12},
	}
)

// mustPutFaces stores a response with its rows and fails unless it is stored.
func mustPutFaces(t *testing.T, st *store.SQLiteStore, row store.FacesRow, body string, values []faces.ShotValues) {
	t.Helper()
	if ok, err := st.PutFaces(context.Background(), row, []byte(body), values); err != nil || !ok {
		t.Fatalf("PutFaces: stored=%v err=%v", ok, err)
	}
}

func markFacesFailed(t *testing.T, st *store.SQLiteStore, docID, nowUnix int64) {
	t.Helper()
	if err := st.MarkFacesFailed(context.Background(), docID, nowUnix); err != nil {
		t.Fatalf("MarkFacesFailed: %v", err)
	}
}

// assertFaces checks the stored row, the stored response and the per-shot
// rows of a document together.
func assertFaces(t *testing.T, st *store.SQLiteStore, want store.FacesRow, body string, values []faces.ShotValues) {
	t.Helper()
	if row := facesRowOf(t, st, want.DocID); row != want {
		t.Fatalf("row = %+v, want %+v", row, want)
	}
	if got := facesResponseOf(t, st, want.DocID); got != body {
		t.Fatalf("stored response = %q, want %q", got, body)
	}
	if rows := shotFacesOf(t, st, want.DocID); !reflect.DeepEqual(rows, values) {
		t.Fatalf("rows = %+v, want %+v", rows, values)
	}
}

func TestFaces0109_StoreReplaceAndFailure(t *testing.T) {
	st := newTestStore(t)
	doc := seedCaptionDoc(t, st, "news.mp4")
	if _, found, err := st.FacesState(context.Background(), doc.DocID); err != nil || found {
		t.Fatalf("no row yet: found=%v err=%v", found, err)
	}

	// A failure with no earlier response gives a row with no response.
	markFacesFailed(t, st, doc.DocID, 5)
	assertFaces(t, st, store.FacesRow{DocID: doc.DocID, FailedUnix: 5}, "", []faces.ShotValues{})

	// A success writes the response, rules_json and the rows together and
	// clears the failure.
	put := store.FacesRow{DocID: doc.DocID, ContentHash: "c1", RequestHash: "r1",
		EngineJSON: `{"name":"fake-faces","version":"2.1"}`, RulesJSON: `{"min_score":0.6}`, CreatedUnix: 7}
	mustPutFaces(t, st, put, `{"v":1}`, oldValues)
	want := put
	want.HasResponse, want.ShotRows = true, 2
	assertFaces(t, st, want, `{"v":1}`, oldValues)

	// A later failure keeps the stored response, its hashes and the rows.
	markFacesFailed(t, st, doc.DocID, 9)
	want.FailedUnix = 9
	assertFaces(t, st, want, `{"v":1}`, oldValues)

	// The next success in the same second still moves created_unix forward,
	// and replaces all rows of the video.
	put.RequestHash = "r2"
	mustPutFaces(t, st, put, `{"v":2}`, newValues)
	want = put
	want.HasResponse, want.ShotRows, want.CreatedUnix = true, 1, 8
	assertFaces(t, st, want, `{"v":2}`, newValues)
}

// TestFaces0109_StoreOneTransaction: a failure between the response write
// and the rows leaves the old response and the old rows together (SPEC
// §8.14.6). The new rows hold two shots with the same start, so the row
// insert fails after the response was written in the transaction.
func TestFaces0109_StoreOneTransaction(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	doc := seedCaptionDoc(t, st, "news.mp4")
	old := store.FacesRow{DocID: doc.DocID, ContentHash: "c1", RequestHash: "r1", EngineJSON: `{"name":"a","version":"1"}`,
		RulesJSON: `{"old":true}`, CreatedUnix: 7}
	if ok, err := st.PutFaces(ctx, old, []byte(`{"old":true}`), oldValues); err != nil || !ok {
		t.Fatalf("PutFaces: stored=%v err=%v", ok, err)
	}
	before := facesRowOf(t, st, doc.DocID)

	broken := []faces.ShotValues{{StartMS: 0, EndMS: 2000, Frames: 1}, {StartMS: 0, EndMS: 4000, Frames: 1}}
	next := store.FacesRow{DocID: doc.DocID, ContentHash: "c1", RequestHash: "r2", EngineJSON: `{"name":"b","version":"2"}`,
		RulesJSON: `{"new":true}`, CreatedUnix: 100}
	if ok, err := st.PutFaces(ctx, next, []byte(`{"new":true}`), broken); err == nil || ok {
		t.Fatalf("PutFaces with a failing row insert: stored=%v err=%v, want an error", ok, err)
	}
	if row := facesRowOf(t, st, doc.DocID); row != before {
		t.Fatalf("row after the failed write = %+v, want the old %+v", row, before)
	}
	if body := facesResponseOf(t, st, doc.DocID); body != `{"old":true}` {
		t.Fatalf("response after the failed write = %q, want the old one", body)
	}
	if rows := shotFacesOf(t, st, doc.DocID); !reflect.DeepEqual(rows, oldValues) {
		t.Fatalf("rows after the failed write = %+v, want the old rows", rows)
	}

	// The same holds for a parse-rule rebuild: rows and rules_json together.
	if ok, err := st.RebuildShotFaces(ctx, doc.DocID, before.CreatedUnix, `{"new":true}`, broken); err == nil || ok {
		t.Fatalf("RebuildShotFaces with a failing row insert: stored=%v err=%v", ok, err)
	}
	if row := facesRowOf(t, st, doc.DocID); row.RulesJSON != `{"old":true}` {
		t.Fatalf("rules_json after the failed rebuild = %s, want the old one", row.RulesJSON)
	}
	if rows := shotFacesOf(t, st, doc.DocID); !reflect.DeepEqual(rows, oldValues) {
		t.Fatalf("rows after the failed rebuild = %+v", rows)
	}
}

func TestFaces0109_StoreRebuild(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	doc := seedCaptionDoc(t, st, "news.mp4")
	put := store.FacesRow{DocID: doc.DocID, ContentHash: "c1", RequestHash: "r1", RulesJSON: `{"a":1}`, CreatedUnix: 7}
	if _, err := st.PutFaces(ctx, put, []byte(`{"v":1}`), oldValues); err != nil {
		t.Fatal(err)
	}
	// A rebuild for another stored response revision writes nothing.
	if ok, err := st.RebuildShotFaces(ctx, doc.DocID, 6, `{"a":2}`, newValues); err != nil || ok {
		t.Fatalf("rebuild of a replaced response: stored=%v err=%v", ok, err)
	}
	if row := facesRowOf(t, st, doc.DocID); row.RulesJSON != `{"a":1}` {
		t.Fatalf("rules_json = %s", row.RulesJSON)
	}
	// A rebuild of the current response writes rows and rules_json.
	if ok, err := st.RebuildShotFaces(ctx, doc.DocID, 7, `{"a":2}`, newValues); err != nil || !ok {
		t.Fatalf("rebuild: stored=%v err=%v", ok, err)
	}
	row := facesRowOf(t, st, doc.DocID)
	if row.RulesJSON != `{"a":2}` || row.ShotRows != 1 || row.CreatedUnix != 7 || row.RequestHash != "r1" {
		t.Fatalf("row after the rebuild = %+v", row)
	}
	if body := facesResponseOf(t, st, doc.DocID); body != `{"v":1}` {
		t.Fatalf("a rebuild must keep the stored response: %q", body)
	}
}

// TestFaces0109_StoreMediaChange covers the media change rule: the rows of
// changed content go, and the stored response stays, unused.
func TestFaces0109_StoreMediaChange(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	doc := seedCaptionDoc(t, st, "news.mp4")
	other := seedCaptionDoc(t, st, "other.mp4")
	for _, id := range []int64{doc.DocID, other.DocID} {
		mustPutFaces(t, st, store.FacesRow{DocID: id, ContentHash: "c1", RequestHash: "r1", RulesJSON: "{}", CreatedUnix: 7}, `{"v":1}`, oldValues)
	}
	// Unchanged media: the sweep deletes nothing.
	if n, err := st.DeleteStaleShotFaces(ctx); err != nil || n != 0 {
		t.Fatalf("sweep of unchanged media: n=%d err=%v", n, err)
	}
	// Changed media of one document: its rows go, its response stays.
	changed := doc
	changed.ContentHash = "c2"
	if err := st.UpsertDocument(ctx, changed); err != nil {
		t.Fatal(err)
	}
	if n, err := st.DeleteStaleShotFaces(ctx); err != nil || n != 2 {
		t.Fatalf("sweep of changed media: n=%d err=%v, want 2", n, err)
	}
	assertFaces(t, st, store.FacesRow{DocID: doc.DocID, ContentHash: "c1", RequestHash: "r1", RulesJSON: "{}",
		HasResponse: true, CreatedUnix: 7}, `{"v":1}`, []faces.ShotValues{})
	if rows := shotFacesOf(t, st, other.DocID); len(rows) != 2 {
		t.Fatalf("rows of the unchanged document = %+v", rows)
	}
	// The per-document rule deletes the rows of one document.
	if n, err := st.DeleteShotFaces(ctx, other.DocID); err != nil || n != 2 {
		t.Fatalf("DeleteShotFaces: n=%d err=%v", n, err)
	}
}

// TestFaces0109_StoreLateResponseForChangedContent: a response whose request
// read content that changed during the request is not stored. The stored
// response and the rows of the earlier content stay for the media change rule.
func TestFaces0109_StoreLateResponseForChangedContent(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	doc := seedCaptionDoc(t, st, "news.mp4")
	mustPutFaces(t, st, store.FacesRow{DocID: doc.DocID, ContentHash: "c1", RequestHash: "r1", RulesJSON: "{}", CreatedUnix: 7}, `{"v":1}`, oldValues)
	changed := doc
	changed.ContentHash = "c2"
	if err := st.UpsertDocument(ctx, changed); err != nil {
		t.Fatal(err)
	}
	late := store.FacesRow{DocID: doc.DocID, ContentHash: "c1", RequestHash: "r2", RulesJSON: "{}", CreatedUnix: 8}
	if ok, err := st.PutFaces(ctx, late, []byte(`{"v":2}`), newValues); err != nil || ok {
		t.Fatalf("PutFaces for content that changed: stored=%v err=%v, want false", ok, err)
	}
	assertFaces(t, st, store.FacesRow{DocID: doc.DocID, ContentHash: "c1", RequestHash: "r1", RulesJSON: "{}",
		HasResponse: true, CreatedUnix: 7, ShotRows: 2}, `{"v":1}`, oldValues)
	// An empty content hash never matches.
	if ok, err := st.PutFaces(ctx, store.FacesRow{DocID: doc.DocID, CreatedUnix: 9}, []byte(`{}`), newValues); err != nil || ok {
		t.Fatalf("PutFaces with no content hash: stored=%v err=%v, want false", ok, err)
	}
	// The response for the current content is stored.
	current := store.FacesRow{DocID: doc.DocID, ContentHash: "c2", RequestHash: "r2", RulesJSON: "{}", CreatedUnix: 10}
	mustPutFaces(t, st, current, `{"v":3}`, newValues)
}

// TestFaces0109_StoreTombstone: a tombstoned document loses the stored
// response and the rows, and a late write for it stores nothing.
func TestFaces0109_StoreTombstone(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	doc := seedCaptionDoc(t, st, "other.mp4")
	mustPutFaces(t, st, store.FacesRow{DocID: doc.DocID, ContentHash: "c1", CreatedUnix: 9}, `{}`, oldValues)
	if err := st.MarkDocumentDeleted(ctx, "other.mp4"); err != nil {
		t.Fatalf("MarkDocumentDeleted: %v", err)
	}
	if _, found, err := st.FacesState(ctx, doc.DocID); err != nil || found {
		t.Fatalf("a tombstoned document kept its stored response: found=%v err=%v", found, err)
	}
	if rows := shotFacesOf(t, st, doc.DocID); len(rows) != 0 {
		t.Fatalf("a tombstoned document kept its rows: %+v", rows)
	}
	if ok, err := st.PutFaces(ctx, store.FacesRow{DocID: doc.DocID, ContentHash: "c1", CreatedUnix: 10}, []byte(`{}`), oldValues); err != nil || ok {
		t.Fatalf("PutFaces for a tombstoned document: stored=%v err=%v", ok, err)
	}
	if ok, err := st.RebuildShotFaces(ctx, doc.DocID, 9, "{}", oldValues); err != nil || ok {
		t.Fatalf("RebuildShotFaces for a tombstoned document: stored=%v err=%v", ok, err)
	}
}
