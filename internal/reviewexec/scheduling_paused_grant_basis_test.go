package reviewexec

import (
	"context"
	"database/sql"
	"slices"
	"testing"
)

func TestAutomaticGrantBasisOmitsPausedPullAndIncludesItAfterResume(t *testing.T) {
	f := schedulingFixture(t)
	roundGrant(t, f, 2, "hosted", 0, 1, 2, "paused-basis-grant")
	roundGrant(t, f, 4, "hosted", 0, 1, 2, "neighbor-basis-grant")
	schedulingPause(t, f, 2, 0, true)
	check := func(want []int64) {
		t.Helper()
		err := f.e.readAdmission(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
			got, err := readAutomaticGrantRevisions(ctx, tx, attemptProject, "hosted", []int64{2, 4})
			if err == nil && !slices.Equal(got, want) {
				t.Errorf("grant revisions = %v, want %v", got, want)
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	check([]int64{-2, 1})
	schedulingPause(t, f, 2, 1, false)
	check([]int64{1, 1})
}
