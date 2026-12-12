package reviewruntime

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/FireController-FireDevOps/FireController/internal/reviewexec"
)

func TestPruneCLICapturesRemovesOnlyAgedFinishedAttempts(t *testing.T) {
	f, _, attempt, _ := hostedRetainFixture(t, false)
	data := t.TempDir()
	other := "review_attempt_" + "0123456789abcdef0123456789abcdef"
	var files []string
	for _, dir := range []string{"review-captures", "cli-exhaustion-captures"} {
		if err := os.Mkdir(filepath.Join(data, dir), 0o700); err != nil {
			t.Fatal(err)
		}
		for _, id := range []string{attempt.ID, other} {
			path := filepath.Join(data, dir, id+".json")
			if err := os.WriteFile(path, []byte("{}"), 0o600); err != nil {
				t.Fatal(err)
			}
			files = append(files, path)
		}
	}
	exists := func(path string) bool { _, err := os.Lstat(path); return err == nil }
	aged := time.Now().Add(reviewexec.HostedCaptureRetention + time.Hour)
	// Running attempt: nothing goes, however old.
	if n, err := PruneCLICaptures(t.Context(), f.store, data, aged); err != nil || n != 0 {
		t.Fatal("running attempt lost a CLI capture", n, err)
	}
	if _, err := f.engine.Advance(t.Context(), f.project, attempt.ID, cliAttemptRevision(t, f, attempt.ID), "completed", "review_completed", "100"); err != nil {
		t.Fatal(err)
	}
	// Finished but inside the retention period: nothing goes.
	if n, err := PruneCLICaptures(t.Context(), f.store, data, time.Now()); err != nil || n != 0 {
		t.Fatal("recent attempt lost a CLI capture", n, err)
	}
	if n, err := PruneCLICaptures(t.Context(), f.store, data, aged); err != nil || n != 2 {
		t.Fatal("aged finished captures not removed", n, err)
	}
	if exists(files[0]) || exists(files[2]) || !exists(files[1]) || !exists(files[3]) {
		t.Fatal("wrong files removed")
	}
	if cliCount(t, f.store, `SELECT count(*) FROM review_cli_capture_releases WHERE attempt_id=?`, attempt.ID) != 1 {
		t.Fatal("CLI release not recorded")
	}
	// Idempotent, and a released file left by an interrupted pass is swept.
	if err := os.WriteFile(files[0], []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if n, err := PruneCLICaptures(t.Context(), f.store, data, aged); err != nil || n != 1 || exists(files[0]) {
		t.Fatal("leftover released file not swept", n, err)
	}
}
