package tests

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dirstral/dir2mcp/internal/config"
	"github.com/dirstral/dir2mcp/internal/ingest"
	"github.com/dirstral/dir2mcp/internal/model"
	"github.com/dirstral/dir2mcp/internal/retrieval"
	"github.com/dirstral/dir2mcp/internal/store"
)

// Give the indexed control in list_files fixtures a searchable text chunk.
func seedListedTextChunk(t *testing.T, st *store.SQLiteStore, path string) {
	t.Helper()
	if err := st.UpsertChunkTask(t.Context(), model.ChunkTask{
		Label: 1, Text: "x", IndexKind: "text",
		Metadata: model.ChunkMetadata{ChunkID: 1, RelPath: path, DocType: "md"},
	}); err != nil {
		t.Fatal(err)
	}
}

// SPEC §15.5: observe a real scan between publishing the document row and
// committing its first chunk. Both list_files and stats must describe the
// same snapshot that a caller can actually search.
func TestListFilesDocumentReadinessDuringScan(t *testing.T) {
	cfg := config.Default()
	cfg.RootDir, cfg.StateDir = t.TempDir(), t.TempDir()
	const path, term = "meeting.md", "goldfinch"
	if err := os.WriteFile(filepath.Join(cfg.RootDir, path), []byte("The goldfinch arrived.\n"), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	st := store.NewSQLiteStore(filepath.Join(cfg.StateDir, "meta.sqlite"))
	if err := st.Init(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	svc, err := ingest.NewService(cfg, st)
	if err != nil {
		t.Fatal(err)
	}

	var sawRow atomic.Bool
	svc.SetOnDocumentContentHash(func(p, hash string) {
		if p == path && hash == "" && sawRow.CompareAndSwap(false, true) {
			// Notifications run synchronously after the document write. Keep
			// assertions in a subtest so a failure cannot exit the scan worker.
			t.Run("before first chunk", func(t *testing.T) {
				checkReadiness(t, cfg, st, path, term, "pending", 0)
			})
		}
	})
	if err := svc.Run(ctx); err != nil {
		t.Fatal(err)
	}
	if !sawRow.Load() {
		t.Fatal("scan never published an unfinished document")
	}

	checkReadiness(t, cfg, st, path, term, "ok", 1)

	// A retry on another track can withhold the hash after a usable chunk
	// has committed. This corpus has no embedding worker, but BM25 works.
	doc, err := st.GetDocumentByPath(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	doc.ContentHash = ""
	if err := st.UpsertDocument(ctx, doc); err != nil {
		t.Fatal(err)
	}
	checkReadiness(t, cfg, st, path, term, "ok", 1)
}

func checkReadiness(t *testing.T, cfg config.Config, st *store.SQLiteStore, path, term, want string, indexed int64) {
	ctx := t.Context()
	t.Helper()
	if got := listFileStatuses(t, cfg.StateDir, cfg.RootDir, st)[path]; got != want {
		t.Errorf("list_files status = %q, want %q", got, want)
	}
	reader := retrieval.NewService(st, nil, nil, nil)
	reader.SetRootDir(cfg.RootDir)
	reader.SetStateDir(cfg.StateDir)
	stats := statsIndexingWith(t, reader)
	if stats["scanned"] != float64(1) || stats["indexed"] != float64(indexed) {
		t.Errorf("scanned=%v indexed=%v, want 1 and %d", stats["scanned"], stats["indexed"], indexed)
	}
	hits, err := st.SearchBM25(ctx, term, 1, "text")
	if err != nil {
		t.Fatal(err)
	}
	if int64(len(hits)) != indexed {
		t.Fatalf("got %d lexical hits, want %d", len(hits), indexed)
	}
	if len(hits) > 0 {
		text, err := reader.OpenFile(ctx, hits[0].RelPath, hits[0].Span, 1000)
		if err != nil || !strings.Contains(text, term) {
			t.Fatalf("open_file on the hit returned %q, %v", text, err)
		}
	}
}
