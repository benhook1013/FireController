package reviewexec

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/benhook1013/FireController/internal/core"
	"github.com/benhook1013/FireController/internal/reviewprovider"
)

func cliSourceRetryFixture(t *testing.T) (*attemptFixture, Run) {
	t.Helper()
	f := schedulingFixtureWithQueue(t, []int64{2})
	schedulingCLIEnable(t, f, 0, true)
	schedulingCLIGenerate(t, f, true)
	selectionNext(t, f, &refreshTestReader{repository: func(context.Context, int64) (reviewprovider.Repository, error) {
		return reviewprovider.Repository{}, context.DeadlineExceeded
	}})
	r := schedulingLatest(t, f)
	if r.Channel != "cli" || r.State != "held" || r.Revision != 3 || r.OperationID != "" {
		t.Fatal(r)
	}
	return f, r
}

func TestAutomaticCLISourceRetryKeepsOriginalIntentAndBudget(t *testing.T) {
	for _, mode := range []string{"success", "budget"} {
		t.Run(mode, func(t *testing.T) {
			f, original := cliSourceRetryFixture(t)
			schedulingCLIGenerate(t, f, false)
			for _, revision := range []int64{6, 9} {
				ageSourceRetry(t, f, original.ID)
				restarted, err := New(f.store, attemptCapabilities)
				if err != nil {
					t.Fatal(err)
				}
				f.e = restarted
				if err = f.e.RecoverReviewRuns(t.Context()); err != nil {
					t.Fatal(err)
				}
				schedulingCLIGenerate(t, f, true)
				r := schedulingLatest(t, f)
				if r.ID != original.ID || r.ActorID != original.ActorID || r.WorkerID != original.WorkerID || r.ConfigurationRevision != original.ConfigurationRevision || r.PolicyRevision != original.PolicyRevision {
					t.Fatal("recovery replaced intent", r)
				}
				schedulingCLIGenerate(t, f, false)
				reader := &refreshTestReader{}
				if mode == "budget" {
					reader.repository = func(context.Context, int64) (reviewprovider.Repository, error) {
						return reviewprovider.Repository{}, context.DeadlineExceeded
					}
				}
				selectionNext(t, f, reader)
				r = schedulingLatest(t, f)
				if r.Revision != revision {
					t.Fatal(r)
				}
				if mode == "success" {
					if r.State != "selected" || r.OperationID == "" {
						t.Fatal(r)
					}
					if attemptCount(t, f.store, `SELECT count(*) FROM review_operations`) != 1 {
						t.Fatal("recovery duplicated child")
					}
					break
				}
				if r.State != "held" || r.OperationID != "" {
					t.Fatal(r)
				}
			}
			ageSourceRetry(t, f, original.ID)
			schedulingCLIGenerate(t, f, false)
			if attemptCount(t, f.store, `SELECT count(*) FROM review_selections`) != 1 || attemptCount(t, f.store, `SELECT count(*) FROM review_execution_attempts`) != 0 {
				t.Fatal("recovery manufactured intent or provider work")
			}
		})
	}
}

func TestAutomaticCLISourceRetrySafetyFences(t *testing.T) {
	for _, mode := range []string{"revoked", "disabled", "pause", "restore", "later-cli", "later-hosted", "rate-limited", "configuration"} {
		t.Run(mode, func(t *testing.T) {
			f, r := cliSourceRetryFixture(t)
			ageSourceRetry(t, f, r.ID)
			switch mode {
			case "revoked":
				admissionSQL(t, f, `UPDATE credentials SET revoked=1 WHERE id='exec-writer-cred'`)
			case "disabled":
				schedulingCLIEnable(t, f, 1, false)
			case "pause":
				schedulingPause(t, f, 2, 0, true)
			case "restore":
				admissionSQL(t, f, `INSERT INTO metadata VALUES('restore:provider_state','held')`)
			case "later-cli", "later-hosted":
				channel := "cli"
				if mode == "later-hosted" {
					channel = "hosted"
				}
				later, _ := selectionEnqueue(t, f, "later-recovery-fence", channel, nil)
				// A later settled intent must still prevent revival of the old one.
				admissionSQL(t, f, `UPDATE review_selections SET state='held',reason='selection_changed',revision=revision+1 WHERE id=?`, later.ID)
			case "rate-limited":
				admissionSQL(t, f, `UPDATE review_selections SET reason='source_rate_limited' WHERE id=?`, r.ID)
			case "configuration":
				f.configure(t, attemptProject, "other-account", 1, false)
			}
			if mode == "pause" || mode == "restore" {
				schedulingCLIGenerate(t, f, false)
				if got := selectionRead(t, f, r.ID); got.State != "held" || got.Revision != r.Revision {
					t.Fatal("coordinator safety hold revived selection", got)
				}
				return
			}
			// Deliberate control changes can authorize a new semantic intent; inspect only
			// whether this exact retained source hold may be recovered under its authority.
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
				worked, err = f.e.retryAutomaticSourceChannelTx(ctx, tx, r.ProjectID, basis, s.Revision, time.Now(), "cli")
				return err
			})
			if err != nil {
				t.Fatal(err)
			}
			if worked != (mode == "later-hosted") {
				t.Fatalf("%s: recovery=%v", mode, worked)
			}
		})
	}
}

func TestAutomaticGeneratorsIsolateRetainedParentCycle(t *testing.T) {
	for _, channel := range []string{"hosted", "cli"} {
		t.Run(channel, func(t *testing.T) {
			f := schedulingFixture(t)
			f.configure(t, otherAttemptProject, "test-capability", 0, false)
			admissionSQL(t, f, `UPDATE review_execution_config SET body_json=json_set(body_json,'$.mode','stacked') WHERE project_id=?`, attemptProject)
			now, sha := stamp(), strings.Repeat("a", 40)
			prefix := []frontPull{{Number: 2, State: "open", HeadSHA: sha, BaseSHA: sha, BaseRef: "four", ParentPullNumber: 4, ParentSHA: sha, ObservedAt: now}, {Number: 4, State: "open", HeadSHA: sha, BaseSHA: sha, BaseRef: "two", ParentPullNumber: 2, ParentSHA: sha, ObservedAt: now}}
			// Use the real writer for both shapes: changing only the back edge
			// must retain the valid prefix, while the cyclic prefix is degraded
			// to the explicit unavailable frame before it reaches storage.
			if err := f.store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
				c, revision, err := readConfiguration(ctx, tx, attemptProject)
				if err != nil {
					return err
				}
				run := Run{ProjectID: attemptProject, ConfigurationRevision: revision, Channel: channel}
				acyclic := append([]frontPull(nil), prefix...)
				acyclic[1].ParentPullNumber = 0
				for _, candidate := range []struct {
					prefix   []frontPull
					complete bool
					reason   string
				}{
					{prefix: acyclic, complete: true},
					{prefix: prefix, reason: "source_unavailable"},
				} {
					plans := (frontFrame{repository: 801, prefix: candidate.prefix}).plans()
					if err := writeFrontFrame(ctx, tx, run, 801, c, runChoice{prefix: plans}); err != nil {
						return err
					}
					frame, found, err := readFrontFrame(ctx, tx, attemptProject, channel)
					if err != nil {
						return err
					}
					wantPrefix := 0
					if candidate.complete {
						wantPrefix = len(candidate.prefix)
					}
					if !found || frame.complete != candidate.complete || frame.sourceReason != candidate.reason || len(frame.prefix) != wantPrefix {
						t.Fatalf("unexpected persisted front frame: found=%v complete=%v reason=%q prefix=%d", found, frame.complete, frame.sourceReason, len(frame.prefix))
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}

			// Simulate a legacy retained row from before the writer enforced
			// the graph invariant; do not bypass the guard in production.
			raw, err := json.Marshal(prefix)
			if err != nil {
				t.Fatal(err)
			}
			admissionSQL(t, f, `UPDATE review_front_frames SET checked_at=?,source_observed_at=?,complete=1,source_reason='',prefix_json=? WHERE project_id=? AND channel=?`, now, now, string(raw), attemptProject, channel)
			err = f.store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
				_, err := automaticDependenciesChannel(ctx, tx, attemptProject, 2, channel)
				return err
			})
			var refusal *core.Error
			if !automaticProjectRefused(err) || !errors.As(err, &refusal) || refusal.Code != "storage_unavailable" {
				t.Fatal("expected a project-local retained-frame refusal", err)
			}
			for _, project := range []string{attemptProject, otherAttemptProject} {
				zero := int64(0)
				hosted, cli := channel == "hosted", channel == "cli"
				_, err := f.e.ConfigureScheduling(t.Context(), selectionScope(t, f, project, f.admin, "write"), core.NewID("enable"), SchedulingRequest{ExpectedRevision: &zero, AutomaticHosted: &hosted, AutomaticCLI: &cli})
				if err != nil {
					t.Fatal(err)
				}
			}
			readers := map[string]TargetReader{"test-capability": &refreshTestReader{}}
			generate := f.e.generateAutomaticHosted
			if channel == "cli" {
				generate = f.e.generateAutomaticCLI
			}
			worked, err := generate(t.Context(), readers)
			if err != nil || !worked {
				t.Fatal("project cycle stopped healthy project", worked, err)
			}
			var selections, healthy int
			if err := f.store.DB().QueryRow(`SELECT count(*),count(CASE WHEN project_id=? THEN 1 END) FROM review_automatic_selections`, otherAttemptProject).Scan(&selections, &healthy); err != nil {
				t.Fatal(err)
			}
			if selections != 1 || healthy != 1 {
				t.Fatalf("expected exactly one selection for the healthy project: total=%d healthy=%d", selections, healthy)
			}
			// Shared storage failure must still reach the coordinator rather than being hidden.
			admissionSQL(t, f, `ALTER TABLE review_front_frames RENAME TO missing_front_frames`)
			if _, err := generate(t.Context(), readers); err == nil {
				t.Fatal("shared storage failure was swallowed")
			}
		})
	}
}

func TestAutomaticCLISourceRetryRechecksFencesAfterSourceIO(t *testing.T) {
	for _, tc := range []struct{ mode, reason string }{
		{"cancelled-operation", "selection_superseded"},
		{"scheduling", "automation_authorization_changed"},
		{"configuration", "configuration_changed"},
		{"policy", "policy_changed"},
	} {
		mode := tc.mode
		t.Run(mode, func(t *testing.T) {
			f, r := cliSourceRetryFixture(t)
			ageSourceRetry(t, f, r.ID)
			schedulingCLIGenerate(t, f, true)
			var once sync.Once
			var editApplied bool
			reader := &refreshTestReader{repository: func(context.Context, int64) (reviewprovider.Repository, error) {
				once.Do(func() {
					switch mode {
					case "cancelled-operation":
						raw, err := f.e.Enqueue(t.Context(), selectionScope(t, f, attemptProject, f.writer, "write"), "during-source", Request{ExpectedConfigurationRevision: 1, PullNumber: 2, HeadSHA: strings.Repeat("a", 40), Channel: "cli"})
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
						editApplied = cliWaitRead(t, f, receipt.ID).State == "cancelled"
					case "scheduling":
						schedulingCLIEnable(t, f, 1, true)
						editApplied = attemptCount(t, f.store, `SELECT count(*) FROM review_scheduling WHERE project_id=? AND revision=2`, r.ProjectID) == 1
					case "configuration":
						f.configure(t, attemptProject, "test-capability", 1, false)
						editApplied = attemptCount(t, f.store, `SELECT count(*) FROM review_execution_config WHERE project_id=? AND revision=2`, r.ProjectID) == 1
					case "policy":
						assessmentPolicy(t, f, 1, []string{"cli"}, []string{})
						editApplied = attemptCount(t, f.store, `SELECT count(*) FROM review_policy_config WHERE project_id=? AND revision=2`, r.ProjectID) == 1
					}
				})
				return reviewprovider.Repository{ID: 801, FullName: "owner/repo", DefaultBranch: "main"}, nil
			}}
			selectionNext(t, f, reader)
			if !editApplied {
				t.Fatal("source callback did not apply the fence edit")
			}
			got := selectionRead(t, f, r.ID)
			if got.State != "held" || got.Reason != tc.reason || got.OperationID != "" {
				t.Fatalf("want hold reason %q and no child after the fence changed: %+v", tc.reason, got)
			}
			expected := 0
			if mode == "cancelled-operation" {
				expected = 1
			}
			if attemptCount(t, f.store, `SELECT count(*) FROM review_operations`) != expected {
				t.Fatal("retry created a child after its fence changed")
			}
		})
	}
}

func TestAutomaticCoordinatorIsolatesProjectState(t *testing.T) {
	for _, channel := range []string{"hosted", "cli"} {
		for _, fault := range []string{"configuration-type", "configuration-body-type", "policy", "policy-type", "scheduling", "scheduling-type", "pull-scheduling", "pull-scheduling-type", "front", "oversized-front", "oversized-basis", "retry-selection"} {
			t.Run(channel+"/"+fault, func(t *testing.T) {
				f := schedulingFixtureWithQueue(t, []int64{2})
				f.configure(t, otherAttemptProject, "test-capability", 0, false)
				for _, project := range []string{attemptProject, otherAttemptProject} {
					zero, on := int64(0), true
					if _, err := f.e.ConfigureScheduling(t.Context(), selectionScope(t, f, project, f.admin, "write"), core.NewID("enable"), SchedulingRequest{ExpectedRevision: &zero, AutomaticHosted: &on, AutomaticCLI: &on}); err != nil {
						t.Fatal(err)
					}
				}
				readers := map[string]TargetReader{"test-capability": &refreshTestReader{}}
				generate := f.e.generateAutomaticHosted
				if channel == "cli" {
					generate = f.e.generateAutomaticCLI
				}
				switch fault {
				case "configuration-type":
					admissionSQL(t, f, `UPDATE review_execution_config SET revision='malformed' WHERE project_id=?`, attemptProject)
				case "configuration-body-type":
					admissionSQL(t, f, `UPDATE review_execution_config SET body_json=CAST(body_json AS BLOB) WHERE project_id=?`, attemptProject)
				case "policy", "policy-type":
					if fault == "policy" {
						admissionSQL(t, f, `UPDATE review_policy_config SET body_json='not-json' WHERE project_id=?`, attemptProject)
					} else {
						admissionSQL(t, f, `UPDATE review_policy_config SET revision='malformed' WHERE project_id=?`, attemptProject)
					}
				case "scheduling":
					admissionSQL(t, f, `UPDATE review_scheduling SET updated_at='malformed' WHERE project_id=?`, attemptProject)
				case "scheduling-type":
					admissionSQL(t, f, `UPDATE review_scheduling SET revision='malformed' WHERE project_id=?`, attemptProject)
				case "pull-scheduling-type":
					admissionSQL(t, f, `INSERT INTO review_pull_scheduling VALUES(?,2,'malformed',0,'','actor',?)`, attemptProject, stamp())
				case "pull-scheduling":
					admissionSQL(t, f, `INSERT INTO review_pull_scheduling VALUES(?,2,1,0,'unexpected reason','actor',?)`, attemptProject, stamp())
				case "front", "oversized-front":
					body := "not-json"
					if fault == "oversized-front" {
						body = strings.Repeat(" ", maxFrontPrefixBytes+1)
					}
					admissionSQL(t, f, `INSERT INTO review_front_frames VALUES(?,?,801,1,?,'',0,'',?)`, attemptProject, channel, stamp(), body)
				case "oversized-basis":
					// The basis reads only these three columns; a private synthetic table
					// keeps this bound test independent of route creation workflows.
					admissionSQL(t, f, `ALTER TABLE review_finding_routes RENAME TO saved_finding_routes`)
					admissionSQL(t, f, `CREATE TABLE review_finding_routes(project_id TEXT,id TEXT,revision INTEGER,state TEXT,disposition TEXT,has_fix INTEGER,source_pull_number INTEGER,target_pull_number INTEGER)`)
					admissionSQL(t, f, `WITH RECURSIVE n(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM n WHERE x<10001) INSERT INTO review_finding_routes SELECT ?,printf('route-%d',x),1,'active','accepted',0,2,4 FROM n`, attemptProject)
				case "retry-selection":
					if before := attemptCount(t, f.store, `SELECT count(*) FROM review_automatic_selections WHERE project_id=?`, otherAttemptProject); before != 0 {
						t.Fatal("healthy project was selected before retry fixture", before)
					}
					if worked, err := generate(t.Context(), readers); err != nil || !worked {
						t.Fatal(worked, err)
					}
					selectionNext(t, f, &refreshTestReader{repository: func(context.Context, int64) (reviewprovider.Repository, error) {
						return reviewprovider.Repository{}, context.DeadlineExceeded
					}})
					r := schedulingLatest(t, f)
					if r.ProjectID != attemptProject || r.State != "held" || r.Channel != channel {
						t.Fatalf("retry fixture targeted another project or was not held: %+v", r)
					}
					if before := attemptCount(t, f.store, `SELECT count(*) FROM review_automatic_selections WHERE project_id=?`, otherAttemptProject); before != 0 {
						t.Fatal("healthy project already has an intent", before)
					}
					admissionSQL(t, f, `UPDATE review_selections SET updated_at='malformed' WHERE id=?`, r.ID)
					// Ensure the bad project is considered before the healthy one again.
					f.e.automaticCursor, f.e.automaticCLICursor = "", ""
				}
				worked, err := generate(t.Context(), readers)
				if err != nil || !worked {
					t.Fatal("project-local state stopped the healthy project", worked, err)
				}
				if got := attemptCount(t, f.store, `SELECT count(*) FROM review_automatic_selections a JOIN review_selections s ON s.id=a.selection_id WHERE a.project_id=? AND s.channel=?`, otherAttemptProject, channel); got != 1 {
					t.Fatal("healthy project not selected", got)
				}
				// A corrupt Hosted project must not prevent the independent CLI pass.
				if worked, err = f.e.coordinateAutomaticHosted(t.Context(), readers); err != nil || !worked {
					t.Fatal("project-local state stopped the other channel", worked, err)
				}
				otherChannel := "cli"
				if channel == "cli" {
					otherChannel = "hosted"
				}
				// Front frames and retry selections are channel-local. On the
				// unaffected channel either project can legitimately be selected.
				if fault == "front" || fault == "oversized-front" || fault == "retry-selection" {
					if got := attemptCount(t, f.store, `SELECT count(*) FROM review_automatic_selections a JOIN review_selections s ON s.id=a.selection_id WHERE s.channel=?`, otherChannel); got < 1 {
						t.Fatal("other channel was suppressed", got)
					}
					return
				}
				const otherProjectIntents = `SELECT count(*) FROM review_automatic_selections a JOIN review_selections s ON s.id=a.selection_id WHERE a.project_id=? AND s.channel=?`
				if got := attemptCount(t, f.store, otherProjectIntents, otherAttemptProject, otherChannel); got != 1 {
					t.Fatal("healthy project not selected on the other channel", got)
				}
				if got := attemptCount(t, f.store, otherProjectIntents, attemptProject, otherChannel); got != 0 {
					t.Fatal("project with shared invalid state selected on the other channel", got)
				}
			})
		}
	}
}

func TestAutomaticCoordinatorPreservesStorageFailuresAndCancellation(t *testing.T) {
	for _, fault := range []string{"front-table", "scheduling-table", "write-rollback", "cancelled", "cancelled-throttled"} {
		t.Run(fault, func(t *testing.T) {
			f := schedulingFixtureWithQueue(t, []int64{2})
			schedulingEnable(t, f, 0, true)
			switch fault {
			case "front-table":
				admissionSQL(t, f, `ALTER TABLE review_front_frames RENAME TO missing_front_frames`)
			case "scheduling-table":
				admissionSQL(t, f, `ALTER TABLE review_scheduling RENAME TO missing_scheduling`)
			case "write-rollback":
				admissionSQL(t, f, `CREATE TRIGGER fail_automatic_attribution BEFORE INSERT ON review_automatic_selections BEGIN SELECT RAISE(ABORT, 'synthetic attribution failure'); END`)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if strings.HasPrefix(fault, "cancelled") {
				cancel()
				if fault == "cancelled-throttled" {
					f.e.automaticNext = time.Now().Add(time.Minute)
				}
			}
			before := selectionCounts(t, f)
			worked, err := f.e.coordinateAutomaticHosted(ctx, map[string]TargetReader{"test-capability": &refreshTestReader{}})
			if err == nil || worked || automaticProjectRefused(err) {
				t.Fatal("storage/cancellation error was suppressed", worked, err)
			}
			if strings.HasPrefix(fault, "cancelled") && !errors.Is(err, context.Canceled) {
				t.Fatal("parent cancellation lost", err)
			}
			if before != selectionCounts(t, f) || attemptCount(t, f.store, `SELECT count(*) FROM review_automatic_selections`) != 0 {
				t.Fatal("failed transaction retained partial intent")
			}
		})
	}
	for _, err := range []error{core.Fail("storage_unavailable", "Shared storage failed", 503), core.Fail("storage_unavailable", "Shared storage failed", 500), core.Fail("overloaded", "Shared writer busy", 503), core.Fail("unrelated", "Unknown refusal", 403), context.Canceled, sql.ErrTxDone} {
		if automaticProjectRefused(err) {
			t.Fatal("public error code alone was classified project-local", err)
		}
	}
}

func TestAutomaticMalformedProjectDoesNotStopExplicitSelectionWorkers(t *testing.T) {
	f := schedulingFixtureWithQueue(t, []int64{2})
	f.configure(t, otherAttemptProject, "test-capability", 0, false)
	schedulingEnable(t, f, 0, true)
	admissionSQL(t, f, `UPDATE review_scheduling SET updated_at='malformed' WHERE project_id=?`, attemptProject)
	raw, err := f.e.EnqueueRun(t.Context(), selectionScope(t, f, otherAttemptProject, f.admin, "write"), "healthy-explicit", RunRequest{Channel: "cli"})
	if err != nil {
		t.Fatal(err)
	}
	var receipt Receipt
	if err = json.Unmarshal(raw, &receipt); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	reader := &refreshTestReader{pull: func(_ context.Context, _ string, number int64) (reviewprovider.Pull, error) {
		return reviewprovider.Pull{Number: number, RepositoryID: 802, State: "open", HeadSHA: strings.Repeat("a", 40), BaseSHA: strings.Repeat("b", 40), BaseRef: "main", ChangedFiles: 1}, nil
	}}
	done, err := f.e.StartReviewRuns(ctx, map[string]TargetReader{"test-capability": reader})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Error("selection workers failed", err)
		}
	}()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		var state string
		if err := f.store.DB().QueryRow(`SELECT state FROM review_selections WHERE id=?`, receipt.ID).Scan(&state); err != nil {
			t.Fatal(err)
		}
		if state == "selected" {
			return
		}
		if state == "held" || state == "empty" {
			t.Fatal("healthy explicit request not selected", state)
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("healthy explicit selection did not finish")
}

func TestAutomaticSupervisorIsolatesSchedulingRefusals(t *testing.T) {
	for _, channel := range []string{"hosted", "cli"} {
		for _, fault := range []string{"automatic", "automatic-revision", "pull", "pending-prefix"} {
			t.Run(channel+"/"+fault, func(t *testing.T) {
				f := schedulingFixtureWithQueue(t, []int64{2, 4})
				f.configure(t, otherAttemptProject, "other-account", 0, false)
				var bad string
				if fault == "automatic" || fault == "automatic-revision" {
					if channel == "hosted" {
						schedulingEnable(t, f, 0, true)
						schedulingGenerate(t, f, true)
					} else {
						schedulingCLIEnable(t, f, 0, true)
						schedulingCLIGenerate(t, f, true)
					}
					selectionNext(t, f, &refreshTestReader{})
					bad = schedulingLatest(t, f).OperationID
					if fault == "automatic-revision" {
						admissionSQL(t, f, `UPDATE review_automatic_selections SET scheduling_revision='malformed' WHERE project_id=?`, attemptProject)
					} else {
						admissionSQL(t, f, `UPDATE review_scheduling SET updated_at='malformed' WHERE project_id=?`, attemptProject)
					}
				} else {
					bad = f.enqueue(t, attemptProject, "bad", channel, 2, 1).ID
					if fault == "pending-prefix" {
						f.enqueue(t, attemptProject, "bad-later", channel, 4, 1)
					}
					admissionSQL(t, f, `INSERT INTO review_pull_scheduling VALUES(?,2,1,0,'invalid unpaused reason','actor',?)`, attemptProject, stamp())
				}
				healthy := f.enqueue(t, otherAttemptProject, "healthy", channel, 2, 1)
				driver := &controlledDriver{prepare: func(_ context.Context, o Operation, _ Configuration, _ Attempt) (Preparation, error) {
					if o.ID != healthy.ID {
						t.Error("wrong candidate reached provider", o.ID)
					}
					return Preparation{}, sourceHold("synthetic_stop")
				}}
				if err := f.e.processNext(t.Context(), map[string]Driver{"test-capability": driver, "other-account": driver}); err != nil {
					t.Fatal("local scheduling refusal stopped supervisor", err)
				}
				if driver.prepares.Load() != 1 || driver.calls.Load() != 0 {
					t.Fatal("healthy candidate not reached", driver.prepares.Load())
				}
				if got := cliWaitRead(t, f, bad); got.State != "queued" || got.AttemptID != "" {
					t.Fatal("corrupt candidate changed", got)
				}
				if attemptCount(t, f.store, `SELECT count(*) FROM review_execution_attempts WHERE project_id=?`, attemptProject) != 0 {
					t.Fatal("corrupt project reserved attempt")
				}
			})
		}
	}
}

func TestAutomaticSelectionSettlementRefusalIsAtomicAndLocal(t *testing.T) {
	for _, fault := range []string{"basis-cap", "front-after-child", "sql-after-child", "hold-write"} {
		t.Run(fault, func(t *testing.T) {
			f := schedulingFixtureWithQueue(t, []int64{2})
			schedulingEnable(t, f, 0, true)
			schedulingGenerate(t, f, true)
			r := schedulingLatest(t, f)
			admissionSQL(t, f, `UPDATE review_selections SET state='selecting',revision=2 WHERE id=?`, r.ID)
			r = selectionRead(t, f, r.ID)
			var c Configuration
			if err := f.store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
				var err error
				c, _, err = readConfiguration(ctx, tx, r.ProjectID)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			choice, err := f.e.chooseRun(t.Context(), r, 801, c, &refreshTestReader{})
			if err != nil || choice.state != "selected" {
				t.Fatal("invalid selected fixture", choice, err)
			}
			if fault == "basis-cap" {
				admissionSQL(t, f, `ALTER TABLE review_finding_routes RENAME TO saved_finding_routes`)
				admissionSQL(t, f, `CREATE TABLE review_finding_routes(project_id TEXT,id TEXT,revision INTEGER,state TEXT,disposition TEXT,has_fix INTEGER,source_pull_number INTEGER,target_pull_number INTEGER)`)
				admissionSQL(t, f, `WITH RECURSIVE n(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM n WHERE x<10001) INSERT INTO review_finding_routes SELECT ?,printf('route-%d',x),1,'active','accepted',0,2,4 FROM n`, attemptProject)
			} else {
				if fault == "sql-after-child" {
					admissionSQL(t, f, `CREATE TRIGGER fail_basis BEFORE UPDATE ON review_automatic_selections BEGIN SELECT RAISE(ABORT,'synthetic settlement write failure'); END`)
				} else {
					admissionSQL(t, f, `CREATE TRIGGER corrupt_basis AFTER INSERT ON review_operations BEGIN UPDATE review_front_frames SET prefix_json='not-json' WHERE project_id=NEW.project_id; END`)
					if fault == "hold-write" {
						admissionSQL(t, f, `CREATE TRIGGER fail_local_hold BEFORE UPDATE ON review_selections WHEN NEW.reason='automatic_scheduling_unavailable' BEGIN SELECT RAISE(ABORT,'synthetic local hold failure'); END`)
					}
				}
			}
			attribution := snapshotTable(t, f, "review_automatic_selections")
			frames := snapshotTable(t, f, "review_front_frames")
			timeout := 3 * time.Second
			if fault == "basis-cap" {
				// Reading the deliberately oversized basis is slower under the race detector.
				timeout = 10 * time.Second
			}
			ctx, cancel := context.WithTimeout(t.Context(), timeout)
			defer cancel()
			_, err = f.e.finishRunChoice(ctx, r, 801, nil, choice)
			fatal := fault == "sql-after-child" || fault == "hold-write"
			if fatal {
				var wrapped *core.Error
				if errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil ||
					!errors.As(err, &wrapped) || wrapped.Code != "storage_unavailable" || wrapped.Status != 500 || automaticProjectRefused(err) {
					t.Fatal("expected normalized injected storage failure, not a retry timeout", err)
				}
			} else if err != nil {
				t.Fatal("local basis refusal escaped or retried", err)
			}
			got := selectionRead(t, f, r.ID)
			if fatal {
				if got.State != "selecting" || got.Revision != 2 {
					t.Fatal("failed transaction changed selection", got)
				}
			} else if got.State != "held" || got.Reason != "automatic_scheduling_unavailable" || got.Revision != 3 || got.OperationID != "" {
				t.Fatal("local hold not retained", got)
			}
			if attribution != snapshotTable(t, f, "review_automatic_selections") || frames != snapshotTable(t, f, "review_front_frames") || attemptCount(t, f.store, `SELECT count(*) FROM review_operations`) != 0 || attemptCount(t, f.store, `SELECT count(*) FROM review_execution_reservations`) != 0 {
				t.Fatal("settlement failure retained partial child, frame or basis")
			}
			if fatal {
				return
			}
			if fault == "basis-cap" {
				admissionSQL(t, f, `DELETE FROM review_finding_routes`)
			} else {
				admissionSQL(t, f, `DROP TRIGGER corrupt_basis`)
			}
			restarted, err := New(f.store, attemptCapabilities)
			if err != nil {
				t.Fatal(err)
			}
			f.e = restarted
			if err = f.e.RecoverReviewRuns(t.Context()); err != nil {
				t.Fatal(err)
			}
			schedulingGenerate(t, f, false)
			if got := selectionRead(t, f, r.ID); got.State != "held" || got.Reason != "automatic_scheduling_unavailable" {
				t.Fatal("restart reopened refusal", got)
			}
			// The same worker can still select an independent explicit channel.
			healthy, _ := selectionEnqueue(t, f, "healthy-cli", "cli", nil)
			selectionNext(t, f, &refreshTestReader{})
			if got := selectionRead(t, f, healthy.ID); got.State != "selected" {
				t.Fatal("healthy channel did not progress", got)
			}
		})
	}
}

func TestAutomaticSelectionRetryNeverRetriesTypedRefusal(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 250*time.Millisecond)
	defer cancel()
	calls := 0
	refusal := automaticProjectStateFailure("overloaded", "Retained basis limit", 503)
	err := retryRunSelectionLocal(ctx, func() error { calls++; return refusal })
	if err != refusal || calls != 1 {
		t.Fatal("deterministic refusal entered transient retry", calls, err)
	}
}

func TestSelectionLocalRefusalKeepsExplicitAttribution(t *testing.T) {
	for _, automatic := range []bool{false, true} {
		name := "explicit"
		if automatic {
			name = "automatic"
		}
		t.Run(name, func(t *testing.T) {
			f := schedulingFixtureWithQueue(t, []int64{2})
			var r Run
			if automatic {
				schedulingEnable(t, f, 0, true)
				schedulingGenerate(t, f, true)
				r = schedulingLatest(t, f)
			} else {
				receipt, _ := selectionEnqueue(t, f, "explicit-attribution", "hosted", nil)
				r = selectionRead(t, f, receipt.ID)
			}
			admissionSQL(t, f, `UPDATE review_selections SET state='selecting',revision=2 WHERE id=?`, r.ID)
			r = selectionRead(t, f, r.ID)
			admissionSQL(t, f, `UPDATE review_execution_config SET body_json='not-json' WHERE project_id=?`, r.ProjectID)
			before := snapshotTable(t, f, "review_selections")
			frames := snapshotTable(t, f, "review_front_frames")
			_, err := f.e.finishRunChoice(t.Context(), r, 801, nil, runChoice{state: "held", reason: "source_fetch_timeout", sourceReason: "source_fetch_timeout"})
			if automatic {
				if err != nil {
					t.Fatal("automatic refusal escaped", err)
				}
				var state, reason string
				if err := f.store.DB().QueryRow(`SELECT state,reason FROM review_selections WHERE id=?`, r.ID).Scan(&state, &reason); err != nil || state != "held" || reason != "automatic_scheduling_unavailable" {
					t.Fatal("automatic hold missing", state, reason, err)
				}
			} else if !automaticProjectRefused(err) || before != snapshotTable(t, f, "review_selections") {
				t.Fatal("explicit request became an automatic hold instead of preserving its error path", err)
			}
			if frames != snapshotTable(t, f, "review_front_frames") || attemptCount(t, f.store, `SELECT count(*) FROM review_operations`) != 0 {
				t.Fatal("refusal retained source or child writes")
			}
		})
	}
}

func TestAutomaticParentReadersIsolateRetainedCorruption(t *testing.T) {
	for _, channel := range []string{"hosted", "cli"} {
		for _, fault := range []string{"proof", "round-body", "round-type", "route", "adoption"} {
			t.Run(channel+"/"+fault, func(t *testing.T) {
				f := schedulingFixtureWithQueue(t, []int64{2})
				f.configure(t, otherAttemptProject, "test-capability", 0, false)
				now, sha := stamp(), strings.Repeat("a", 40)
				prefix := []frontPull{{Number: 2, State: "open", HeadSHA: sha, BaseSHA: sha, BaseRef: "four", ParentPullNumber: 4, ParentSHA: sha, ObservedAt: now}, {Number: 4, State: "open", HeadSHA: sha, BaseSHA: sha, BaseRef: "main", ObservedAt: now}}
				raw, err := json.Marshal(prefix)
				if err != nil {
					t.Fatal(err)
				}
				admissionSQL(t, f, `INSERT INTO review_front_frames VALUES(?,?,801,1,?,?,1,'',?)`, attemptProject, channel, now, now, string(raw))
				switch fault {
				case "proof":
					// Isolate the bounded proof reader from unrelated evidence construction.
					admissionSQL(t, f, `ALTER TABLE review_comparison_proofs RENAME TO saved_comparison_proofs`)
					admissionSQL(t, f, `CREATE TABLE review_comparison_proofs(project_id TEXT,pull_number INTEGER,channel TEXT,state TEXT,repository_id INTEGER)`)
					admissionSQL(t, f, `INSERT INTO review_comparison_proofs VALUES(?,4,?,'dirty',801)`, attemptProject, channel)
				case "round-body", "round-type":
					roundGrant(t, f, 4, channel, 0, 1, 2, "parent-grant")
					if fault == "round-body" {
						admissionSQL(t, f, `UPDATE review_round_changes SET body_json='not-json' WHERE project_id=?`, attemptProject)
					} else {
						admissionSQL(t, f, `UPDATE review_round_controls SET updated_at=123 WHERE project_id=?`, attemptProject)
					}
				case "adoption":
					integrationImportHold(t, f, 4)
					admissionSQL(t, f, `DROP TRIGGER review_adoption_originals_immutable`)
					admissionSQL(t, f, `UPDATE review_adoption_obligations SET original_json='not-json' WHERE project_id=?`, attemptProject)
				case "route":
					admissionSQL(t, f, `INSERT INTO review_route_policy_invalidations VALUES(?,4,'broken-route')`, attemptProject)
				}
				err = f.store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
					_, err := automaticDependenciesChannel(ctx, tx, attemptProject, 2, channel)
					return err
				})
				if !automaticProjectRefused(err) {
					t.Fatal("retained corruption not classified", err)
				}
				for _, project := range []string{attemptProject, otherAttemptProject} {
					zero := int64(0)
					hosted, cli := channel == "hosted", channel == "cli"
					if _, err = f.e.ConfigureScheduling(t.Context(), selectionScope(t, f, project, f.admin, "write"), core.NewID("enable"), SchedulingRequest{ExpectedRevision: &zero, AutomaticHosted: &hosted, AutomaticCLI: &cli}); err != nil {
						t.Fatal(err)
					}
				}
				generate := f.e.generateAutomaticHosted
				if channel == "cli" {
					generate = f.e.generateAutomaticCLI
				}
				worked, err := generate(t.Context(), map[string]TargetReader{"test-capability": &refreshTestReader{}})
				if err != nil || !worked {
					t.Fatal("corruption stopped healthy project", worked, err)
				}
				if n := attemptCount(t, f.store, `SELECT count(*) FROM review_automatic_selections WHERE project_id=?`, otherAttemptProject); n != 1 {
					t.Fatal("healthy project not selected", n)
				}
			})
		}
	}
}

func TestAutomaticSharedReadersPreserveSQLFailures(t *testing.T) {
	for _, table := range []string{"review_policy_config", "review_comparison_proofs", "review_round_controls", "review_route_policy_invalidations", "review_adoption_obligations"} {
		t.Run(table, func(t *testing.T) {
			f := schedulingFixtureWithQueue(t, []int64{2})
			admissionSQL(t, f, `ALTER TABLE `+table+` RENAME TO unavailable_retained_table`)
			err := f.store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
				var err error
				switch table {
				case "review_policy_config":
					_, err = readPolicy(ctx, tx, attemptProject)
				case "review_comparison_proofs":
					_, err = channelProgress(ctx, tx, attemptProject, 801, 4, "hosted")
				case "review_round_controls":
					_, err = readRoundRecord(ctx, tx, attemptProject, 4, "hosted")
				case "review_route_policy_invalidations":
					_, err = pendingIncomingRoutes(ctx, tx, attemptProject, 4)
				case "review_adoption_obligations":
					_, err = sourceObligationCount(ctx, tx, attemptProject, 4)
				}
				return err
			})
			if err == nil || automaticProjectRefused(err) {
				t.Fatal("SQL failure hidden as project-local refusal", err)
			}
		})
	}
}

func TestSelectionWorkerIsolatesRetainedRefusalsAtEveryStage(t *testing.T) {
	for _, channel := range []string{"hosted", "cli"} {
		for _, automatic := range []bool{false, true} {
			for _, stage := range []string{"claim", "retained-revision", "choose", "finish"} {
				if stage == "retained-revision" && !automatic {
					continue // This attribution exists only for automatic requests.
				}
				name := channel + "/explicit/" + stage
				if automatic {
					name = channel + "/automatic/" + stage
				}
				t.Run(name, func(t *testing.T) {
					f := schedulingFixtureWithQueue(t, []int64{2})
					f.configure(t, otherAttemptProject, "other-account", 0, false)
					var bad Run
					if automatic {
						if channel == "hosted" {
							schedulingEnable(t, f, 0, true)
							schedulingGenerate(t, f, true)
						} else {
							schedulingCLIEnable(t, f, 0, true)
							schedulingCLIGenerate(t, f, true)
						}
						bad = schedulingLatest(t, f)
					} else {
						r, _ := selectionEnqueue(t, f, "bad", channel, nil)
						bad = selectionRead(t, f, r.ID)
					}
					switch stage {
					case "retained-revision":
						admissionSQL(t, f, `UPDATE review_automatic_selections SET scheduling_revision='malformed' WHERE project_id=?`, attemptProject)
					case "claim":
						if automatic {
							admissionSQL(t, f, `UPDATE review_scheduling SET updated_at='malformed' WHERE project_id=?`, attemptProject)
						} else {
							admissionSQL(t, f, `UPDATE review_policy_config SET body_json='not-json' WHERE project_id=?`, attemptProject)
						}
					case "choose":
						admissionSQL(t, f, `INSERT INTO review_pull_scheduling VALUES(?,2,1,0,'invalid unpaused reason','actor',?)`, attemptProject, stamp())
					case "finish":
						admissionSQL(t, f, `CREATE TRIGGER corrupt_selection_finish AFTER INSERT ON review_front_frames BEGIN INSERT INTO review_pull_scheduling VALUES(NEW.project_id,2,1,0,'invalid unpaused reason','actor',NEW.checked_at); END`)
					}
					beforeFrames := snapshotTable(t, f, "review_front_frames")
					worked, err := f.e.runNext(t.Context(), map[string]TargetReader{"test-capability": &refreshTestReader{}})
					if err != nil || !worked {
						t.Fatal("local failure stopped worker", worked, err)
					}
					got := selectionRead(t, f, bad.ID)
					reason := "local_read_unavailable"
					if automatic {
						reason = "automatic_scheduling_unavailable"
					}
					if got.State != "held" || got.Reason != reason || got.OperationID != "" {
						t.Fatal("incorrect refusal attribution", got)
					}
					if beforeFrames != snapshotTable(t, f, "review_front_frames") || attemptCount(t, f.store, `SELECT count(*) FROM review_operations`) != 0 {
						t.Fatal("partial source or child retained")
					}
					if stage == "finish" {
						admissionSQL(t, f, `DROP TRIGGER corrupt_selection_finish`)
					}
					raw, err := f.e.EnqueueRun(t.Context(), selectionScope(t, f, otherAttemptProject, f.admin, "write"), "healthy", RunRequest{Channel: channel})
					if err != nil {
						t.Fatal(err)
					}
					var healthy Receipt
					if err = json.Unmarshal(raw, &healthy); err != nil {
						t.Fatal(err)
					}
					readers := map[string]TargetReader{"test-capability": &refreshTestReader{}, "other-account": &refreshTestReader{pull: func(_ context.Context, _ string, n int64) (reviewprovider.Pull, error) {
						return reviewprovider.Pull{Number: n, RepositoryID: 802, State: "open", HeadSHA: strings.Repeat("a", 40), BaseSHA: strings.Repeat("b", 40), BaseRef: "main", ChangedFiles: 1}, nil
					}}}
					if worked, err = f.e.runNext(t.Context(), readers); err != nil || !worked {
						t.Fatal("healthy project stopped", worked, err)
					}
					var state string
					if err = f.store.DB().QueryRow(`SELECT state FROM review_selections WHERE id=?`, healthy.ID).Scan(&state); err != nil || state != "selected" {
						t.Fatal("healthy project not selected", state, err)
					}
					if err = f.e.RecoverReviewRuns(t.Context()); err != nil {
						t.Fatal(err)
					}
					if got = selectionRead(t, f, bad.ID); got.State != "held" {
						t.Fatal("restart reopened poison selection", got)
					}
				})
			}
		}
	}
}

func TestSelectionWorkerLocalHoldPreservesPersistenceFailuresAndRaces(t *testing.T) {
	for _, fault := range []string{"hold-write", "concurrent-transition", "canceled"} {
		t.Run(fault, func(t *testing.T) {
			f := schedulingFixtureWithQueue(t, []int64{2})
			receipt, _ := selectionEnqueue(t, f, "local-hold", "cli", nil)
			r := selectionRead(t, f, receipt.ID)
			switch fault {
			case "hold-write":
				admissionSQL(t, f, `CREATE TRIGGER fail_local_hold BEFORE UPDATE ON review_selections WHEN NEW.reason='local_read_unavailable' BEGIN SELECT RAISE(ABORT,'synthetic persistence failure'); END`)
			case "concurrent-transition":
				admissionSQL(t, f, `UPDATE review_selections SET state='held',reason='configuration_changed',revision=revision+1 WHERE id=?`, r.ID)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if fault == "canceled" {
				cancel()
			}
			before := snapshotTable(t, f, "review_selections")
			worked, err := f.e.holdRunLocalRefusal(ctx, r)
			if worked {
				t.Fatal("failed or stale hold reported progress")
			}
			if fault == "concurrent-transition" {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil || automaticProjectRefused(err) {
				t.Fatal("real failure hidden", err)
			}
			if before != snapshotTable(t, f, "review_selections") {
				t.Fatal("failed or stale hold changed selection")
			}
		})
	}
}

func TestStartupIsolatesDamagedFrontCacheButSnapshotsRejectIt(t *testing.T) {
	for _, fault := range []string{"json", "oversized", "timestamp", "type"} {
		t.Run(fault, func(t *testing.T) {
			f := schedulingFixtureWithQueue(t, []int64{2})
			f.configure(t, otherAttemptProject, "test-capability", 0, false)
			for _, project := range []string{attemptProject, otherAttemptProject} {
				zero := int64(0)
				on := true
				if _, err := f.e.ConfigureScheduling(t.Context(), selectionScope(t, f, project, f.admin, "write"), core.NewID("enable"), SchedulingRequest{ExpectedRevision: &zero, AutomaticHosted: &on, AutomaticCLI: &on}); err != nil {
					t.Fatal(err)
				}
			}
			now := stamp()
			admissionSQL(t, f, `INSERT INTO review_front_frames VALUES(?,'hosted',801,1,?,'',0,'','[]')`, attemptProject, now)
			switch fault {
			case "json":
				admissionSQL(t, f, `UPDATE review_front_frames SET prefix_json='not-json'`)
			case "oversized":
				// Whitespace around an array is valid JSON. Exercise only
				// the physical bound here: full snapshot validation also
				// requires canonical JSON and would reject either padded row.
				bounded := strings.Repeat(" ", maxFrontPrefixBytes-2) + "[]"
				admissionSQL(t, f, `UPDATE review_front_frames SET prefix_json=?`, bounded)
				if err := f.e.readAdmission(t.Context(), func(ctx context.Context, tx *sql.Tx) error { return validateFrontPhysical(ctx, tx) }); err != nil {
					t.Fatalf("physical front prefix at limit was refused: %v", err)
				}
				admissionSQL(t, f, `UPDATE review_front_frames SET prefix_json=?`, " "+bounded)
				if err := f.e.readAdmission(t.Context(), func(ctx context.Context, tx *sql.Tx) error { return validateFrontPhysical(ctx, tx) }); err == nil {
					t.Fatal("physical front prefix exceeded its size limit")
				}
			case "timestamp":
				admissionSQL(t, f, `UPDATE review_front_frames SET checked_at='not-time'`)
			case "type":
				admissionSQL(t, f, `UPDATE review_front_frames SET repository_id='bad'`)
			}
			before := snapshotTable(t, f, "review_front_frames")
			if err := EnsureSchema(t.Context(), f.store); err != nil {
				t.Fatal("one cache row blocked startup", err)
			}
			if before != snapshotTable(t, f, "review_front_frames") {
				t.Fatal("startup rewrote retained cache")
			}
			err := f.store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error { return ValidateFrontSnapshot(ctx, tx) })
			if err == nil {
				t.Fatal("backup validation accepted damaged cache")
			}
			worked, err := f.e.generateAutomaticHosted(t.Context(), map[string]TargetReader{"test-capability": &refreshTestReader{}})
			if err != nil || !worked {
				t.Fatal("healthy project blocked after restart", worked, err)
			}
			if n := attemptCount(t, f.store, `SELECT count(*) FROM review_automatic_selections WHERE project_id=?`, otherAttemptProject); n != 1 {
				t.Fatal("healthy project not selected", n)
			}
		})
	}
}

func TestStartupStillRejectsSharedFrontSchemaDamage(t *testing.T) {
	f := schedulingFixtureWithQueue(t, []int64{2})
	admissionSQL(t, f, `CREATE INDEX unexpected_front_index ON review_front_frames(repository_id)`)
	if err := EnsureFrontSchema(t.Context(), f.store); err == nil {
		t.Fatal("shared physical schema damage accepted")
	}
}

func TestDamagedPendingSelectionQuarantinesWithoutStoppingOtherProjects(t *testing.T) {
	for _, state := range []string{"queued", "selecting"} {
		for _, fault := range []string{"time", "revision-type", "revision-limit", "fingerprint-type", "write-failure"} {
			t.Run(state+"/"+fault, func(t *testing.T) {
				f := schedulingFixtureWithQueue(t, []int64{2})
				f.configure(t, otherAttemptProject, "other-account", 0, false)
				bad, _ := selectionEnqueue(t, f, "damaged", "cli", nil)
				admissionSQL(t, f, `UPDATE review_selections SET state=? WHERE id=?`, state, bad.ID)
				switch fault {
				case "revision-type":
					admissionSQL(t, f, `UPDATE review_selections SET revision='broken' WHERE id=?`, bad.ID)
				case "revision-limit":
					admissionSQL(t, f, `UPDATE review_selections SET revision=9223372036854775807 WHERE id=?`, bad.ID)
				case "fingerprint-type":
					admissionSQL(t, f, `UPDATE review_selections SET capability_fingerprint=CAST(capability_fingerprint AS BLOB) WHERE id=?`, bad.ID)
				default:
					admissionSQL(t, f, `UPDATE review_selections SET updated_at='broken' WHERE id=?`, bad.ID)
				}
				if fault == "write-failure" {
					admissionSQL(t, f, `CREATE TRIGGER refuse_quarantine BEFORE UPDATE ON review_selections WHEN NEW.state='held' BEGIN SELECT RAISE(ABORT,'synthetic failure'); END`)
				}
				before := snapshotTable(t, f, "review_selections")
				var err error
				if state == "selecting" {
					err = f.e.RecoverReviewRuns(t.Context())
				} else {
					_, err = f.e.runNext(t.Context(), map[string]TargetReader{"test-capability": &refreshTestReader{}})
				}
				if fault == "write-failure" {
					if err == nil || automaticProjectRefused(err) || before != snapshotTable(t, f, "review_selections") {
						t.Fatal("persistence failure suppressed or partially committed", err)
					}
					return
				}
				if err != nil {
					t.Fatal("damaged row stopped workers", err)
				}
				var got, reason string
				if err = f.store.DB().QueryRow(`SELECT state,reason FROM review_selections WHERE id=?`, bad.ID).Scan(&got, &reason); err != nil || got != "held" || reason != "local_read_unavailable" {
					t.Fatal(got, reason, err)
				}
				if attemptCount(t, f.store, `SELECT count(*) FROM review_operations`) != 0 {
					t.Fatal("damaged row created child")
				}
				if err = f.e.RecoverReviewRuns(t.Context()); err != nil {
					t.Fatal("restart failed", err)
				}
				raw, err := f.e.EnqueueRun(t.Context(), selectionScope(t, f, otherAttemptProject, f.admin, "write"), "healthy", RunRequest{Channel: "cli"})
				if err != nil {
					t.Fatal(err)
				}
				var receipt Receipt
				json.Unmarshal(raw, &receipt)
				reader := &refreshTestReader{pull: func(_ context.Context, _ string, n int64) (reviewprovider.Pull, error) {
					return reviewprovider.Pull{Number: n, RepositoryID: 802, State: "open", HeadSHA: strings.Repeat("a", 40), BaseSHA: strings.Repeat("b", 40), BaseRef: "main", ChangedFiles: 1}, nil
				}}
				if worked, err := f.e.runNext(t.Context(), map[string]TargetReader{"other-account": reader}); err != nil || !worked {
					t.Fatal("healthy request blocked", worked, err)
				}
				if err = f.store.DB().QueryRow(`SELECT state FROM review_selections WHERE id=?`, receipt.ID).Scan(&got); err != nil || got != "selected" {
					t.Fatal("healthy request not selected", got, err)
				}
			})
		}
	}
}

// These digests were captured from the previous per-pull reader. Reusing a
// transaction's shared reads must not rearm existing automatic selections.
func TestSchedulingPlanningDigestCompatibility(t *testing.T) {
	f := schedulingFixture(t)
	schedulingEnable(t, f, 0, true)
	golden := map[string]string{
		"hosted": "6fb77710b10a99e847fcc73888722a511b59d9e66bc6973a295f34df6a5251ab",
		"cli":    "652c41394ef250db0e52f95df26f1b8e2badb766d25273f184e4e81a41d0dcf1",
	}
	check := func(changed bool) {
		t.Helper()
		err := f.e.readAdmission(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
			for _, channel := range []string{"hosted", "cli"} {
				shared, err := readAutomaticBasis(ctx, tx, attemptProject, channel)
				if err != nil {
					return err
				}
				for _, pull := range []int64{2, 4} {
					got, err := automaticPullBasisWithRead(ctx, tx, attemptProject, pull, channel, shared)
					if err != nil {
						return err
					}
					if (got != golden[channel]) != (changed && channel == "hosted") {
						t.Fatalf("digest compatibility/freshness: %s %d %s changed=%v", channel, pull, got, changed)
					}
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	check(false)
	// A later transaction must refresh shared control facts, not reuse a cache
	// from the prior planning pass, even for an unchanged PR queue.
	schedulingEnable(t, f, 1, true)
	check(true)
}

func TestSchedulingRefusedAuthorizerDoesNotSettleReplacementBasis(t *testing.T) {
	for _, channel := range []string{"hosted", "cli"} {
		t.Run(channel, func(t *testing.T) {
			f := schedulingFixtureWithQueue(t, []int64{2})
			if channel == "hosted" {
				schedulingEnable(t, f, 0, true)
				schedulingGenerate(t, f, true)
			} else {
				schedulingCLIEnable(t, f, 0, true)
				schedulingCLIGenerate(t, f, true)
			}
			original := schedulingLatest(t, f)
			reader := &refreshTestReader{}
			reader.repository = func(context.Context, int64) (reviewprovider.Repository, error) {
				admissionSQL(t, f, `INSERT INTO workers VALUES(?,'replacement-worker','Replacement manager')`, attemptProject)
				continuityConfigure(t, f, 1, true, true)
				return reviewprovider.Repository{ID: 801, FullName: "owner/repo", DefaultBranch: "main"}, nil
			}
			selectionNext(t, f, reader)
			got := selectionRead(t, f, original.ID)
			if got.State != "held" || got.Reason != "automation_authorization_changed" || got.OperationID != "" {
				t.Fatal("changed authorizer was not refused", got)
			}
			var settled string
			if err := f.store.DB().QueryRow(`SELECT settled_basis_sha256 FROM review_automatic_selections WHERE selection_id=?`, original.ID).Scan(&settled); err != nil || settled != "" {
				t.Fatal("refused intent settled replacement authorization", settled, err)
			}
			if channel == "hosted" {
				schedulingGenerate(t, f, true)
			} else {
				schedulingCLIGenerate(t, f, true)
			}
			next := schedulingLatest(t, f)
			if next.ID == original.ID || next.WorkerID != "replacement-worker" {
				t.Fatal("replacement manager could not select new intent", next)
			}
		})
	}
}
