package tests

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dirstral/dir2mcp/internal/mcp"
	"github.com/dirstral/dir2mcp/internal/model"
	"github.com/dirstral/dir2mcp/internal/shares"
	"github.com/dirstral/dir2mcp/internal/store"
)

const (
	sharePath   = "/shares/readers/mcp"
	shareCall   = `{"jsonrpc":"2.0","id":13,"method":"tools/call","params":{"name":"dirstral_search_share","arguments":{"query":"  wind  ","k":1}}}`
	sharePolicy = `{
	  "publisher":"atlas",
	  "shares":[{
	    "id":"readers","revision":"r2","path_prefix":"archive/",
	    "assets":{
	      "archive/local.mp4":{"id":"a","title":"Public title","owner":"Atlas","license":"Review"},
	      "archive/old.txt":{"id":"b","title":"Withdrawn","owner":"Atlas","license":"Review"}
	    },
	    "consumers":[{"id":"desk","token_env":"DESK_KEY","scopes":["search"],
	       "expires_at":"2099-12-31T23:59:59Z","per_minute":1,"monthly":1,"monthly_chars":500}]
	  }]
	}`
)

type shareFixture struct {
	handler                    http.Handler
	policy, ledger, key, admin string
	ret                        *askAudioRetrieverStub
	st                         *store.SQLiteStore
	repID                      int64
	hit                        model.SearchHit
}

func setupShare(t *testing.T) *shareFixture {
	t.Helper()
	cfg, st, _ := setupMCPToolStore(t, "archive/local.mp4", "video", []byte("example"))
	cfg.AuthMode, cfg.ResolvedAuthToken = "auto", rand.Text()
	f := &shareFixture{
		key: rand.Text(), admin: cfg.ResolvedAuthToken,
		policy: filepath.Join(cfg.StateDir, "shares.json"),
		ledger: filepath.Join(cfg.StateDir, "share-usage.sqlite"),
		ret:    &askAudioRetrieverStub{indexingComplete: true},
		st:     st,
	}
	doc, err := st.GetDocumentByPath(t.Context(), "archive/local.mp4")
	if err != nil {
		t.Fatal(err)
	}
	f.repID, err = st.UpsertRepresentation(t.Context(), model.Representation{
		DocID: doc.DocID, RepHash: "fixture", RepType: "transcript",
	})
	if err != nil {
		t.Fatal(err)
	}
	f.hit = model.SearchHit{RelPath: doc.RelPath, Title: "LOCAL_ONLY", MediaRef: "LOCAL_ONLY",
		RepType: "transcript", Score: 0.73, Snippet: strings.Repeat("風", 480) + "LOCAL_ONLY",
		Span: model.Span{Kind: "time", StartMS: 50, EndMS: 100, SpeakerLabel: "LOCAL_ONLY", Attributes: map[string]string{"note": "LOCAL_ONLY"}}}
	chunk, err := st.InsertChunkWithSpans(t.Context(), model.Chunk{RepID: f.repID, Text: f.hit.Snippet}, []model.Span{f.hit.Span})
	if err != nil {
		t.Fatal(err)
	}
	f.hit.ChunkID = uint64(chunk)
	t.Setenv("DIR2MCP_SHARES_FILE", f.policy)
	t.Setenv("DESK_KEY", f.key)
	f.replace(t, sharePolicy)
	// Same folder, disallowed asset; allowed asset, withdrawn status.
	for path, status := range map[string]string{"archive/hidden.txt": "ok", "archive/old.txt": "skipped"} {
		if err := st.UpsertDocument(t.Context(), model.Document{
			RelPath: path, DocType: "text", SourceType: "filesystem", SizeBytes: 6,
			MTimeUnix: 1, ContentHash: path, Status: status,
		}); err != nil {
			t.Fatal(err)
		}
	}
	f.handler = mcp.NewServer(cfg, f.ret, mcp.WithStore(st)).Handler()
	return f
}

func (f *shareFixture) replace(t *testing.T, data string) {
	t.Helper()
	tmp := f.policy + ".tmp"
	if err := os.WriteFile(tmp, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, f.policy); err != nil {
		t.Fatal(err)
	}
}

func (f *shareFixture) post(t *testing.T, path, key, body string, status int) string {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("MCP-Protocol-Version", "2025-11-25")
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	resp := httptest.NewRecorder()
	f.handler.ServeHTTP(resp, req)
	got := resp.Body.String()
	for _, private := range []string{f.key, f.admin, "archive/", "LOCAL_ONLY", "chunk_id", "rel_path", "media_ref"} {
		if strings.Contains(got, private) {
			t.Fatal("share response disclosed an internal field or unapproved data")
		}
	}
	if resp.Code != status {
		t.Fatalf("%s HTTP %d, want %d: %s", path, resp.Code, status, got)
	}
	return got
}

func (f *shareFixture) ledgerRows(t *testing.T) []shares.Usage {
	t.Helper()
	rows, err := shares.Report(t.Context(), f.ledger)
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

func TestShareProjectionAndQuota(t *testing.T) {
	f := setupShare(t)
	f.ret.OnSearch = func(q model.SearchQuery) ([]model.SearchHit, error) {
		_, ok := q.AllowedPaths["archive/local.mp4"]
		if q.Query != "wind" || q.PathPrefix != "archive/" || q.K != 1 || !ok || len(q.AllowedPaths) != 2 {
			t.Fatal("publisher allowlist missing from retrieval request")
		}
		// The handler must independently defend the disclosure boundary even
		// if an index returns more than k hits or stale metadata.
		return []model.SearchHit{
			{RelPath: "archive/hidden.txt", Snippet: "LOCAL_ONLY"},
			{RelPath: "archive/old.txt", Snippet: "LOCAL_ONLY"},
			f.hit,
			{RelPath: "archive/local.mp4", Snippet: "LOCAL_ONLY"},
		}, nil
	}
	got := f.post(t, sharePath, f.key, shareCall, 200)
	assertShareProjection(t, got)
	f.ret.searchCalled.Store(false)
	f.post(t, sharePath, f.key, shareCall, 429)
	if f.ret.searchCalled.Load() {
		t.Fatal("exhausted grant triggered retrieval")
	}
	rows := f.ledgerRows(t)
	if len(rows) != 1 || rows[0].Requests != 1 || rows[0].Results != 1 || rows[0].Characters != 480 {
		t.Fatalf("unexpected usage: %+v", rows)
	}
}

func TestShareRevokedDuringSearch(t *testing.T) {
	for _, tc := range []struct{ name, policy string }{
		{"removed", `{"publisher":"atlas","shares":[]}`},
		{"replaced", strings.Replace(sharePolicy, "Public title", "New title", 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setupShare(t)
			f.ret.OnSearch = func(model.SearchQuery) ([]model.SearchHit, error) {
				f.replace(t, tc.policy)
				return []model.SearchHit{f.hit}, nil
			}
			f.post(t, sharePath, f.key, shareCall, 401)
			if !f.ret.searchCalled.Load() || len(f.ledgerRows(t)) != 0 {
				t.Fatal("in-flight revocation must cancel a pending disclosure without charge")
			}
		})
	}
}

func TestShareWithdrawnChunkWithLiveParent(t *testing.T) {
	for _, action := range []string{"retired", "replaced"} {
		t.Run(action, func(t *testing.T) {
			f := setupShare(t)
			ctx := t.Context()
			f.ret.OnSearch = func(model.SearchQuery) ([]model.SearchHit, error) {
				if action == "retired" {
					if _, err := f.st.SoftDeleteRepresentations(ctx, f.hit.RelPath, []int64{f.repID}); err != nil {
						t.Fatal(err)
					}
				} else {
					id, err := f.st.InsertChunkWithSpans(ctx, model.Chunk{RepID: f.repID, Text: "new text"}, []model.Span{f.hit.Span})
					if err != nil || uint64(id) != f.hit.ChunkID {
						t.Fatalf("replace chunk in place: %d %v", id, err)
					}
				}
				return []model.SearchHit{f.hit}, nil
			}
			got := f.post(t, sharePath, f.key, shareCall, 503)
			doc, err := f.st.GetDocumentByPath(ctx, f.hit.RelPath)
			if err != nil || doc.Deleted || doc.Status != "ok" || strings.Contains(got, "風") || len(f.ledgerRows(t)) != 0 {
				t.Fatal("expected live parent and no disclosure or charge")
			}
		})
	}
}

func TestShareRejectsOtherCapabilities(t *testing.T) {
	f := setupShare(t)
	f.post(t, sharePath, "", shareCall, 401)
	f.post(t, sharePath, f.admin, shareCall, 401)
	f.post(t, "/mcp", f.key, shareCall, 401)
	f.post(t, "/shares/private/mcp", f.key, shareCall, 401)
	list := f.post(t, sharePath, f.key, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, 200)
	if strings.Contains(list, "dir2mcp_open_file") || !strings.Contains(list, "dirstral_search_share") {
		t.Fatal("share tool list must be restricted")
	}
	for _, req := range []string{
		strings.Replace(shareCall, "dirstral_search_share", "dir2mcp_open_file", 1),
		strings.Replace(shareCall, "dirstral_search_share", "dir2mcp_open_media_clip", 1),
		strings.Replace(shareCall, `"k":1`, `"k":21`, 1),
		strings.Replace(shareCall, `"k":1`, `"k":null`, 1),
		strings.Replace(shareCall, `"k":1`, `"path_prefix":"private/"`, 1),
		strings.Replace(shareCall, "wind", "", 1),
		strings.Replace(shareCall, "wind", strings.Repeat("x", 513), 1),
	} {
		if !strings.Contains(f.post(t, sharePath, f.key, req, 200), `"code":-32602`) {
			t.Fatal("invalid request must return invalid params")
		}
	}
	if f.ret.searchCalled.Load() || len(f.ledgerRows(t)) != 0 {
		t.Fatal("rejected calls triggered retrieval or consumed quota")
	}
}

func TestShareFailsClosed(t *testing.T) {
	f := setupShare(t)
	f.ret.searchErr = errors.New("LOCAL_ONLY")
	f.post(t, sharePath, f.key, shareCall, 503)
	f.ret.searchErr = nil
	f.ret.searchCalled.Store(false)
	f.ret.OnSearch = func(model.SearchQuery) ([]model.SearchHit, error) {
		t.Fatal("unavailable policy or overlapping credentials allowed retrieval")
		return nil, nil
	}
	f.replace(t, `{"private":"LOCAL_ONLY"}`)
	f.post(t, sharePath, f.key, shareCall, 503)
	f.replace(t, sharePolicy)
	t.Setenv("DESK_KEY", f.admin)
	f.post(t, sharePath, f.admin, shareCall, 503)
	if len(f.ledgerRows(t)) != 0 {
		t.Fatal("failed requests consumed quota")
	}
}

func assertShareProjection(t *testing.T, got string) {
	t.Helper()
	var reply struct {
		Result struct {
			Content           []struct{ Text string }
			StructuredContent json.RawMessage
		}
	}
	if err := json.Unmarshal([]byte(got), &reply); err != nil {
		t.Fatal(err)
	}
	if len(reply.Result.Content) != 1 || reply.Result.Content[0].Text != string(reply.Result.StructuredContent) {
		t.Fatal("fallback text must match the same approved JSON projection")
	}
	for _, want := range []string{`"publisher":"atlas"`, `"revision":"r2"`, `"asset_id":"a"`, `"title":"Public title"`, `"owner":"Atlas"`, `"license":"Review"`, `"start_ms":50`, `"end_ms":100`, strings.Repeat("風", 480)} {
		if !strings.Contains(string(reply.Result.StructuredContent), want) {
			t.Fatalf("missing projected value %q", want)
		}
	}
}
