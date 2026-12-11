//go:build unix || windows

package reviewworkspace

import (
	"context"
	"os"
	"os/exec"
	"testing"
	"time"
)

func TestBoundedFetchInvocationProvesCleanWriterExit(t *testing.T) {
	if os.Getenv("FC_TEST_FETCH_DISPOSAL_CHILD") == "1" {
		return
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, self, "-test.run=^TestBoundedFetchInvocationProvesCleanWriterExit$")
	command.Env = append(os.Environ(), "FC_TEST_FETCH_DISPOSAL_CHILD=1")
	command.WaitDelay = time.Second
	if disposed, err := runFetchWithCustody(command); err != nil || !disposed {
		t.Fatalf("ordinary owned writer did not supply disposal evidence: %v (%v)", err, disposed)
	}
}
