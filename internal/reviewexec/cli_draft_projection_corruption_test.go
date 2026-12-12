package reviewexec

import (
	"strings"
	"testing"
)

func TestCLIDraftProjectionCorruptOptionalAllowance(t *testing.T) {
	for _, corruption := range []string{"malformed", "blob", "oversized"} {
		t.Run(corruption, func(t *testing.T) {
			f := attemptProjectionFixture(t, true)
			a := f.start(t, attemptProject, f.enqueue(t, attemptProject, "draft-corrupt-projection", "cli", 2, 1))
			in := CLIAllowanceObservation{Anchor: attemptAnchor(attemptProject, 2), ObservedAt: stamp(), Remaining: 3, Limit: 5, FullCapacityInMS: 12000, RollingWindowMS: 3600000, ChangedFiles: 2}
			if err := f.e.RecordCLIAllowance(t.Context(), attemptProject, a.ID, a.Revision, in); err != nil {
				t.Fatal(err)
			}
			body := any("{")
			if corruption == "blob" {
				var validBody string
				if err := f.store.DB().QueryRow("SELECT body_json FROM review_cli_preflight WHERE attempt_id=?", a.ID).Scan(&validBody); err != nil {
					t.Fatal(err)
				}
				body = []byte(validBody)
			}
			if corruption == "oversized" {
				body = strings.Repeat("x", 8193)
			}
			admissionSQL(t, f, "UPDATE review_cli_preflight SET body_json=? WHERE attempt_id=?", body, a.ID)
			before := snapshotTable(t, f, "review_cli_preflight")
			held, err := f.e.Advance(t.Context(), attemptProject, a.ID, a.Revision, "held", cliDraftWait, "")
			if err != nil {
				t.Fatal("optional corrupt allowance rolled back draft detachment", err)
			}
			o, err := readOperationBase(t.Context(), f.store.DB(), attemptProject, a.OperationID)
			if err != nil || o.State != "queued" || o.Reason != cliDraftWait || o.AttemptID != "" {
				t.Fatal(o, err)
			}
			if held.State != "held" || attemptCount(t, f.store, "SELECT count(*) FROM review_execution_reservations") != 0 {
				t.Fatal("unused attempt retained capacity", held)
			}
			_, projected := projectedAttempt(t, f, held)
			assertProjectedTimes(t, f, held, projected, true)
			if after := snapshotTable(t, f, "review_cli_preflight"); after != before {
				t.Fatal("projection changed corrupt evidence")
			}
			if _, err := readCLIAllowanceRecord(t.Context(), f.store.DB(), o, held); !storedAllowanceUnavailable(err) {
				t.Fatal("history projection granted usable allowance", err)
			}
			assertCLIWaitNoCredit(t, f)
		})
	}
}
