package tests

import (
	"context"
	"reflect"
	"testing"

	"github.com/dirstral/dir2mcp/internal/index"
	"github.com/dirstral/dir2mcp/internal/model"
	"github.com/dirstral/dir2mcp/internal/retrieval"
)

// SPEC §8.12.6, §9.9, §9.10, §9.11 (spec 0.106.0): an on-screen text hit is
// eligible for the attribute filter by its role only. The entity, event and
// source filters never select it.

func onscreenRetrievalService(t *testing.T) *retrieval.Service {
	t.Helper()
	idx := index.NewHNSWIndex("")
	svc := retrieval.NewService(nil, idx, &fakeRetrievalEmbedder{vectorsByModel: map[string][]float32{
		"mistral-embed": {1, 0},
	}}, &fakeGenerator{out: "ok"})
	hits := []struct {
		repType string
		span    model.Span
	}{
		// 1: an on-screen text chunk with a role.
		{"onscreen_text", model.Span{Kind: "time", StartMS: 0, EndMS: 4000,
			Attributes: map[string]string{"role": "lower_third"}}},
		// 2: an on-screen text chunk with no role (mixed roles).
		{"onscreen_text", model.Span{Kind: "time", StartMS: 4000, EndMS: 10000}},
		// 3: a recognition annotation that also carries a role.
		{"recognition", model.Span{Kind: "time", StartMS: 0, EndMS: 1000,
			Entities: []string{"person:jane"}, Event: "appears", Sources: []string{"face"},
			Attributes: map[string]string{"role": "lower_third"}}},
		// 4: a transcript hit.
		{"transcript", model.Span{Kind: "time", StartMS: 0, EndMS: 4000}},
	}
	for i, h := range hits {
		id := uint64(i + 1)
		if err := idx.Upsert(context.Background(), []float32{1, 0}, model.IndexPayload{
			ChunkID: id, RelPath: "news.mp4", DocType: "video", RepType: h.repType,
			Snippet: "Jane Roe", Span: h.span,
		}); err != nil {
			t.Fatalf("Upsert(%d): %v", id, err)
		}
		svc.SetChunkMetadata(id, model.SearchHit{
			ChunkID: id, RelPath: "news.mp4", DocType: "video", RepType: h.repType,
			Snippet: "Jane Roe", Span: h.span,
		})
	}
	return svc
}

func onscreenSearchIDs(t *testing.T, svc *retrieval.Service, q model.SearchQuery) map[uint64]bool {
	t.Helper()
	q.Query, q.K = "Jane Roe", 10
	hits, err := svc.Search(context.Background(), q)
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	out := map[uint64]bool{}
	for _, h := range hits {
		out[h.ChunkID] = true
	}
	return out
}

func TestOnscreenFilters0106_RoleAttributeSelectsOnscreenText(t *testing.T) {
	svc := onscreenRetrievalService(t)
	got := onscreenSearchIDs(t, svc, model.SearchQuery{Attributes: map[string][]string{"role": {"lower_third"}}})
	if !reflect.DeepEqual(got, map[uint64]bool{1: true, 3: true}) {
		t.Fatalf("role=lower_third selected %v, want the on-screen text hit {1} and the annotation {3}", got)
	}
	if got := onscreenSearchIDs(t, svc, model.SearchQuery{Attributes: map[string][]string{"role": {"ticker"}}}); len(got) != 0 {
		t.Fatalf("role=ticker selected %v, want nothing", got)
	}
}

func TestOnscreenFilters0106_EntitiesEventsAndSourcesNeverSelectOnscreenText(t *testing.T) {
	svc := onscreenRetrievalService(t)
	onlyAnnotation := map[uint64]bool{3: true}
	for name, q := range map[string]model.SearchQuery{
		"entities": {Entities: []string{"person:jane"}},
		"events":   {Events: []string{"appears"}},
		"sources":  {Sources: []string{"face"}},
	} {
		if got := onscreenSearchIDs(t, svc, q); !reflect.DeepEqual(got, onlyAnnotation) {
			t.Fatalf("%s filter selected %v, want exactly the annotation {3}", name, got)
		}
	}
	// With no filter every hit stays, so the filters above removed
	// candidates rather than finding nothing.
	if got := onscreenSearchIDs(t, svc, model.SearchQuery{}); len(got) != 4 {
		t.Fatalf("an unfiltered search selected %v, want every hit", got)
	}
}
