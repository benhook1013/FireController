package core

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"
)

func TestWorkerRetirementCoreOnlyStartupAndHistoricalIdentity(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "store")
	store, err := Open(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	firstStore := store
	closed := false
	defer func() {
		if !closed {
			_ = firstStore.Close()
		}
	}()
	err = store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO projects(id,name,github_repository_id,repository) VALUES('project','Project',1,'owner/repo'); INSERT INTO project_handles VALUES('project','project'); INSERT INTO workers(project_id,id,name) VALUES('project','worker','Worker')`); err != nil {
			return err
		}
		if err := CheckActiveWorker(ctx, tx, "project", "worker"); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO worker_retirements(project_id,worker_id,retired_at,actor_id) VALUES('project','worker','2026-11-01T00:00:00Z','synthetic-actor')`)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	closed = true
	store, err = Open(t.Context(), dir)
	if err != nil {
		t.Fatal("retirement schema did not survive ordinary startup", err)
	}
	defer store.Close()
	tx, err := store.DB().BeginTx(t.Context(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := CheckWorker(t.Context(), tx, "project", "worker"); err != nil {
		t.Fatal("historical identity was deleted", err)
	}
	receiptCode(t, CheckActiveWorker(t.Context(), tx, "project", "worker"), "worker_retired")
	if err := ValidateWorkerRetirementsSnapshot(t.Context(), tx); err != nil {
		t.Fatal(err)
	}
	var version string
	if err := tx.QueryRowContext(t.Context(), `SELECT value FROM metadata WHERE key='schema:worker_retirements'`).Scan(&version); err != nil || version != "1" {
		t.Fatal("retirement domain version missing", version, err)
	}
	var domains int
	if err := tx.QueryRowContext(t.Context(), `SELECT count(*) FROM sqlite_schema WHERE name IN('jobs','notes','inbox_messages')`).Scan(&domains); err != nil || domains != 0 {
		t.Fatal("active identity check required application domains", domains, err)
	}
}

func TestRetirementReceiptReaderHasIndependentDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _, _ := streamFixture(t)
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "http://synthetic", nil)
		req.SetPathValue("project_id", "project")
		req.SetPathValue("worker_id", "worker")
		req.Header.Set("Authorization", "Bearer synthetic-core-stream-token-1234567")
		req.Header.Set("X-FC-Worker", "worker")
		if _, err := s.db.ExecContext(t.Context(), "INSERT INTO connector_credentials VALUES('credential','project','worker')"); err != nil {
			t.Fatal(err)
		}
		scope, err := s.Scope(req, "write")
		if err != nil {
			t.Fatal(err)
		}
		m := Mutation{Operation: "workers.retire", Target: scope.WorkerID, Key: "retire", Request: struct{}{}}
		first, err := s.Mutate(t.Context(), scope, m, func(ctx context.Context, tx *sql.Tx) (any, error) {
			_, err := tx.ExecContext(ctx, "INSERT INTO worker_retirements VALUES(?,?,?,?)", scope.ProjectID, scope.WorkerID, time.Now().UTC().Format(time.RFC3339Nano), scope.PrincipalID)
			return map[string]string{"id": scope.WorkerID, "outcome": "retired"}, err
		})
		if err != nil {
			t.Fatal(err)
		}
		held := make([]*sql.Conn, 0, ReaderPoolSize)
		for range ReaderPoolSize {
			conn, err := s.db.Conn(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			held = append(held, conn)
			defer conn.Close()
		}
		// The caller watchdog avoids deadlock when the recovery deadline is absent.
		ctx, cancel := context.WithTimeout(t.Context(), 3*retirementReceiptReadTimeout)
		defer cancel()
		started := time.Now()
		_, err = s.ReplayRetiredConnectorSelfRetirement(req.WithContext(ctx), m.Key)
		var failure *Error
		if !errors.As(err, &failure) || failure.Code != "overloaded" || ctx.Err() != nil || time.Since(started) != retirementReceiptReadTimeout {
			t.Fatalf("recovery did not time out independently of the caller: elapsed=%v err=%v caller=%v", time.Since(started), err, ctx.Err())
		}
		for _, conn := range held {
			if err := conn.Close(); err != nil {
				t.Fatal(err)
			}
		}
		replayed, err := s.ReplayRetiredConnectorSelfRetirement(req, m.Key)
		if err != nil || !bytes.Equal(first, replayed) {
			t.Fatalf("recovery after reader availability did not return the exact receipt: %v", err)
		}
	})
}
