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
			return map[string]any{"id": scope.WorkerID, "revision": 2, "outcome": "retired"}, err
		})
		if err != nil {
			t.Fatal(err)
		}
		acquirePool := func() []*sql.Conn {
			t.Helper()
			acquire, cancel := context.WithTimeout(t.Context(), retirementReceiptReadTimeout)
			defer cancel()
			held := make([]*sql.Conn, 0, ReaderPoolSize)
			for range ReaderPoolSize {
				conn, err := s.db.Conn(acquire)
				if err != nil {
					t.Fatal("acquire reader pool fixture:", err)
				}
				held = append(held, conn)
				t.Cleanup(func() { _ = conn.Close() })
			}
			return held
		}
		held := acquirePool()
		// The caller watchdog avoids deadlock when the recovery deadline is absent.
		ctx, cancel := context.WithTimeout(t.Context(), 3*retirementReceiptReadTimeout)
		defer cancel()
		started := time.Now()
		_, err = s.ReplayRetiredConnectorRetirement(req.WithContext(ctx), m.Key)
		var failure *Error
		if !errors.As(err, &failure) || failure.Code != "overloaded" || ctx.Err() != nil || time.Since(started) != retirementReceiptReadTimeout {
			t.Fatalf("recovery did not time out independently of the caller: elapsed=%v err=%v caller=%v", time.Since(started), err, ctx.Err())
		}
		for _, conn := range held {
			if err := conn.Close(); err != nil {
				t.Fatal(err)
			}
		}
		replayed, err := s.ReplayRetiredConnectorRetirement(req, m.Key)
		if err != nil || !bytes.Equal(first, replayed) {
			t.Fatalf("recovery after reader availability did not return the exact receipt: %v", err)
		}

		held = acquirePool()
		started = time.Now()
		// Modeling a caller that advertises its cutoff before signaling
		// cancellation. The longer watchdog still protects the fixture.
		parent := retirementAdvertisedDeadline{ctx, started.Add(time.Second)}
		_, err = s.ReplayRetiredConnectorRetirement(req.WithContext(parent), m.Key)
		if !errors.As(err, &failure) || failure.Code != "overloaded" || parent.Err() != nil || time.Since(started) != time.Second {
			t.Fatalf("recovery did not own the earlier caller deadline: elapsed=%v err=%v caller=%v", time.Since(started), err, parent.Err())
		}
		for _, conn := range held {
			if err := conn.Close(); err != nil {
				t.Fatal(err)
			}
		}

		// Hold only the receipt's reader: actually authenticate before
		// exhausting the pool, then spend half the shared budget.
		authenticated := false
		started = time.Now()
		_, err = s.replayRetiredConnectorRetirement(req.WithContext(ctx), m.Key, func(r *http.Request) (Scope, error) {
			scope, err := s.authenticate(r)
			if err != nil {
				t.Fatal("the test did not reach receipt lookup", err)
			}
			authenticated = true
			held = acquirePool()
			time.Sleep(retirementReceiptReadTimeout / 2)
			return scope, nil
		})
		if !authenticated || !errors.As(err, &failure) || failure.Code != "overloaded" || ctx.Err() != nil || time.Since(started) != retirementReceiptReadTimeout {
			t.Fatalf("authenticated lookup escaped the remaining deadline: elapsed=%v err=%v caller=%v", time.Since(started), err, ctx.Err())
		}
		for _, conn := range held {
			if err := conn.Close(); err != nil {
				t.Fatal(err)
			}
		}
		replayed, err = s.ReplayRetiredConnectorRetirement(req, m.Key)
		if err != nil || !bytes.Equal(first, replayed) {
			t.Fatalf("recovery after authenticated wait did not return the exact receipt: %v", err)
		}

		// Request cancellation also stops a saturated receipt lookup after
		// successful authentication, before the recovery timer expires.
		parentCtx, cancelParent := context.WithCancel(ctx)
		defer cancelParent()
		authenticated = false
		const cancelAfter = 100 * time.Millisecond
		started = time.Now()
		_, err = s.replayRetiredConnectorRetirement(req.WithContext(parentCtx), m.Key, func(r *http.Request) (Scope, error) {
			scope, err := s.authenticate(r)
			if err != nil {
				t.Fatal("the cancellation test did not reach receipt lookup", err)
			}
			authenticated = true
			held = acquirePool()
			time.AfterFunc(cancelAfter, cancelParent)
			return scope, nil
		})
		if !authenticated || !errors.As(err, &failure) || failure.Code != "overloaded" || parentCtx.Err() != context.Canceled || time.Since(started) != cancelAfter {
			t.Fatalf("receipt lookup did not stop at parent cancellation: elapsed=%v err=%v caller=%v", time.Since(started), err, parentCtx.Err())
		}
		for _, conn := range held {
			if err := conn.Close(); err != nil {
				t.Fatal(err)
			}
		}
	})
}

type retirementAdvertisedDeadline struct {
	context.Context
	deadline time.Time
}

func (ctx retirementAdvertisedDeadline) Deadline() (time.Time, bool) { return ctx.deadline, true }

func TestRetiredConnectorRecoversOriginalPeerReceiptAfterThirdPartyRetirement(t *testing.T) {
	s, _, _ := streamFixture(t)
	ctx := t.Context()
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "http://synthetic", nil)
	req.SetPathValue("project_id", "project")
	req.SetPathValue("worker_id", "peer")
	req.Header.Set("Authorization", "Bearer synthetic-core-stream-token-1234567")
	req.Header.Set("X-FC-Worker", "worker")
	if _, err := s.db.ExecContext(ctx, `INSERT INTO connector_credentials VALUES('credential','project','worker');
		INSERT INTO workers VALUES('project','peer','Peer')`); err != nil {
		t.Fatal(err)
	}
	scope, err := s.Scope(req, "write")
	if err != nil {
		t.Fatal(err)
	}
	at := time.Now().UTC().Format(time.RFC3339Nano)
	m := Mutation{Operation: "workers.retire", Target: "peer", Key: "retire-peer", Request: struct{}{}}
	first, err := s.Mutate(ctx, scope, m, func(ctx context.Context, tx *sql.Tx) (any, error) {
		_, err := tx.ExecContext(ctx, "INSERT INTO worker_retirements VALUES(?,?,?,?)", scope.ProjectID, m.Target, at, scope.PrincipalID)
		return map[string]any{"id": m.Target, "revision": 2, "outcome": "retired"}, err
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, "INSERT INTO worker_retirements VALUES(?,?,?,?)", scope.ProjectID, scope.WorkerID, at, "different-synthetic-retiring-principal"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Scope(req, "write"); !IsRetiredConnectorBindingRefusal(err) {
		t.Fatalf("retained binding still authorized new work: %v", err)
	}
	receiptCount := func() int {
		t.Helper()
		var count int
		if err := s.db.QueryRowContext(ctx, "SELECT count(*) FROM receipts").Scan(&count); err != nil {
			t.Fatal(err)
		}
		return count
	}
	before := receiptCount()
	recovered, err := s.ReplayRetiredConnectorRetirement(req, m.Key)
	if err != nil || !bytes.Equal(recovered, first) {
		t.Fatalf("current original caller lost exact peer receipt after third-party retirement: %v", err)
	}
	assertDenied := func(r *http.Request, key string) {
		t.Helper()
		body, err := s.ReplayRetiredConnectorRetirement(r, key)
		receiptCode(t, err, "unauthorized")
		if len(body) != 0 {
			t.Fatal("denied lookup returned retained response")
		}
	}
	assertDenied(req, "fresh-key")
	req.SetPathValue("worker_id", "worker")
	assertDenied(req, m.Key)
	req.SetPathValue("worker_id", "peer")
	unrelated := req.Clone(ctx)
	unrelated.Header.Set("Authorization", "Bearer synthetic-unrelated-token")
	assertDenied(unrelated, m.Key)
	if _, err := s.db.ExecContext(ctx, "UPDATE worker_retirements SET retired_at='not-a-time' WHERE project_id=? AND worker_id=?", scope.ProjectID, scope.WorkerID); err != nil {
		t.Fatal(err)
	}
	assertDenied(req, m.Key)
	if _, err := s.db.ExecContext(ctx, "UPDATE worker_retirements SET retired_at=? WHERE project_id=? AND worker_id=?", at, scope.ProjectID, scope.WorkerID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, "UPDATE grants SET can_write=0 WHERE credential_id='credential' AND project_id=?", scope.ProjectID); err != nil {
		t.Fatal(err)
	}
	assertDenied(req, m.Key)
	if after := receiptCount(); before != after {
		t.Fatalf("receipt recovery wrote effects: %d -> %d", before, after)
	}
}

func TestRecoverWorkerReceiptResponsePreservesPublishedBytes(t *testing.T) {
	zero, later := int64(0), int64(7)
	for _, tc := range []struct {
		operation, response string
		expectedRevision    *int64
	}{
		{"workers.retire", `{ "id":"worker-current", "revision":2, "outcome":"retired" }`, nil},
		{"workers.retire", `{"id":"worker-current","revision":2,"outcome":"unchanged"}`, nil},
		{"workers.pause", `{"id":"worker-current","revision":1,"outcome":"updated"}`, &zero},
		{"workers.pause", `{"id":"worker-current","revision":7,"outcome":"unchanged"}`, &later},
		{"workers.primary-job", `{"id":"worker-current","revision":0,"outcome":"unchanged"}`, &zero},
		{"workers.primary-job", `{"id":"worker-current","revision":1,"outcome":"updated"}`, &zero},
	} {
		got, err := recoverWorkerReceiptResponse(tc.response, "worker-current", tc.operation, tc.expectedRevision)
		if err != nil || string(got) != tc.response {
			t.Fatalf("%s changed a valid stored receipt: %q, %v", tc.operation, got, err)
		}
	}
}
