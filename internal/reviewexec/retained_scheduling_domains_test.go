package reviewexec

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/benhook1013/FireController/internal/core"
	"strings"
	"testing"
	"time"
)

func TestRetainedSchedulingDomains(t *testing.T) {
	for _, v := range []string{"1", "2"} {
		t.Run(v, func(t *testing.T) {
			f := newAttemptFixture(t)
			ctx := t.Context()
			if v == "1" {
				if err := f.store.BackgroundWrite(ctx, func(ctx context.Context, tx *sql.Tx) error {
					if _, err := tx.ExecContext(ctx, "ALTER TABLE review_scheduling DROP COLUMN automatic_cli"); err != nil {
						return err
					}
					_, err := tx.ExecContext(ctx, "UPDATE metadata SET value='1' WHERE key='schema:review_scheduling'")
					return err
				}); err != nil {
					t.Fatal(err)
				}
			} else if err := EnsureSchedulingSchema(ctx, f.store); err != nil {
				t.Fatal(err)
			}
			if err := f.store.EnsureSchema(ctx, "review_selection_decision_history", DecisionHistorySchemaStatements()); err != nil {
				t.Fatal(err)
			}
			if err := hostedContinuationSchema(ctx, f.store); err != nil {
				t.Fatal(err)
			}
			d := SelectionDecision{Phase: "automatic_plan", Outcome: "unavailable", Candidates: []SelectionCandidateDecision{}}
			body, err := json.Marshal(d)
			if err != nil {
				t.Fatal(err)
			}
			hash := sha256.Sum256(body)
			now := time.Date(2026, 11, 1, 3, 5, 0, 0, time.UTC).Format(time.RFC3339Nano)
			err = f.store.BackgroundWrite(ctx, func(ctx context.Context, tx *sql.Tx) error {
				var project string
				if err := tx.QueryRowContext(ctx, "SELECT id FROM projects ORDER BY id LIMIT 1").Scan(&project); err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, `INSERT INTO review_scheduling(project_id,revision,automatic_hosted,actor_id,worker_id,credential_id,updated_at) VALUES(?,1,0,'actor','','',?)`, project, now); err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, `INSERT INTO events(project_id,event_type,resource_id,revision,actor_id,payload_json,created_at)
					VALUES(?1,'review.scheduling_updated',?1,1,'actor','{"automatic_hosted":false}',?2)`, project, now); err != nil {
					return err
				}

				if _, err := tx.ExecContext(ctx, `INSERT INTO review_selection_decision_history(project_id,channel,phase,fingerprint,body,first_seen_at,last_seen_at,occurrences) VALUES(?,?,?,?,?,?,?,1)`, project, "hosted", d.Phase, hex.EncodeToString(hash[:]), string(body), now, now); err != nil {
					return err
				}
				if err := ValidateSchedulingSnapshot(ctx, tx); err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, `DELETE FROM events WHERE project_id=? AND event_type='review.scheduling_updated'`, project); err != nil {
					return err
				}
				if err := ValidateSchedulingSnapshot(ctx, tx); err == nil {
					t.Fatal("snapshot admitted scheduling without its exact audit")
				}

				if err := ValidateDecisionHistorySnapshot(ctx, tx); err != nil {
					return err
				}
				return ValidateHostedContinuationsSnapshot(ctx, tx)
			})
			if err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestRetainedHostedContinuationSnapshotChecksLegacyReleaseTime(t *testing.T) {
	f, a, observation := hostedObservationFixture(t)
	ctx := t.Context()
	if _, err := f.e.RecordHostedObservation(ctx, a.ProjectID, a.ID, observation); err != nil {
		t.Fatal(err)
	}
	var err error
	a, err = f.e.Advance(ctx, a.ProjectID, a.ID, a.Revision, "active", "trigger_recorded", "101")
	if err != nil {
		t.Fatal(err)
	}
	a, err = f.e.Advance(ctx, a.ProjectID, a.ID, a.Revision, "uncertain", "hosted_finished_inventory_unproven", "")
	if err != nil {
		t.Fatal(err)
	}
	a, err = f.e.Advance(ctx, a.ProjectID, a.ID, a.Revision, "failed", HostedFinishedIncompleteReason, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.store.BackgroundWrite(ctx, func(ctx context.Context, tx *sql.Tx) error {
		o, err := readOperationBase(ctx, tx, a.ProjectID, a.OperationID)
		if err != nil {
			return err
		}
		c := hostedContinuation{Root: a.ID, Project: o.ProjectID, Operation: o.ID, Capture: observation.CaptureSHA256,
			AnchorJSON: encoded(*a.Anchor), Revision: a.Revision, Scheduling: 1, Configuration: o.ConfigurationRevision, Policy: o.PolicyRevision}
		var releasedAt string
		if err := tx.QueryRowContext(ctx, `SELECT created_at FROM review_execution_transitions WHERE attempt_id=? AND revision=?`, a.ID, a.Revision).Scan(&releasedAt); err != nil {
			return err
		}
		released, ok := attemptRecordedTime(releasedAt)
		if !ok {
			t.Fatal("fixture release transition did not have a canonical time")
		}
		c.Due = released.Add(hostedContinuationDelay).Format(time.RFC3339Nano)
		if err := tx.QueryRowContext(ctx, `SELECT sequence FROM events WHERE project_id=? AND resource_id=? AND event_type='review.requested'`, o.ProjectID, o.ID).Scan(&c.Event); err != nil {
			return err
		}
		// Production no longer mints legacy continuation receipts. Recreate
		// the retained receipt and audit for this historical snapshot only.
		if _, err := tx.ExecContext(ctx, `INSERT INTO review_hosted_continuations(root_attempt,project_id,root_operation,release_revision,capture_sha256,anchor_json,scheduling_revision,configuration_revision,policy_revision,accepted_sequence,not_before) VALUES(?,?,?,?,?,?,?,?,?,?,?)`, c.Root, c.Project, c.Operation, c.Revision, c.Capture, c.AnchorJSON, c.Scheduling, c.Configuration, c.Policy, c.Event, c.Due); err != nil {
			return err
		}
		scope := core.Scope{ProjectID: o.ProjectID, PrincipalID: o.ActorID, WorkerID: o.WorkerID}
		if err := core.AppendEvent(ctx, tx, scope, "review.hosted_incomplete_released", a.ID, a.Revision, map[string]string{"operation_id": o.ID, "capture_sha256": c.Capture, "released_at": releasedAt}); err != nil {
			return err
		}
		if err := core.AppendEvent(ctx, tx, scope, "review.hosted_continuation_qualified", a.ID, a.Revision, continuationProvenance(&c)); err != nil {
			return err
		}
		if err := ValidateHostedContinuationsSnapshot(ctx, tx); err != nil {
			t.Fatalf("valid retained continuation failed validation: %v", err)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE review_hosted_continuations SET not_before=? WHERE root_attempt=?`, released.Add(hostedContinuationDelay+time.Second).Format(time.RFC3339Nano), c.Root); err != nil {
			return err
		}
		if err := ValidateHostedContinuationsSnapshot(ctx, tx); !isWaitUnavailable(err) {
			t.Fatalf("inconsistent retained due time did not receive a typed refusal: %v", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestConfirmedHostedSettlementTypesMissingAdmission(t *testing.T) {
	f, a, _ := hostedObservationFixture(t)
	ctx := t.Context()
	a, err := f.e.Advance(ctx, a.ProjectID, a.ID, a.Revision, "active", "trigger_recorded", "101")
	if err != nil {
		t.Fatal(err)
	}
	tx, err := f.store.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	o, err := readOperationBase(ctx, tx, a.ProjectID, a.OperationID)
	if err != nil {
		t.Fatal(err)
	}
	if err := validateConfirmedHostedSettlement(ctx, tx, a, o); err != nil {
		t.Fatalf("valid trigger refused: %v", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM review_execution_transitions WHERE attempt_id=? AND revision=2`, a.ID); err != nil {
		t.Fatal(err)
	}
	var failure *core.Error
	if err := validateConfirmedHostedSettlement(ctx, tx, a, o); !errors.As(err, &failure) || failure.Code != "review_settlement_unavailable" {
		t.Fatalf("missing admission got unclassified error: %v", err)
	}
}

func TestHostedContinuationObservationsPreserveStorageFailure(t *testing.T) {
	for _, absent := range []bool{true, false} {
		t.Run(fmt.Sprint(absent), func(t *testing.T) {
			f, a, _, input := queryObservationFixture(t)
			ctx := t.Context()
			if _, err := f.e.RecordHostedObservation(ctx, a.ProjectID, a.ID, input); err != nil {
				t.Fatal(err)
			}
			tx, err := f.store.DB().BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			o, err := readOperationBase(ctx, tx, a.ProjectID, a.OperationID)
			if err != nil {
				t.Fatal(err)
			}
			statement := "ALTER TABLE review_hosted_allowance_queries RENAME TO fixture_temporarily_unavailable"
			if absent {
				statement = "DELETE FROM review_hosted_allowance_queries"
			}
			if _, err := tx.ExecContext(ctx, statement); err != nil {
				t.Fatal(err)
			}
			err = validateHostedContinuationObservations(ctx, tx, a, o)
			var failure *core.Error
			unavailable := errors.As(err, &failure) && failure.Code == "review_settlement_unavailable"
			if absent && !unavailable || !absent && (err == nil || unavailable || !strings.Contains(err.Error(), "no such table")) {
				t.Fatalf("wrong classification: %v", err)
			}
		})
	}
}

func TestDecisionHistoryExactFractionCutoffForReadAndPrune(t *testing.T) {
	f := newAttemptFixture(t)
	ctx := t.Context()
	if err := f.store.EnsureSchema(ctx, "review_selection_decision_history", DecisionHistorySchemaStatements()); err != nil {
		t.Fatal(err)
	}
	scope := f.scope(t, attemptProject, f.writer, false)
	cutoff := time.Date(2026, 11, 1, 12, 0, 0, 100000000, time.UTC)
	now := cutoff.Add(decisionHistoryDays * 24 * time.Hour)
	for i, at := range []string{"2026-11-01T12:00:00.099999999Z", "2026-11-01T12:00:00.1Z", "2026-11-01T13:00:00.11+01:00", "2026-11-01T12:00:00.11Z"} {
		body := encoded(SelectionDecision{Phase: "automatic_plan", Outcome: "unavailable", Reason: fmt.Sprintf("fixture_%d", i), Candidates: []SelectionCandidateDecision{}})
		sum := sha256.Sum256([]byte(body))
		if _, err := f.store.DB().ExecContext(ctx, `INSERT INTO review_selection_decision_history(project_id,channel,phase,fingerprint,body,first_seen_at,last_seen_at,occurrences) VALUES(?,?,?,?,?,?,?,1)`, scope.ProjectID, "hosted", "automatic_plan", hex.EncodeToString(sum[:]), body, at, at); err != nil {
			t.Fatal(err)
		}
	}
	before, err := f.e.readSelectionDecisionHistoryAt(ctx, scope, "hosted", 0, 10, now)
	if err != nil || len(before.Items) != 3 || before.Items[2].LastSeenAt != "2026-11-01T12:00:00.1Z" {
		t.Fatalf("incorrect chronological read: %+v %v", before.Items, err)
	}
	if err := f.store.BackgroundWrite(ctx, func(ctx context.Context, tx *sql.Tx) error {
		return writeSelectionDecision(ctx, tx, scope.ProjectID, "hosted", SelectionDecision{Phase: "automatic_plan", Outcome: "unavailable"}, now)
	}); err != nil {
		t.Fatal(err)
	}
	var retained string
	if err := f.store.DB().QueryRowContext(ctx, `SELECT group_concat(last_seen_at, ',') FROM (
		SELECT last_seen_at FROM review_selection_decision_history
		WHERE project_id=? AND channel='hosted' AND last_seen_at!=?
		ORDER BY sequence
	)`, scope.ProjectID, now.Format(time.RFC3339Nano)).Scan(&retained); err != nil || retained != "2026-11-01T12:00:00.1Z,2026-11-01T13:00:00.11+01:00,2026-11-01T12:00:00.11Z" {
		t.Fatalf("chronological pruning kept unexpected timestamps %q (%v)", retained, err)
	}
}

func TestRetainedHostedBasisAllowsOnlySameChannelHistory(t *testing.T) {
	f := newAttemptFixture(t)
	err := f.store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO events(project_id,event_type,resource_id,revision,actor_id,payload_json,created_at) VALUES
			(?1,'review.scheduling_updated',?1,2,'actor','{"automatic_hosted":true,"automatic_cli":true,"hosted_basis_revision":1,"cli_basis_revision":2}',?2),
			(?1,'review.scheduling_updated',?1,3,'actor','{"automatic_hosted":true,"automatic_cli":true,"hosted_basis_revision":3,"cli_basis_revision":2}',?2)`,
			attemptProject, stamp()); err != nil {
			return err
		}
		for _, tc := range []struct {
			revision int64
			want     bool
		}{{2, true}, {3, false}, {4, false}} {
			got, err := retainedHostedBasisContainsRelease(ctx, tx, attemptProject, tc.revision, 1)
			if err != nil || got != tc.want {
				t.Fatalf("revision=%d: accepted=%t want=%t err=%v", tc.revision, got, tc.want, err)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
func TestSchedulingCheckpointDurableChildBothLanes(t *testing.T) {
	for _, channel := range []string{"hosted", "cli"} {
		t.Run(channel, func(t *testing.T) {
			f := selectionFixtureWithQueue(t, []int64{2, 4})
			ctx := t.Context()
			scope := selectionScope(t, f, attemptProject, f.writer, "write")
			zero, yes := int64(0), true
			hosted, cli := channel == "hosted", channel == "cli"
			if _, err := f.e.ConfigurePullScheduling(ctx, scope, "checkpoint-pause", 2, PullSchedulingRequest{ExpectedRevision: &zero, Paused: &yes, Reason: "Finishing fixes"}); err != nil {
				t.Fatal(err)
			}
			if _, err := f.e.ConfigureScheduling(ctx, scope, "checkpoint-enable", SchedulingRequest{ExpectedRevision: &zero, AutomaticHosted: &hosted, AutomaticCLI: &cli}); err != nil {
				t.Fatal(err)
			}
			reader := &refreshTestReader{}
			providers := map[string]TargetReader{"test-capability": reader}
			generated, err := f.e.coordinateAutomaticHosted(ctx, providers)
			if err != nil || !generated {
				t.Fatalf("automatic generation failed: %v %v", generated, err)
			}
			selectionNext(t, f, reader)
			if err := f.store.BackgroundWrite(ctx, func(ctx context.Context, tx *sql.Tx) error {
				var actualChannel, state, operationID, pullBasis string
				var pull int64
				if err := tx.QueryRowContext(ctx, `SELECT s.channel,s.state,s.operation_id,a.pull_number,a.pull_basis_sha256
                FROM review_selections s JOIN review_automatic_selections a ON s.id=a.selection_id WHERE s.project_id=?`, attemptProject).Scan(&actualChannel, &state, &operationID, &pull, &pullBasis); err != nil {
					return err
				}
				if actualChannel != channel || state != "selected" || operationID == "" || pull != 4 || len(pullBasis) != 64 {
					t.Errorf("unexpected retained child: %s %s %s %d", actualChannel, state, operationID, pull)
				}
				return ValidateSchedulingSnapshot(ctx, tx)
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}
