package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/dirstral/dir2mcp/internal/faces"
)

// FacesRow is the stored state of the faces of one video (SPEC §5.11,
// §8.14.6), without the response body. A row can hold a failure and no
// response: the hashes, the engine and the rules are then empty.
type FacesRow struct {
	DocID       int64
	ContentHash string // the content that the backend read
	RequestHash string // the hash of the request inputs (§8.14.6)
	EngineJSON  string // the backend's {name, version}
	RulesJSON   string // the parse rules that built the per-shot rows
	HasResponse bool
	CreatedUnix int64
	FailedUnix  int64 // set when the last request failed
	ShotRows    int   // the number of media_shot_faces rows of the document
}

// FacesState returns the stored state of a document, without the response
// body. found is false when the document has no row.
func (s *SQLiteStore) FacesState(ctx context.Context, docID int64) (row FacesRow, found bool, err error) {
	db, err := s.ensureDB(ctx)
	if err != nil {
		return FacesRow{}, false, err
	}
	defer s.ReleaseDB()
	row.DocID = docID
	err = db.QueryRowContext(ctx, `
		SELECT content_hash, request_hash, engine_json, rules_json,
		       response IS NOT NULL AND length(response) > 0, created_unix, failed_unix,
		       (SELECT COUNT(*) FROM media_shot_faces sf WHERE sf.doc_id = media_faces.doc_id)
		  FROM media_faces WHERE doc_id = ?`, docID).
		Scan(&row.ContentHash, &row.RequestHash, &row.EngineJSON, &row.RulesJSON,
			&row.HasResponse, &row.CreatedUnix, &row.FailedUnix, &row.ShotRows)
	if errors.Is(err, sql.ErrNoRows) {
		return FacesRow{}, false, nil
	}
	if err != nil {
		return FacesRow{}, false, err
	}
	return row, true, nil
}

// FacesResponse returns the stored normalized response of a document (SPEC
// §8.14.4). A document with no row or no response gives nil.
func (s *SQLiteStore) FacesResponse(ctx context.Context, docID int64) ([]byte, error) {
	db, err := s.ensureDB(ctx)
	if err != nil {
		return nil, err
	}
	defer s.ReleaseDB()
	var body []byte
	err = db.QueryRowContext(ctx, `SELECT response FROM media_faces WHERE doc_id = ?`, docID).Scan(&body)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return body, err
}

// ShotFaces returns the per-shot rows of a document in shot order (SPEC
// §5.11). A document with no rows returns an empty slice.
func (s *SQLiteStore) ShotFaces(ctx context.Context, docID int64) ([]faces.ShotValues, error) {
	db, err := s.ensureDB(ctx)
	if err != nil {
		return nil, err
	}
	defer s.ReleaseDB()
	rows, err := db.QueryContext(ctx, `
		SELECT start_ms, end_ms, frames, face_frames, face_count, face_frame_share, largest_face_share
		  FROM media_shot_faces WHERE doc_id = ? ORDER BY start_ms ASC`, docID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []faces.ShotValues{}
	for rows.Next() {
		var v faces.ShotValues
		if err := rows.Scan(&v.StartMS, &v.EndMS, &v.Frames, &v.FaceFrames, &v.FaceCount,
			&v.FaceFrameShare, &v.LargestFaceShare); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// PutFaces stores a successful response and the per-shot rows built from it
// in ONE transaction (SPEC §8.14.6): the media_faces row with its rules_json
// (failure cleared) and all media_shot_faces rows of the document. A stop or
// an error at any point leaves the earlier response with its earlier rows.
//
// Each replacement moves created_unix forward by at least one, also within
// one second, so it names the response revision that a rebuild read. The
// write is guarded by the active-document check, so a document that a delete
// tombstoned during the request gets no row back, and by the content hash: a
// response for content that changed during the request is not stored. stored
// is then false, and the next scan requests the video again.
func (s *SQLiteStore) PutFaces(ctx context.Context, row FacesRow, response []byte, values []faces.ShotValues) (stored bool, err error) {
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
	// An empty hash never matches: a missing or tombstoned document reads as
	// "", and a response must name the content that the backend read.
	if current, err := documentContentHash(ctx, tx, row.DocID); err != nil || row.ContentHash == "" || current != row.ContentHash {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO media_faces (doc_id, content_hash, request_hash, engine_json, response, rules_json, created_unix, failed_unix)
		VALUES (?, ?, ?, ?, ?, ?, ?, 0)
		ON CONFLICT(doc_id) DO UPDATE SET
		  content_hash = excluded.content_hash, request_hash = excluded.request_hash,
		  engine_json = excluded.engine_json, response = excluded.response, rules_json = excluded.rules_json,
		  created_unix = MAX(excluded.created_unix, media_faces.created_unix + 1), failed_unix = 0`,
		row.DocID, row.ContentHash, row.RequestHash, row.EngineJSON, response, row.RulesJSON, row.CreatedUnix); err != nil {
		return false, fmt.Errorf("store the faces response: %w", err)
	}
	if err := replaceShotFaces(ctx, tx, row.DocID, values); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

// RebuildShotFaces replaces the per-shot rows of a document and its
// rules_json in ONE transaction (SPEC §8.14.6), for a rebuild from the stored
// response with no request. createdUnix names the stored response that the
// rows were built from: when another response replaced it meanwhile, or the
// document is no longer active, nothing is written and stored is false.
func (s *SQLiteStore) RebuildShotFaces(ctx context.Context, docID, createdUnix int64, rulesJSON string, values []faces.ShotValues) (stored bool, err error) {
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
	if active, err := documentActive(ctx, tx, docID); err != nil || !active {
		return false, err
	}
	res, err := tx.ExecContext(ctx, `UPDATE media_faces SET rules_json = ? WHERE doc_id = ? AND created_unix = ?`,
		rulesJSON, docID, createdUnix)
	if err != nil {
		return false, fmt.Errorf("store the faces rules: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return false, err
	}
	if err := replaceShotFaces(ctx, tx, docID, values); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

// documentContentHash returns the content_hash of an active document, inside
// tx. A missing or tombstoned document gives "" and no error.
func documentContentHash(ctx context.Context, tx *sql.Tx, docID int64) (string, error) {
	var hash sql.NullString
	err := tx.QueryRowContext(ctx, `SELECT content_hash FROM documents WHERE doc_id = ? AND deleted = 0`, docID).Scan(&hash)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return hash.String, err
}

// replaceShotFaces deletes all per-shot rows of a document and inserts
// values, inside tx.
func replaceShotFaces(ctx context.Context, tx *sql.Tx, docID int64, values []faces.ShotValues) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM media_shot_faces WHERE doc_id = ?`, docID); err != nil {
		return fmt.Errorf("delete the per-shot faces: %w", err)
	}
	stmt, err := tx.PrepareContext(ctx, `
		INSERT INTO media_shot_faces (doc_id, start_ms, end_ms, frames, face_frames, face_count, face_frame_share, largest_face_share)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return err
	}
	defer func() { _ = stmt.Close() }()
	for _, v := range values {
		if _, err := stmt.ExecContext(ctx, docID, v.StartMS, v.EndMS, v.Frames, v.FaceFrames, v.FaceCount,
			v.FaceFrameShare, v.LargestFaceShare); err != nil {
			return fmt.Errorf("store the per-shot faces: %w", err)
		}
	}
	return nil
}

// MarkFacesFailed records that the last request of the document failed
// (SPEC §8.14.7). It keeps the stored response, its hashes and the per-shot
// rows. A document with no row gets a row with only the failure.
func (s *SQLiteStore) MarkFacesFailed(ctx context.Context, docID int64, nowUnix int64) error {
	db, err := s.ensureDB(ctx)
	if err != nil {
		return err
	}
	defer s.ReleaseDB()
	_, err = db.ExecContext(ctx, `
		INSERT INTO media_faces (doc_id, failed_unix)
		SELECT ?, ? WHERE EXISTS (SELECT 1 FROM documents WHERE doc_id = ? AND deleted = 0)
		ON CONFLICT(doc_id) DO UPDATE SET failed_unix = excluded.failed_unix`,
		docID, nowUnix, docID)
	return err
}

// DeleteShotFaces deletes the per-shot rows of a document (SPEC §8.14.6, the
// media change rule). The stored response stays, unused, until a new
// response replaces it. It returns the number of deleted rows.
func (s *SQLiteStore) DeleteShotFaces(ctx context.Context, docID int64) (int64, error) {
	db, err := s.ensureDB(ctx)
	if err != nil {
		return 0, err
	}
	defer s.ReleaseDB()
	res, err := db.ExecContext(ctx, `DELETE FROM media_shot_faces WHERE doc_id = ?`, docID)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// DeleteStaleShotFaces applies the media change rule of SPEC §8.14.6 to
// every document: it deletes the per-shot rows of a document whose current
// content_hash differs from the content_hash of its stored response. A
// document whose done marker is withheld (an empty content_hash) waits; the
// per-document rule deletes its rows when the changed content is processed.
// It returns the number of deleted rows.
func (s *SQLiteStore) DeleteStaleShotFaces(ctx context.Context) (int64, error) {
	db, err := s.ensureDB(ctx)
	if err != nil {
		return 0, err
	}
	defer s.ReleaseDB()
	res, err := db.ExecContext(ctx, `
		DELETE FROM media_shot_faces WHERE doc_id IN (
		  SELECT f.doc_id FROM media_faces f JOIN documents d ON d.doc_id = f.doc_id
		   WHERE COALESCE(d.content_hash, '') != '' AND f.content_hash != d.content_hash)`)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}
