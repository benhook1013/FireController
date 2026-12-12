package reviewexec

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/FireController-FireDevOps/FireController/internal/reviewprovider"
)

// confirmHostedRunning marks attemptID as triggered with external ID trigger
// and, when started, retains CodeRabbit's check run as activity evidence.
func confirmHostedRunning(t *testing.T, f *attemptFixture, operationID, trigger string, started bool) {
	t.Helper()
	db := f.store.DB()
	var attemptID string
	if err := db.QueryRow(`SELECT attempt_id FROM review_operations WHERE id=?`, operationID).Scan(&attemptID); err != nil {
		t.Fatal(err)
	}
	if attemptID == "" {
		attemptID = "review_attempt_confirmed_" + trigger
		if _, err := db.Exec(`INSERT INTO review_execution_attempts(id,operation_id,project_id,provider,account,state,revision,anchor_json,intent,external_id) SELECT ?,id,project_id,'coderabbit','test-account','active',3,'null','',? FROM review_operations WHERE id=?`, attemptID, trigger, operationID); err != nil {
			t.Fatal(err)
		}
	}
	at := time.Now().UTC().Format(time.RFC3339Nano)
	if _, err := db.Exec(`UPDATE review_operations SET state='active',attempt_id=?,updated_at=? WHERE id=?`, attemptID, at, operationID); err != nil {
		t.Fatal(err)
	}
	if started {
		body := `{"attempt_id":"` + attemptID + `","kind":"hosted_check_observed","trigger_id":"` + trigger + `","check_run_id":1}`
		if _, err := db.Exec(`INSERT INTO review_activity_evidence(attempt_id,project_id,body_json) SELECT ?,project_id,? FROM review_operations WHERE id=?`, attemptID, body, operationID); err != nil {
			t.Fatal(err)
		}
	}
}

// Hosted dispatch stays strictly serial until CodeRabbit has visibly started
// the front PR's review, so the front PR gets the slot on a one-per-hour
// plan; once it is confirmed running, the next PR may start (Ben, 12 Dec 2026).
func TestHostedLaneStaysSerialUntilFrontRunIsConfirmed(t *testing.T) {
	for _, started := range []bool{false, true} {
		f := schedulingFixtureWithQueue(t, []int64{2, 4})
		schedulingEnable(t, f, 0, true)
		schedulingGenerate(t, f, true)
		selectionNext(t, f, &refreshTestReader{})
		first := schedulingLatest(t, f)
		var pull int64
		if err := f.store.DB().QueryRow(`SELECT pull_number FROM review_operations WHERE id=?`, first.OperationID).Scan(&pull); err != nil || pull != 2 {
			t.Fatal("front PR did not get the first Hosted slot", pull, err)
		}
		confirmHostedRunning(t, f, first.OperationID, "101", started)
		schedulingGenerate(t, f, started)
		if started {
			selectionNext(t, f, &refreshTestReader{})
			var pulls int
			if err := f.store.DB().QueryRow(`SELECT count(DISTINCT pull_number) FROM review_operations WHERE channel='hosted'`).Scan(&pulls); err != nil || pulls != 2 {
				t.Fatal("lane did not move on past the confirmed running PR", pulls, err)
			}
		}
	}
}

// A stated CodeRabbit cooldown on one PR holds every PR of the project until
// it ends: the limit is the account's, so asking on other PRs only wastes
// query comments (FireMUD 11 Dec 2026).
func TestHostedCooldownHoldsTheWholeLane(t *testing.T) {
	for _, ended := range []bool{false, true} {
		f := schedulingFixtureWithQueue(t, []int64{2, 4})
		schedulingEnable(t, f, 0, true)
		schedulingGenerate(t, f, true)
		selectionNext(t, f, &refreshTestReader{})
		first := schedulingLatest(t, f)
		attempt := "review_attempt_cooldown_baseline"
		if _, err := f.store.DB().Exec(`INSERT INTO review_execution_attempts(id,operation_id,project_id,provider,account,state,revision,anchor_json,intent,external_id) SELECT ?,id,project_id,'coderabbit','test-account','held',2,'null','','' FROM review_operations WHERE id=?`, attempt, first.OperationID); err != nil {
			t.Fatal(err)
		}
		due := time.Now().UTC().Add(50 * time.Minute)
		if ended {
			due = time.Now().UTC().Add(-time.Minute)
		}
		if _, err := f.store.DB().Exec(`INSERT INTO review_operation_waits(operation_id,baseline_attempt_id,retry_not_before,paused) VALUES(?,?,?,0)`, first.OperationID, attempt, due.Format(time.RFC3339Nano)); err != nil {
			t.Fatal(err)
		}
		if _, err := f.store.DB().Exec(`UPDATE review_operations SET state='queued',attempt_id='' WHERE id=?`, first.OperationID); err != nil {
			t.Fatal(err)
		}
		schedulingGenerate(t, f, ended)
	}
}

// CodeRabbit's chat limit is the account's: while a chat cooldown met in
// any project is live, no Hosted lane on the account starts anything, and the
// automatic front its gate stopped retries by itself once it passes, instead
// of counting its commit as tried (12 Dec 2026, FireMUD #3461).
func TestHostedChatCooldownHoldsTheLaneThenRetriesTheStoppedFront(t *testing.T) {
	f := schedulingFixtureWithQueue(t, []int64{2, 4})
	schedulingEnable(t, f, 0, true)
	schedulingGenerate(t, f, true)
	selectionNext(t, f, &refreshTestReader{})
	front := cliWaitRead(t, f, schedulingLatest(t, f).OperationID)
	if front.PullNumber != 2 {
		t.Fatal(front)
	}
	holdAutomaticCLISource(t, f, front, hostedChatGateHold)
	stopped := cliWaitRead(t, f, front.ID)

	// The chat limit was met by a query in another project on the same account.
	f.configure(t, otherAttemptProject, "test-capability", 0, false)
	other := f.enqueue(t, otherAttemptProject, "chat-limit-elsewhere", "hosted", 2, 1)
	heldAt, _ := attemptRecordedTime(stopped.UpdatedAt)
	due := heldAt.Add(40 * time.Minute)
	if _, err := f.store.DB().Exec(`INSERT INTO review_execution_attempts(id,operation_id,project_id,provider,account,state,revision,anchor_json,intent,external_id) VALUES('review_attempt_chat_limit',?,?,'coderabbit','test-account','held',2,'null','','')`, other.ID, otherAttemptProject); err != nil {
		t.Fatal(err)
	}
	body := `{"input":{"observation":{"State":"cooldown_observed","Reason":"` + reviewprovider.HostedChatCooldownReason + `","RetryNotBefore":"` + due.UTC().Format(time.RFC3339Nano) + `"}}}`
	if _, err := f.store.DB().Exec(`INSERT INTO review_hosted_preflight(attempt_id,project_id,body_json) VALUES('review_attempt_chat_limit',?,?)`, otherAttemptProject, body); err != nil {
		t.Fatal(err)
	}

	now := due.Add(-time.Second)
	f.e.schedulingNow = func() time.Time { return now }
	schedulingGenerate(t, f, false)
	if n := attemptCount(t, f.store, "SELECT count(*) FROM review_operations WHERE project_id='"+attemptProject+"'"); n != 1 {
		t.Fatal("a request started during the chat cooldown", n)
	}
	if held := cliWaitRead(t, f, front.ID); held.State != "held" {
		t.Fatal("front retried before the chat cooldown passed", held)
	}

	now = due.Add(time.Second)
	schedulingGenerate(t, f, true)
	retried := cliWaitRead(t, f, front.ID)
	if retried.State != "queued" || retried.Revision != stopped.Revision+1 || retried.AttemptID != "" || retried.Wait != nil {
		t.Fatal("stopped front did not retry after the chat cooldown", retried)
	}
	var action string
	if err := f.store.DB().QueryRow(`SELECT json_extract(payload_json,'$.action') FROM events WHERE event_type='review.operation_updated' AND resource_id=? AND revision=?`, retried.ID, retried.Revision).Scan(&action); err != nil || action != "retry_chat_cooldown" {
		t.Fatal(action, err)
	}
	if err := f.e.readAdmission(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
		return ValidateOperationWaitsSnapshot(ctx, tx)
	}); err != nil {
		t.Fatal("retried chat hold failed backup validation", err)
	}
}
