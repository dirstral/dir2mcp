package shares_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/dirstral/dir2mcp/internal/shares"
)

func TestLedgerUsesExactFilesystemPath(t *testing.T) {
	// On Windows t.TempDir supplies the drive prefix. A literal %23 and a
	// fragment delimiter also exercise URI escaping on every platform.
	db := filepath.Join(t.TempDir(), "usage #1 %23.db")
	ctx := t.Context()
	c := &shares.Consumer{ID: "desk", PerMinute: 1, Monthly: 1, MonthlyChars: 100}
	want, err := shares.Charge(ctx, db, "p", "s", c, time.Now(), 1, 10)
	if err != nil {
		t.Fatal(err)
	}
	// The ledger pre-creates an empty file, so existence alone is insufficient.
	info, err := os.Stat(db)
	if err != nil || info.Size() == 0 {
		t.Fatalf("no SQLite data at the requested path: %v", err)
	}
	got, err := shares.Report(ctx, db)
	if err != nil || len(got) != 1 || got[0] != want {
		t.Fatalf("reopened ledger: got %+v, want [%+v], error %v", got, want, err)
	}
}

func TestLedgerBudgetsAndRollover(t *testing.T) {
	db := filepath.Join(t.TempDir(), "usage #1.db")
	ctx := t.Context()
	c := &shares.Consumer{ID: "desk", PerMinute: 1, Monthly: 2, MonthlyChars: 100}
	now := time.Date(2031, 1, 31, 23, 58, 0, 0, time.UTC)
	if err := shares.Check(ctx, db, "p", "s", c, now); err != nil {
		t.Fatal(err)
	}
	charge := func(at time.Time, chars int, want error) {
		t.Helper()
		_, err := shares.Charge(ctx, db, "p", "s", c, at, 3, chars)
		if !errors.Is(err, want) {
			t.Fatalf("charge: got %v, want %v", err, want)
		}
	}
	charge(now, 60, nil)
	charge(now, 20, shares.ErrQuota)
	next := now.Add(time.Minute)
	charge(next, 41, shares.ErrQuota)
	charge(next, 40, nil)
	c.MonthlyChars = 1000
	c.PerMinute = 10
	if err := shares.Check(ctx, db, "p", "s", c, next); !errors.Is(err, shares.ErrQuota) {
		t.Fatalf("monthly preflight: %v", err)
	}
	charge(next, 0, shares.ErrQuota)
	charge(next.Add(time.Minute), 50, nil)
	usage, err := shares.Report(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	if len(usage) != 2 || usage[0].Month != "2031-01" || usage[0].Requests != 2 || usage[0].Results != 6 ||
		usage[0].Characters != 100 || usage[1].Month != "2031-02" || usage[1].Requests != 1 {
		t.Fatalf("unexpected report: %+v", usage)
	}
}

func TestLedgerIsolationAndCancellation(t *testing.T) {
	db := filepath.Join(t.TempDir(), "usage.db")
	ctx := t.Context()
	now := time.Now()
	c := &shares.Consumer{ID: "desk", PerMinute: 1, Monthly: 1, MonthlyChars: 100}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := shares.Charge(cancelled, db, "p", "s", c, now, 1, 1); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled charge: %v", err)
	}
	if rows, err := shares.Report(ctx, db); err != nil || len(rows) != 0 {
		t.Fatalf("report after cancelled initialization: %+v %v", rows, err)
	}
	if info, err := os.Stat(db); err != nil || info.Size() != 0 {
		t.Fatal("reading an uninitialized ledger created a schema")
	}
	refused := errors.New("publication withdrawn")
	if _, err := shares.ChargeIf(ctx, db, "p", "s", c, now, 1, 1, func() error { return refused }); !errors.Is(err, refused) {
		t.Fatalf("withdrawn publication: %v", err)
	}
	if rows, err := shares.Report(ctx, db); err != nil || len(rows) != 0 {
		t.Fatalf("withdrawn publication consumed budget: %+v %v", rows, err)
	}
	for _, key := range [][3]string{{"p", "s", "a"}, {"p", "s", "b"}, {"p", "t", "a"}, {"q", "s", "a"}} {
		c.ID = key[2]
		if _, err := shares.Charge(ctx, db, key[0], key[1], c, now, 1, 1); err != nil {
			t.Fatalf("valid consumer refused: %v", err)
		}
	}
	usage, err := shares.Report(ctx, db)
	if err != nil || len(usage) != 4 {
		t.Fatalf("expected 4 independent charges: %+v %v", usage, err)
	}
}

func TestLedgerParallelCharges(t *testing.T) {
	ctx := t.Context()
	db := filepath.Join(t.TempDir(), "usage.db")
	c := &shares.Consumer{ID: "desk", PerMinute: 100, Monthly: 100, MonthlyChars: 50}
	now := time.Now()
	var wg sync.WaitGroup
	for range 24 {
		wg.Go(func() {
			if _, err := shares.Charge(ctx, db, "p", "s", c, now, 1, 10); err != nil && !errors.Is(err, shares.ErrQuota) {
				t.Errorf("charge failed: %v", err)
			}
		})
	}
	wg.Wait()
	report, err := shares.Report(ctx, db)
	if err != nil || len(report) != 1 || report[0].Requests != 5 || report[0].Characters != 50 {
		t.Fatalf("parallel budget: %+v, %v", report, err)
	}
	if err := shares.Check(ctx, db, "p", "s", c, now); !errors.Is(err, shares.ErrQuota) {
		t.Fatalf("disclosure quota did not survive reopen: %v", err)
	}
}

func TestLedgerReportIsReadOnly(t *testing.T) {
	db := filepath.Join(t.TempDir(), "usage.db")
	ctx := t.Context()
	if rows, err := shares.Report(ctx, db); err != nil || len(rows) != 0 {
		t.Fatalf("new ledger: %+v %v", rows, err)
	}
	if _, err := os.Stat(db); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("reading a report created a ledger")
	}
}

func TestLedgerLateWriterDoesNotResetWindow(t *testing.T) {
	db := filepath.Join(t.TempDir(), "usage.db")
	ctx := t.Context()
	c := &shares.Consumer{ID: "desk", PerMinute: 1, Monthly: 20, MonthlyChars: 1000}
	loc := time.FixedZone("local", 3600)
	now := time.Date(2031, 2, 1, 0, 10, 0, 0, loc)
	result, err := shares.Charge(ctx, db, "p", "s", c, now, 0, 0)
	if err != nil || result.Month != "2031-01" {
		t.Fatalf("expected UTC month for no-match request: %+v, %v", result, err)
	}
	for _, at := range []time.Time{now.Add(-time.Minute), now} {
		if _, err := shares.Charge(ctx, db, "p", "s", c, at, 1, 2); !errors.Is(err, shares.ErrQuota) {
			t.Fatalf("late request or exhausted window accepted, got %v", err)
		}
	}
}
