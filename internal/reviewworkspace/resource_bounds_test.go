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
	// Choose the final entry in this ordinary directory's observed order,
	// rather than assuming host-specific ReadDir ordering.
	order, err := root.Open(".")
	if err != nil {
		t.Fatal(err)
	}
	entries, err := order.ReadDir(-1)
	_ = order.Close()
	if err != nil || len(entries) != 5 {
		t.Fatalf("read scan order: %d %v", len(entries), err)
	}
	last := entries[len(entries)-1].Name()
	var cursor pruneCursor
	defer cursor.close()
	for i := range 5 {
		ctx, cancel := context.WithCancel(t.Context())
		n, err := pruneCheckouts(ctx, root, &cursor, func(_ context.Context, id string) (bool, error) {
			if id == last {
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
	for _, entry := range entries {
		_, err := root.Stat(entry.Name())
		if entry.Name() == last && !os.IsNotExist(err) || entry.Name() != last && err != nil {
			t.Fatalf("incorrect cleanup decision for %s: %v", entry.Name(), err)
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
	}{{changedFilesOutputLimit, nil}, {changedFilesOutputLimit + 1, errVerification}} {
		if err := os.WriteFile(script, []byte(fmt.Sprintf("#!/bin/sh\nexec %s -c %d /dev/zero\n", workspaceFixtureShellQuote(head), test.size)), 0700); err != nil {
			t.Fatal(err)
		}
		m := &Manager{git: script}
		if err := m.run(t.Context(), dir, io.Discard, changedFilesOutputLimit); !errors.Is(err, test.want) {
			t.Fatalf("runner output length %d: got %v, want %v", test.size, err, test.want)
		}
	}
}
