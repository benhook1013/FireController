package adoptionholds_test

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	h "github.com/FireController-FireDevOps/FireController/internal/adoptionholds"
	"github.com/FireController-FireDevOps/FireController/internal/core"
)

type snapshotReadFailure struct {
	h.Query
	match      string
	skip, hits int
	failureCtx context.Context
	missing    bool
}

func (q *snapshotReadFailure) fail(query string) bool {
	if !strings.Contains(query, q.match) {
		return false
	}
	q.hits++
	return q.hits > q.skip
}

func (q *snapshotReadFailure) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	if q.fail(query) {
		if q.missing {
			return q.Query.QueryRowContext(ctx, query+" AND 0", args...)
		}
		if q.failureCtx != nil {
			return q.Query.QueryRowContext(q.failureCtx, query, args...)
		}
		return q.Query.QueryRowContext(ctx, `SELECT * FROM missing_snapshot_failure_fixture`)
	}
	return q.Query.QueryRowContext(ctx, query, args...)
}

func (q *snapshotReadFailure) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	if q.fail(query) {
		if q.failureCtx != nil {
			return q.Query.QueryContext(q.failureCtx, query, args...)
		}
		return q.Query.QueryContext(ctx, `SELECT * FROM missing_snapshot_failure_fixture`)
	}
	return q.Query.QueryContext(ctx, query, args...)
}

func TestSnapshotTraversalPreservesOperationalErrors(t *testing.T) {
	f := fresh(t)
	f.apply(batch(), "snapshot-errors")
	f.validate()
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	expired, cancelDeadline := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancelDeadline()
	for _, stage := range []struct {
		name, query string
		skip        int
	}{
		{"source", "SELECT repository_id", 0},
		{"project", "SELECT github_repository_id", 0},
		{"import", "SELECT batch_json,batch_sha256,actor_id", 0},
		{"obligation-id", "SELECT id FROM review_adoption_obligations", 0},
		{"source-detail", "SELECT id,project_id,namespace,source_revision", 0},
		{"source-targets", "SELECT project_id,pull_number", 0},
		{"source-resolution", "SELECT revision,reason,evidence_json", 0},
		// Each original is checked during source traversal before the separate
		// obligation traversal. Exercise both callers of the retained reader.
		{"snapshot-detail", "SELECT id,project_id,namespace,source_revision", len(batch().Obligations)},
		{"snapshot-targets", "SELECT project_id,pull_number", len(batch().Obligations)},
	} {
		for _, failure := range []struct {
			name string
			ctx  context.Context
			want error
		}{
			{"driver", nil, nil},
			{"canceled", canceled, context.Canceled},
			{"deadline", expired, context.DeadlineExceeded},
		} {
			t.Run(stage.name+"/"+failure.name, func(t *testing.T) {
				q := &snapshotReadFailure{Query: f.store.DB(), match: stage.query, skip: stage.skip, failureCtx: failure.ctx}
				err := h.ValidateSnapshot(t.Context(), q)
				if q.hits != stage.skip+1 {
					t.Fatalf("did not reach the intended read: hits=%d, error=%v", q.hits, err)
				}
				if failure.want != nil {
					if !errors.Is(err, failure.want) {
						t.Fatalf("lost operational error %v: %v", failure.want, err)
					}
				} else {
					var code interface{ Code() int }
					if !errors.As(err, &code) || code.Code()&255 != 1 {
						t.Fatal("lost SQLite query failure", err)
					}
				}
			})
		}
	}
}

func TestSnapshotTraversalMissingRowsRemainUnavailable(t *testing.T) {
	f := fresh(t)
	f.apply(batch(), "snapshot-missing")
	for _, stage := range []struct {
		query string
		skip  int
	}{
		{"SELECT repository_id", 0},
		{"SELECT github_repository_id", 0},
		{"SELECT batch_json,batch_sha256,actor_id", 0},
		{"SELECT id FROM review_adoption_obligations", 0},
		{"SELECT id,project_id,namespace,source_revision", 0},
		{"SELECT id,project_id,namespace,source_revision", len(batch().Obligations)},
	} {
		q := &snapshotReadFailure{Query: f.store.DB(), match: stage.query, skip: stage.skip, missing: true}
		err := h.ValidateSnapshot(t.Context(), q)
		var failure *core.Error
		if q.hits != stage.skip+1 || !errors.As(err, &failure) || failure.Code != "storage_unavailable" {
			t.Fatalf("missing row escaped protective classification (%s, skip=%d): %v", stage.query, stage.skip, err)
		}
	}
}
