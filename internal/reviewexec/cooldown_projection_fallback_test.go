package reviewexec

import "testing"

// The native projection path must hold the same way and keep the hold visible.
func TestNativeProjectionUnusableHostedCooldownHoldsOnlyItsOperation(t *testing.T) {
	fixture := func(t *testing.T) *attemptFixture { return attemptProjectionFixture(t, true) }
	testUnusableCooldownHoldsOnlyItsOperation(t, "hosted", fixture, func(t *testing.T, f *attemptFixture, operationID, scenario string) {
		if scenario != "absent" {
			_, err := f.e.ReadOperation(t.Context(), f.scope(t, attemptProject, f.writer, false), operationID)
			attemptCode(t, err, "storage_unavailable")
		}
		var attemptID string
		if err := f.store.DB().QueryRow(`SELECT attempt_id FROM review_operations WHERE id=?`, operationID).Scan(&attemptID); err != nil {
			t.Fatal(err)
		}
		_, projected := projectedAttempt(t, f, Attempt{ID: attemptID})
		if projected.State != "held" {
			t.Fatal("local hold not projected", projected.State)
		}
	})
}
