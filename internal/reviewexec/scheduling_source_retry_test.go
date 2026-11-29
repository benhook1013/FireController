package reviewexec

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/benhook1013/FireController/internal/reviewprovider"
)

func sourceRetryFixture(t *testing.T) (*attemptFixture, Run) {
	t.Helper()
	f := schedulingFixtureWithQueue(t, []int64{2})
	schedulingEnable(t, f, 0, true)
	schedulingGenerate(t, f, true)
	selectionNext(t, f, &refreshTestReader{repository: func(context.Context, int64) (reviewprovider.Repository, error) {
		return reviewprovider.Repository{}, context.DeadlineExceeded
	}})
	r := schedulingLatest(t, f)
	if r.State != "held" || r.Revision != 3 || r.OperationID != "" {
		t.Fatal(r)
	}
	return f, r
}
func ageSourceRetry(t *testing.T, f *attemptFixture, id string) {
	t.Helper()
	at := time.Now().Add(-time.Minute).UTC().Format(time.RFC3339Nano)
	if _, err := f.store.DB().Exec(`UPDATE review_selections SET created_at=?,updated_at=? WHERE id=?`, at, at, id); err != nil {
		t.Fatal(err)
	}
}
func retrySourceDirect(t *testing.T, f *attemptFixture, r Run, now time.Time) bool {
	t.Helper()
	var worked bool
	err := f.store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
		var basis string
		if err := tx.QueryRowContext(ctx, `SELECT settled_basis_sha256 FROM review_automatic_selections WHERE selection_id=?`, r.ID).Scan(&basis); err != nil {
			return err
		}
		s, err := readScheduling(ctx, tx, r.ProjectID)
		if err != nil {
			return err
		}
		worked, err = f.e.retryAutomaticSourceTx(ctx, tx, r.ProjectID, basis, s.Revision, now)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return worked
}
func TestAutomaticHostedFreshBasisAfterPullPauseAndResume(t *testing.T) {
	f, original := sourceRetryFixture(t)
	schedulingPause(t, f, 2, 0, true)
	schedulingPause(t, f, 2, 1, false)
	schedulingGenerate(t, f, true)
	selectionNext(t, f, &refreshTestReader{})
	retained := selectionRead(t, f, original.ID)
	fresh := schedulingLatest(t, f)
	if retained.State != original.State || retained.Revision != original.Revision || retained.OperationID != "" ||
		fresh.ID == original.ID || fresh.State != "selected" || fresh.OperationID == "" {
		t.Fatalf("fresh selection did not preserve the original source hold: old=%+v new=%+v", retained, fresh)
	}
	if operations := attemptCount(t, f.store, `SELECT count(*) FROM review_operations`); operations != 1 {
		t.Fatalf("created %d review operations; want one", operations)
	}
}

func TestAutomaticSourceRetryDelayedSameIntentSingleChild(t *testing.T) {
	f, original := sourceRetryFixture(t)
	schedulingGenerate(t, f, false)
	if got := schedulingLatest(t, f); got.Revision != original.Revision {
		t.Fatal(got)
	}
	ageSourceRetry(t, f, original.ID)
	schedulingGenerate(t, f, true)
	got := schedulingLatest(t, f)
	if got.ID != original.ID || got.State != "queued" || got.Revision != 4 || got.ActorID != original.ActorID || got.WorkerID != original.WorkerID || got.ConfigurationRevision != original.ConfigurationRevision || got.PolicyRevision != original.PolicyRevision {
		t.Fatal(got)
	}
	schedulingGenerate(t, f, false)
	selectionNext(t, f, &refreshTestReader{})
	got = schedulingLatest(t, f)
	if got.State != "selected" || got.OperationID == "" || got.ID != original.ID {
		t.Fatal(got)
	}
	schedulingGenerate(t, f, false)
	if attemptCount(t, f.store, `SELECT count(*) FROM review_selections`) != 1 || attemptCount(t, f.store, `SELECT count(*) FROM review_operations`) != 1 || attemptCount(t, f.store, `SELECT count(*) FROM review_execution_attempts`) != 0 {
		t.Fatal("retry duplicated intent or started provider work")
	}
}
func TestAutomaticSourceRetryBudgetSurvivesEngineRestart(t *testing.T) {
	f, original := sourceRetryFixture(t)
	reader := &refreshTestReader{repository: func(context.Context, int64) (reviewprovider.Repository, error) {
		return reviewprovider.Repository{}, context.DeadlineExceeded
	}}
	for _, expected := range []int64{6, 9} {
		ageSourceRetry(t, f, original.ID)
		restarted, err := New(f.store, attemptCapabilities)
		if err != nil {
			t.Fatal(err)
		}
		f.e = restarted
		if err = f.e.RecoverReviewRuns(t.Context()); err != nil {
			t.Fatal(err)
		}
		schedulingGenerate(t, f, true)
		selectionNext(t, f, reader)
		if got := schedulingLatest(t, f); got.ID != original.ID || got.Revision != expected || got.State != "held" {
			t.Fatal(got)
		}
	}
	ageSourceRetry(t, f, original.ID)
	for range 3 {
		schedulingGenerate(t, f, false)
		if err := f.e.RecoverReviewRuns(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if reader.calls.Load() != 2 || attemptCount(t, f.store, `SELECT count(*) FROM review_selections`) != 1 || attemptCount(t, f.store, `SELECT count(*) FROM review_operations`) != 0 {
		t.Fatal("retry budget reset")
	}
}
func TestAutomaticSourceRetryReasonAllowlist(t *testing.T) {
	for _, reason := range []string{"source_budget_exhausted", "source_fetch_timeout", "source_provider_unavailable", "source_rate_limited", "source_unauthorized", "source_not_found", "source_response_invalid", "source_unavailable", "restore_abandoned", "selection_changed", "provider_unavailable", "cancelled", "source_reader_unavailable"} {
		t.Run(reason, func(t *testing.T) {
			f, r := sourceRetryFixture(t)
			if _, err := f.store.DB().Exec(`UPDATE review_selections SET reason=? WHERE id=?`, reason, r.ID); err != nil {
				t.Fatal(err)
			}
			want := reason == "source_budget_exhausted" || reason == "source_fetch_timeout" || reason == "source_provider_unavailable"
			if got := retrySourceDirect(t, f, r, time.Now().Add(time.Minute)); got != want {
				t.Fatal(reason, got)
			}
		})
	}
}
func TestAutomaticSourceRetryFences(t *testing.T) {
	for _, mode := range []string{"configuration", "policy", "authorization", "worker", "scheduling", "newer-intent", "explicit", "budget", "capability"} {
		t.Run(mode, func(t *testing.T) {
			f, r := sourceRetryFixture(t)
			var basis string
			var schedulingRevision int64
			switch mode {
			case "configuration":
				f.configure(t, attemptProject, "test-capability", 1, false)
			case "policy":
				assessmentPolicy(t, f, 1, []string{"cli"}, []string{})
			case "authorization":
				admissionSQL(t, f, `UPDATE credentials SET revoked=1 WHERE id='exec-writer-cred'`)
			case "worker":
				admissionSQL(t, f, `DELETE FROM workers WHERE project_id='`+attemptProject+`' AND id='selection-worker'`)
			case "scheduling":
				schedulingEnable(t, f, 1, true)
			case "newer-intent":
				selectionEnqueue(t, f, "later-intent", "hosted", nil)
			case "explicit":
				if err := f.store.DB().QueryRow(`SELECT settled_basis_sha256,scheduling_revision FROM review_automatic_selections WHERE selection_id=?`, r.ID).Scan(&basis, &schedulingRevision); err != nil {
					t.Fatal(err)
				}
				admissionSQL(t, f, `DELETE FROM review_automatic_selections WHERE selection_id='`+r.ID+`'`)
			case "budget":
				admissionSQL(t, f, `UPDATE review_selections SET revision=9 WHERE id='`+r.ID+`'`)
			case "capability":
				admissionSQL(t, f, `UPDATE review_selections SET capability_fingerprint='aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa' WHERE id='`+r.ID+`'`)
			}
			if mode == "explicit" {
				ageSourceRetry(t, f, r.ID)
				// Direct helper cannot find a retained automatic intent for this selection.
				err := f.store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
					worked, err := f.e.retryAutomaticSourceTx(ctx, tx, attemptProject, basis, schedulingRevision, time.Now())
					if worked {
						t.Error("explicit intent retried")
					}
					return err
				})
				if err != nil {
					t.Fatal(err)
				}
			} else if retrySourceDirect(t, f, r, time.Now().Add(time.Minute)) {
				t.Fatal("fence ignored", mode)
			}
		})
	}
}
func TestAutomaticSourceRetryConcurrentTicks(t *testing.T) {
	f, r := sourceRetryFixture(t)
	ageSourceRetry(t, f, r.ID)
	var wg sync.WaitGroup
	results := make(chan bool, 2)
	failures := make(chan error, 2)
	for range 2 {
		wg.Go(func() {
			worked, err := f.e.coordinateAutomaticHosted(t.Context(), map[string]TargetReader{"test-capability": &refreshTestReader{}})
			results <- worked
			failures <- err
		})
	}
	wg.Wait()
	close(results)
	close(failures)
	count := 0
	for worked := range results {
		if worked {
			count++
		}
	}
	for err := range failures {
		if err != nil {
			t.Fatal(err)
		}
	}
	if count != 1 || schedulingLatest(t, f).Revision != 4 {
		t.Fatal("concurrent ticks duplicated recovery", count)
	}
}

func TestAutomaticSourceRetryInterruptedClaimConsumesBudget(t *testing.T) {
	f, r := sourceRetryFixture(t)
	ageSourceRetry(t, f, r.ID)
	schedulingGenerate(t, f, true)
	// Crash after claiming this recovery but before completing its source read.
	if err := f.store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
		current, err := readRun(ctx, tx, r.ProjectID, r.ID)
		if err != nil {
			return err
		}
		return updateRun(ctx, tx, current, "selecting", "", "")
	}); err != nil {
		t.Fatal(err)
	}
	restarted, err := New(f.store, attemptCapabilities)
	if err != nil {
		t.Fatal(err)
	}
	f.e = restarted
	if err = f.e.RecoverReviewRuns(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := schedulingLatest(t, f); got.Revision != 6 || got.State != "queued" {
		t.Fatal(got)
	}
	selectionNext(t, f, &refreshTestReader{repository: func(context.Context, int64) (reviewprovider.Repository, error) {
		return reviewprovider.Repository{}, context.DeadlineExceeded
	}})
	if got := schedulingLatest(t, f); got.Revision != 8 || got.State != "held" {
		t.Fatal(got)
	}
	ageSourceRetry(t, f, r.ID)
	schedulingGenerate(t, f, false)
}

func TestAutomaticSourceRetryFencedByLaterOperation(t *testing.T) {
	for _, state := range []string{"queued", "uncertain", "cancelled", "held", "completed"} {
		t.Run(state, func(t *testing.T) {
			f, r := sourceRetryFixture(t)
			ageSourceRetry(t, f, r.ID)
			raw, err := f.e.Enqueue(t.Context(), selectionScope(t, f, attemptProject, f.writer, "write"), "new-direct-operation", Request{ExpectedConfigurationRevision: 1, PullNumber: 2, HeadSHA: strings.Repeat("a", 40), Channel: "hosted"})
			if err != nil {
				t.Fatal(err)
			}
			var receipt Receipt
			if err = json.Unmarshal(raw, &receipt); err != nil {
				t.Fatal(err)
			}
			if state == "cancelled" {
				_, err = f.e.ControlOperation(t.Context(), selectionScope(t, f, attemptProject, f.writer, "write"), "cancel-later-intent", receipt.ID, OperationControl{ExpectedRevision: 1, Action: "cancel"})
				if err != nil {
					t.Fatal(err)
				}
			} else if state != "queued" {
				admissionSQL(t, f, `UPDATE review_operations SET state=? WHERE id=?`, state, receipt.ID)
			}
			if retrySourceDirect(t, f, r, time.Now()) {
				t.Fatal("later operation ignored", state)
			}
			if attemptCount(t, f.store, `SELECT count(*) FROM review_operations`) != 1 {
				t.Fatal("operation duplicated")
			}
		})
	}
}

func TestAutomaticSourceRetryTransactionRollbackDoesNotConsumeBudget(t *testing.T) {
	f, r := sourceRetryFixture(t)
	ageSourceRetry(t, f, r.ID)
	admissionSQL(t, f, `CREATE TRIGGER retry_failure BEFORE INSERT ON events WHEN NEW.event_type='review.selection_updated' AND json_extract(NEW.payload_json,'$.state')='queued' BEGIN SELECT RAISE(ABORT,'synthetic failure'); END`)
	worked, err := f.e.generateAutomaticHosted(t.Context(), map[string]TargetReader{"test-capability": &refreshTestReader{}})
	if err == nil || worked {
		t.Fatal("failed transaction appeared successful", worked, err)
	}
	if got := schedulingLatest(t, f); got.State != "held" || got.Revision != 3 {
		t.Fatal(got)
	}
	admissionSQL(t, f, `DROP TRIGGER retry_failure`)
	schedulingGenerate(t, f, true)
	if got := schedulingLatest(t, f); got.ID != r.ID || got.Revision != 4 {
		t.Fatal(got)
	}
}

func TestAutomaticSourceRetryCoordinatorSafetyHolds(t *testing.T) {
	for _, mode := range []string{"disabled", "paused", "restore", "inactive"} {
		t.Run(mode, func(t *testing.T) {
			f, r := sourceRetryFixture(t)
			ageSourceRetry(t, f, r.ID)
			switch mode {
			case "disabled":
				schedulingEnable(t, f, 1, false)
			case "paused":
				schedulingPause(t, f, 2, 0, true)
			case "restore":
				admissionSQL(t, f, `INSERT INTO metadata(key,value) VALUES('restore:provider_state','held')`)
			case "inactive":
				admissionSQL(t, f, `INSERT INTO metadata(key,value) VALUES('restore:state','inactive')`)
			}
			schedulingGenerate(t, f, false)
			if got := schedulingLatest(t, f); got.ID != r.ID || got.State != "held" || got.Revision != r.Revision {
				t.Fatal(got)
			}
		})
	}
}

func TestAutomaticSourceRetryFencesEventlessSuccessorAfterClockRollback(t *testing.T) {
	for _, channel := range []string{"hosted", "cli"} {
		for _, kind := range []string{"selection", "operation"} {
			t.Run(channel+"/"+kind, func(t *testing.T) {
				f, r := sourceRetryFixture(t)
				ageSourceRetry(t, f, r.ID)
				at := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339Nano)
				switch kind {
				case "selection":
					later, _ := selectionEnqueue(t, f, "eventless-later-selection", channel, nil)
					admissionSQL(t, f, `DELETE FROM events WHERE event_type='review.selection_requested' AND resource_id=?`, later.ID)
					admissionSQL(t, f, `UPDATE review_selections SET created_at=?,updated_at=? WHERE id=?`, at, at, later.ID)
					// Supported restore still recognizes this legacy explicit row.
					if err := ValidateSelectionSnapshot(t.Context(), f.store.DB()); err != nil {
						t.Fatalf("legacy selection rejected: %v", err)
					}
				case "operation":
					later := f.enqueue(t, attemptProject, "eventless-later-operation", channel, 2, 1)
					admissionSQL(t, f, `DELETE FROM events WHERE event_type='review.requested' AND resource_id=?`, later.ID)
					admissionSQL(t, f, `UPDATE review_operations SET created_at=?,updated_at=? WHERE id=?`, at, at, later.ID)
				}
				if worked := retrySourceDirect(t, f, r, time.Now()); worked != (channel != r.Channel) {
					t.Fatalf("retry=%t for %s successor against %s source", worked, channel, r.Channel)
				}
			})
		}
	}
}

func TestAutomaticSourceRetryRechecksFencesAfterSourceIO(t *testing.T) {
	for _, mode := range []string{"cancelled-operation", "scheduling", "configuration", "policy"} {
		t.Run(mode, func(t *testing.T) {
			f, r := sourceRetryFixture(t)
			ageSourceRetry(t, f, r.ID)
			schedulingGenerate(t, f, true)
			var once sync.Once
			edited := false
			reader := &refreshTestReader{repository: func(context.Context, int64) (reviewprovider.Repository, error) {
				once.Do(func() {
					edited = true
					switch mode {
					case "cancelled-operation":
						raw, err := f.e.Enqueue(t.Context(), selectionScope(t, f, attemptProject, f.writer, "write"), "during-source", Request{ExpectedConfigurationRevision: 1, PullNumber: 2, HeadSHA: strings.Repeat("a", 40), Channel: "hosted"})
						if err != nil {
							t.Fatal(err)
						}
						var receipt Receipt
						if err = json.Unmarshal(raw, &receipt); err != nil {
							t.Fatal(err)
						}
						_, err = f.e.ControlOperation(t.Context(), selectionScope(t, f, attemptProject, f.writer, "write"), "cancel-during-source", receipt.ID, OperationControl{ExpectedRevision: 1, Action: "cancel"})
						if err != nil {
							t.Fatal(err)
						}
					case "scheduling":
						schedulingEnable(t, f, 1, true)
					case "configuration":
						f.configure(t, attemptProject, "test-capability", 1, false)
					case "policy":
						assessmentPolicy(t, f, 1, []string{"cli"}, []string{})
					}
				})
				return reviewprovider.Repository{ID: 801, FullName: "owner/repo", DefaultBranch: "main"}, nil
			}}
			selectionNext(t, f, reader)
			if !edited {
				t.Fatal("Hosted retry never reached its repository callback")
			}
			want := map[string]string{"cancelled-operation": "selection_superseded", "scheduling": "automation_authorization_changed", "configuration": "configuration_changed", "policy": "policy_changed"}[mode]
			got := selectionRead(t, f, r.ID)
			if got.State != "held" || got.OperationID != "" || got.Reason != want {
				t.Fatal("changed authority or cancelled successor ignored", got)
			}
			expected := 0
			if mode == "cancelled-operation" {
				expected = 1
				if got.Reason != "selection_superseded" {
					t.Fatal(got)
				}
			}
			if attemptCount(t, f.store, `SELECT count(*) FROM review_operations`) != expected {
				t.Fatal("retry created a child after its fence changed")
			}
		})
	}
}

func TestAutomaticCLISourceRetryRejectsBlobSchedulingRevisionAfterSourceIO(t *testing.T) {
	f, r := cliSourceRetryFixture(t)
	ageSourceRetry(t, f, r.ID)
	schedulingCLIGenerate(t, f, true)
	beforeBasis := snapshotTable(t, f, "review_automatic_selections")
	beforeFront := snapshotTable(t, f, "review_front_frames")
	var checked bool
	reader := &refreshTestReader{repository: func(ctx context.Context, _ int64) (reviewprovider.Repository, error) {
		admissionSQL(t, f, `UPDATE review_scheduling SET revision=CAST(revision AS BLOB) WHERE project_id=?`, r.ProjectID)
		err := f.e.readAdmission(ctx, func(ctx context.Context, tx *sql.Tx) error {
			current, err := readRun(ctx, tx, r.ProjectID, r.ID)
			if err != nil {
				return err
			}
			if current.State != "selecting" || current.Revision != 5 {
				t.Fatalf("expected an in-flight source retry, got %+v", current)
			}
			var storageClass, revisionHex string
			if err := tx.QueryRowContext(ctx, `SELECT typeof(revision),hex(revision) FROM review_scheduling WHERE project_id=?`, r.ProjectID).Scan(&storageClass, &revisionHex); err != nil {
				return err
			}
			if storageClass != "blob" || revisionHex != "31" {
				t.Fatal("expected a BLOB containing 1, got", storageClass, revisionHex)
			}
			checked = true
			_, err = automaticSourceRecoveryFence(ctx, tx, current)
			return err
		})
		if !automaticProjectRefused(err) {
			t.Errorf("source retry fence accepted a malformed scheduling revision: %v", err)
		}
		return reviewprovider.Repository{ID: 801, FullName: "owner/repo", DefaultBranch: "main"}, nil
	}}
	selectionNext(t, f, reader)
	got := selectionRead(t, f, r.ID)
	if !checked || got.State != "held" || got.Reason != "automatic_scheduling_unavailable" || got.Revision != 6 || got.OperationID != "" {
		t.Fatal("expected a local refusal at retry settlement", got)
	}
	if beforeBasis != snapshotTable(t, f, "review_automatic_selections") || beforeFront != snapshotTable(t, f, "review_front_frames") || attemptCount(t, f.store, `SELECT count(*) FROM review_operations`) != 0 {
		t.Fatal("refused retry retained front frame, basis, or child changes")
	}
	admissionSQL(t, f, `UPDATE review_scheduling SET revision=1 WHERE project_id=?`, r.ProjectID)
	ageSourceRetry(t, f, r.ID)
	schedulingCLIGenerate(t, f, false)
	if afterRepair := selectionRead(t, f, r.ID); afterRepair.State != got.State || afterRepair.Reason != got.Reason || afterRepair.Revision != got.Revision {
		t.Fatal("repair reopened the refused retry", afterRepair)
	}
}

func TestAutomaticSourceRetryAcceptanceOrderSurvivesClockRollback(t *testing.T) {
	f, r := sourceRetryFixture(t)
	ageSourceRetry(t, f, r.ID)
	later, _ := selectionEnqueue(t, f, "later-with-clock-rollback", "hosted", nil)
	at := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339Nano)
	admissionSQL(t, f, `UPDATE review_selections SET created_at=?,updated_at=? WHERE id=?`, at, at, later.ID)
	if retrySourceDirect(t, f, r, time.Now()) {
		t.Fatal("wall-clock rollback erased a later accepted intent")
	}
}

func TestAutomaticSourceRetryIgnoresEarlierAcceptanceWithFutureTimestamp(t *testing.T) {
	f := schedulingFixtureWithQueue(t, []int64{2})
	older := f.enqueue(t, attemptProject, "earlier-accepted-operation", "hosted", 2, 1)
	scope := selectionScope(t, f, attemptProject, f.writer, "write")
	if _, err := f.e.ControlOperation(t.Context(), scope, "cancel-earlier-operation", older.ID, OperationControl{ExpectedRevision: 1, Action: "cancel"}); err != nil {
		t.Fatal(err)
	}
	schedulingEnable(t, f, 0, true)
	schedulingGenerate(t, f, true)
	r := schedulingLatest(t, f)
	at := time.Now().UTC().Add(time.Hour).Format(time.RFC3339Nano)
	admissionSQL(t, f, "UPDATE review_operations SET created_at=?,updated_at=? WHERE id=?", at, at, older.ID)
	if err := f.e.readAdmission(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
		superseded, err := automaticSourceSuperseded(ctx, tx, r)
		if err == nil && superseded {
			t.Fatal("earlier durable acceptance cannot supersede its later intent")
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func TestAutomaticInitialReadHonorsInterveningIntent(t *testing.T) {
	for _, withIntervening := range []bool{false, true} {
		name := "no-intervening"
		if withIntervening {
			name = "cancelled-intervening"
		}
		t.Run(name, func(t *testing.T) {
			f := schedulingFixtureWithQueue(t, []int64{2})
			schedulingEnable(t, f, 0, true)
			schedulingGenerate(t, f, true)
			original := schedulingLatest(t, f)
			recovery0030Claim(t, f, original.ID)
			if withIntervening {
				intervening := f.enqueue(t, attemptProject, "intervening-operation", "hosted", 2, 1)
				scope := selectionScope(t, f, attemptProject, f.writer, "write")
				if _, err := f.e.ControlOperation(t.Context(), scope, "cancel-intervening-operation", intervening.ID, OperationControl{ExpectedRevision: 1, Action: "cancel"}); err != nil {
					t.Fatal(err)
				}
			}
			if err := f.e.RecoverReviewRuns(t.Context()); err != nil {
				t.Fatal(err)
			}
			selectionNext(t, f, &refreshTestReader{})
			got := selectionRead(t, f, original.ID)
			if withIntervening {
				if got.State != "held" || got.Reason != "selection_superseded" || got.OperationID != "" {
					t.Fatalf("later cancelled intent did not fence recovery: %+v", got)
				}
			} else if got.State != "selected" || got.OperationID == "" {
				t.Fatalf("proven unfinished initial read did not resume: %+v", got)
			}
		})
	}
}
