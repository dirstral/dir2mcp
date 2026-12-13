package tests

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/dirstral/dir2mcp/internal/mcp"
	"github.com/dirstral/dir2mcp/internal/model"
)

// The CLI and MCP share this public projection. Word timing can include
// transcript text beyond the snippet, and the raw ranking and filtering
// metadata on a hit is internal (§9.2). Neither belongs in ask JSON.
func TestAskJSONOmitsPrivateTranscriptAndRankingData(t *testing.T) {
	span := model.Span{Kind: "time", StartMS: 1000, EndMS: 4000, Speaker: "S1"}
	result := model.AskResult{
		Question: "When?", Answer: "Today.",
		AnswerSource: "retrieval_only", AnswerSourceReason: "generator_unavailable",
		Citations: []model.Citation{{ChunkID: 1, RelPath: "call.mp4", Span: span}},
		Hits: []model.SearchHit{{
			ChunkID: 1, RelPath: "call.mp4", DocType: "video", RepType: "transcript",
			Snippet: "Today.", Span: span, EvidenceVerdict: "sufficient",
		}},
	}
	render := func() []byte {
		t.Helper()
		out, err := json.Marshal(mcp.BuildAskStructuredContent(result))
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	public := render()
	if bytes.Count(public, []byte(`"start_ms":1000`)) != 2 || !bytes.Contains(public, []byte(`"snippet":"Today."`)) ||
		!bytes.Contains(public, []byte(`"answer_source_reason":"generator_unavailable"`)) {
		t.Fatalf("missing public span, snippet or fallback reason: %s", public)
	}

	span.Words = []model.WordSpan{{T: 2000, D: 500, W: "outside-snippet"}}
	span.Cues = []model.CueSpan{{T: 1000, D: 3000, N: 24}}
	result.Citations[0].Span = span
	result.Citations[0].RepType = "transcript"
	hit := &result.Hits[0]
	hit.Span = span
	hit.Language, hit.MTimeUnix = "en-GB", 1700000000
	hit.EvidenceScale, hit.EvidenceScore = "cosine", 0.873
	if !bytes.Equal(public, render()) {
		t.Error("adding internal metadata changed the public ask result")
	}
}
