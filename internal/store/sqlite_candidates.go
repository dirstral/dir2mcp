package store

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/dirstral/dir2mcp/internal/model"
)

// VectorCandidateIDs returns a bounded superset of the vector labels eligible
// for a path, share or date query (#1213). A nil result means "too broad, use the
// normal plan". A non-nil empty result means "no matches". Never push only a
// prefix of the ID list: that would silently exclude valid nearest neighbours.
//
// Use the live SQLite catalog, including the document timestamp that existing
// Qdrant payloads lack. The vector collection already separates text/code.
// Retrieval rechecks every predicate and liveness after scoring.
func (s *SQLiteStore) VectorCandidateIDs(ctx context.Context, scope model.SearchQuery, limit int) ([]uint64, error) {
	if limit <= 0 || (scope.PathPrefix == "" && scope.DateFrom == 0 && scope.DateTo == 0 && scope.AllowedPaths == nil) {
		return nil, nil
	}
	db, err := s.ensureReadDB(ctx)
	if err != nil {
		return nil, err
	}
	defer s.ReleaseDB()

	// With dates, enumerate documents first, then seek their chunk IDs via
	// idx_chunks_rel_path_deleted. CROSS JOIN fixes that loop order in SQLite.
	// Without dates, scan the covering path index; standalone chunks with
	// no parent row are searchable too (§9.6 excludes them only for dates).
	stmt := "SELECT c.chunk_id FROM chunks c WHERE c.deleted = 0"
	path := "c.rel_path"
	if scope.DateFrom != 0 || scope.DateTo != 0 {
		stmt = `SELECT c.chunk_id FROM documents d CROSS JOIN chunks c
			WHERE c.rel_path = d.rel_path AND c.deleted = 0 AND ` + liveParentDocument
		path = "d.rel_path"
	}
	stmt, args, err := applyCandidateScope(stmt, nil, path, scope)
	if err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx, stmt+" LIMIT ?", append(args, limit+1)...)
	if err != nil {
		return nil, fmt.Errorf("select vector candidate ids: %w", err)
	}
	defer func() { _ = rows.Close() }()
	ids := make([]uint64, 0)
	for rows.Next() {
		if len(ids) == limit {
			return nil, nil
		}
		var id uint64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return ids, nil
}

// path names the trusted SQL column (documents or chunks). Every query
// value is bound; the two retrieval paths must agree at the date boundaries.
func applyCandidateScope(stmt string, args []any, path string, scope model.SearchQuery) (string, []any, error) {
	from, to := scope.DateFrom, scope.DateTo
	if from != 0 || to != 0 {
		stmt += " AND d.mtime_unix > 0"
		if from != 0 {
			stmt += " AND d.mtime_unix >= ?"
			args = append(args, from)
		}
		if to != 0 {
			stmt += " AND d.mtime_unix <= ?"
			args = append(args, to)
		}
	}
	if prefix := model.NormalizePathPrefix(scope.PathPrefix); prefix != "" {
		// LIKE folds ASCII only. Treat the caller's '%' and '_' literally.
		stmt += " AND " + path + ` LIKE ? ESCAPE '!'`
		args = append(args, strings.NewReplacer("!", "!!", "%", "!%", "_", "!_").Replace(prefix)+"%")
	}
	if scope.AllowedPaths != nil {
		// One bound JSON object avoids SQLite's host-parameter limit. An empty
		// grant produces zero keys. The equality match is case sensitive.
		paths, err := json.Marshal(scope.AllowedPaths)
		if err != nil {
			return "", nil, err
		}
		stmt += " AND " + path + " IN (SELECT key FROM json_each(?))"
		args = append(args, string(paths))
	}
	return stmt, args, nil
}
