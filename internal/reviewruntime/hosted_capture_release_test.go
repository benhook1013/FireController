package reviewruntime

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/FireController-FireDevOps/FireController/internal/reviewexec"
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

	// Raw internals go only once the PR has closed: the released superseded
	// poll, its release row and its event. The evidence observation stays and
	// the journal reads on from the marker.
	for _, stmt := range []string{
		`INSERT INTO review_snapshots(project_id,snapshot_id,revision,repository_id,source,observed_at,recorded_at,payload_sha256) VALUES(?1,'review_snapshot_closed',1,901,'native-executor','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z','` + strings.Repeat("a", 64) + `')`,
		`INSERT INTO review_pull_versions(project_id,number,version_revision,title,state,head_sha,base_ref,base_sha,ci_state,mergeability,complete,run_count,attempt_count,recent_runs_json,latest_attempts_json) VALUES(?1,2,1,'Retained','open','','main','','success','mergeable',1,0,0,'[]','[]')`,
		`INSERT INTO review_pull_memberships(project_id,number,start_revision,end_revision,version_revision,position) VALUES(?1,2,1,NULL,1,0)`,
		`INSERT INTO review_current_pulls(project_id,number,start_revision,position) VALUES(?1,2,1,0)`,
	} {
		if _, err := f.store.DB().Exec(stmt, f.project); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := reviewexec.PruneHostedObservations(t.Context(), f.store, aged, false); err != nil || n.Observations != 0 {
		t.Fatal("observations of an open PR pruned", n, err)
	}
	if _, err := f.store.DB().Exec(`UPDATE review_pull_versions SET state='merged'`); err != nil {
		t.Fatal(err)
	}
	if n, err := reviewexec.PruneHostedObservations(t.Context(), f.store, aged, true); err != nil || n != (reviewexec.HostedObservationPruneReport{Attempts: 1, Observations: 1, Releases: 1, Events: 1}) ||
		cliCount(t, f.store, `SELECT count(*) FROM review_hosted_observations WHERE attempt_id=?`, attempt.ID) != 2 {
		t.Fatal("dry run did not count exactly or deleted rows", n, err)
	}
	if n, err := reviewexec.PruneHostedObservations(t.Context(), f.store, aged, false); err != nil || n != (reviewexec.HostedObservationPruneReport{Attempts: 1, Observations: 1, Releases: 1, Events: 1}) {
		t.Fatal("closed PR internals not pruned", n, err)
	}
	if cliCount(t, f.store, `SELECT count(*) FROM review_hosted_observations WHERE attempt_id=? AND capture_sha256=?`, attempt.ID, final.Capture.SHA256) != 1 ||
		cliCount(t, f.store, `SELECT count(*) FROM review_hosted_capture_releases WHERE attempt_id=?`, attempt.ID) != 1 ||
		cliCount(t, f.store, `SELECT count(*) FROM events WHERE event_type='review.capture_observed'`) != 1 ||
		cliCount(t, f.store, `SELECT pruned_through FROM review_hosted_observation_prunes WHERE attempt_id=?`, attempt.ID) != 1 ||
		cliCount(t, f.store, `SELECT count(*) FROM review_execution_evidence WHERE attempt_id=?`, attempt.ID) != 1 {
		t.Fatal("pruning removed the wrong rows")
	}
	if observations, err := f.engine.ReadHostedObservations(t.Context(), f.project, attempt.ID); err != nil || len(observations) != 1 || observations[0].Position != 2 {
		t.Fatal("pruned journal unreadable", observations, err)
	}
	if n, err := reviewexec.PruneHostedObservations(t.Context(), f.store, aged, false); err != nil || n.Observations != 0 {
		t.Fatal("repeat prune not idempotent", n, err)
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

// An undecided unread Hosted review keeps its capture past the retention period
// while its PR is open, so an agent can still recover it. A decision, or the
// PR closing, lets the ordinary rule release it.
func TestPruneHostedCapturesKeepsUndecidedUnreadReview(t *testing.T) {
	f, captures, attempt, complete := hostedRetainFixture(t, false)
	pending := hostedRetainClone(t, complete)
	pending.Snapshot.Reviews[0].Body = strings.Replace(pending.Snapshot.Reviews[0].Body, "batch=1/1", "batch=1/2", 1)
	held, err := RetainHosted(t.Context(), captures, f.engine, attempt, pending)
	if err != nil || held.Complete {
		t.Fatal("pending poll not retained", held, err)
	}
	for _, stmt := range []string{
		`UPDATE review_execution_attempts SET state='failed' WHERE id=?1`,
		`UPDATE review_operations SET state='failed',reason='hosted_finished_incomplete' WHERE attempt_id=?1`,
	} {
		if _, err := f.store.DB().Exec(stmt, attempt.ID); err != nil {
			t.Fatal(err)
		}
	}
	exists := func() bool {
		_, err := os.Lstat(filepath.Join(captures.root, hostedCaptureFilename(attempt.ID, held.Capture)))
		return err == nil
	}
	aged := time.Now().Add(reviewexec.HostedCaptureRetention + time.Hour)
	if n, err := PruneHostedCaptures(t.Context(), f.store, captures, aged); err != nil || n != 0 || !exists() {
		t.Fatal("undecided unread capture released", n, err)
	}
	var operation string
	if err := f.store.DB().QueryRow(`SELECT id FROM review_operations WHERE attempt_id=?`, attempt.ID).Scan(&operation); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.DB().Exec(`INSERT INTO review_hosted_unread_releases(attempt_id,project_id,operation_id,reason,actor_id,released_at) VALUES(?,?,?,?,?,?)`, attempt.ID, f.project, operation, "Cannot be decoded.", "principal_test", time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	if n, err := PruneHostedCaptures(t.Context(), f.store, captures, aged); err != nil || n != 1 || exists() {
		t.Fatal("released unread capture kept", n, err)
	}
}
