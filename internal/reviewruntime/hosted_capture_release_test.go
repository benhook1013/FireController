package reviewruntime

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/benhook1013/FireController/internal/reviewexec"
)

func TestPruneHostedCapturesKeepsEvidenceLatestAndUnfinished(t *testing.T) {
	f, captures, attempt, complete := hostedRetainFixture(t, false)
	pending := hostedRetainClone(t, complete)
	pending.Snapshot.Reviews[0].Body = strings.Replace(pending.Snapshot.Reviews[0].Body, "batch=1/1", "batch=1/2", 1)
	held, err := RetainHosted(t.Context(), captures, f.engine, attempt, pending)
	if err != nil || held.Complete {
		t.Fatal("pending poll not retained", held, err)
	}
	final, err := RetainHosted(t.Context(), captures, f.engine, attempt, complete)
	if err != nil || !final.Complete {
		t.Fatal("final evidence not retained", final, err)
	}
	file := func(ref CaptureReference) string {
		return filepath.Join(captures.root, hostedCaptureFilename(attempt.ID, ref))
	}
	exists := func(ref CaptureReference) bool {
		_, err := os.Lstat(file(ref))
		return err == nil
	}
	later := time.Now().Add(96 * time.Hour)

	// An attempt that is still running keeps every capture, however old.
	aged := time.Now().Add(reviewexec.HostedCaptureRetention + time.Hour)
	if n, err := PruneHostedCaptures(t.Context(), f.store, captures, aged); err != nil || n != 0 || !exists(held.Capture) {
		t.Fatal("unfinished attempt lost a capture", n, err)
	}
	current, err := f.engine.Advance(t.Context(), f.project, attempt.ID, cliAttemptRevision(t, f, attempt.ID), "completed", "review_completed", "100")
	if err != nil || current.State != "completed" {
		t.Fatal(current, err)
	}
	// Inside the grace window nothing is released.
	if n, err := PruneHostedCaptures(t.Context(), f.store, captures, time.Now()); err != nil || n != 0 || !exists(held.Capture) {
		t.Fatal("capture released inside the grace window", n, err)
	}
	n, err := PruneHostedCaptures(t.Context(), f.store, captures, later)
	if err != nil || n != 1 || exists(held.Capture) || !exists(final.Capture) {
		t.Fatal("superseded poll not removed or evidence capture lost", n, err)
	}
	if cliCount(t, f.store, `SELECT count(*) FROM review_hosted_capture_releases WHERE attempt_id=? AND capture_sha256=?`, attempt.ID, held.Capture.SHA256) != 1 ||
		cliCount(t, f.store, `SELECT count(*) FROM review_hosted_observations WHERE attempt_id=?`, attempt.ID) != 2 {
		t.Fatal("release not recorded or observation metadata lost")
	}
	if _, err := captures.Read(t.Context(), attempt.ID, final.Capture); err != nil {
		t.Fatal("evidence capture unreadable", err)
	}
	// Repeating is idempotent, and a file left behind by an interrupted pass is swept.
	if err := os.WriteFile(file(held.Capture), []byte("left behind"), 0600); err != nil {
		t.Fatal(err)
	}
	if n, err := PruneHostedCaptures(t.Context(), f.store, captures, later); err != nil || n != 1 || exists(held.Capture) {
		t.Fatal("leftover released file not swept", n, err)
	}
	if n, err := PruneHostedCaptures(t.Context(), f.store, captures, later); err != nil || n != 0 {
		t.Fatal("repeat pass not idempotent", n, err)
	}
	// Past the retention period the evidence capture goes too; rows stay.
	if n, err := PruneHostedCaptures(t.Context(), f.store, captures, aged); err != nil || n != 1 || exists(final.Capture) {
		t.Fatal("aged evidence capture not removed", n, err)
	}
	if cliCount(t, f.store, `SELECT count(*) FROM review_hosted_capture_releases WHERE attempt_id=?`, attempt.ID) != 2 ||
		cliCount(t, f.store, `SELECT count(*) FROM review_hosted_observations WHERE attempt_id=?`, attempt.ID) != 2 ||
		cliCount(t, f.store, `SELECT count(*) FROM review_execution_evidence WHERE attempt_id=?`, attempt.ID) != 1 {
		t.Fatal("aged release lost database rows")
	}
}

func cliAttemptRevision(t *testing.T, f *cliEvidenceFixture, attemptID string) int64 {
	t.Helper()
	var revision int64
	if err := f.store.DB().QueryRow(`SELECT revision FROM review_execution_attempts WHERE id=?`, attemptID).Scan(&revision); err != nil {
		t.Fatal(err)
	}
	return revision
}
