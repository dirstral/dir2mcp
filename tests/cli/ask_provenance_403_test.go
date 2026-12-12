package tests

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/dirstral/dir2mcp/internal/cli"
	"github.com/dirstral/dir2mcp/internal/config"
	"github.com/dirstral/dir2mcp/internal/model"
	"github.com/dirstral/dir2mcp/internal/protocol"
)

// Exercise both the daemon and the in-process compatibility path with the
// same answer. The wire fixture is independent of the production serializer.
func TestAskCitationLocationsAndProvenance(t *testing.T) {
	t.Setenv("NO_COLOR", "1")
	t.Setenv("MISTRAL_API_KEY", "test-key")
	const fixture = `{
 "question":"Where?", "answer":"Here.",
 "answer_source":"retrieval_only","answer_source_reason":"generator_unavailable",
 "evidence":"strong","faithfulness":"unchecked",
 "citations":[
  {"rel_path":"meeting.txt","chunk_id":1,"span":{"kind":"lines","start_line":3,"end_line":9}},
  {"rel_path":"minutes.pdf","chunk_id":2,"span":{"kind":"page","page":7}},
  {"rel_path":"meeting.mp4","chunk_id":3,"span":{"kind":"time","start_ms":63500,"end_ms":68800}},
  {"rel_path":"notes.md","chunk_id":4,"span":{"kind":"document"}},
  {"rel_path":"figure.pdf","chunk_id":5,"span":{"kind":"region","start_page":2,"end_page":3,"section":["Results"],"bbox":{"page":2,"l":1,"t":1,"r":3,"b":3,"coord_origin":"TOPLEFT"}}}
 ],
 "indexing_complete":true,"hits":[]
}`
	var payload map[string]interface{}
	if err := json.Unmarshal([]byte(fixture), &payload); err != nil {
		t.Fatal(err)
	}
	result := model.AskResult{
		Question: "Where?", Answer: "Here.", IndexingComplete: true,
		AnswerSource: "retrieval_only", AnswerSourceReason: "generator_unavailable",
		EvidenceVerdict: "strong", Faithfulness: "unchecked",
		Citations: []model.Citation{
			{ChunkID: 1, RelPath: "meeting.txt", Span: model.Span{Kind: "lines", StartLine: 3, EndLine: 9}},
			{ChunkID: 2, RelPath: "minutes.pdf", Span: model.Span{Kind: "page", Page: 7}},
			{ChunkID: 3, RelPath: "meeting.mp4", Span: model.Span{Kind: "time", StartMS: 63500, EndMS: 68800}},
			{ChunkID: 4, RelPath: "notes.md", Span: model.Span{Kind: "document"}},
			{ChunkID: 5, RelPath: "figure.pdf", Span: model.Span{Kind: "region", Region: &model.RegionSpan{
				StartPage: 2, EndPage: 3, Section: []string{"Results"}, BBox: &model.BBox{Page: 2, L: 1, T: 1, R: 3, B: 3, CoordOrigin: "TOPLEFT"},
			}}},
		},
	}
	for _, mode := range []string{"local", "remote"} {
		t.Run(mode, func(t *testing.T) {
			root := t.TempDir()
			if mode == "remote" {
				serveAskFixture(t, root, payload)
			}
			out := askCLI(t, root, result, false)
			for _, want := range []string{"chunk=1 span=L3-L9", "chunk=2 span=page:7", "chunk=3 span=time:63500-68800ms", "chunk=4 span=document", "chunk=5 span=region:2-3"} {
				if !strings.Contains(out, want) {
					t.Errorf("missing %q in %s", want, out)
				}
			}
			var got map[string]interface{}
			if err := json.Unmarshal([]byte(askCLI(t, root, result, true)), &got); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, payload) {
				t.Errorf("ask JSON lost provenance: got %v, want %v", got, payload)
			}
		})
	}
}

func TestAskInvalidRemoteLocationIsUnavailable(t *testing.T) {
	root := t.TempDir()
	serveAskFixture(t, root, map[string]interface{}{"citations": []interface{}{
		map[string]interface{}{"span": map[string]interface{}{"kind": "future"}},
		map[string]interface{}{"span": map[string]interface{}{"kind": "lines", "start_line": 2}},
		map[string]interface{}{"span": map[string]interface{}{"kind": "page", "page": 1.5}},
		map[string]interface{}{"span": map[string]interface{}{"kind": "time", "start_ms": 0, "end_ms": 100}},
	}})
	out := askCLI(t, root, model.AskResult{}, false)
	if strings.Count(out, "span=?") != 3 || !strings.Contains(out, "span=time:0-100ms") {
		t.Fatal(out)
	}
}

func serveAskFixture(t *testing.T, root string, payload map[string]interface{}) {
	t.Helper()
	ts := newMCPTestServer(t, func(name string, args map[string]interface{}) map[string]interface{} {
		if name != protocol.ToolNameAsk {
			t.Errorf("unexpected tool %q", name)
		}
		return payload
	})
	t.Cleanup(ts.Close)
	writeConnectionMetadata(t, root, ts.URL, "")
}

func askCLI(t *testing.T, root string, result model.AskResult, asJSON bool) string {
	t.Helper()
	var out, errs bytes.Buffer
	app := cli.NewAppWithIOAndHooks(&out, &errs, cli.RuntimeHooks{
		NewStore:     func(config.Config) model.Store { return &commandTestNoopStore{} },
		NewRetriever: func(config.Config, model.Store) model.Retriever { return &commandTestRetrieverStub{askResult: result} },
	})
	args := []string{"--dir", root, "--state-dir", filepath.Join(root, ".dir2mcp"), "--non-interactive"}
	if asJSON {
		args = append(args, "--json")
	}
	if rc := app.Run(append(args, "ask", "Where?")); rc != 0 {
		t.Fatalf("exit %d: %s", rc, errs.String())
	}
	return out.String()
}
