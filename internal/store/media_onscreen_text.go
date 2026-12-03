package store

import (
	"context"
	"database/sql"
	"errors"
)

// OnscreenTextRow is the stored state of the on-screen text of one video
// (SPEC §5.9, §8.12.7), without the response body. A row can hold a failure
// and no response: the hashes and the engine are then empty.
type OnscreenTextRow struct {
	DocID       int64
	ContentHash string // the content that the backend read
	RequestHash string // the hash of the request inputs (§8.12.7)
	EngineJSON  string // the backend's {name, version}
	HasResponse bool
	CreatedUnix int64
	FailedUnix  int64 // set when the last request failed
}

// OnscreenTextState returns the stored state of a document, without the
// response body. found is false when the document has no row.
func (s *SQLiteStore) OnscreenTextState(ctx context.Context, docID int64) (row OnscreenTextRow, found bool, err error) {
	db, err := s.ensureDB(ctx)
	if err != nil {
		return OnscreenTextRow{}, false, err
	}
	defer s.ReleaseDB()
	row.DocID = docID
	err = db.QueryRowContext(ctx, `
		SELECT content_hash, request_hash, engine_json, response IS NOT NULL AND length(response) > 0,
		       created_unix, failed_unix
		  FROM media_onscreen_text WHERE doc_id = ?`, docID).
		Scan(&row.ContentHash, &row.RequestHash, &row.EngineJSON, &row.HasResponse, &row.CreatedUnix, &row.FailedUnix)
	if errors.Is(err, sql.ErrNoRows) {
		return OnscreenTextRow{}, false, nil
	}
	if err != nil {
		return OnscreenTextRow{}, false, err
	}
	return row, true, nil
}

// OnscreenTextResponse returns the stored response body of a document, as the
// backend returned it. A document with no row or no response gives nil.
func (s *SQLiteStore) OnscreenTextResponse(ctx context.Context, docID int64) ([]byte, error) {
	db, err := s.ensureDB(ctx)
	if err != nil {
		return nil, err
	}
	defer s.ReleaseDB()
	var body []byte
	err = db.QueryRowContext(ctx, `SELECT response FROM media_onscreen_text WHERE doc_id = ?`, docID).Scan(&body)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return body, err
}

// PutOnscreenText stores a successful response and clears a failure mark
// (SPEC §5.9): the row of the document is replaced in one statement. Each
// replacement moves created_unix forward by at least one, also within one
// second, so it names the response revision that a build read (§8.12.7). The
// statement is guarded by the active-document check, so a document that a
// delete tombstoned during the request gets no row back.
func (s *SQLiteStore) PutOnscreenText(ctx context.Context, row OnscreenTextRow, response []byte) error {
	db, err := s.ensureDB(ctx)
	if err != nil {
		return err
	}
	defer s.ReleaseDB()
	_, err = db.ExecContext(ctx, `
		INSERT INTO media_onscreen_text (doc_id, content_hash, request_hash, engine_json, response, created_unix, failed_unix)
		SELECT ?, ?, ?, ?, ?, ?, 0 WHERE EXISTS (SELECT 1 FROM documents WHERE doc_id = ? AND deleted = 0)
		ON CONFLICT(doc_id) DO UPDATE SET
		  content_hash = excluded.content_hash, request_hash = excluded.request_hash,
		  engine_json = excluded.engine_json, response = excluded.response,
		  created_unix = MAX(excluded.created_unix, media_onscreen_text.created_unix + 1), failed_unix = 0`,
		row.DocID, row.ContentHash, row.RequestHash, row.EngineJSON, response, row.CreatedUnix, row.DocID)
	return err
}

// MarkOnscreenTextFailed records that the last request of the document failed
// (SPEC §8.12.8). It keeps the stored response and its hashes. A document with
// no row gets a row with only the failure.
func (s *SQLiteStore) MarkOnscreenTextFailed(ctx context.Context, docID int64, nowUnix int64) error {
	db, err := s.ensureDB(ctx)
	if err != nil {
		return err
	}
	defer s.ReleaseDB()
	_, err = db.ExecContext(ctx, `
		INSERT INTO media_onscreen_text (doc_id, failed_unix)
		SELECT ?, ? WHERE EXISTS (SELECT 1 FROM documents WHERE doc_id = ? AND deleted = 0)
		ON CONFLICT(doc_id) DO UPDATE SET failed_unix = excluded.failed_unix`,
		docID, nowUnix, docID)
	return err
}
