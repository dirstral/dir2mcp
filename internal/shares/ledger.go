package shares

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// ErrQuota means the caller must withhold the entire response.
var ErrQuota = errors.New("shares: quota exhausted")

// Usage is one UTC calendar month's totals. Neither token rotation nor changing
// a share revision resets a consumer's budget. No search terms or paths persist.
type Usage struct {
	Publisher  string `json:"publisher"`
	Share      string `json:"share"`
	Consumer   string `json:"consumer"`
	Month      string `json:"month"`
	Requests   int64  `json:"requests"`
	Results    int64  `json:"results"`
	Characters int64  `json:"characters"`
}

const schema = `CREATE TABLE IF NOT EXISTS share_usage (
	publisher TEXT NOT NULL, share TEXT NOT NULL, consumer TEXT NOT NULL, month TEXT NOT NULL,
	requests INTEGER NOT NULL, results INTEGER NOT NULL, characters INTEGER NOT NULL,
	minute INTEGER NOT NULL, minute_requests INTEGER NOT NULL,
	PRIMARY KEY (publisher, share, consumer, month)
) STRICT`

func ledger(ctx context.Context, path string, readOnly bool) (*sql.DB, error) {
	if path == "" || path == ":memory:" {
		return nil, errors.New("shares: durable ledger path required")
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	// A Windows drive belongs in the URI path (file:///D:/...), otherwise
	// SQLite interprets the drive letter as the authority. Keep UNC slashes.
	p := filepath.ToSlash(abs)
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	uri := url.URL{Scheme: "file", Path: p}
	dsn := uri.String() + "?_pragma=busy_timeout(5000)"
	if readOnly {
		return sql.Open("sqlite", dsn+"&mode=ro")
	}
	f, err := os.OpenFile(abs, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err = f.Close(); err != nil {
		return nil, err
	}
	// Acquire the write lock up front so the release check runs after any
	// waiting for readers or other writers, immediately before commit.
	db, err := sql.Open("sqlite", dsn+"&_txlock=exclusive")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.ExecContext(ctx, schema); err != nil {
		_ = db.Close()
		return nil, err
	}
	return db, nil
}

type queryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

type counters struct {
	Usage
	minute   int64
	inMinute int64
}

func current(ctx context.Context, q queryer, publisher, share string, c *Consumer, now time.Time) (counters, error) {
	var u counters
	u.Publisher, u.Share, u.Consumer = publisher, share, c.ID
	u.Month = now.UTC().Format("2006-01")
	err := q.QueryRowContext(ctx, `
		SELECT requests, results, characters, minute, minute_requests FROM share_usage
		WHERE publisher=? AND share=? AND consumer=? AND month=?`,
		publisher, share, c.ID, u.Month).Scan(&u.Requests, &u.Results, &u.Characters, &u.minute, &u.inMinute)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return counters{}, err
	}
	// A delayed writer from the previous minute must never reset a newer bucket.
	minute := now.Unix() / 60
	if minute > u.minute {
		u.minute, u.inMinute = minute, 0
	}
	if minute < u.minute || u.inMinute >= c.PerMinute || u.Requests >= c.Monthly || u.Characters >= c.MonthlyChars {
		return counters{}, ErrQuota
	}
	return u, nil
}

// Check is a preflight only. Other processes may consume the remaining budget
// during retrieval. Every response also needs a successful Charge.
func Check(ctx context.Context, dbPath, publisher, share string, c *Consumer, now time.Time) error {
	db, err := ledger(ctx, dbPath, false)
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()
	_, err = current(ctx, db, publisher, share, c, now)
	return err
}

// Charge reserves one successful search, its hit count and the total Unicode
// characters disclosed in snippets. BEGIN EXCLUSIVE serializes read-check-write
// across goroutines and independent processes sharing the same local ledger.
func Charge(ctx context.Context, dbPath, publisher, share string, c *Consumer, now time.Time, results, characters int) (Usage, error) {
	return ChargeIf(ctx, dbPath, publisher, share, c, now, results, characters, nil)
}

// ChargeIf rolls back the charge if the pending disclosure is no longer
// authorized. The check runs under the ledger lock and must not re-enter it.
func ChargeIf(ctx context.Context, dbPath, publisher, share string, c *Consumer, now time.Time, results, characters int, check func() error) (Usage, error) {
	if results < 0 || characters < 0 {
		return Usage{}, errors.New("shares: invalid usage")
	}
	db, err := ledger(ctx, dbPath, false)
	if err != nil {
		return Usage{}, err
	}
	defer func() { _ = db.Close() }()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return Usage{}, err
	}
	defer func() { _ = tx.Rollback() }()
	u, err := current(ctx, tx, publisher, share, c, now)
	if err != nil {
		return Usage{}, err
	}
	if int64(characters) > c.MonthlyChars-u.Characters {
		return Usage{}, ErrQuota
	}
	u.Requests++
	u.Results += int64(results)
	u.Characters += int64(characters)
	u.inMinute++
	_, err = tx.ExecContext(ctx, `
		INSERT OR REPLACE INTO share_usage
		(publisher, share, consumer, month, requests, results, characters, minute, minute_requests)
		VALUES (?,?,?,?,?,?,?,?,?)`,
		publisher, share, c.ID, u.Month, u.Requests, u.Results, u.Characters, u.minute, u.inMinute)
	if err != nil {
		return Usage{}, err
	}
	if check != nil {
		if err := check(); err != nil {
			return Usage{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return Usage{}, err
	}
	return u.Usage, nil
}

// Report returns deterministic monthly totals, including withdrawn grants.
func Report(ctx context.Context, dbPath string) ([]Usage, error) {
	if _, err := os.Stat(dbPath); errors.Is(err, os.ErrNotExist) {
		return []Usage{}, nil
	}
	db, err := ledger(ctx, dbPath, true)
	if err != nil {
		return nil, err
	}
	defer func() { _ = db.Close() }()
	// A cancelled first write can leave a zero-length file. Opening it
	// read-only must not initialize a ledger or hide a database error.
	var exists bool
	if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='share_usage')`).Scan(&exists); err != nil {
		return nil, err
	}
	if !exists {
		return []Usage{}, nil
	}
	rows, err := db.QueryContext(ctx, `
		SELECT publisher, share, consumer, month, requests, results, characters
		FROM share_usage ORDER BY publisher, share, consumer, month`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []Usage{}
	for rows.Next() {
		var u Usage
		if err := rows.Scan(&u.Publisher, &u.Share, &u.Consumer, &u.Month, &u.Requests, &u.Results, &u.Characters); err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}
