//go:build unix

package reviewworkspace

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func TestFetchCustodyDoesNotDisposeWhileOwnedChildRemains(t *testing.T) {
	const key = "FC_TEST_FETCH_CUSTODY_MODE"
	const stopKey = "FC_TEST_FETCH_CUSTODY_STOP"
	args := []string{"-test.run=^TestFetchCustodyDoesNotDisposeWhileOwnedChildRemains$"}
	switch os.Getenv(key) {
	case "child":
		command := exec.Command(os.Args[0], args...)
		command.Env = append(os.Environ(), key+"=leaf")
		if err := command.Start(); err != nil {
			t.Fatal(err)
		}
		if err := command.Process.Release(); err != nil {
			t.Fatal(err)
		}
		return
	case "leaf":
		// End automatically so this harmless marker fixture cannot leave
		// a background process running if the test exits unexpectedly.
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(os.Getenv(stopKey)); err == nil {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		return
	}
	signal := filepath.Join(t.TempDir(), "done")
	defer os.WriteFile(signal, nil, 0o600)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, os.Args[0], args...)
	command.Env = append(os.Environ(), key+"=child", stopKey+"="+signal)
	disposed, observe, err := runFetchWithObservation(command)
	if err != nil || disposed || observe == nil || observe() {
		t.Fatalf("live owned child was not treated conservatively: disposed=%v err=%v", disposed, err)
	}
	// The ordinary no-child test separately verifies positive disposal.
	// This fixture does not assume PID 1 immediately reaps orphaned children.
}
