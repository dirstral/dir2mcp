package tests

import (
	"context"
	"path/filepath"
	"slices"
	"testing"

	"github.com/qdrant/go-client/qdrant"

	"github.com/dirstral/dir2mcp/internal/index/qdrantindex"
	"github.com/dirstral/dir2mcp/internal/model"
	"github.com/dirstral/dir2mcp/internal/retrieval"
	"github.com/dirstral/dir2mcp/internal/store"
)

func newCandidateStore1213(t *testing.T) *store.SQLiteStore {
	t.Helper()
	ctx := t.Context()
	st := store.NewSQLiteStore(filepath.Join(t.TempDir(), "catalog.sqlite"))
	t.Cleanup(func() { _ = st.Close() })
	db, _, _, err := st.HandlesForTest(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.ExecContext(ctx, `
		INSERT INTO documents(rel_path,doc_type,status,mtime_unix)
		VALUES ('A_!%/acts.md','md','ok',12),('AX!Z/acts.md','md','ok',12),
		       ('A_!%/action.md','md','ok',11),('A_!%/active.md','md','ok',13),
		       ('A_!%/act-old.md','md','ok',10),('A_!%/act-zero.md','md','ok',0);
		INSERT INTO chunks(chunk_id,rel_path,doc_type,text)
		SELECT doc_id,rel_path,'md','meeting' FROM documents;`)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func TestQdrantCatalogScope1213(t *testing.T) {
	ctx := t.Context()
	st := newCandidateStore1213(t)
	const prefix = "./a_!%\\ACT"
	query := model.SearchQuery{Query: "meeting", K: 1, Index: "text", PathPrefix: prefix, DateFrom: 11, DateTo: 13}
	ids, err := st.VectorCandidateIDs(ctx, query, 3)
	slices.Sort(ids)
	if err != nil || !slices.Equal(ids, []uint64{1, 3, 4}) {
		t.Fatalf("escaped prefix, partial segment or inclusive date mismatch: %v, %v", ids, err)
	}
	ids, err = st.VectorCandidateIDs(ctx, query, 2)
	if err != nil || ids != nil {
		t.Fatalf("a truncated list must never be pushed: %v, %v", ids, err)
	}
	s := newStubQdrant()
	s.collExists = true
	s.queryResult = []*qdrant.ScoredPoint{{Id: qdrant.NewIDNum(3), Score: 1}}
	svc := retrieval.NewService(st, newStubIndex(t, s), &fakeEmbedder{vectors: [][]float32{{1}}}, nil)
	svc.SetHybridEnabled(false)
	svc.SetChunkMetadata(3, model.SearchHit{RelPath: "A_!%/action.md", MTimeUnix: 11, Snippet: "meeting"})

	hits, err := svc.Search(ctx, query)
	if err != nil || len(hits) != 1 || hits[0].ChunkID != 3 {
		t.Fatalf("filtered retrieval = %+v, %v", hits, err)
	}
	req := s.lastQuery
	if req.GetWithPayload().GetEnable() || len(req.GetFilter().GetMust()) != 1 {
		t.Fatalf("expected a payload-free ID restriction, got %v", req)
	}
	var pushed []uint64
	for _, id := range req.GetFilter().GetMust()[0].GetHasId().GetHasId() {
		pushed = append(pushed, id.GetNum())
	}
	slices.Sort(pushed)
	if !slices.Equal(pushed, []uint64{1, 3, 4}) {
		t.Fatalf("wrong labels pushed: %v", pushed)
	}
	query.DateFrom, query.DateTo = 20, 21
	s.lastQuery = nil
	if hits, err := svc.Search(ctx, query); err != nil || len(hits) != 0 || s.lastQuery != nil {
		t.Fatalf("empty allowlist must not query all points: %v %v %v", hits, err, s.lastQuery)
	}
}

type pagedQdrant1213 struct {
	*stubQdrant
	t    *testing.T
	next uint64
}

func (s *pagedQdrant1213) Query(_ context.Context, req *qdrant.QueryPoints) ([]*qdrant.ScoredPoint, error) {
	if req.GetWithPayload().GetEnable() || req.GetLimit() > 8192 || req.GetOffset() != s.next {
		s.t.Fatalf("unexpected page (next=%d): %v", s.next, req)
	}
	const size = 24001
	out := make([]*qdrant.ScoredPoint, 0, req.GetLimit())
	for end := min(size, req.GetOffset()+req.GetLimit()); s.next < end; {
		s.next++
		out = append(out, &qdrant.ScoredPoint{Id: qdrant.NewIDNum(s.next), Score: 1})
	}
	return out, nil
}

func TestQdrantBoundedRefill1213(t *testing.T) {
	s := &pagedQdrant1213{stubQdrant: newStubQdrant(), t: t}
	s.collExists = true
	idx, err := qdrantindex.NewWithClient(s, qdrantindex.Config{Collection: "test"})
	if err != nil {
		t.Fatal(err)
	}
	svc := retrieval.NewService(nil, idx, &fakeEmbedder{vectors: [][]float32{{1}}}, nil)
	svc.SetHybridEnabled(false)
	svc.SetChunkMetadata(24001, model.SearchHit{RelPath: "last.mp4", Language: "nl-NL"})
	hits, err := svc.Search(t.Context(), model.SearchQuery{Index: "text", Query: "meeting", K: 1, Languages: []string{"nl"}})
	if err != nil || len(hits) != 1 || hits[0].ChunkID != 24001 {
		t.Fatalf("expected the last label despite sparse filter: %v, %v", hits, err)
	}
}

func TestScopedAllowlistBeforeRanking1213(t *testing.T) {
	st := newCandidateStore1213(t)
	ctx := t.Context()
	for _, path := range []string{"", "A_!%/ACtion.md", "A_!%/action.md"} {
		scope := model.SearchQuery{AllowedPaths: map[string]struct{}{}}
		if path != "" {
			scope.AllowedPaths[path] = struct{}{}
		}
		want := 0
		if path == "A_!%/action.md" {
			want = 1
		}
		ids, err := st.VectorCandidateIDs(ctx, scope, 1)
		if err != nil || ids == nil || len(ids) != want || (want == 1 && ids[0] != 3) {
			t.Fatalf("scope %q: got ids %+v, %v", path, ids, err)
		}
		hits, err := st.SearchBM25Scoped(ctx, "meeting", 1, "text", scope)
		if err != nil || len(hits) != want || (want == 1 && hits[0].ChunkID != 3) {
			t.Fatalf("scope %q: got matches %+v, %v", path, hits, err)
		}
	}
}

// Any of the first 50 results would crowd out the only authorized hit if
// the lexical branch applied its grant after ranking.
func TestBM25GrantBeyondPool1213(t *testing.T) {
	st := newCandidateStore1213(t)
	db, _, _, err := st.HandlesForTest(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.ExecContext(t.Context(), `
		WITH RECURSIVE seq(id) AS (SELECT 10 UNION ALL SELECT id+1 FROM seq WHERE id < 75)
		INSERT INTO chunks(chunk_id,rel_path,doc_type,text)
		SELECT id, CASE WHEN id=75 THEN 'A_!%/action.md' ELSE 'A_!%/acts.md' END,
		       'md','firefly' FROM seq;`)
	if err != nil {
		t.Fatal(err)
	}
	svc := retrieval.NewService(st, newStubIndex(t, newStubQdrant()), &fakeEmbedder{vectors: [][]float32{{1}}}, nil)
	hits, err := svc.Search(t.Context(), model.SearchQuery{
		Query: "firefly", Index: "text", K: 1, AllowedPaths: map[string]struct{}{"A_!%/action.md": {}},
	})
	if err != nil || len(hits) != 1 || hits[0].ChunkID != 75 {
		t.Fatalf("eligible lexical hit missed: %+v, %v", hits, err)
	}
}
