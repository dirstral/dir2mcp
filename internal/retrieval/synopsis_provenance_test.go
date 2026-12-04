package retrieval

import (
	"strings"
	"testing"

	"github.com/dirstral/dir2mcp/internal/model"
)

// A synopsis hit (SPEC §8.13) is never cited as a transcript citation alone
// or as an editor annotation (SPEC §9.3): a tag that lands in a synopsis
// block gets the generated synopsis label, and a synopsis tag on another
// block loses it.
func TestClampCitationTagSpans_SynopsisProvenance(t *testing.T) {
	syn := model.Span{Kind: "time", StartMS: 10000, EndMS: 20000, Derivation: model.DerivationGenerated}
	synopsisBlock := []model.Citation{{RelPath: "news.mp4", Span: syn, RepType: "synopsis"}}

	out, n := clampCitationTagSpans("Claim [news.mp4@t=00:12-00:15].", synopsisBlock)
	if n != 1 || !strings.Contains(out, "[news.mp4@t=00:12-00:15 › generated synopsis]") {
		t.Fatalf("a plain tag on a synopsis block was not given its label (n=%d): %s", n, out)
	}
	out, n = clampCitationTagSpans("Claim [news.mp4@t=00:12-00:15 › editor annotation (source-a)].", synopsisBlock)
	if n != 1 || !strings.Contains(out, "› generated synopsis]") || strings.Contains(out, "editor annotation") {
		t.Fatalf("an editor tag on a synopsis block kept the editor label (n=%d): %s", n, out)
	}
	kept := "Claim [news.mp4@t=00:12-00:15 › generated synopsis]."
	if out, n := clampCitationTagSpans(kept, synopsisBlock); n != 0 || out != kept {
		t.Fatalf("a correct synopsis tag was rewritten (n=%d): %s", n, out)
	}

	plain := model.Span{Kind: "time", StartMS: 10000, EndMS: 20000}
	out, n = clampCitationTagSpans("Claim [news.mp4@t=00:12-00:15 › generated synopsis].",
		[]model.Citation{{RelPath: "news.mp4", Span: plain, RepType: "transcript"}})
	if n != 1 || !strings.Contains(out, "[news.mp4@t=00:12-00:15]") || strings.Contains(out, "synopsis") {
		t.Fatalf("a synopsis tag on a transcript block kept the synopsis label (n=%d): %s", n, out)
	}
}

// Synopsis hits and editorial hits never share a moment block.
func TestGroupMoments_SeparatesSynopsis(t *testing.T) {
	span := model.Span{Kind: "time", StartMS: 0, EndMS: 60000, Event: "segment"}
	ed := span
	ed.Sources = []string{"source-a"}
	moments := groupMoments([]model.SearchHit{
		{RelPath: "news.mp4", RepType: "synopsis", Span: span},
		{RelPath: "news.mp4", RepType: "editorial", Span: ed},
	})
	if len(moments) != 2 {
		t.Fatalf("moments = %d, want 2: a synopsis hit is not editor text", len(moments))
	}
}
