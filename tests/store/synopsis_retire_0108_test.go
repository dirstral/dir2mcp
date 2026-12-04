package tests

import (
	"context"
	"testing"

	"github.com/dirstral/dir2mcp/internal/model"
	"github.com/dirstral/dir2mcp/internal/store"
)

// SPEC §8.13.6 (spec 0.108.0): the end-of-scan sweep retires a synopsis whose
// recorded content_hash is not the document's. The scan lock is shared, so
// another scan can write a current synopsis for the same path between the
// sweep's list and its delete. The upsert keeps the rep_id and changes the
// meta_json. The delete compares the meta_json in its UPDATE statement, so
// the newer synopsis survives.
func TestSynopsis0108_SweepKeepsANewerSynopsisOfThePath(t *testing.T) {
	ctx := context.Background()
	st := newAnnotationStore(t)
	annotationChunk(t, st, "news.mp4", "synopsis", model.Span{Kind: "time", StartMS: 0, EndMS: 1000})
	doc, err := st.GetDocumentByPath(ctx, "news.mp4")
	if err != nil {
		t.Fatalf("GetDocumentByPath: %v", err)
	}
	stale := `{"source":"synopsis","content_hash":"old"}`
	upsertSynopsisMeta(t, st, doc.DocID, stale)
	// The sweep lists the stale representation.
	examined := oneActiveSynopsis(t, st, stale)

	// Another scan writes the current synopsis for the same path.
	current := `{"source":"synopsis","content_hash":"new"}`
	if repID := upsertSynopsisMeta(t, st, doc.DocID, current); repID != examined.RepID {
		t.Fatalf("the upsert gave rep_id %d, want %d: the test needs the same row", repID, examined.RepID)
	}

	if retired, err := st.RetireRepresentationIfUnchanged(ctx, examined.RepID, examined.MetaJSON); err != nil || retired {
		t.Fatalf("retire the examined stale state = %v, %v; want false: the newer synopsis must stay", retired, err)
	}
	now := oneActiveSynopsis(t, st, current)
	if n := bm25Hits(t, st, "moment"); n == 0 {
		t.Fatal("the chunk of the newer synopsis is not found")
	}

	// The representation the sweep examines now is retired, with its chunks.
	if retired, err := st.RetireRepresentationIfUnchanged(ctx, now.RepID, now.MetaJSON); err != nil || !retired {
		t.Fatalf("retire the examined representation = %v, %v; want true", retired, err)
	}
	if rows, err := st.ActiveRepresentationsOfType(ctx, "synopsis"); err != nil || len(rows) != 0 {
		t.Fatalf("active synopsis after the retire = %+v, %v; want none", rows, err)
	}
	if n := bm25Hits(t, st, "moment"); n != 0 {
		t.Fatalf("%d chunk(s) of the retired synopsis are still found", n)
	}
}

func upsertSynopsisMeta(t *testing.T, st *store.SQLiteStore, docID int64, metaJSON string) int64 {
	t.Helper()
	repID, err := st.UpsertRepresentation(context.Background(), model.Representation{
		DocID: docID, RepType: "synopsis", RepHash: metaJSON, MetaJSON: metaJSON, CreatedUnix: 2,
	})
	if err != nil {
		t.Fatalf("UpsertRepresentation: %v", err)
	}
	return repID
}

// oneActiveSynopsis returns the one active synopsis representation and checks
// its meta_json.
func oneActiveSynopsis(t *testing.T, st *store.SQLiteStore, wantMeta string) store.ActiveRepresentationOfType {
	t.Helper()
	rows, err := st.ActiveRepresentationsOfType(context.Background(), "synopsis")
	if err != nil || len(rows) != 1 || rows[0].MetaJSON != wantMeta {
		t.Fatalf("active synopsis = %+v, %v; want one with meta %s", rows, err, wantMeta)
	}
	return rows[0]
}

func bm25Hits(t *testing.T, st *store.SQLiteStore, query string) int {
	t.Helper()
	hits, err := st.SearchBM25(context.Background(), query, 10, "")
	if err != nil {
		t.Fatalf("SearchBM25: %v", err)
	}
	return len(hits)
}
