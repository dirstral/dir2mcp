package mcp

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/dirstral/dir2mcp/internal/model"
	"github.com/dirstral/dir2mcp/internal/protocol"
	"github.com/dirstral/dir2mcp/internal/shares"
)

const shareSearch = "dirstral_search_share"

// The separately versioned, opt-in share profile never mounts the full tool
// registry. It has no sessions and does not change the normal /mcp endpoint.
//
//go:embed search-input.json
var shareInput json.RawMessage

//go:embed search-output.json
var shareOutput json.RawMessage

type shareGrant struct {
	publisher string
	share     *shares.Share
	consumer  *shares.Consumer
}

func (s *Server) withShares(other http.Handler) http.Handler {
	path := os.Getenv("DIR2MCP_SHARES_FILE")
	if path == "" {
		return other
	}
	// No implicit free route on paid servers, and no deployment next to
	// an unauthenticated administrator endpoint.
	disabled := s.cfg.AuthMode == "none" || s.authToken == "" || s.cfg.StateDir == "" ||
		(s.cfg.X402.Mode != "" && s.cfg.X402.Mode != "off")
	handler := s.withMiddlewares(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if disabled {
			shareUnavailable(w, nil)
			return
		}
		g := s.shareAccess(w, r, path)
		if g != nil {
			s.shareRPC(w, r, path, g)
		}
	}), s.rateLimitMiddleware, s.protocolValidationMiddleware, s.originMiddleware)
	mux := http.NewServeMux()
	mux.Handle("/shares/{shareID}/mcp", handler)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/shares/") && r.URL.Path != s.cfg.MCPPath {
			mux.ServeHTTP(w, r)
			return
		}
		other.ServeHTTP(w, r)
	})
}

func shareUnavailable(w http.ResponseWriter, id any) {
	writeError(w, 503, id, -32603, "share unavailable", "UNAVAILABLE", true)
}

func denyShare(w http.ResponseWriter) {
	w.Header().Set("WWW-Authenticate", "Bearer")
	writeError(w, 401, nil, -32000, "share access denied", protocol.ErrorCodeUnauthorized, false)
}

func (s *Server) shareAccess(w http.ResponseWriter, r *http.Request, path string) *shareGrant {
	scheme, token, ok := strings.Cut(r.Header.Get("Authorization"), " ")
	if !ok || !strings.EqualFold(scheme, "bearer") || token == "" || len(r.Header.Values("Authorization")) != 1 {
		denyShare(w)
		return nil
	}
	p, err := shares.Load(path)
	if err != nil || p.UsesToken(s.authToken) {
		shareUnavailable(w, nil)
		return nil
	}
	sh, c, ok := p.Authorize(r.PathValue("shareID"), token, time.Now())
	if !ok {
		denyShare(w)
		return nil
	}
	return &shareGrant{p.Publisher, sh, c}
}

func (s *Server) shareRPC(w http.ResponseWriter, r *http.Request, path string, g *shareGrant) {
	req, err := parseRequest(http.MaxBytesReader(w, r.Body, 16<<10))
	id, hasID, idErr := parseID(req.ID)
	if err != nil || idErr != nil || req.Method == "" {
		writeError(w, 400, nil, -32600, "invalid request", "INVALID_FIELD", false)
		return
	}
	if v := r.Header.Get(protocol.MCPProtocolVersionHeader); v != "" && v != protocol.ProtocolDefaultVersion {
		writeError(w, 400, id, -32600, "unsupported protocol version", protocol.ErrorCodeUnsupportedProtocolVersion, false)
		return
	}
	if !hasID {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	switch req.Method {
	case "initialize":
		writeResult(w, 200, id, map[string]any{"protocolVersion": protocol.ProtocolDefaultVersion,
			"capabilities": map[string]any{"tools": struct{}{}},
			"serverInfo":   map[string]any{"name": "dirstral-share", "version": "1.0.0"}})
	case "ping":
		writeResult(w, 200, id, struct{}{})
	case "tools/list":
		writeResult(w, 200, id, map[string]any{"tools": []any{map[string]any{
			"name": shareSearch, "description": "Search the publisher-approved collection for excerpts with provenance.",
			"inputSchema": shareInput, "outputSchema": shareOutput}}})
	case "tools/call":
		query, k, valid := parseShareQuery(req.Params)
		if !valid {
			writeError(w, 200, id, -32602, "invalid share tool or arguments", "INVALID_FIELD", false)
			return
		}
		s.runShareQuery(w, r, path, g, id, query, k)
	default:
		writeError(w, 200, id, -32601, "method not found", "METHOD_NOT_FOUND", false)
	}
}

func parseShareQuery(raw json.RawMessage) (string, int, bool) {
	var call struct {
		Name string                     `json:"name"`
		Args map[string]json.RawMessage `json:"arguments"`
	}
	if json.Unmarshal(raw, &call) != nil || call.Name != shareSearch {
		return "", 0, false
	}
	var query string
	k := 10
	for name, value := range call.Args {
		switch name {
		case "query":
			if json.Unmarshal(value, &query) != nil {
				return "", 0, false
			}
		case "k":
			k = 0
			if json.Unmarshal(value, &k) != nil {
				return "", 0, false
			}
		default:
			return "", 0, false
		}
	}
	return strings.TrimSpace(query), k, strings.TrimSpace(query) != "" && utf8.RuneCountInString(query) <= 512 && k >= 1 && k <= 20
}

func shareBudgetOK(w http.ResponseWriter, id any, err error) bool {
	if err == nil {
		return true
	}
	if errors.Is(err, shares.ErrQuota) {
		writeError(w, 429, id, -32000, "share quota exceeded", protocol.ErrorCodeRateLimitExceeded, false)
	} else {
		shareUnavailable(w, id)
	}
	return false
}

func (s *Server) runShareQuery(w http.ResponseWriter, r *http.Request, path string, g *shareGrant, id any, query string, k int) {
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	db := filepath.Join(s.cfg.StateDir, "share-usage.sqlite")
	if !shareBudgetOK(w, id, shares.Check(ctx, db, g.publisher, g.share.ID, g.consumer, time.Now())) {
		return
	}
	if s.retriever == nil || s.store == nil {
		shareUnavailable(w, id)
		return
	}
	allowed := make(map[string]struct{}, len(g.share.Assets))
	for asset := range g.share.Assets {
		allowed[asset] = struct{}{}
	}
	hits, err := s.retriever.Search(ctx, model.SearchQuery{Query: query, K: k, Index: "auto", PathPrefix: g.share.PathPrefix, AllowedPaths: allowed})
	if err != nil {
		shareUnavailable(w, id)
		return
	}
	complete, err := s.retriever.IndexingComplete(ctx)
	result, chars := s.projectShare(ctx, g.share, hits, k)
	data := map[string]any{"publisher": g.publisher, "share": g.share.ID, "revision": g.share.Revision,
		"indexing_complete": err == nil && complete, "hits": result}
	// Only serialize the explicitly projected result, including in the text
	// fallback for MCP clients. Never render raw search hits or raw errors.
	payload, err := json.Marshal(data)
	if err != nil {
		shareUnavailable(w, id)
		return
	}
	// Re-check the actual grant after retrieval. Even a policy replacement
	// retaining the revision string must invalidate an in-flight disclosure.
	current := s.shareAccess(w, r, path)
	if current == nil {
		return
	}
	if !reflect.DeepEqual(g, current) {
		denyShare(w)
		return
	}
	_, err = shares.Charge(ctx, db, g.publisher, g.share.ID, g.consumer, time.Now(), len(result), chars)
	if !shareBudgetOK(w, id, err) {
		return
	}
	writeResult(w, 200, id, map[string]any{"structuredContent": json.RawMessage(payload), "content": []toolContentItem{{Type: "text", Text: string(payload)}}})
}

func (s *Server) projectShare(ctx context.Context, sh *shares.Share, hits []model.SearchHit, k int) ([]map[string]any, int) {
	result := make([]map[string]any, 0, k)
	chars := 0
	for _, h := range hits {
		a, ok := sh.Assets[h.RelPath]
		if !ok || !strings.HasPrefix(h.RelPath, sh.PathPrefix) || math.IsNaN(h.Score) || math.IsInf(h.Score, 0) {
			continue
		}
		doc, err := s.store.GetDocumentByPath(ctx, h.RelPath)
		if err != nil || doc.Deleted || doc.Status != "ok" || doc.RelPath != h.RelPath {
			continue
		}
		snippet := []rune(strings.TrimSpace(h.Snippet))
		if len(snippet) == 0 {
			continue
		}
		snippet = snippet[:min(len(snippet), 480)]
		rep := h.RepType
		if rep == "" {
			rep = "text"
		}
		result = append(result, map[string]any{"asset_id": a.ID, "title": a.Title, "owner": a.Owner, "license": a.License,
			"snippet": string(snippet), "rep_type": rep, "score": h.Score, "span": shareSpan(h.Span)})
		chars += len(snippet)
		if len(result) == k {
			break
		}
	}
	return result, chars
}

func shareSpan(span model.Span) map[string]any {
	out := shareCoordinates(span)
	if span.Derivation == "generated" || span.Derivation == "observed" {
		out["derivation"] = span.Derivation
	}
	return out
}

func shareCoordinates(span model.Span) map[string]any {
	switch {
	case span.Kind == "lines" && span.StartLine > 0 && span.EndLine >= span.StartLine:
		return map[string]any{"kind": "lines", "start_line": span.StartLine, "end_line": span.EndLine}
	case span.Kind == "page" && span.Page > 0:
		return map[string]any{"kind": "page", "page": span.Page}
	case span.Kind == "time" && span.StartMS >= 0 && span.EndMS > span.StartMS:
		return map[string]any{"kind": "time", "start_ms": span.StartMS, "end_ms": span.EndMS}
	}
	return map[string]any{"kind": "document"}
}
