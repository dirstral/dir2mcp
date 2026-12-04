package store

import (
	"context"
	"database/sql"
	"errors"
)

// SynopsisAnswer is one stored answer of the media synopsis (SPEC §5.10,
// §8.13.7). The key is (DocID, ContentHash, IdentityHash, InputHash,
// RequestIndex). Answer is the answer as the provider returned it, or empty:
// an empty answer, or an answer withheld by the secret screen (§8.13.6).
type SynopsisAnswer struct {
	DocID        int64
	ContentHash  string
	IdentityHash string
	InputHash    string
	// RequestIndex is 0 for a document in one request, 0 to Parts-1 for the
	// parts and Parts for the final request of a document in parts.
	RequestIndex int
	Parts        int
	Answer       string
	CreatedUnix  int64
}

// SynopsisAnswers returns the stored answers of a document under one content,
// one synopsis identity and one input hash, in request order. Answers under
// another key are not returned: they are unused (SPEC §8.13.7).
func (s *SQLiteStore) SynopsisAnswers(ctx context.Context, docID int64, contentHash, identityHash, inputHash string) ([]SynopsisAnswer, error) {
	db, err := s.ensureDB(ctx)
	if err != nil {
		return nil, err
	}
	defer s.ReleaseDB()
	rows, err := db.QueryContext(ctx, `
		SELECT request_index, parts, answer, created_unix
		  FROM media_synopses
		 WHERE doc_id = ? AND content_hash = ? AND identity_hash = ? AND input_hash = ?
		 ORDER BY request_index ASC`,
		docID, contentHash, identityHash, inputHash)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []SynopsisAnswer{}
	for rows.Next() {
		a := SynopsisAnswer{DocID: docID, ContentHash: contentHash, IdentityHash: identityHash, InputHash: inputHash}
		if err := rows.Scan(&a.RequestIndex, &a.Parts, &a.Answer, &a.CreatedUnix); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// PutSynopsisAnswer stores one answer. An answer under the same key is
// replaced. The write is one statement guarded by the active-document check,
// so a document that a delete tombstoned during the request gets no answer
// back. written is false when the guard stopped the write: then no row was
// stored.
func (s *SQLiteStore) PutSynopsisAnswer(ctx context.Context, a SynopsisAnswer) (written bool, err error) {
	db, err := s.ensureDB(ctx)
	if err != nil {
		return false, err
	}
	defer s.ReleaseDB()
	res, err := db.ExecContext(ctx, `
		INSERT INTO media_synopses (doc_id, content_hash, identity_hash, input_hash, request_index, parts, answer, created_unix)
		SELECT ?, ?, ?, ?, ?, ?, ?, ? WHERE EXISTS (SELECT 1 FROM documents WHERE doc_id = ? AND deleted = 0)
		ON CONFLICT(doc_id, content_hash, identity_hash, input_hash, request_index) DO UPDATE SET
		  parts = excluded.parts, answer = excluded.answer, created_unix = excluded.created_unix`,
		a.DocID, a.ContentHash, a.IdentityHash, a.InputHash, a.RequestIndex, a.Parts, a.Answer, a.CreatedUnix, a.DocID)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// DeleteUnusedSynopsisAnswers deletes the stored answers of a document under
// any key other than (contentHash, identityHash, inputHash). SPEC §8.13.7
// lets the daemon delete them: they are for an earlier identity, input or
// content. It returns the number of rows deleted.
func (s *SQLiteStore) DeleteUnusedSynopsisAnswers(ctx context.Context, docID int64, contentHash, identityHash, inputHash string) (int64, error) {
	db, err := s.ensureDB(ctx)
	if err != nil {
		return 0, err
	}
	defer s.ReleaseDB()
	res, err := db.ExecContext(ctx, `
		DELETE FROM media_synopses
		 WHERE doc_id = ? AND NOT (content_hash = ? AND identity_hash = ? AND input_hash = ?)`,
		docID, contentHash, identityHash, inputHash)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// RetireRepresentationIfUnchanged soft-deletes one active representation and
// its chunks, but only when its meta_json is still metaJSON: the state that a
// caller examined. The check is in the UPDATE statement, so a scan that
// rewrote the representation between the read and this call keeps its newer
// representation. retired is false when the representation is not active or
// has another meta_json.
func (s *SQLiteStore) RetireRepresentationIfUnchanged(ctx context.Context, repID int64, metaJSON string) (retired bool, err error) {
	db, err := s.ensureDB(ctx)
	if err != nil {
		return false, err
	}
	defer s.ReleaseDB()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.ExecContext(ctx, `
		UPDATE representations SET deleted = 1
		 WHERE rep_id = ? AND deleted = 0 AND COALESCE(meta_json, '') = ?`,
		repID, metaJSON)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil || n == 0 {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE chunks SET deleted = 1 WHERE rep_id = ?`, repID); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

// SynopsisDocument is one active, ok audio or video document: what the
// synopsis pass needs to plan a document (SPEC §8.13.2).
type SynopsisDocument struct {
	DocID       int64
	RelPath     string
	DocType     string
	ContentHash string // the document's done marker; empty while withheld
}

// SynopsisDocuments lists every active, ok audio and video document, in
// rel_path order.
func (s *SQLiteStore) SynopsisDocuments(ctx context.Context) ([]SynopsisDocument, error) {
	db, err := s.ensureDB(ctx)
	if err != nil {
		return nil, err
	}
	defer s.ReleaseDB()
	rows, err := db.QueryContext(ctx, `
		SELECT doc_id, rel_path, doc_type, COALESCE(content_hash, '')
		  FROM documents
		 WHERE deleted = 0 AND status = 'ok' AND doc_type IN ('audio', 'video')
		 ORDER BY rel_path ASC`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []SynopsisDocument
	for rows.Next() {
		var d SynopsisDocument
		if err := rows.Scan(&d.DocID, &d.RelPath, &d.DocType, &d.ContentHash); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// ActiveRepresentationRef returns the rep_id and meta_json of the active
// representation of one type of a document. found is false when there is
// none, or when it is retired.
func (s *SQLiteStore) ActiveRepresentationRef(ctx context.Context, docID int64, repType string) (repID int64, metaJSON string, found bool, err error) {
	db, err := s.ensureDB(ctx)
	if err != nil {
		return 0, "", false, err
	}
	defer s.ReleaseDB()
	err = db.QueryRowContext(ctx, `
		SELECT rep_id, COALESCE(meta_json, '') FROM representations
		 WHERE doc_id = ? AND rep_type = ? AND deleted = 0`,
		docID, repType).Scan(&repID, &metaJSON)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, "", false, nil
	}
	if err != nil {
		return 0, "", false, err
	}
	return repID, metaJSON, true, nil
}

// RepresentationChunk is one active chunk of a representation with its first
// time span: the time span with the smallest start. HasTime is false when the
// chunk has no time span.
type RepresentationChunk struct {
	Ordinal int
	Text    string
	HasTime bool
	StartMS int
	EndMS   int
}

// RepresentationChunks returns the active chunks of one representation in
// chunk order (ordinal, then chunk id), each with its first time span.
func (s *SQLiteStore) RepresentationChunks(ctx context.Context, repID int64) ([]RepresentationChunk, error) {
	db, err := s.ensureDB(ctx)
	if err != nil {
		return nil, err
	}
	defer s.ReleaseDB()
	rows, err := db.QueryContext(ctx, `
		SELECT c.chunk_id, c.ordinal, c.text, sp.start IS NOT NULL, COALESCE(sp.start, 0), COALESCE(sp.end, 0)
		  FROM chunks c
		  LEFT JOIN spans sp ON sp.chunk_id = c.chunk_id AND sp.span_kind = 'time'
		 WHERE c.rep_id = ? AND c.deleted = 0
		 ORDER BY c.ordinal ASC, c.chunk_id ASC, sp.start ASC, sp.end ASC, sp.span_id ASC`,
		repID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []RepresentationChunk
	lastChunk := int64(-1)
	for rows.Next() {
		var (
			chunkID int64
			c       RepresentationChunk
		)
		if err := rows.Scan(&chunkID, &c.Ordinal, &c.Text, &c.HasTime, &c.StartMS, &c.EndMS); err != nil {
			return nil, err
		}
		if chunkID == lastChunk {
			continue
		}
		lastChunk = chunkID
		out = append(out, c)
	}
	return out, rows.Err()
}

// RepresentationRef is one active representation of a document.
type RepresentationRef struct {
	RepID    int64
	RepType  string
	MetaJSON string
}

// SourceTranscriptCandidates returns the active transcript representations of
// the first audio track of a document (SPEC §8.6.12): the bare `transcript`
// rep_type first, then the language-suffixed ones, each in rep_id order.
// Transcripts of other tracks (`transcript@t<N>...`) are not returned. The
// caller drops the translations and the representations with no chunk.
func (s *SQLiteStore) SourceTranscriptCandidates(ctx context.Context, docID int64) ([]RepresentationRef, error) {
	db, err := s.ensureDB(ctx)
	if err != nil {
		return nil, err
	}
	defer s.ReleaseDB()
	rows, err := db.QueryContext(ctx, `
		SELECT rep_id, rep_type, COALESCE(meta_json, '')
		  FROM representations
		 WHERE doc_id = ? AND deleted = 0 AND (rep_type = 'transcript' OR rep_type LIKE 'transcript-%')
		 ORDER BY CASE WHEN rep_type = 'transcript' THEN 0 ELSE 1 END, rep_id ASC`,
		docID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []RepresentationRef
	for rows.Next() {
		var r RepresentationRef
		if err := rows.Scan(&r.RepID, &r.RepType, &r.MetaJSON); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
