package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/dirstral/dir2mcp/internal/shots"
)

// VideoShotState is one active video document with the state of its shot set
// (SPEC §5.7, §8.10.6): what the shots pass needs to decide whether to detect.
type VideoShotState struct {
	DocID       int64
	RelPath     string
	ContentHash string // the document's done marker; empty while withheld
	HasSet      bool
	// The stored set, when HasSet.
	IdentityJSON   string
	SetContentHash string
	FailedUnix     int64
}

// A no_speech skip says nothing about the picture. No other skip may be
// processed by the visual passes, including documents pending a policy check.
const visualSource = `d.deleted = 0 AND d.doc_type = 'video' AND d.secret_reeval_pending = 0
	AND (d.status = 'ok' OR (d.status = 'skipped' AND d.skip_reason = 'no_speech'))`

// VideoShotStates lists every eligible video with its shot set, in rel_path order.
func (s *SQLiteStore) VideoShotStates(ctx context.Context) ([]VideoShotState, error) {
	db, err := s.ensureDB(ctx)
	if err != nil {
		return nil, err
	}
	defer s.ReleaseDB()
	rows, err := db.QueryContext(ctx, `
		SELECT d.doc_id, d.rel_path, COALESCE(d.content_hash, ''),
		       m.doc_id IS NOT NULL,
		       COALESCE(m.identity_json, ''), COALESCE(m.content_hash, ''), COALESCE(m.failed_unix, 0)
		  FROM documents d
		  LEFT JOIN media_shot_sets m ON m.doc_id = d.doc_id
		 WHERE `+visualSource+`
		 ORDER BY d.rel_path ASC`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []VideoShotState
	for rows.Next() {
		var st VideoShotState
		if err := rows.Scan(&st.DocID, &st.RelPath, &st.ContentHash, &st.HasSet,
			&st.IdentityJSON, &st.SetContentHash, &st.FailedUnix); err != nil {
			return nil, err
		}
		out = append(out, st)
	}
	return out, rows.Err()
}

// PrepareVisualOutput validates the exact revision the visual pass processed.
// A watch event may have changed, withdrawn or deleted the video in the
// meantime. Promoting a silent video takes place in the same transaction as
// the first searchable visual output, so a failed insert leaves it skipped.
// Keep the independent no-speech identity (§8.6.13) for transcript requests.
func (t *txSQLiteStore) PrepareVisualOutput(ctx context.Context, docID int64, contentHash string) error {
	var status, path string
	err := t.tx.QueryRowContext(ctx, `SELECT d.status, d.rel_path FROM documents d
		WHERE d.doc_id = ? AND d.content_hash = ? AND d.content_hash <> '' AND `+visualSource,
		docID, contentHash).Scan(&status, &path)
	if err != nil {
		return fmt.Errorf("check visual source revision: %w", err)
	}
	if status == "ok" {
		return nil
	}
	// A pre-#1151 database can still have stale outputs on a skipped row.
	// Never reactivate those while publishing a new caption.
	if err := retireDocumentOutputs(ctx, t.tx, path); err != nil {
		return err
	}
	_, err = t.tx.ExecContext(ctx, `UPDATE documents SET status = 'ok', skip_reason = '', error_message = ''
		WHERE doc_id = ?`, docID)
	return err
}

// ReplaceShots stores a successful detection: the set row (failure cleared)
// and all shots of the document, in one transaction, so a reader never sees
// shots from two detections (SPEC §5.7).
func (s *SQLiteStore) ReplaceShots(ctx context.Context, docID int64, identity shots.Identity, contentHash string, nowUnix int64, list []shots.Shot) error {
	db, err := s.ensureDB(ctx)
	if err != nil {
		return err
	}
	defer s.ReleaseDB()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	// The pass detects outside any transaction, so a watch-driven delete can
	// tombstone the document meanwhile. The check runs in the write
	// transaction: a tombstoned document gets no shots back.
	if active, err := documentActive(ctx, tx, docID); err != nil || !active {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO media_shot_sets (doc_id, detector, identity_json, content_hash, created_unix, failed_unix)
		VALUES (?, ?, ?, ?, ?, 0)
		ON CONFLICT(doc_id) DO UPDATE SET
		  detector = excluded.detector, identity_json = excluded.identity_json,
		  content_hash = excluded.content_hash, created_unix = excluded.created_unix,
		  failed_unix = 0`,
		docID, identity.Detector, identity.JSON(), contentHash, nowUnix); err != nil {
		return fmt.Errorf("store shot set: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM media_shots WHERE doc_id = ?`, docID); err != nil {
		return fmt.Errorf("clear shots: %w", err)
	}
	stmt, err := tx.PrepareContext(ctx, `INSERT INTO media_shots (doc_id, shot_index, start_ms, end_ms) VALUES (?, ?, ?, ?)`)
	if err != nil {
		return err
	}
	defer func() { _ = stmt.Close() }()
	for _, sh := range list {
		if _, err := stmt.ExecContext(ctx, docID, sh.Index, sh.StartMS, sh.EndMS); err != nil {
			return fmt.Errorf("store shot %d: %w", sh.Index, err)
		}
	}
	return tx.Commit()
}

// MarkShotsFailed records that the last detection of the document failed
// (SPEC §8.10.7). It keeps the shots of an earlier detection; a document with
// none gets a set row with only the failure.
func (s *SQLiteStore) MarkShotsFailed(ctx context.Context, docID int64, nowUnix int64) error {
	db, err := s.ensureDB(ctx)
	if err != nil {
		return err
	}
	defer s.ReleaseDB()
	// One statement, so the active-document check and the write are atomic:
	// a tombstoned document gets no failure mark.
	_, err = db.ExecContext(ctx, `
		INSERT INTO media_shot_sets (doc_id, failed_unix)
		SELECT ?, ? WHERE EXISTS (SELECT 1 FROM documents WHERE doc_id = ? AND deleted = 0)
		ON CONFLICT(doc_id) DO UPDATE SET failed_unix = excluded.failed_unix`,
		docID, nowUnix, docID)
	return err
}

// documentActive reports whether the document exists and is not tombstoned.
func documentActive(ctx context.Context, tx *sql.Tx, docID int64) (bool, error) {
	var one int
	err := tx.QueryRowContext(ctx, `SELECT 1 FROM documents WHERE doc_id = ? AND deleted = 0`, docID).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// Shots returns the stored shots of a document in index order. A document
// with no shots returns an empty slice.
func (s *SQLiteStore) Shots(ctx context.Context, docID int64) ([]shots.Shot, error) {
	db, err := s.ensureDB(ctx)
	if err != nil {
		return nil, err
	}
	defer s.ReleaseDB()
	rows, err := db.QueryContext(ctx,
		`SELECT shot_index, start_ms, end_ms FROM media_shots WHERE doc_id = ? ORDER BY shot_index ASC`, docID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []shots.Shot{}
	for rows.Next() {
		var sh shots.Shot
		if err := rows.Scan(&sh.Index, &sh.StartMS, &sh.EndMS); err != nil {
			return nil, err
		}
		out = append(out, sh)
	}
	return out, rows.Err()
}

// deleteShotsForPath removes the shots, the shot set, the stored shot
// captions, the stored on-screen text response, the stored synopsis answers
// and the stored faces with their per-shot rows of a tombstoned document
// (SPEC §8.10.6, §8.11.5, §8.12.7, §8.13.7, §8.14.6), inside the tombstone
// transaction.
func deleteShotsForPath(ctx context.Context, tx *sql.Tx, normalizedPath string) error {
	for _, table := range []string{"media_shots", "media_shot_sets", "media_shot_captions", "media_onscreen_text",
		"media_synopses", "media_faces", "media_shot_faces"} {
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM `+table+` WHERE doc_id IN (SELECT doc_id FROM documents WHERE rel_path = ?)`,
			normalizedPath); err != nil {
			return fmt.Errorf("delete %s: %w", table, err)
		}
	}
	return nil
}
