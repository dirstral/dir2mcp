package tests

import (
	"context"
	"testing"

	"github.com/dirstral/dir2mcp/internal/model"
	"github.com/dirstral/dir2mcp/internal/store"
)

// SPEC §5.8 (spec 0.105.0): media_shot_captions holds the stored answers of
// shot captions, keyed by (doc_id, start_ms, end_ms, content_hash,
// identity_hash). A tombstoned document's answers are deleted with it.

func seedCaptionDoc(t *testing.T, st *store.SQLiteStore, relPath string) model.Document {
	t.Helper()
	ctx := context.Background()
	if err := st.UpsertDocument(ctx, model.Document{
		RelPath: relPath, DocType: "video", Status: "ok", ContentHash: "c1",
	}); err != nil {
		t.Fatalf("UpsertDocument: %v", err)
	}
	doc, err := st.GetDocumentByPath(ctx, relPath)
	if err != nil {
		t.Fatalf("GetDocumentByPath: %v", err)
	}
	return doc
}

func TestShotCaptions0105_KeyedStorage(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	doc := seedCaptionDoc(t, st, "news.mp4")
	put := func(start, end int, content, identity, answer string) {
		t.Helper()
		if err := st.PutShotCaption(ctx, store.ShotCaption{
			DocID: doc.DocID, StartMS: start, EndMS: end, ContentHash: content,
			IdentityHash: identity, Answer: answer, CreatedUnix: 1,
		}); err != nil {
			t.Fatalf("PutShotCaption: %v", err)
		}
	}
	put(4000, 10000, "c1", "id1", "second")
	put(0, 4000, "c1", "id1", "first")
	put(0, 4000, "c1", "id2", "other identity")
	put(0, 4000, "c2", "id1", "other content")
	put(0, 4000, "c1", "id1", "first, replaced") // same key: replaced
	put(0, 5000, "c1", "id1", "")                // another range; an empty answer is stored

	got, err := st.ShotCaptions(ctx, doc.DocID, "c1", "id1")
	if err != nil {
		t.Fatalf("ShotCaptions: %v", err)
	}
	want := []store.ShotCaption{
		{StartMS: 0, EndMS: 4000, Answer: "first, replaced"},
		{StartMS: 0, EndMS: 5000, Answer: ""},
		{StartMS: 4000, EndMS: 10000, Answer: "second"},
	}
	if len(got) != len(want) {
		t.Fatalf("ShotCaptions = %+v, want %d rows", got, len(want))
	}
	for i := range want {
		if got[i].StartMS != want[i].StartMS || got[i].EndMS != want[i].EndMS || got[i].Answer != want[i].Answer {
			t.Fatalf("row %d = %+v, want %+v", i, got[i], want[i])
		}
	}
	requireOneAnswer(t, st, doc.DocID, "c1", "id2", "other identity")
	requireOneAnswer(t, st, doc.DocID, "c2", "id1", "other content")
}

// requireOneAnswer requires exactly one stored answer at [0,4000) under one
// content and one identity.
func requireOneAnswer(t *testing.T, st *store.SQLiteStore, docID int64, content, identity, answer string) {
	t.Helper()
	got, err := st.ShotCaptions(context.Background(), docID, content, identity)
	if err != nil || len(got) != 1 || got[0].StartMS != 0 || got[0].EndMS != 4000 || got[0].Answer != answer {
		t.Fatalf("(%s, %s) = %+v (err %v), want %q at [0,4000)", content, identity, got, err, answer)
	}
}

func TestShotCaptions0105_TombstoneDeletesAnswers(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	doc := seedCaptionDoc(t, st, "news.mp4")
	c := store.ShotCaption{DocID: doc.DocID, StartMS: 0, EndMS: 4000, ContentHash: "c1", IdentityHash: "id1", Answer: "a desk"}
	if err := st.PutShotCaption(ctx, c); err != nil {
		t.Fatalf("PutShotCaption: %v", err)
	}
	if err := st.MarkDocumentDeleted(ctx, "news.mp4"); err != nil {
		t.Fatalf("MarkDocumentDeleted: %v", err)
	}
	if got, err := st.ShotCaptions(ctx, doc.DocID, "c1", "id1"); err != nil || len(got) != 0 {
		t.Fatalf("a tombstoned document kept its stored answers: %+v (err %v)", got, err)
	}
	// A request that returns after the delete stores nothing.
	if err := st.PutShotCaption(ctx, c); err != nil {
		t.Fatalf("PutShotCaption after the delete: %v", err)
	}
	if got, err := st.ShotCaptions(ctx, doc.DocID, "c1", "id1"); err != nil || len(got) != 0 {
		t.Fatalf("a tombstoned document got an answer back: %+v (err %v)", got, err)
	}
}

// seedCaptionRep writes an active caption representation for doc.
func seedCaptionRep(t *testing.T, st *store.SQLiteStore, doc model.Document) int64 {
	t.Helper()
	repID, err := st.UpsertRepresentation(context.Background(), model.Representation{
		DocID: doc.DocID, RepType: "caption", RepHash: "h1", MetaJSON: `{"content_hash":"c1"}`,
	})
	if err != nil {
		t.Fatalf("UpsertRepresentation: %v", err)
	}
	return repID
}

func TestShotCaptions0105_ActiveRepresentationState(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	doc := seedCaptionDoc(t, st, "news.mp4")
	if _, _, found, err := st.ActiveRepresentationState(ctx, doc.DocID, "caption"); err != nil || found {
		t.Fatalf("no representation yet: found=%v err=%v", found, err)
	}
	repID := seedCaptionRep(t, st, doc)
	hash, meta, found, err := st.ActiveRepresentationState(ctx, doc.DocID, "caption")
	if err != nil || !found || hash != "h1" || meta != `{"content_hash":"c1"}` {
		t.Fatalf("state = %q %q found=%v err=%v", hash, meta, found, err)
	}
	if _, err := st.SoftDeleteRepresentations(ctx, "news.mp4", []int64{repID}); err != nil {
		t.Fatalf("SoftDeleteRepresentations: %v", err)
	}
	if _, _, found, err := st.ActiveRepresentationState(ctx, doc.DocID, "caption"); err != nil || found {
		t.Fatalf("a retired representation is still active: found=%v err=%v", found, err)
	}
}

func TestShotCaptions0105_ActiveRepresentationsOfType(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	doc := seedCaptionDoc(t, st, "news.mp4")
	repID := seedCaptionRep(t, st, doc)
	rows, err := st.ActiveRepresentationsOfType(ctx, "caption")
	if err != nil || len(rows) != 1 || rows[0].RepID != repID || rows[0].ContentHash != "c1" || rows[0].RelPath != "news.mp4" {
		t.Fatalf("ActiveRepresentationsOfType = %+v (err %v)", rows, err)
	}
	if _, err := st.SoftDeleteRepresentations(ctx, "news.mp4", []int64{repID}); err != nil {
		t.Fatalf("SoftDeleteRepresentations: %v", err)
	}
	if rows, err := st.ActiveRepresentationsOfType(ctx, "caption"); err != nil || len(rows) != 0 {
		t.Fatalf("a retired representation is still listed: %+v (err %v)", rows, err)
	}
}
