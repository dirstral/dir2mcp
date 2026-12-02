package store

import (
	"context"
	"database/sql"
	"errors"
)

// ShotCaption is one stored answer of a shot caption (SPEC §5.8, §8.11.5).
// The key is (DocID, StartMS, EndMS, ContentHash, IdentityHash). Answer is
// the vision answer as the provider returned it, or empty: an empty answer,
// or an answer withheld by the secret screen (§8.11.4).
type ShotCaption struct {
	DocID        int64
	StartMS      int
	EndMS        int
	ContentHash  string
	IdentityHash string
	Answer       string
	CreatedUnix  int64
}

// ShotCaptions returns the stored answers of a document under one content and
// one caption identity, in time order. Answers under another content or
// identity are not returned: they are unused (SPEC §8.11.5).
func (s *SQLiteStore) ShotCaptions(ctx context.Context, docID int64, contentHash, identityHash string) ([]ShotCaption, error) {
	db, err := s.ensureDB(ctx)
	if err != nil {
		return nil, err
	}
	defer s.ReleaseDB()
	rows, err := db.QueryContext(ctx, `
		SELECT start_ms, end_ms, answer, created_unix
		  FROM media_shot_captions
		 WHERE doc_id = ? AND content_hash = ? AND identity_hash = ?
		 ORDER BY start_ms ASC, end_ms ASC`,
		docID, contentHash, identityHash)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []ShotCaption{}
	for rows.Next() {
		c := ShotCaption{DocID: docID, ContentHash: contentHash, IdentityHash: identityHash}
		if err := rows.Scan(&c.StartMS, &c.EndMS, &c.Answer, &c.CreatedUnix); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// PutShotCaption stores one answer. An answer under the same key is replaced.
// The write is one statement guarded by the active-document check, so a
// document that a delete tombstoned during the request gets no answer back.
func (s *SQLiteStore) PutShotCaption(ctx context.Context, c ShotCaption) error {
	db, err := s.ensureDB(ctx)
	if err != nil {
		return err
	}
	defer s.ReleaseDB()
	_, err = db.ExecContext(ctx, `
		INSERT INTO media_shot_captions (doc_id, start_ms, end_ms, content_hash, identity_hash, answer, created_unix)
		SELECT ?, ?, ?, ?, ?, ?, ? WHERE EXISTS (SELECT 1 FROM documents WHERE doc_id = ? AND deleted = 0)
		ON CONFLICT(doc_id, start_ms, end_ms, content_hash, identity_hash) DO UPDATE SET
		  answer = excluded.answer, created_unix = excluded.created_unix`,
		c.DocID, c.StartMS, c.EndMS, c.ContentHash, c.IdentityHash, c.Answer, c.CreatedUnix, c.DocID)
	return err
}

// ActiveRepresentationState returns the rep_hash and meta_json of the active
// representation of one type of a document. found is false when there is
// none, or when it is retired.
func (s *SQLiteStore) ActiveRepresentationState(ctx context.Context, docID int64, repType string) (repHash, metaJSON string, found bool, err error) {
	db, err := s.ensureDB(ctx)
	if err != nil {
		return "", "", false, err
	}
	defer s.ReleaseDB()
	err = db.QueryRowContext(ctx, `
		SELECT rep_hash, meta_json FROM representations
		 WHERE doc_id = ? AND rep_type = ? AND deleted = 0`,
		docID, repType).Scan(&repHash, &metaJSON)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", false, nil
	}
	if err != nil {
		return "", "", false, err
	}
	return repHash, metaJSON, true, nil
}

// ActiveRepresentationOfType is one active representation of a given type
// with its document's path and current done marker.
type ActiveRepresentationOfType struct {
	DocID       int64
	RelPath     string
	ContentHash string // the document's done marker; empty while withheld
	RepID       int64
	MetaJSON    string
}

// ActiveRepresentationsOfType lists every active representation of one type
// on an active document, in rel_path order. The captions pass uses it to find
// caption representations that describe content that is gone (SPEC §8.11.4).
func (s *SQLiteStore) ActiveRepresentationsOfType(ctx context.Context, repType string) ([]ActiveRepresentationOfType, error) {
	db, err := s.ensureDB(ctx)
	if err != nil {
		return nil, err
	}
	defer s.ReleaseDB()
	rows, err := db.QueryContext(ctx, `
		SELECT d.doc_id, d.rel_path, COALESCE(d.content_hash, ''), r.rep_id, r.meta_json
		  FROM representations r
		  JOIN documents d ON d.doc_id = r.doc_id
		 WHERE r.rep_type = ? AND r.deleted = 0 AND d.deleted = 0
		 ORDER BY d.rel_path ASC`, repType)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []ActiveRepresentationOfType
	for rows.Next() {
		var r ActiveRepresentationOfType
		if err := rows.Scan(&r.DocID, &r.RelPath, &r.ContentHash, &r.RepID, &r.MetaJSON); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
