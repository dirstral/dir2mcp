package tests

import (
	"path/filepath"
	"testing"

	"github.com/dirstral/dir2mcp/internal/store"
)

func newLexicalStore(t testing.TB) *store.SQLiteStore {
	t.Helper()
	st := store.NewSQLiteStore(filepath.Join(t.TempDir(), "lexical.sqlite"))
	if err := st.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

// All scores tie, so smaller IDs sort first. The first four rows must not
// consume the limit. The fifth has two spans and the sixth has none.
func TestBM25RanksEligibleChunksAndUsesFirstSpan(t *testing.T) {
	ctx := t.Context()
	st := newLexicalStore(t)
	db, _, _, err := st.HandlesForTest(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// An alternative covering index makes the implicit ordering of GROUP BY
	// observable. The earliest span ID must win regardless of the query plan.
	_, err = db.ExecContext(ctx, `
  INSERT INTO documents(rel_path,doc_type,status,deleted,title,mtime_unix)
  VALUES ('gone.md','md','ok',1,'',0),('bad.md','md','error',0,'',0),('live.md','md','ok',0,'Minutes',1234);
  INSERT INTO chunks(chunk_id,rel_path,doc_type,text,index_kind,embedding_status,deleted)
  VALUES (1,'gone.md','md','meeting','text','ok',0),
         (2,'bad.md','md','meeting','text','ok',0),
         (3,'live.md','md','meeting','text','error',0),
         (4,'live.md','md','meeting','code','ok',0),
         (5,'live.md','md','meeting','text','pending',0),
         (6,'live.md','md','meeting','text','ok',0),
         (7,'live.md','md','meeting','text','ok',0);
  INSERT INTO spans(chunk_id,span_kind,start,end)
  VALUES (5,'lines',30,32),(5,'lines',10,12),(7,'lines',50,55);
  CREATE INDEX reverse_spans ON spans(chunk_id,span_id DESC,span_kind,start,end,extra_json);`)
	if err != nil {
		t.Fatal(err)
	}
	hits, err := st.SearchBM25(ctx, "meeting", 2, "text")
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 2 || hits[0].ChunkID != 5 || hits[1].ChunkID != 6 {
		t.Fatalf("want two distinct eligible hits 5 and 6, got %+v", hits)
	}
	if s := hits[0].Span; s.Kind != "lines" || s.StartLine != 30 || s.EndLine != 32 {
		t.Errorf("want first span L30-L32, got %+v", s)
	}
	if hits[1].Span.Kind != "" {
		t.Errorf("expected no span for second hit: %+v", hits[1])
	}
	if hits[0].Title != "Minutes" || hits[0].MTimeUnix != 1234 || hits[0].Score != hits[1].Score {
		t.Errorf("metadata or rank changed: %+v", hits)
	}
}

// The rare query matches only 100 chunks. The common one must score all
// 100,000. Run with go test -run '^$' -bench BenchmarkBM25TopSpans ./tests/store.
func BenchmarkBM25TopSpans(b *testing.B) {
	ctx := b.Context()
	st := newLexicalStore(b)
	db, _, _, err := st.HandlesForTest(ctx)
	if err != nil {
		b.Fatal(err)
	}
	_, err = db.ExecContext(ctx, `
  WITH RECURSIVE seq(id) AS (SELECT 1 UNION ALL SELECT id+1 FROM seq WHERE id < 1000)
  INSERT INTO documents(rel_path,doc_type,status) SELECT id||'.txt','text','ok' FROM seq;
  WITH RECURSIVE seq(id) AS (SELECT 1 UNION ALL SELECT id+1 FROM seq WHERE id < 100000)
  INSERT INTO chunks(chunk_id,rel_path,doc_type,text,index_kind)
  SELECT id,((id-1)/100+1)||'.txt','text','common passage '||id||CASE WHEN id%1000=0 THEN ' rareword' ELSE '' END,'text' FROM seq;
  INSERT INTO spans(chunk_id,span_kind,start,end)
  SELECT chunk_id,'lines',chunk_id%100+1,chunk_id%100+1 FROM chunks;`)
	if err != nil {
		b.Fatal(err)
	}
	for _, q := range []string{"rareword", "common", "absent"} {
		b.Run(q, func(b *testing.B) {
			want := 10
			if q == "absent" {
				want = 0
			}
			for b.Loop() {
				hits, e := st.SearchBM25(ctx, q, 10, "text")
				if e != nil || len(hits) != want {
					b.Fatalf("got %d hits, want %d: %v", len(hits), want, e)
				}
			}
		})
	}
}
