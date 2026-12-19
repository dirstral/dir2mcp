package retrieval

import (
	"context"

	"github.com/dirstral/dir2mcp/internal/model"
)

// Optional index and catalog capabilities (#1213). The vector DB does not
// have to duplicate SQLite's normalized prefix or document timestamp.
type candidatePager interface {
	SearchCandidatePage(ctx context.Context, vector []float32, offset, limit int, filter model.Filter, ids []uint64, payload bool) ([]model.IndexHit, error)
}

type candidateCatalog interface {
	VectorCandidateIDs(ctx context.Context, scope model.SearchQuery, limit int) ([]uint64, error)
}

type scopedLexicalSearcher interface {
	SearchBM25Scoped(ctx context.Context, query string, k int, kind string, scope model.SearchQuery) ([]model.SearchHit, error)
}

func lexicalCandidates(ctx context.Context, ls model.LexicalSearcher, query, kind string, scope model.SearchQuery) ([]model.SearchHit, error) {
	if scoped, ok := ls.(scopedLexicalSearcher); ok {
		return scoped.SearchBM25Scoped(ctx, query, hybridCandidatePoolSize, kind, scope)
	}
	return ls.SearchBM25(ctx, query, hybridCandidatePoolSize, kind)
}

func (s *Service) collectCandidatePages(ctx context.Context, remote candidatePager, vector []float32, indexName string, filters model.SearchQuery, pushed model.Filter, k, fanout int, registered bool) ([]model.SearchHit, error) {
	// Bound both wire directions. A broad predicate yields nil, never a
	// truncated allowlist. Once metadata has been registered it is authoritative
	// even after the last eviction (#687). Avoid sending duplicate payloads
	// then; a payload-only backend still returns full metadata in smaller pages.
	const maxCandidateIDs = 65536
	var ids []uint64
	if catalog, ok := s.store.(candidateCatalog); ok {
		var err error
		ids, err = catalog.VectorCandidateIDs(ctx, filters, maxCandidateIDs)
		if err != nil {
			return nil, err
		}
		if ids != nil && len(ids) == 0 {
			return nil, nil
		}
	}
	pageSize := 8192
	if !registered {
		pageSize = 256
	}
	filtered := make([]model.SearchHit, 0, min(k, 1024))
	seen := make(map[uint64]struct{}, min(k, 1024))
	for offset, limit := 0, min(pageSize, fanout); len(filtered) < k; {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		hits, err := remote.SearchCandidatePage(ctx, vector, offset, limit, pushed, ids, !registered)
		if err != nil {
			return nil, err
		}
		s.collectFilteredHits(hits, indexName, filters, k, seen, &filtered)
		offset += len(hits)
		if len(hits) < limit || (ids != nil && offset >= len(ids)) {
			break
		}
		limit = min(limit*2, pageSize)
	}
	return filtered, nil
}
