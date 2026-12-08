package backup

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/benhook1013/FireController/internal/core"
)

func TestProviderResumptionOneAcquisitionBudgetAcrossBothLocks(t *testing.T) {
	f, in, _ := resumptionFixture(t)
	caller := t.Context()
	before := activationRows(t, f.dir)
	db, err := sql.Open("sqlite", filepath.Join(f.dir, "firecontroller.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	conn, err := db.Conn(caller)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	var journalMode string
	if err := conn.QueryRowContext(caller, "PRAGMA journal_mode=delete").Scan(&journalMode); err != nil || journalMode != "delete" {
		t.Fatal("select rollback journal mode", journalMode, err)
	}
	if _, err := conn.ExecContext(caller, "BEGIN EXCLUSIVE"); err != nil {
		t.Fatal("hold connection setup lock", err)
	}
	defer conn.ExecContext(caller, "ROLLBACK")

	var phases []string
	acquire := &resumptionObservedDeadline{Context: caller}
	budgetStarts := 0
	out, err := resumeProvidersWithAcquisitionContext(caller, f.dir, in,
		func(context.Context) (context.Context, context.CancelFunc) {
			budgetStarts++
			return acquire, func() {}
		},
		func() {
			if len(phases) != 0 {
				t.Fatal("connection remained blocked after switch to reserved lock", phases)
			}
			phases = append(phases, "connection")
			if _, err := conn.ExecContext(caller, "ROLLBACK"); err != nil {
				t.Fatal("release exclusive lock", err)
			}
			// A reserved lock permits the retry to open the database
			// and configure the connection, but blocks its BEGIN IMMEDIATE.
			if _, err := conn.ExecContext(caller, "BEGIN IMMEDIATE"); err != nil {
				t.Fatal("hold transaction acquisition lock", err)
			}
		},
		func() {
			phases = append(phases, "transaction")
			if len(phases) > 2 {
				t.Fatal("transaction retried past the original budget", phases)
			}
			acquire.expired.Store(true)
		}, nil)
	var failure *core.Error
	if budgetStarts != 1 || !reflect.DeepEqual(phases, []string{"connection", "transaction"}) ||
		!errors.As(err, &failure) || failure.Status != 503 || failure.Code != "backup_unavailable" || out != (ProviderResumptionSummary{}) || caller.Err() != nil {
		t.Fatal("one acquisition budget did not cover both phases", budgetStarts, phases, out, err, caller.Err())
	}
	if _, err := conn.ExecContext(caller, "ROLLBACK"); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before, activationRows(t, f.dir)) {
		t.Fatal("timed-out acquisition changed retained provider state")
	}
	resumed, err := ResumeProviders(caller, f.dir, in)
	if err != nil || resumed.ReleasedAt == "" || resumed.ProvidersHeld || resumed.Counts.Attempts != 1 {
		t.Fatal("same request did not reconcile after unlock", resumed, err)
	}
	replayed, err := ResumeProviders(caller, f.dir, in)
	if err != nil || replayed != resumed {
		t.Fatal("exact replay did not retain the committed receipt", replayed, err)
	}
}
