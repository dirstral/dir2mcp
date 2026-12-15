package tests

import (
	"context"
	"encoding/json"
	"math"
	"strings"
	"testing"

	"github.com/dirstral/dir2mcp/internal/index"
	"github.com/dirstral/dir2mcp/internal/model"
	"github.com/dirstral/dir2mcp/internal/retrieval"
)

// A short answerable question can score below even the median probe on
// transcripts (#1209). Keep the probe distribution fixed when the corpus
// changes so this test isolates the choice of statistic.
type transcriptEmbedder struct{ batches int }

func (e *transcriptEmbedder) Embed(_ context.Context, _ string, _ model.EmbedRole, texts []string) ([][]float32, error) {
	out := make([][]float32, len(texts))
	if len(texts) > 1 {
		e.batches++
		for i := range texts {
			out[i] = unitVec(0.40 + 0.01*float64(i))
		}
		return out, nil
	}
	// p25=0.4775, p45=0.5395, p50=0.555 for the probes above.
	out[0] = unitVec(0.545)
	if texts[0] == "When does the next train leave?" {
		out[0] = unitVec(0.51)
	}
	return out, nil
}

func transcriptService(t *testing.T, dir string, embedder *transcriptEmbedder) (*retrieval.Service, *index.HNSWIndex) {
	t.Helper()
	idx := index.NewHNSWIndex("")
	addVec(t, idx, 1, []float32{1, 0})
	s := retrieval.NewService(nil, idx, embedder, &fakeGenerator{out: "The flag is up. [radio.mp3]"})
	s.SetStateDir(dir)
	s.SetEvidenceThreshold(true, 0)
	s.SetChunkMetadataForIndex("text", 1, transcriptHit(1))
	return s, idx
}

func transcriptHit(id uint64) model.SearchHit {
	return model.SearchHit{ChunkID: id, RelPath: "radio.mp3", Snippet: "The flag is up.",
		DocType: "audio", RepType: "transcript@t2-en", Span: model.Span{Kind: "time", StartMS: 100, EndMS: 200}}
}

func requireThreshold(t *testing.T, svc *retrieval.Service, expected float64) {
	t.Helper()
	report := svc.EvidenceReport(t.Context())
	if report.CosineThresholdSource != "auto" || math.Abs(report.CosineThreshold-expected) > 1e-5 {
		t.Fatalf("got %+v, want auto threshold %.4f", report, expected)
	}
	if b := report.Baseline; b == nil || math.Abs(b.P50-0.555) > 1e-5 || math.Abs(b.P90-0.679) > 1e-5 {
		t.Fatalf("unexpected null baseline: %+v", b)
	}
	// The MCP schema is closed. The selected quantile is exposed via the
	// effective threshold, never added to the published probe summary.
	body, err := json.Marshal(report)
	if err != nil || strings.Contains(strings.ToLower(string(body)), "p45") {
		t.Fatalf("unexpected evidence payload %s: %v", body, err)
	}
}

func TestEvidence1209_TranscriptAskAndRestart(t *testing.T) {
	dir := t.TempDir()
	svc, _ := transcriptService(t, dir, &transcriptEmbedder{})
	got, err := svc.Ask(t.Context(), "When is the flag raised?", model.SearchQuery{K: 1})
	if err != nil || got.EvidenceVerdict != "sufficient" || len(got.Citations) != 1 || got.Citations[0].Span.Kind != "time" {
		t.Fatalf("transcript answer was refused or missing its time citation: %+v, %v", got, err)
	}
	requireThreshold(t, svc, 0.5395)
	unrelated, err := svc.Ask(t.Context(), "When does the next train leave?", model.SearchQuery{K: 1})
	if err != nil || unrelated.EvidenceVerdict != "insufficient" || len(unrelated.Citations) != 0 {
		t.Fatalf("off-topic question passed the transcript cutoff: %+v, %v", unrelated, err)
	}
	second := &transcriptEmbedder{}
	restarted, _ := transcriptService(t, dir, second)
	requireThreshold(t, restarted, 0.5395)
	if second.batches != 0 {
		t.Fatalf("restart recomputed a valid cache %d times", second.batches)
	}
	restarted.SetEvidenceThreshold(false, 0.65)
	report := restarted.EvidenceReport(t.Context())
	if report.CosineThresholdSource != "config" || report.CosineThreshold != 0.65 {
		t.Fatalf("pin lost: %+v", report)
	}
}

func TestEvidence1209_MixedCorpusKeepsP90(t *testing.T) {
	dir := t.TempDir()
	svc, _ := transcriptService(t, dir, &transcriptEmbedder{})
	text := model.SearchHit{ChunkID: 1, RepType: "raw_text", RelPath: "notes.md"}
	svc.SetChunkMetadata(1, text)
	requireThreshold(t, svc, 0.679)

	// A pre-upgrade cache has no transcript percentile. Identical counts and
	// embed identities must not keep a transcript corpus on the old rule.
	svc, idx := transcriptService(t, dir, &transcriptEmbedder{})
	requireThreshold(t, svc, 0.5395)
	svc.SetChunkMetadata(1, transcriptHit(1))
	addVec(t, idx, 2, []float32{1, 0})
	svc.SetChunkMetadata(2, transcriptHit(2))
	requireThreshold(t, svc, 0.5395)
	svc.SetChunkMetadata(1, text)
	requireThreshold(t, svc, 0.679)
	svc.EvictChunks([]uint64{1})
	requireThreshold(t, svc, 0.5395)
	svc.SetChunkMetadata(2, model.SearchHit{ChunkID: 2, RepType: "frame_ocr"})
	requireThreshold(t, svc, 0.679)
}
