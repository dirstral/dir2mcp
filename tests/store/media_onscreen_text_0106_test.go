package tests

import (
	"context"
	"testing"

	"github.com/dirstral/dir2mcp/internal/store"
)

// SPEC §5.9 (spec 0.106.0): media_onscreen_text holds one stored response for
// each video that the daemon requested. A success replaces the row, a failure
// keeps the stored response, and a tombstoned document's row is deleted.

// onscreenRowOf returns the stored row of docID and fails when there is none.
func onscreenRowOf(t *testing.T, st *store.SQLiteStore, docID int64) store.OnscreenTextRow {
	t.Helper()
	row, found, err := st.OnscreenTextState(context.Background(), docID)
	if err != nil || !found {
		t.Fatalf("OnscreenTextState: found=%v err=%v", found, err)
	}
	return row
}

func putOnscreen(t *testing.T, st *store.SQLiteStore, row store.OnscreenTextRow, body string) {
	t.Helper()
	if err := st.PutOnscreenText(context.Background(), row, []byte(body)); err != nil {
		t.Fatalf("PutOnscreenText: %v", err)
	}
}

func markOnscreenFailed(t *testing.T, st *store.SQLiteStore, docID, nowUnix int64) {
	t.Helper()
	if err := st.MarkOnscreenTextFailed(context.Background(), docID, nowUnix); err != nil {
		t.Fatalf("MarkOnscreenTextFailed: %v", err)
	}
}

func TestOnscreenText0106_StoreReplaceAndFailure(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	doc := seedCaptionDoc(t, st, "news.mp4")
	if _, found, err := st.OnscreenTextState(ctx, doc.DocID); err != nil || found {
		t.Fatalf("no row yet: found=%v err=%v", found, err)
	}

	// A failure with no earlier response gives a row with no response.
	markOnscreenFailed(t, st, doc.DocID, 5)
	want := store.OnscreenTextRow{DocID: doc.DocID, FailedUnix: 5}
	if row := onscreenRowOf(t, st, doc.DocID); row != want {
		t.Fatalf("failure-only row = %+v, want %+v", row, want)
	}

	// A success replaces the row and clears the failure.
	put := store.OnscreenTextRow{DocID: doc.DocID, ContentHash: "c1", RequestHash: "r1",
		EngineJSON: `{"name":"paddle","version":"3.0"}`, CreatedUnix: 7}
	putOnscreen(t, st, put, `{"engine":{}}`)
	want = put
	want.HasResponse = true
	if row := onscreenRowOf(t, st, doc.DocID); row != want {
		t.Fatalf("row after success = %+v, want %+v", row, want)
	}

	// A later failure keeps the stored response and its hashes.
	markOnscreenFailed(t, st, doc.DocID, 9)
	want.FailedUnix = 9
	if row := onscreenRowOf(t, st, doc.DocID); row != want {
		t.Fatalf("row after a failure = %+v, want %+v", row, want)
	}
	body, err := st.OnscreenTextResponse(ctx, doc.DocID)
	if err != nil || string(body) != `{"engine":{}}` {
		t.Fatalf("stored response = %q err=%v", body, err)
	}

	// The next success replaces the response and clears the failure.
	put.RequestHash = "r2"
	putOnscreen(t, st, put, `{"second":true}`)
	if row := onscreenRowOf(t, st, doc.DocID); row.FailedUnix != 0 || row.RequestHash != "r2" {
		t.Fatalf("row after the second success = %+v", row)
	}
	if body, _ := st.OnscreenTextResponse(ctx, doc.DocID); string(body) != `{"second":true}` {
		t.Fatalf("stored response = %q, want the second body", body)
	}
}

func TestOnscreenText0106_StoreTombstoneDeletesTheRow(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	doc := seedCaptionDoc(t, st, "news.mp4")
	put := store.OnscreenTextRow{DocID: doc.DocID, ContentHash: "c1", RequestHash: "r1", EngineJSON: "{}"}
	if err := st.PutOnscreenText(ctx, put, []byte(`{}`)); err != nil {
		t.Fatalf("PutOnscreenText: %v", err)
	}
	if _, found, _ := st.OnscreenTextState(ctx, doc.DocID); !found {
		t.Fatal("the row was not stored")
	}
	if err := st.MarkDocumentDeleted(ctx, "news.mp4"); err != nil {
		t.Fatalf("MarkDocumentDeleted: %v", err)
	}
	if _, found, err := st.OnscreenTextState(ctx, doc.DocID); err != nil || found {
		t.Fatalf("a tombstoned document kept its row: found=%v err=%v", found, err)
	}
	// A request that returns after the delete stores nothing, and neither
	// does a failure.
	if err := st.PutOnscreenText(ctx, put, []byte(`{}`)); err != nil {
		t.Fatalf("PutOnscreenText after the delete: %v", err)
	}
	if err := st.MarkOnscreenTextFailed(ctx, doc.DocID, 3); err != nil {
		t.Fatalf("MarkOnscreenTextFailed after the delete: %v", err)
	}
	if _, found, err := st.OnscreenTextState(ctx, doc.DocID); err != nil || found {
		t.Fatalf("a tombstoned document got a row back: found=%v err=%v", found, err)
	}
}

// TestOnscreenText0106_StoreRevisionMovesForward covers two successful
// responses stored within one second. Each replacement moves created_unix
// forward, so a build that recorded the first revision sees the second one
// as new (SPEC §8.12.7).
func TestOnscreenText0106_StoreRevisionMovesForward(t *testing.T) {
	st := newTestStore(t)
	doc := seedCaptionDoc(t, st, "news.mp4")
	row := store.OnscreenTextRow{DocID: doc.DocID, ContentHash: "c1", RequestHash: "r1",
		EngineJSON: `{"name":"paddle","version":"3.0"}`, CreatedUnix: 100}
	putOnscreen(t, st, row, `{"engine":{},"frames":[]}`)
	first := onscreenRowOf(t, st, doc.DocID).CreatedUnix
	putOnscreen(t, st, row, `{"engine":{},"frames":[{"t_ms":1000,"lines":[]}]}`)
	second := onscreenRowOf(t, st, doc.DocID).CreatedUnix
	if first != 100 || second <= first {
		t.Fatalf("created_unix = %d then %d, want 100 then a larger value", first, second)
	}
	// A later clock still wins.
	row.CreatedUnix = 500
	putOnscreen(t, st, row, `{"engine":{},"frames":[]}`)
	if got := onscreenRowOf(t, st, doc.DocID).CreatedUnix; got != 500 {
		t.Fatalf("created_unix = %d, want 500", got)
	}
}
