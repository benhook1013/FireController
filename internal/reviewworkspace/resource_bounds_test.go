package reviewworkspace

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
)

func TestPruneContinuationAdvancesAcrossCancelledPasses(t *testing.T) {
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	for i := range 5 {
		if err := root.Mkdir(fmt.Sprintf("review_attempt_%032x", i), 0700); err != nil {
			t.Fatal(err)
		}
	}
	// Observe the directory stream actually owned by the prune cursor.
	seen := map[string]bool{}
	var last string
	var cursor pruneCursor
	defer cursor.close()
	for i := range 5 {
		ctx, cancel := context.WithCancel(t.Context())
		n, err := pruneCheckouts(ctx, root, &cursor, func(_ context.Context, id string) (bool, error) {
			if seen[id] {
				t.Fatalf("prune cursor revisited %s before reaching the fifth candidate", id)
			}
			seen[id] = true
			if len(seen) == 5 {
				last = id
				return true, nil
			}
			// Model the remaining pass budget being consumed by a normal
			// protected checkout's journal eligibility read.
			cancel()
			return false, nil
		})
		cancel()
		if i < 4 && (n != 0 || !errors.Is(err, context.Canceled)) {
			t.Fatalf("pass %d: unexpected result %d, %v", i, n, err)
		}
		if i == 4 && (n != 1 || err != nil) {
			t.Fatalf("terminal checkout was never reached: %d, %v", n, err)
		}
	}
	if len(seen) != 5 || last == "" {
		t.Fatal("cursor did not visit all five candidates")
	}
	for id := range seen {
		_, err := root.Stat(id)
		if id == last && !errors.Is(err, os.ErrNotExist) || id != last && err != nil {
			t.Fatalf("incorrect cleanup decision for %s: %v", id, err)
		}
	}
}

func TestWorkspaceOutputLimitBeforeParsing(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("normal fixed output helper requires a Unix shell")
	}
	head, err := exec.LookPath("head")
	if err != nil {
		t.Skip("bounded output fixture requires head")
	}
	dir := t.TempDir()
	script := filepath.Join(dir, "output")
	for _, test := range []struct {
		size int64
		want error
	}{{changedFilesOutputLimit, nil}, {changedFilesOutputLimit + 1, errWorkspaceOutputLimit}} {
		if err := os.WriteFile(script, []byte(fmt.Sprintf("#!/bin/sh\nexec %s -c %d /dev/zero\n", workspaceFixtureShellQuote(head), test.size)), 0700); err != nil {
			t.Fatal(err)
		}
		m := &Manager{git: script}
		if err := m.run(t.Context(), dir, io.Discard, changedFilesOutputLimit); !errors.Is(err, test.want) {
			t.Fatalf("runner output length %d: got %v, want %v", test.size, err, test.want)
		}
	}
}

func TestPruneBoundsProtectedScanAndMaintainsProgress(t *testing.T) {
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	var cursor pruneCursor
	defer cursor.close()
	protected := make(map[string]bool)
	const candidates = 2*checkoutPruneScanLimit + 10
	for i := range candidates {
		id := fmt.Sprintf("review_attempt_%032x", i)
		if err := root.Mkdir(id, 0700); err != nil {
			t.Fatal(err)
		}
		protected[id] = i != candidates-1
	}
	seen := make(map[string]bool)
	removed := 0
	for i := 0; i < 8 && (len(seen) < candidates || removed == 0); i++ {
		examined := 0
		n, err := pruneCheckouts(t.Context(), root, &cursor, func(_ context.Context, id string) (bool, error) {
			examined++
			seen[id] = true
			return !protected[id], nil
		})
		if err != nil || examined > checkoutPruneScanLimit {
			t.Fatalf("pass %d examined %d entries: %v", i, examined, err)
		}
		if i == 0 && (examined != 0 || n != 0 || cursor.scans[0].atEnd || cursor.scans[1].dir != nil) {
			t.Fatal("the first pass must spend its entire budget scanning ordinary names in the retired phase")
		}
		removed += n
	}
	if len(seen) != candidates || removed != 1 {
		t.Fatalf("bounded continuation saw %d of %d, removed %d", len(seen), candidates, removed)
	}
}

func TestPruneReportsExpiredPassBeforeScratch(t *testing.T) {
	for _, expireEarly := range []bool{true, false} {
		ctx, cancel := context.WithCancel(t.Context())
		maintenanceCalled := false
		if expireEarly {
			cancel()
		}
		err := completePruneMaintenance(ctx, nil, func(context.Context) error {
			maintenanceCalled = true
			cancel()
			return nil
		}, func(context.Context) error {
			t.Fatal("scratch ran after pass expired")
			return nil
		})
		cancel()
		if !errors.Is(err, context.Canceled) || maintenanceCalled == expireEarly {
			t.Fatalf("deadline gate lost its cancellation: early=%t, maintenance=%t, err=%v", expireEarly, maintenanceCalled, err)
		}
	}
}

type checkoutFixtureRecordError struct{ error }

func (checkoutFixtureRecordError) CheckoutEligibilityRecordError() {}
func (e checkoutFixtureRecordError) Unwrap() error                 { return e.error }

func TestPruneContinuesPastIndependentEligibilityFailure(t *testing.T) {
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	first := "review_attempt_" + fmt.Sprintf("%032x", 1)
	second := "review_attempt_" + fmt.Sprintf("%032x", 2)
	for _, id := range []string{first, second} {
		if err := root.Mkdir(id, 0700); err != nil {
			t.Fatal(err)
		}
	}
	localFailure := errors.New("fixture checkout eligibility unavailable")
	var cursor pruneCursor
	defer cursor.close()
	var protected string
	n, err := pruneCheckouts(t.Context(), root, &cursor, func(_ context.Context, id string) (bool, error) {
		if protected == "" {
			protected = id // Check that a candidate after the failure advances.
			return false, checkoutFixtureRecordError{localFailure}
		}
		return true, nil
	})
	if n != 1 || !errors.Is(err, localFailure) {
		t.Fatalf("independent error lost or stopped progress: removed %d, error %v", n, err)
	}
	if _, err := root.Stat(protected); err != nil {
		t.Fatal("a checkout with unproven eligibility was not protected", err)
	}
}
