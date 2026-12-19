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
	t              *testing.T
	next           uint64
	size           uint64
	calls, scrolls int
}

func (s *pagedQdrant1213) Query(_ context.Context, req *qdrant.QueryPoints) ([]*qdrant.ScoredPoint, error) {
	s.calls++
	if req.GetWithPayload().GetEnable() || req.GetLimit() > 8192 || req.GetOffset() != 0 {
		s.t.Fatalf("unexpected page (next=%d, offset=%d, limit=%d)", s.next, req.GetOffset(), req.GetLimit())
	}
	if s.scrolls > 0 {
		var out []*qdrant.ScoredPoint
		for _, id := range req.GetFilter().GetMust()[0].GetHasId().GetHasId() {
			if id.GetNum() <= s.next {
				s.t.Fatal("already examined point in ID batch")
			}
			out = append(out, &qdrant.ScoredPoint{Id: id, Score: float32(id.GetNum()) / float32(s.size)})
		}
		return out, nil
	}
	excluded := req.GetFilter().GetMustNot()[0].GetHasId().GetHasId()
	if uint64(len(excluded)) != s.next+1 || len(excluded) > 65536 {
		s.t.Fatalf("expected sentinel and %d examined labels, got %d", s.next, len(excluded))
	}
	out := make([]*qdrant.ScoredPoint, 0, req.GetLimit())
	for end := min(s.size, s.next+req.GetLimit()); s.next < end; {
		s.next++
		out = append(out, &qdrant.ScoredPoint{Id: qdrant.NewIDNum(s.next), Score: 1})
	}
	return out, nil
}

func (s *pagedQdrant1213) ScrollAndOffset(_ context.Context, req *qdrant.ScrollPoints) ([]*qdrant.RetrievedPoint, *qdrant.PointId, error) {
	s.scrolls++
	start := req.GetOffset().GetNum()
	if req.GetLimit() > 8192 || req.GetWithPayload().GetEnable() {
		s.t.Fatal("oversized scroll")
	}
	var points []*qdrant.RetrievedPoint
	end := min(s.size+1, start+uint64(req.GetLimit()))
	for id := start; id < end; id++ {
		points = append(points, &qdrant.RetrievedPoint{Id: qdrant.NewIDNum(id)})
	}
	if end > s.size {
		return points, nil, nil
	}
	return points, qdrant.NewIDNum(end), nil
}

func TestQdrantBoundedRefill1213(t *testing.T) {
	for _, size := range []uint64{24001, 90001} {
		s := &pagedQdrant1213{stubQdrant: newStubQdrant(), t: t, size: size}
		s.collExists = true
		idx, err := qdrantindex.NewWithClient(s, qdrantindex.Config{Collection: "test"})
		if err != nil {
			t.Fatal(err)
		}
		svc := retrieval.NewService(nil, idx, &fakeEmbedder{vectors: [][]float32{{1}}}, nil)
		svc.SetHybridEnabled(false)
		svc.SetChunkMetadata(size, model.SearchHit{RelPath: "last.mp4", Language: "nl-NL"})
		if size > 65536 {
			// A lower-scoring match on an earlier ID batch cannot end a scroll.
			svc.SetChunkMetadata(80000, model.SearchHit{RelPath: "early.mp4", Language: "nl-NL"})
		}
		hits, err := svc.Search(t.Context(), model.SearchQuery{Index: "text", Query: "meeting", K: 1, Languages: []string{"nl"}})
		t.Logf("%d points, %d queries and %d ID scrolls", size, s.calls, s.scrolls)
		if err != nil || len(hits) != 1 || hits[0].ChunkID != size {
			t.Fatalf("expected the last label despite sparse filter: %v, %v", hits, err)
		}
	}
}

// A high-ranked point disappears and the last point moves to rank one.
// Offset 256 would now skip it, leaving the direct search a result short.
type shiftingRanks1213 struct {
	*stubQdrant
	calls int
}

func (s *shiftingRanks1213) Query(_ context.Context, req *qdrant.QueryPoints) ([]*qdrant.ScoredPoint, error) {
	s.calls++
	excluded := map[uint64]bool{}
	for _, id := range req.GetFilter().GetMustNot()[0].GetHasId().GetHasId() {
		excluded[id.GetNum()] = true
	}
	var out []*qdrant.ScoredPoint
	if s.calls > 1 && !excluded[257] {
		out = append(out, &qdrant.ScoredPoint{Id: qdrant.NewIDNum(257), Score: 1})
	}
	for id := uint64(1); id <= 256; id++ {
		if excluded[id] || s.calls > 1 && id == 1 {
			continue
		}
		out = append(out, &qdrant.ScoredPoint{Id: qdrant.NewIDNum(id), Score: 0.5})
	}
	start := min(uint64(len(out)), req.GetOffset())
	return out[start:min(start+req.GetLimit(), uint64(len(out)))], nil
}

func TestQdrantRefillAfterRanksChange1213(t *testing.T) {
	s := &shiftingRanks1213{stubQdrant: newStubQdrant()}
	s.collExists = true
	idx, err := qdrantindex.NewWithClient(s, qdrantindex.Config{Collection: "test"})
	if err != nil {
		t.Fatal(err)
	}
	hits, err := idx.Search(t.Context(), []float32{1}, 257, model.Filter{})
	if err != nil || len(hits) != 257 || hits[0].ChunkID != 257 || s.calls != 2 {
		t.Fatalf("refill: got %d hits in %d queries, err %v", len(hits), s.calls, err)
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
