package reviewexec

import (
	"testing"

	"github.com/FireController-FireDevOps/FireController/internal/reviews"
)

// Enqueue settings land in the same transaction as enrollment, so the PR is
// never schedulable with only the project defaults.
func TestQueueAddAppliesReviewClosedAndRoundLimitsAtomically(t *testing.T) {
	f := queueEnrollmentFixture(t)
	configureQueue(t, f, 0, 2)
	route := "/api/v1/projects/" + attemptProject + "/reviews/execution/queue/"
	for _, test := range []struct{ action, body string }{
		{"add", `{"expected_configuration_revision":1,"pull_number":3,"rounds":{}}`},
		{"add", `{"expected_configuration_revision":1,"pull_number":3,"rounds":{"other":{"closed":true}}}`},
		{"add", `{"expected_configuration_revision":1,"pull_number":3,"rounds":{"cli":{"minimum":1}}}`},
		{"add", `{"expected_configuration_revision":1,"pull_number":3,"rounds":{"cli":{"minimum":3,"maximum":2}}}`},
		{"add", `{"expected_configuration_revision":1,"pull_number":3,"rounds":{"cli":{"taper":0}}}`},
		{"move", `{"expected_configuration_revision":1,"pull_number":2,"position":"first","review_closed":true}`},
		{"restore", `{"expected_configuration_revision":1,"pull_number":2,"review_closed":true}`},
	} {
		if w := f.request("POST", route+test.action, f.writer, "reject", test.body); w.Code != 400 {
			t.Fatal(test, w.Code, w.Body.String())
		}
	}
	closed := queueChangeHTTP(t, f, f.writer, "add-closed", "add", QueueChange{ExpectedConfigurationRevision: 1, PullNumber: 3, ReviewClosed: true})
	if closed.Revision != 2 {
		t.Fatal(closed)
	}
	for _, channel := range []string{"hosted", "cli"} {
		if c := roundRead(t, f, 3, channel); !c.Configured || !c.Closed || c.Minimum != 2 {
			t.Fatalf("review-closed enqueue %s: %+v", channel, c)
		}
	}
	one, two := int64(1), int64(2)
	limited := QueueChange{ExpectedConfigurationRevision: 2, PullNumber: 4, Rounds: map[string]QueueAddRound{"cli": {Minimum: &one, Maximum: &two, Taper: &one}, "hosted": {Closed: true}}}
	queueChangeHTTP(t, f, f.writer, "add-limited", "add", limited)
	if c := roundRead(t, f, 4, "cli"); c.Closed || c.Minimum != 1 || c.Maximum != 2 || c.Taper != 1 {
		t.Fatalf("cli limits: %+v", c)
	}
	if c := roundRead(t, f, 4, "hosted"); !c.Closed {
		t.Fatalf("hosted closed: %+v", c)
	}
	assertEnrollmentDefault(t, f, 2, "cli")
	if err := ValidateRoundSnapshot(t.Context(), f.store.DB()); err != nil {
		t.Fatal(err)
	}
	if err := reviews.ValidateHistoryReferences(t.Context(), f.store.DB()); err != nil {
		t.Fatal(err)
	}
	// A refused setting rolls back the whole enqueue.
	state := projectionDigest(t, f, "") + enrollmentState(t, f)
	admissionSQL(t, f, `CREATE TRIGGER refuse_close BEFORE INSERT ON review_round_changes WHEN NEW.action='close' BEGIN SELECT RAISE(ABORT,'close refused'); END`)
	if _, err := f.e.ChangeQueue(t.Context(), f.scope(t, attemptProject, f.writer, false), "add-rollback", "add", QueueChange{ExpectedConfigurationRevision: 3, PullNumber: 5, ReviewClosed: true}); err == nil || state != projectionDigest(t, f, "")+enrollmentState(t, f) {
		t.Fatal("partial enqueue with settings", err)
	}
}
