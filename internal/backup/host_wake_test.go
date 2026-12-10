package backup

import (
	"path/filepath"
	"reflect"
	"testing"
)

func TestHostWakeClaimBackupPreservesEnrollment(t *testing.T) {
	f := newRestoreFixture(t)
	path := "/api/v1/projects/" + f.project + "/workers/" + f.worker + "/wake-location"
	f.request(t, "PUT", path, map[string]any{"host_wake": true, "host": "test-host", "kind": "codex", "target": "test-thread"})
	want := restoreRows(t, f.store.DB(), "SELECT project_id,worker_id,generation FROM worker_host_wake_claims")
	if len(want) != 1 {
		t.Fatalf("missing managed enrollment: %v", want)
	}
	bundle := restoreBundle(t, f)
	if _, err := Inspect(t.Context(), bundle.Path); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(t.TempDir(), "inactive")
	if _, err := Restore(t.Context(), bundle.Path, dest); err != nil {
		t.Fatal(err)
	}
	if got := generationRead(t, dest, "SELECT project_id,worker_id,generation FROM worker_host_wake_claims"); !reflect.DeepEqual(got, want) {
		t.Fatalf("restored enrollment %v want %v", got, want)
	}
}
