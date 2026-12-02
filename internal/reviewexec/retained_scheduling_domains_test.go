package reviewexec

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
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
