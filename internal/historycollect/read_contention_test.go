package historycollect

import (
	"context"
	"testing"
	"time"
)

func TestCollectionQuietWaitSurvivesReadAdmission(t *testing.T) {
	t.Run("retry-before-deadline", func(t *testing.T) { testCollectionWaitAdmission(t, 3*time.Second) })
	t.Run("one-final-read-after-deadline", func(t *testing.T) { testCollectionWaitAdmission(t, 2050*time.Millisecond) })
}

func testCollectionWaitAdmission(t *testing.T, duration time.Duration) {
	t.Helper()
	f := newCollectionStoreFixture(t)
	project, worker := f.project(t, "selected/repository")
	scope := f.scope(t, project, worker, f.admin)
	e := f.engine(t)
	receipt := f.enqueue(t, scope, "read-admission", Selection{[]int64{47}})
	before := collectionStoreRows(t, f)
	f.store.DB().SetMaxOpenConns(1)
	conn, err := f.store.DB().Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	beforeWait := f.store.DB().Stats().WaitCount
	done := make(chan collectionWaitResult, 1)
	go func() {
		value, err := e.Wait(ctx, scope, receipt.ID, duration)
		done <- collectionWaitResult{value, err}
	}()
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	timeout := time.NewTimer(3 * time.Second)
	defer timeout.Stop()
	for f.store.DB().Stats().WaitCount < beforeWait+2 {
		select {
		case got := <-done:
			t.Fatalf("wait ended before the observed admission retry: %v", got.err)
		case <-timeout.C:
			t.Fatal("wait never made a second read admission attempt")
		case <-tick.C:
		}
	}
	if err = conn.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-done:
		if got.err != nil || got.operation.State != "queued" || got.operation.ID != receipt.ID {
			t.Fatal("wrong recovered result", got.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("read recovery exceeded original wait")
	}
	collectionWaitCount(t, e, 0)
	if collectionStoreRows(t, f) != before || len(f.provider.calls) != 0 {
		t.Fatal("read retry mutated state or contacted provider")
	}
}
