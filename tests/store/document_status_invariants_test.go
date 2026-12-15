package tests

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/dirstral/dir2mcp/internal/model"
	"github.com/dirstral/dir2mcp/internal/store"
	"github.com/dirstral/dir2mcp/tests/testutil"
)

// seedDocWithPendingChunk creates a document at relPath with the given status and
// a single live, pending text chunk hung off a fresh representation. It returns
// the chunk id so callers can assert NextPending visibility.
func seedDocWithPendingChunk(ctx context.Context, t *testing.T, st *store.SQLiteStore, relPath, status string) int64 {
	t.Helper()
	if err := st.UpsertDocument(ctx, model.Document{
		RelPath: relPath, DocType: "md", SourceType: "filesystem", Status: status,
	}); err != nil {
		t.Fatalf("UpsertDocument(%s, %s): %v", relPath, status, err)
	}
	doc, err := st.GetDocumentByPath(ctx, relPath)
	if err != nil {
		t.Fatalf("GetDocumentByPath(%s): %v", relPath, err)
	}

	var chunkID int64
	err = st.WithTx(ctx, func(tx model.RepresentationStore) error {
		repID, rerr := tx.UpsertRepresentation(ctx, model.Representation{
			DocID: doc.DocID, RepType: "raw_text", RepHash: "h-" + relPath,
		})
		if rerr != nil {
			return rerr
		}
		id, cerr := tx.InsertChunkWithSpans(ctx, model.Chunk{
			RepID: repID, Ordinal: 0, Text: "body of " + relPath, TextHash: "th-" + relPath,
			IndexKind: "text", EmbeddingStatus: "pending",
		}, []model.Span{{Kind: "lines", StartLine: 1, EndLine: 1}})
		chunkID = id
		return cerr
	})
	if err != nil {
		t.Fatalf("seed chunk for %s: %v", relPath, err)
	}
	return chunkID
}

// TestDocumentStatus_SecretExcludedRoundTrips pins issue #425 invariant 1: a
// document withheld because it contains secrets is persisted faithfully as
// "secret_excluded" (not collapsed to "ok" by normalizeStatus) and is counted as
// skipped, not indexed, so the audit signal survives.
func TestDocumentStatus_SecretExcludedRoundTrips(t *testing.T) {
	ctx := context.Background()
	st := store.NewSQLiteStore(filepath.Join(testutil.TempDir(t), "meta.sqlite"))
	defer func() { _ = st.Close() }()
	if err := st.Init(ctx); err != nil {
		t.Fatalf("Init: %v", err)
	}

	const relPath = "secrets/leaked.env"
	if err := st.UpsertDocument(ctx, model.Document{
		RelPath: relPath, DocType: "env", SourceType: "filesystem", Status: "secret_excluded",
	}); err != nil {
		t.Fatalf("UpsertDocument: %v", err)
	}

	doc, err := st.GetDocumentByPath(ctx, relPath)
	if err != nil {
		t.Fatalf("GetDocumentByPath: %v", err)
	}
	if doc.Status != "secret_excluded" {
		t.Fatalf("status = %q, want secret_excluded (must not collapse to ok)", doc.Status)
	}

	// Add an ordinary indexed doc so we can tell indexed/skipped apart.
	seedDocWithPendingChunk(ctx, t, st, "docs/ok.md", "ok")

	stats, err := st.CorpusStats(ctx)
	if err != nil {
		t.Fatalf("CorpusStats: %v", err)
	}
	if stats.Indexed != 1 {
		t.Fatalf("Indexed = %d, want 1 (secret_excluded must not be indexed)", stats.Indexed)
	}
	if stats.Skipped != 1 {
		t.Fatalf("Skipped = %d, want 1 (secret_excluded must count as skipped)", stats.Skipped)
	}
}

// TestNextPending_SkipsErroredAndDeletedParents pins issue #425 invariant 2:
// NextPending must not hand out chunks whose parent document is status='error'
// or tombstoned, while chunks of an 'ok' document remain visible.
func TestNextPending_SkipsErroredAndDeletedParents(t *testing.T) {
	ctx := context.Background()
	st := store.NewSQLiteStore(filepath.Join(testutil.TempDir(t), "meta.sqlite"))
	defer func() { _ = st.Close() }()
	if err := st.Init(ctx); err != nil {
		t.Fatalf("Init: %v", err)
	}

	okChunk := seedDocWithPendingChunk(ctx, t, st, "docs/ok.md", "ok")
	_ = seedDocWithPendingChunk(ctx, t, st, "docs/broken.md", "error")
	deletedChunk := seedDocWithPendingChunk(ctx, t, st, "docs/gone.md", "ok")
	if err := st.MarkDocumentDeleted(ctx, "docs/gone.md"); err != nil {
		t.Fatalf("MarkDocumentDeleted: %v", err)
	}

	tasks, err := st.NextPending(ctx, 100, "text")
	if err != nil {
		t.Fatalf("NextPending: %v", err)
	}

	got := make(map[int64]bool, len(tasks))
	for _, task := range tasks {
		got[int64(task.Label)] = true
	}

	if !got[okChunk] {
		t.Fatalf("ok document's chunk %d missing from NextPending: %#v", okChunk, tasks)
	}
	for _, task := range tasks {
		if task.Metadata.RelPath == "docs/broken.md" {
			t.Fatalf("errored document's chunk leaked into NextPending: %#v", task)
		}
	}
	if got[deletedChunk] {
		t.Fatalf("tombstoned document's chunk %d leaked into NextPending", deletedChunk)
	}
}

func TestDocumentReadinessRequiresALiveChunk(t *testing.T) {
	ctx := t.Context()
	st := store.NewSQLiteStore(filepath.Join(t.TempDir(), "meta.sqlite"))
	if err := st.Init(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	const name = "clip.mp4"
	if err := st.UpsertDocument(ctx, model.Document{RelPath: name, DocType: "video", ContentHash: "finalized", Status: "ok"}); err != nil {
		t.Fatal(err)
	}
	task := model.ChunkTask{Label: 1, Metadata: model.ChunkMetadata{ChunkID: 1, RelPath: name, DocType: "video"}}
	if err := st.UpsertChunkTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	expect := func(want string) {
		t.Helper()
		docs, total, err := st.ListVisibleFiles(ctx, "", "*.mp4", 1, 0, false)
		if err != nil || total != 1 || len(docs) != 1 || docs[0].Status != want {
			t.Fatalf("want one %s document, got %+v total=%d err=%v", want, docs, total, err)
		}
		raw, _, err := st.ListFiles(ctx, "", "*.mp4", 1, 0)
		if err != nil || len(raw) != 1 || raw[0].Status != "ok" {
			t.Fatalf("stored document changed: %+v, %v", raw, err)
		}
	}
	// The bytes are finalized but an empty media chunk needs its vector.
	expect("pending")
	if err := st.MarkEmbedded(ctx, []uint64{1}); err != nil {
		t.Fatal(err)
	}
	expect("ok")
	if err := st.MarkFailed(ctx, []uint64{1}, "failed"); err != nil {
		t.Fatal(err)
	}
	expect("pending")
	task.Text = "transcript"
	if err := st.UpsertChunkTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	expect("ok")
	if _, err := st.ResetForSecretPolicy(ctx, "updated", nil, nil, true); err != nil {
		t.Fatal(err)
	}
	expect("pending")
}

// CorpusStats must see the last published chunk while ingest is replacing it.
// A chunk-only commit changes readiness without changing a document row.
func TestCorpusStats_ReadinessDuringWrite(t *testing.T) {
	ctx := t.Context()
	st := newTestStore(t)
	chunkID := seedDocWithPendingChunk(ctx, t, st, "notes.md", "ok")
	db, _, _, err := st.HandlesForTest(ctx)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, "UPDATE chunks SET deleted = 1 WHERE chunk_id = ?", chunkID); err != nil {
		t.Fatal(err)
	}

	expect := func(want int64) {
		t.Helper()
		readCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		stats, err := st.CorpusStats(readCtx)
		if err != nil {
			t.Fatal(err)
		}
		if stats.Scanned != 1 || stats.Indexed != want || stats.ChunksTotal != want {
			t.Fatalf("want one document and %d indexed with live chunks, got %+v", want, stats)
		}
	}
	expect(1)
	expect(1) // repeat in the same data_version epoch
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	expect(0)
	if _, err := db.ExecContext(ctx, "UPDATE chunks SET deleted = 0 WHERE chunk_id = ?", chunkID); err != nil {
		t.Fatal(err)
	}
	expect(1)
}
