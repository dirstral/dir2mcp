package tests

import (
	"testing"

	"github.com/dirstral/dir2mcp/internal/model"
)

func TestBM25ScopeBeforeLimit1213(t *testing.T) {
	st := newLexicalStore(t)
	ctx := t.Context()
	db, _, _, err := st.HandlesForTest(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.ExecContext(ctx, `
		INSERT INTO documents(rel_path,doc_type,status,mtime_unix)
		VALUES ('A_!%/acts.md','md','ok',10),('AX!Z/acts.md','md','ok',12),
		       ('A_!%/action.md','md','ok',11);
		INSERT INTO chunks(chunk_id,rel_path,doc_type,text)
		SELECT doc_id,rel_path,'md','meeting' FROM documents;`)
	if err != nil {
		t.Fatal(err)
	}
	hits, err := st.SearchBM25Scoped(ctx, "meeting", 1, "text", model.SearchQuery{
		PathPrefix: "./a_!%/ACT", DateFrom: 11, DateTo: 12,
	})
	if err != nil || len(hits) != 1 || hits[0].ChunkID != 3 {
		t.Fatalf("out-of-scope rows consumed the lexical limit: %+v, %v", hits, err)
	}
}
