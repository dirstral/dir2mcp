package tests

import (
	"context"
	"reflect"
	"testing"

	"github.com/dirstral/dir2mcp/internal/index"
	"github.com/dirstral/dir2mcp/internal/model"
	"github.com/dirstral/dir2mcp/internal/retrieval"
)

// SPEC §8.11.4, §9.9, §9.10 (spec 0.105.0): a shot caption hit is eligible for
// the entities filter and the attributes filter, as a recognition hit is. Its
// entities are names as the model wrote them, so an entities value matches a
// caption name literally and case-sensitively. An events or sources filter
// never selects a caption hit: a caption carries neither.

func captionRetrievalService(t *testing.T) *retrieval.Service {
	t.Helper()
	idx := index.NewHNSWIndex("")
	svc := retrieval.NewService(nil, idx, &fakeRetrievalEmbedder{vectorsByModel: map[string][]float32{
		"mistral-embed": {1, 0},
	}}, &fakeGenerator{out: "ok"})
	hits := []struct {
		repType string
		span    model.Span
	}{
		// 1: a structured caption with a name and attributes.
		{"caption", model.Span{Kind: "time", StartMS: 0, EndMS: 4000, Derivation: model.DerivationGenerated,
			Entities:   []string{"Alice Smith"},
			Attributes: map[string]string{"shot_type": "wide", "people_count": "2"}}},
		// 2: a plain caption: no entities, no attributes.
		{"caption", model.Span{Kind: "time", StartMS: 4000, EndMS: 10000, Derivation: model.DerivationGenerated}},
		// 3: a recognition hit with an event and sources.
		{"recognition", model.Span{Kind: "time", StartMS: 0, EndMS: 1000,
			Entities: []string{"Alice Smith"}, Event: "appears", Sources: []string{"face"},
			Attributes: map[string]string{"shot_type": "wide"}}},
		// 4: a transcript hit.
		{"transcript", model.Span{Kind: "time", StartMS: 0, EndMS: 4000}},
	}
	for i, h := range hits {
		id := uint64(i + 1)
		if err := idx.Upsert(context.Background(), []float32{1, 0}, model.IndexPayload{
			ChunkID: id, RelPath: "news.mp4", DocType: "video", RepType: h.repType,
			Snippet: "studio shot", Span: h.span,
		}); err != nil {
			t.Fatalf("Upsert(%d): %v", id, err)
		}
		svc.SetChunkMetadata(id, model.SearchHit{
			ChunkID: id, RelPath: "news.mp4", DocType: "video", RepType: h.repType,
			Snippet: "studio shot", Span: h.span,
		})
	}
	return svc
}

func captionSearchIDs(t *testing.T, svc *retrieval.Service, q model.SearchQuery) map[uint64]bool {
	t.Helper()
	q.Query, q.K = "studio shot", 10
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

func TestCaptionFilters0105_EntitiesMatchNamesLiterally(t *testing.T) {
	svc := captionRetrievalService(t)
	got := captionSearchIDs(t, svc, model.SearchQuery{Entities: []string{"Alice Smith"}})
	if !got[1] || got[2] || !got[3] || got[4] {
		t.Fatalf("entities=[Alice Smith] selected %v, want the caption {1} and the recognition hit {3}", got)
	}
	for _, other := range []string{"alice smith", "person:alice", "Alice"} {
		if got := captionSearchIDs(t, svc, model.SearchQuery{Entities: []string{other}}); got[1] {
			t.Fatalf("entities=[%s] selected the caption; a caption name matches literally and case-sensitively", other)
		}
	}
}

func TestCaptionFilters0105_AttributesSelectCaptions(t *testing.T) {
	svc := captionRetrievalService(t)
	got := captionSearchIDs(t, svc, model.SearchQuery{Attributes: map[string][]string{"people_count": {"2"}}})
	if !got[1] || got[2] || got[3] || got[4] {
		t.Fatalf("people_count=2 selected %v, want the caption {1}", got)
	}
	got = captionSearchIDs(t, svc, model.SearchQuery{Attributes: map[string][]string{"shot_type": {"wide"}}})
	if !got[1] || got[2] || !got[3] || got[4] {
		t.Fatalf("shot_type=wide selected %v, want {1,3}", got)
	}
}

func TestCaptionFilters0105_EventsAndSourcesNeverSelectCaptions(t *testing.T) {
	svc := captionRetrievalService(t)
	onlyRecognition := map[uint64]bool{3: true}
	if got := captionSearchIDs(t, svc, model.SearchQuery{Events: []string{"appears"}}); !reflect.DeepEqual(got, onlyRecognition) {
		t.Fatalf("events=[appears] selected %v, want exactly the recognition hit {3}", got)
	}
	if got := captionSearchIDs(t, svc, model.SearchQuery{Sources: []string{"face"}}); !reflect.DeepEqual(got, onlyRecognition) {
		t.Fatalf("sources=[face] selected %v, want exactly the recognition hit {3}", got)
	}
	// With no filter every hit stays, so the filters above removed candidates
	// rather than finding nothing.
	if got := captionSearchIDs(t, svc, model.SearchQuery{}); !got[1] || !got[2] || !got[3] || !got[4] {
		t.Fatalf("an unfiltered search selected %v, want every hit", got)
	}
}
