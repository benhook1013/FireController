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
	for _, script := range []string{"echo invalid; exit 0", "exit 7", "exec sleep 30"} {
		t.Run(script, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "process")
			if err := os.WriteFile(path, []byte("#!/bin/sh\n"+script+"\n"), 0700); err != nil {
				t.Fatal(err)
			}
			r := &Runner{executable: path, now: time.Now}
			ctx, cancel := context.WithCancel(t.Context())
			var deadline context.CancelFunc
			if script == "exec sleep 30" {
				ctx, deadline = context.WithTimeout(ctx, time.Second)
				defer deadline()
			}
			defer cancel()
			result := r.run(ctx, dir, nil, 1024, 1024)
			if !result.capture.Started || !result.capture.Exited {
				t.Fatalf("exit not proven: %+v", result.capture)
			}
			if script == "exec sleep 30" {
				if !errors.Is(ctx.Err(), context.DeadlineExceeded) || result.err == nil || result.capture.ExitCode != -1 {
					t.Fatalf("fixture did not prove deadline interruption: ctx=%v result=%+v", ctx.Err(), result)
				}
			} else if ctx.Err() != nil || result.err != nil || (script == "exit 7") != (result.capture.ExitCode == 7) {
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
