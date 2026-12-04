package tests

import (
	"testing"

	"github.com/dirstral/dir2mcp/internal/model"
	"github.com/dirstral/dir2mcp/internal/retrieval"
)

// SPEC §9.3, §9.9 to §9.11 (spec 0.108.0): a synopsis hit renders as a
// generated synopsis, and the filters select it as they select an editorial
// hit, except the source filter, which never selects it.

func TestSynopsis0108_CitationLabel(t *testing.T) {
	timed := model.Span{Kind: "time", StartMS: 250000, EndMS: 570000, Derivation: model.DerivationGenerated}
	if got := retrieval.FormatHitCitation("news.mp4", "synopsis", timed); got != "[news.mp4@t=04:10-09:30 › generated synopsis]" {
		t.Fatalf("time span citation = %q", got)
	}
	doc := model.Span{Kind: "document", Derivation: model.DerivationGenerated}
	if got := retrieval.FormatHitCitation("news.mp4", "synopsis", doc); got != "[news.mp4 › generated synopsis]" {
		t.Fatalf("document span citation = %q", got)
	}
}

func TestSynopsis0108_Filters(t *testing.T) {
	span := model.Span{
		Kind: "time", StartMS: 0, EndMS: 60000, Event: "appears",
		Entities:   []string{"alice smith"},
		Attributes: map[string]string{"display_name": "Alice Smith", "role": "anchor", "main": "true"},
		Derivation: model.DerivationGenerated,
	}
	cases := []struct {
		name   string
		filter model.Filter
		want   bool
	}{
		{"entity in another spelling", model.Filter{Entities: []string{"  ALICE   Smith "}}, true},
		{"other entity", model.Filter{Entities: []string{"Bob Jones"}}, false},
		{"event", model.Filter{Events: []string{"appears"}}, true},
		{"attribute", model.Filter{Attributes: map[string][]string{"main": {"true"}}}, true},
		{"source never", model.Filter{Sources: []string{"synopsis"}}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := c.filter.MatchesAnnotationFor("synopsis", span); got != c.want {
				t.Fatalf("MatchesAnnotationFor = %v, want %v", got, c.want)
			}
		})
	}
}
