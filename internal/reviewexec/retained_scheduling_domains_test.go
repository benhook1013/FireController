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
				if _, err := tx.ExecContext(ctx, `INSERT INTO review_selection_decision_history(project_id,channel,phase,fingerprint,body,first_seen_at,last_seen_at,occurrences) VALUES(?,?,?,?,?,?,?,1)`, project, "hosted", d.Phase, hex.EncodeToString(hash[:]), string(body), now, now); err != nil {
					return err
				}
				if err := ValidateSchedulingSnapshot(ctx, tx); err != nil {
					return err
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
		if _, err := f.store.DB().ExecContext(ctx, `INSERT INTO review_selection_decision_history(project_id,channel,phase,fingerprint,body,first_seen_at,last_seen_at,occurrences) VALUES(?,?,?,?,?,?,?,1)`, scope.ProjectID, "hosted", "automatic_plan", fmt.Sprint(i), `{"phase":"automatic_plan","outcome":"unavailable","candidates":[]}`, at, at); err != nil {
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
	var count int
	if err := f.store.DB().QueryRowContext(ctx, `SELECT count(*) FROM review_selection_decision_history WHERE project_id=? AND channel='hosted' AND last_seen_at!=?`, scope.ProjectID, now.Format(time.RFC3339Nano)).Scan(&count); err != nil || count != 3 {
		t.Fatalf("incorrect chronological pruning: %d %v", count, err)
	}
}
