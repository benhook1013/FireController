package reviewprocess

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestCaptureProvesExitDespiteInvalidOutputOrTimeout(t *testing.T) {
	if !processGroupsSupported {
		t.Skip("owned process groups are unavailable on this platform")
	}
	for _, tc := range []struct {
		script   string
		exitCode int
		timeout  bool
	}{
		{script: "echo invalid; exit 0", exitCode: 0},
		{script: "exit 7", exitCode: 7},
		// The leader-only case proves Capture.Exited independently of an
		// adopted zombie. The owned-process-group timeout test separately
		// records a real descendant and proves it stopped.
		{script: "exec sleep 30", exitCode: -1, timeout: true},
	} {
		t.Run(tc.script, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "process")
			if err := os.WriteFile(path, []byte("#!/bin/sh\n"+tc.script+"\n"), 0700); err != nil {
				t.Fatal(err)
			}
			r := &Runner{executable: path, now: time.Now}
			ctx, cancel := context.WithCancel(t.Context())
			var deadline context.CancelFunc
			if tc.timeout {
				ctx, deadline = context.WithTimeout(ctx, time.Second)
				defer deadline()
			}
			defer cancel()
			result := r.run(ctx, dir, nil, 1024, 1024)
			if !result.capture.Started || !result.capture.Exited {
				t.Fatalf("exit not proven: %+v", result.capture)
			}
			if tc.timeout {
				if !errors.Is(ctx.Err(), context.DeadlineExceeded) || result.err == nil || result.capture.ExitCode != tc.exitCode {
					t.Fatalf("fixture did not prove deadline interruption: ctx=%v result=%+v", ctx.Err(), result)
				}
			} else if ctx.Err() != nil || result.err != nil || result.capture.ExitCode != tc.exitCode {
				t.Fatalf("ordinary exit misclassified: ctx=%v result=%+v", ctx.Err(), result)
			}
		})
	}
	r := &Runner{executable: "/missing/executable", now: time.Now}
	result := r.run(context.Background(), t.TempDir(), nil, 1024, 1024)
	if result.capture.Exited || result.capture.Started {
		t.Fatal("failed start claims exit")
	}
}
