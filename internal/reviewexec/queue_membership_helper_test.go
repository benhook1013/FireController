package reviewexec

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/FireController-FireDevOps/FireController/internal/reviews"
)

// enrolledObservation keeps an observation inside the execution queue's
// current membership: once a queue is configured, observations may refresh
// facts but never add, drop or reorder enrolled PRs.
func enrolledObservation(t *testing.T, db *sql.DB, project string, queue []reviews.PullInput) []reviews.PullInput {
	t.Helper()
	rows, err := db.QueryContext(t.Context(), `SELECT q.number FROM `+reviews.QueuePullRelation+` q JOIN review_workspace w ON w.project_id=q.project_id AND w.snapshot_id=q.snapshot_id WHERE q.project_id=? ORDER BY q.position`, project)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	byNumber := make(map[int64]reviews.PullInput, len(queue))
	for _, pull := range queue {
		byNumber[pull.Number] = pull
	}
	var out []reviews.PullInput
	for rows.Next() {
		var number int64
		if err := rows.Scan(&number); err != nil {
			t.Fatal(err)
		}
		pull, ok := byNumber[number]
		if !ok {
			pull = projectionPull(number)
		}
		out = append(out, pull)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if out == nil {
		return queue
	}
	return out
}

// setConfiguredQueue rewrites every stored configuration revision of a
// fixture project to reference the given membership version.
func setConfiguredQueue(t *testing.T, f *attemptFixture, project string, queue []int64) {
	t.Helper()
	if err := f.store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
		version, err := reviews.RetainQueueMembership(ctx, tx, project, queue)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE review_execution_config SET body_json=json_set(body_json,'$.queue',?) WHERE project_id=?`, version, project)
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

// storedConfigurationQueue reads the latest stored configuration's resolved queue.
func storedConfigurationQueue(t *testing.T, db *sql.DB, project string) []int64 {
	t.Helper()
	var body string
	if err := db.QueryRowContext(t.Context(), `SELECT body_json FROM review_execution_config WHERE project_id=? ORDER BY revision DESC LIMIT 1`, project).Scan(&body); err != nil {
		t.Fatal(err)
	}
	body, err := reviews.ResolveQueueConfiguration(t.Context(), db, project, body)
	if err != nil {
		t.Fatal(err)
	}
	var c Configuration
	if err := json.Unmarshal([]byte(body), &c); err != nil {
		t.Fatal(err)
	}
	return c.Queue
}

func workspaceRevision(t *testing.T, db *sql.DB, project string) *int64 {
	t.Helper()
	var revision int64
	if err := db.QueryRowContext(t.Context(), `SELECT revision FROM review_workspace WHERE project_id=?`, project).Scan(&revision); err != nil {
		t.Fatal(err)
	}
	return &revision
}

func configurationRevision(t *testing.T, db *sql.DB, project string) int64 {
	t.Helper()
	var revision int64
	if err := db.QueryRowContext(t.Context(), `SELECT max(revision) FROM review_execution_config WHERE project_id=?`, project).Scan(&revision); err != nil {
		t.Fatal(err)
	}
	return revision
}

// removeFromQueue retires an enrolled PR through the execution queue, the
// only path that may change membership once a queue is configured.
func removeFromQueue(t *testing.T, f *attemptFixture, project string, number int64, reason string) {
	t.Helper()
	change := QueueChange{ExpectedConfigurationRevision: configurationRevision(t, f.store.DB(), project), PullNumber: number, Reason: reason}
	if _, err := f.e.ChangeQueue(t.Context(), f.scope(t, project, f.admin, true), fmt.Sprintf("remove-%d-%d", number, change.ExpectedConfigurationRevision), "remove", change); err != nil {
		t.Fatal(err)
	}
}
