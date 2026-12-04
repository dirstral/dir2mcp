package tests

import (
	"strings"
	"testing"

	"github.com/dirstral/dir2mcp/internal/index"
	"github.com/dirstral/dir2mcp/internal/model"
	"github.com/dirstral/dir2mcp/internal/retrieval"
)

// SPEC §8.13, §9.3 (spec 0.108.0): a synopsis hit is model output. The ask
// path never cites it as a transcript citation alone or as an editor
// annotation, and it never puts it in one moment block with editor text.

// synopsisAsk indexes one chunk for each hit, answers with the fixed text
// and returns the published answer and the prompt the generator read.
func synopsisAsk(t *testing.T, answer string, hits ...model.SearchHit) (string, string) {
	t.Helper()
	idx := index.NewHNSWIndex("")
	for i := range hits {
		addVec(t, idx, uint64(i+1), []float32{1, float32(i) / 1000})
	}
	gen := &fakeGenerator{out: answer}
	svc := retrieval.NewService(nil, idx, &fakeRetrievalEmbedder{vectorsByModel: map[string][]float32{
		"mistral-embed": {1, 0},
	}}, gen)
	for i, h := range hits {
		h.ChunkID = uint64(i + 1)
		svc.SetChunkMetadata(uint64(i+1), h)
	}
	got, err := svc.Ask(t.Context(), "what does the recording cover?", model.SearchQuery{K: len(hits)})
	if err != nil {
		t.Fatalf("Ask: %v", err)
	}
	return got.Answer, gen.lastPrompt
}

func synopsisHit(span model.Span) model.SearchHit {
	span.Derivation = model.DerivationGenerated
	return model.SearchHit{RelPath: "news.mp4", DocType: "video", RepType: "synopsis",
		Snippet: "The budget vote and the weather forecast.", Span: span}
}

func plainHit(span model.Span) model.SearchHit {
	return model.SearchHit{RelPath: "news.mp4", DocType: "video", RepType: "transcript",
		Snippet: "Good evening, the budget vote is tonight.", Span: span}
}

var synopsisTimeSpan = model.Span{Kind: "time", StartMS: 10000, EndMS: 20000}

// A tag that lands in a synopsis block gets the generated synopsis label, an
// editor tag on a synopsis block loses the editor label, a correct synopsis
// tag stays, and a synopsis tag on a transcript block loses the synopsis
// label.
func TestSynopsis0108_AskTagProvenance(t *testing.T) {
	cases := []struct {
		name, answer string
		hit          model.SearchHit
		want         string
		notWant      string
	}{
		{"plain tag on a synopsis block", "Claim [news.mp4@t=00:12-00:15].", synopsisHit(synopsisTimeSpan),
			"[news.mp4@t=00:12-00:15 › generated synopsis]", ""},
		{"editor tag on a synopsis block", "Claim [news.mp4@t=00:12-00:15 › editor annotation (source-a)].", synopsisHit(synopsisTimeSpan),
			"› generated synopsis]", "editor annotation"},
		{"synopsis tag on a synopsis block", "Claim [news.mp4@t=00:12-00:15 › generated synopsis].", synopsisHit(synopsisTimeSpan),
			"Claim [news.mp4@t=00:12-00:15 › generated synopsis].", ""},
		{"synopsis tag on a transcript block", "Claim [news.mp4@t=00:12-00:15 › generated synopsis].", plainHit(synopsisTimeSpan),
			"[news.mp4@t=00:12-00:15]", "synopsis"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			answer, _ := synopsisAsk(t, c.answer, c.hit)
			if !strings.Contains(answer, c.want) || (c.notWant != "" && strings.Contains(answer, c.notWant)) {
				t.Fatalf("answer = %q, want %q and not %q", answer, c.want, c.notWant)
			}
		})
	}
}

// A bare tag names no span, but a document shown only as a synopsis is still
// cited as a generated synopsis.
func TestSynopsis0108_AskBareTagOnASynopsisOnlyDocumentGetsTheLabel(t *testing.T) {
	answer, _ := synopsisAsk(t, "The recording covers the budget vote [news.mp4].",
		synopsisHit(model.Span{Kind: "document", Event: "description"}))
	if !strings.Contains(answer, "[news.mp4 › generated synopsis].") {
		t.Fatalf("the bare tag of a synopsis-only document kept the plain form: %q", answer)
	}
}

// When a plain block of the document was shown too, the bare tag can name
// that block, so it stays as written.
func TestSynopsis0108_AskBareTagWithAPlainBlockStays(t *testing.T) {
	answer, _ := synopsisAsk(t, "The recording covers the budget vote [news.mp4].",
		synopsisHit(model.Span{Kind: "document", Event: "description"}),
		plainHit(model.Span{Kind: "time", StartMS: 1000, EndMS: 5000}))
	if !strings.Contains(answer, "[news.mp4].") || strings.Contains(answer, "generated synopsis") {
		t.Fatalf("a bare tag with a shown plain block was rewritten: %q", answer)
	}
}

// A synopsis hit and an editorial hit with the same time span never share a
// moment block: editor text and model output stay apart. Two synopsis hits
// with the same span do share one, which shows that the grouping runs.
func TestSynopsis0108_AskMomentsKeepSynopsisApartFromEditorText(t *testing.T) {
	span := model.Span{Kind: "time", StartMS: 0, EndMS: 60000, Event: "segment"}
	editorialSpan := span
	editorialSpan.Sources = []string{"source-a"}
	editorialHit := model.SearchHit{RelPath: "news.mp4", DocType: "video", RepType: "editorial",
		Snippet: "Editor note: the budget vote.", Span: editorialSpan}

	_, prompt := synopsisAsk(t, "An answer.", synopsisHit(span), editorialHit)
	if n := countBlocks(t, prompt); n != 2 {
		t.Fatalf("context blocks = %d, want 2: a synopsis hit is not editor text", n)
	}
	other := synopsisHit(span)
	other.Snippet = "Another synopsis line for the same story."
	_, prompt = synopsisAsk(t, "An answer.", synopsisHit(span), other)
	if n := countBlocks(t, prompt); n != 1 {
		t.Fatalf("context blocks = %d, want 1: two synopsis hits of one span group", n)
	}
}
