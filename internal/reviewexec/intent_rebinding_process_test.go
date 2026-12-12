package reviewexec

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/FireController-FireDevOps/FireController/internal/core"
)

func TestIntentRebindProcessHelper(t *testing.T) {
	if os.Getenv("FC_INTENT_TEST_HELPER") != "1" {
		return
	}
	store, err := core.Open(t.Context(), os.Getenv("FC_INTENT_TEST_STORE"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	engine, err := New(store, attemptCapabilities)
	if err != nil {
		t.Fatal(err)
	}
	old, err := readOperationSnapshot(t.Context(), store.DB(), attemptProject, os.Getenv("FC_INTENT_TEST_OPERATION"))
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(os.Getenv("FC_INTENT_TEST_READY"), []byte("ready"), 0600); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(60 * time.Second)
	for {
		if _, err = os.Stat(os.Getenv("FC_INTENT_TEST_GO")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("bounded process barrier expired")
		}
		time.Sleep(10 * time.Millisecond)
	}
	for tries := 0; tries < 50; tries++ {
		if os.Getenv("FC_INTENT_TEST_ACTION") == "claim" {
			a, claimErr := engine.StartAttempt(t.Context(), attemptProject, old.ID)
			err = claimErr
			if err == nil {
				if a.ID == "" {
					os.Exit(3)
				}
				anchor := attemptAnchor(attemptProject, old.PullNumber)
				anchor.CandidateSHA = old.HeadSHA
				a, err = retryIntentProcessAttempt(t.Context(), a, func(current Attempt) (Attempt, error) {
					return engine.Admit(t.Context(), attemptProject, current.ID, current.Revision, anchor, "")
				})
				if err != nil {
					t.Fatal(err)
				}
				if _, err = retryIntentProcessAttempt(t.Context(), a, func(current Attempt) (Attempt, error) {
					return engine.Advance(t.Context(), attemptProject, current.ID, current.Revision, "completed", "fixture_capture", "")
				}); err != nil {
					t.Fatal(err)
				}
				return
			}
		} else {
			_, err = engine.rebindQueuedIntent(t.Context(), old, freshIntentSource(old))
		}
		if err == nil {
			return
		}
		var refusal *core.Error
		if errors.As(err, &refusal) && refusal.Code == "review_conflict" {
			os.Exit(3)
		}
		if !errors.As(err, &refusal) || refusal.Code != "overloaded" {
			t.Fatal(err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("bounded local contention did not settle", err)
}

func TestQueuedIntentRebindCrossProcessSingleWinnerAndRestart(t *testing.T) {
	exerciseIntentProcessRace(t, "rebind")
}
func TestQueuedIntentRebindCrossProcessDispatchClaimFence(t *testing.T) {
	exerciseIntentProcessRace(t, "claim")
}
func exerciseIntentProcessRace(t *testing.T, secondAction string) {
	f := supervisorFixture(t)
	r := f.enqueue(t, attemptProject, "cross-process-intent", "cli", 2, 1)
	var seq int
	var name, dbpath string
	if err := f.store.DB().QueryRow(`PRAGMA database_list`).Scan(&seq, &name, &dbpath); err != nil {
		t.Fatal(err)
	}
	barrier := t.TempDir()
	goFile := filepath.Join(barrier, "go")
	commands := make([]*exec.Cmd, 2)
	outputs := make([]bytes.Buffer, 2)
	for i := range 2 {
		ready := filepath.Join(barrier, string(rune('a'+i)))
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestIntentRebindProcessHelper$", "-test.count=1")
		cmd.Env = append(os.Environ(), "FC_INTENT_TEST_HELPER=1", "FC_INTENT_TEST_STORE="+filepath.Dir(dbpath), "FC_INTENT_TEST_OPERATION="+r.ID, "FC_INTENT_TEST_READY="+ready, "FC_INTENT_TEST_GO="+goFile)
		if i == 1 {
			cmd.Env = append(cmd.Env, "FC_INTENT_TEST_ACTION="+secondAction)
		}
		cmd.Stdout = &outputs[i]
		cmd.Stderr = &outputs[i]
		commands[i] = cmd
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		// Schema initialization is not the race under test. Bring each independent
		// process to the barrier before releasing simultaneous replacement writes.
		readyDeadline := time.Now().Add(30 * time.Second)
		for {
			if _, err := os.Stat(ready); err == nil {
				break
			}
			if time.Now().After(readyDeadline) {
				t.Fatal("child did not initialize before bounded barrier")
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	deadline := time.Now().Add(20 * time.Second)
	for {
		_, a := os.Stat(filepath.Join(barrier, "a"))
		_, b := os.Stat(filepath.Join(barrier, "b"))
		if a == nil && b == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("children did not reach replacement barrier")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := os.WriteFile(goFile, []byte("go"), 0600); err != nil {
		t.Fatal(err)
	}
	won, lost := 0, 0
	for i, cmd := range commands {
		err := cmd.Wait()
		if err == nil {
			won++
		} else {
			var exit *exec.ExitError
			if errors.As(err, &exit) && exit.ExitCode() == 3 {
				lost++
			} else {
				t.Fatalf("child failed: %v %s", err, outputs[i].String())
			}
		}
	}
	if won != 1 || lost != 1 {
		t.Fatal(won, lost)
	}
	old := cliWaitRead(t, f, r.ID)
	if old.State == "completed" {
		if secondAction != "claim" || attemptCount(t, f.store, `SELECT count(*) FROM review_operations`) != 1 || attemptCount(t, f.store, `SELECT count(*) FROM review_intent_rebindings`) != 0 || roundRead(t, f, 2, "cli").Used != 0 {
			t.Fatal("dispatch winner was rebound or unfinalized synthetic run was billed", old)
		}
		return
	}
	var next string
	if err := f.store.DB().QueryRow(`SELECT successor_operation_id FROM review_intent_rebindings WHERE predecessor_operation_id=?`, r.ID).Scan(&next); err != nil {
		t.Fatal(err)
	}
	cliAllowanceReopen(t, f)
	var err error
	f.e, err = New(f.store, attemptCapabilities)
	if err != nil {
		t.Fatal(err)
	}
	if err = f.e.RecoverInterrupted(t.Context()); err != nil {
		t.Fatal(err)
	}
	current := cliWaitRead(t, f, next)
	if current.State != "queued" || current.Intent == nil || current.Intent.RootOperationID != r.ID {
		t.Fatal(current)
	}
	if attemptCount(t, f.store, `SELECT count(*) FROM review_operations`) != 2 || roundRead(t, f, 2, "cli").Used != 0 {
		t.Fatal("restart duplicated or charged intent")
	}
}

// Winning the claim does not mean the losing process has released SQLite yet.
// Retry only local admission pressure, without restarting the claim or replacing
// its attempt/revision with the zero result returned by an unsuccessful write.
func retryIntentProcessAttempt(ctx context.Context, original Attempt, mutate func(Attempt) (Attempt, error)) (Attempt, error) {
	var err error
	for tries := 0; tries < 50; tries++ {
		if err = ctx.Err(); err != nil {
			return Attempt{}, err
		}
		var result Attempt
		result, err = mutate(original)
		if err == nil {
			return result, nil
		}
		var refusal *core.Error
		if !errors.As(err, &refusal) || refusal.Code != "overloaded" {
			return Attempt{}, err
		}
		timer := time.NewTimer(10 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return Attempt{}, ctx.Err()
		case <-timer.C:
		}
	}
	return Attempt{}, err
}

func TestIntentProcessAttemptRetryPreservesClaim(t *testing.T) {
	original := Attempt{ID: "claimed-attempt", Revision: 7}
	calls := 0
	result, err := retryIntentProcessAttempt(t.Context(), original, func(got Attempt) (Attempt, error) {
		calls++
		if got.ID != original.ID || got.Revision != original.Revision {
			t.Fatal("claim changed during retry", got)
		}
		if calls < 3 {
			return Attempt{}, core.Fail("overloaded", "Storage is busy.", 503)
		}
		got.Revision++
		return got, nil
	})
	if err != nil || calls != 3 || result.Revision != 8 {
		t.Fatal(result, calls, err)
	}
}

func TestIntentProcessAttemptRetryRefusesConflictAndCancellation(t *testing.T) {
	for _, code := range []string{"review_conflict", "storage_unavailable"} {
		calls := 0
		expected := core.Fail(code, "fixture", 409)
		_, err := retryIntentProcessAttempt(t.Context(), Attempt{}, func(Attempt) (Attempt, error) { calls++; return Attempt{}, expected })
		if err != expected || calls != 1 {
			t.Fatal(code, calls, err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	calls := 0
	_, err := retryIntentProcessAttempt(ctx, Attempt{}, func(Attempt) (Attempt, error) {
		calls++
		cancel()
		return Attempt{}, core.Fail("overloaded", "busy", 503)
	})
	if !errors.Is(err, context.Canceled) || calls != 1 {
		t.Fatal(calls, err)
	}
}
