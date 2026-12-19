package tests

import (
	"context"
	"errors"
	"testing"

	"github.com/dirstral/dir2mcp/internal/model"
)

func TestWithdrawDocument1151(t *testing.T) {
	for _, status := range []string{"skipped", "secret_excluded", "deleted"} {
		t.Run(status, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			st := newErroredDocStore(t)
			const path = "withdrawn.md"
			id := uint64(seedDocWithPendingChunk(ctx, t, st, path, "ok"))
			addEmbeddedChunk(t, st, 100, path, "withdrawn notice")
			other := seedDocWithPendingChunk(ctx, t, st, "other.md", "ok")
			if status == "deleted" {
				if err := st.MarkDocumentDeleted(ctx, path); err != nil {
					t.Fatal(err)
				}
			} else {
				setDocStatus(t, st, path, status)
			}

			// A later reclassification must not revive the old outputs.
			setDocStatus(t, st, path, "ok")
			reps, err := st.ActiveRepresentations(ctx, path)
			if err != nil || len(reps) != 0 {
				t.Fatalf("withdrawn representations: %v, %v", reps, err)
			}
			for _, label := range []uint64{id, 100} {
				if _, _, err := st.ChunkTaskByID(ctx, label); !errors.Is(err, model.ErrNotFound) {
					t.Fatalf("chunk %d still live: %v", label, err)
				}
			}
			hits, err := st.SearchBM25(ctx, "withdrawn", 10, "text")
			if err != nil || len(hits) != 0 {
				t.Fatalf("lexical hits after withdrawal: %v, %v", hits, err)
			}
			pending, err := st.NextPending(ctx, 10, "text")
			if err != nil || len(pending) != 1 || pending[0].Label != uint64(other) {
				t.Fatalf("pending after withdrawal: %v, %v", pending, err)
			}
		})
	}
}

// A stale task can exist in an older database or arrive from an in-flight
// writer. The read paths must protect the parent even without tombstones.
func TestHiddenParent1151(t *testing.T) {
	for _, status := range []string{"skipped", "secret_excluded", "pending"} {
		t.Run(status, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			st := newErroredDocStore(t)
			const path = "withdrawn.md"
			id := uint64(seedDocWithPendingChunk(ctx, t, st, path, status))
			if _, _, err := st.ChunkTaskByID(ctx, id); !errors.Is(err, model.ErrNotFound) {
				t.Fatalf("ChunkTaskByID: %v", err)
			}
			hits, err := st.SearchBM25(ctx, "withdrawn", 10, "text")
			if err != nil || len(hits) != 0 {
				t.Fatalf("hidden hits: %v, %v", hits, err)
			}
			pending, err := st.NextPending(ctx, 10, "text")
			if err != nil || len(pending) != 0 {
				t.Fatalf("hidden tasks: %v, %v", pending, err)
			}
		})
	}
}
