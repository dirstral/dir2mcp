package tests

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/qdrant/go-client/qdrant"

	"github.com/dirstral/dir2mcp/internal/index/qdrantindex"
	"github.com/dirstral/dir2mcp/internal/model"
	"github.com/dirstral/dir2mcp/internal/retrieval"
	"github.com/dirstral/dir2mcp/internal/store"
)

// Opt-in transport/selection regression, not a latency or ANN-quality benchmark.
// The target collection is created exclusively for this run on local Qdrant.
// One document matches both filters; its 100 chunks rank behind 999,900
// distractors. Only the matching document needs its metadata cached here.
func TestQdrantMillionChunkScope1213(t *testing.T) {
	raw := os.Getenv("DIR2MCP_TEST_QDRANT_PORT")
	if raw == "" {
		t.Skip("set DIR2MCP_TEST_QDRANT_PORT to the gRPC port of a disposable local Qdrant")
	}
	port, err := strconv.Atoi(raw)
	if err != nil || port < 1 || port > 65535 {
		t.Fatal("invalid Qdrant port")
	}
	ctx := t.Context()
	st := store.NewSQLiteStore(filepath.Join(t.TempDir(), "catalog.sqlite"))
	defer func() { _ = st.Close() }()
	db, _, _, err := st.HandlesForTest(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.ExecContext(ctx, `
		WITH RECURSIVE seq(id) AS (SELECT 1 UNION ALL SELECT id+1 FROM seq WHERE id < 10000)
		INSERT INTO documents(rel_path,doc_type,status,mtime_unix)
		SELECT CASE WHEN id%50=0 THEN 'news/' ELSE 'other/' END||id||'.txt','text','ok',id FROM seq;
		WITH RECURSIVE seq(id) AS (SELECT 1 UNION ALL SELECT id+1 FROM seq WHERE id < 100)
		INSERT INTO chunks(chunk_id,rel_path,doc_type,text,index_kind,embedding_status)
		SELECT (doc_id-1)*100+id,rel_path,'text','meeting','text','ok'
		FROM documents CROSS JOIN seq;`)
	if err != nil {
		t.Fatal(err)
	}
	idx := millionPointQdrant1213(t, port)
	svc := retrieval.NewService(st, idx, &fakeEmbedder{vectors: [][]float32{{1, 0}}}, nil)
	svc.SetHybridEnabled(false)
	for id := uint64(999901); id <= 1000000; id++ {
		svc.SetChunkMetadata(id, model.SearchHit{RelPath: "news/10000.txt", MTimeUnix: 10000, Snippet: "meeting"})
	}
	hits, err := svc.Search(ctx, model.SearchQuery{
		Query: "meeting", Index: "text", K: 10, PathPrefix: "./NEWS/", DateFrom: 9994, DateTo: 10000,
	})
	if err != nil || len(hits) != 10 {
		t.Fatalf("want 10 matches from one million points, got %d: %v", len(hits), err)
	}
	for _, hit := range hits {
		if hit.ChunkID <= 999900 || hit.RelPath != "news/10000.txt" {
			t.Fatalf("wrong result: %+v", hit)
		}
	}
}

func millionPointQdrant1213(t *testing.T, port int) *qdrantindex.Index {
	t.Helper()
	ctx := t.Context()
	client, err := qdrant.NewClient(&qdrant.Config{Host: "127.0.0.1", Port: port, SkipCompatibilityCheck: true, PoolSize: 1, KeepAliveTimeout: 60})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	name := fmt.Sprintf("dir2mcp_scale_%d", time.Now().UnixNano())
	err = client.CreateCollection(ctx, &qdrant.CreateCollection{
		CollectionName: name,
		VectorsConfig: qdrant.NewVectorsConfig(&qdrant.VectorParams{
			Size: 2, Distance: qdrant.Distance_Cosine,
		}),
		OptimizersConfig: &qdrant.OptimizersConfigDiff{IndexingThreshold: qdrant.PtrOf(uint64(0))},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if err := client.DeleteCollection(cleanup, name); err != nil {
			t.Errorf("delete %s: %v", name, err)
		}
	})
	const batch = 2000
	points := make([]*qdrant.PointStruct, batch)
	for n := uint64(1); n <= 1000000; n++ {
		v := []float32{1, 0}
		if n > 999900 {
			v = []float32{0.5, 0.5}
		}
		points[(n-1)%batch] = &qdrant.PointStruct{Id: qdrant.NewIDNum(n), Vectors: qdrant.NewVectorsDense(v)}
		if n%batch == 0 {
			if _, err := client.Upsert(ctx, &qdrant.UpsertPoints{
				CollectionName: name, Points: points, Wait: qdrant.PtrOf(true),
			}); err != nil {
				t.Fatal(err)
			}
		}
	}
	idx, err := qdrantindex.New(client, qdrantindex.Config{Collection: name})
	if err != nil {
		t.Fatal(err)
	}
	return idx
}
