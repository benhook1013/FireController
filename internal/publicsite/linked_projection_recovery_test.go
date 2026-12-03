package publicsite

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"
)

// Only deliberately pinned prose may become public, even when source records
// change between preview/apply and exact recovery happens after withdrawal.
func TestLinkedProjectionPrivateEditsAndWithdrawnReplay(t *testing.T) {
	f := newPublicationFixture(t)
	write := func(method, path, key string, input any) []byte {
		t.Helper()
		w := f.call(t, method, path, f.admin, key, input)
		if w.Code != http.StatusOK && w.Code != http.StatusCreated {
			t.Fatalf("synthetic write failed: status=%d", w.Code)
		}
		return append([]byte(nil), w.Body.Bytes()...)
	}
	var job struct{ ID string }
	if json.Unmarshal(write("POST", f.base()+"/jobs", "linked-recovery-create", map[string]any{"title": "PRIVATE original title", "brief": "PRIVATE original brief", "worker_id": f.worker}), &job) != nil || job.ID == "" {
		t.Fatal("job setup failed")
	}
	path := f.base() + "/jobs/" + job.ID
	write("PUT", path+"/summary", "linked-recovery-summary", map[string]any{"expected_job_revision": 1, "expected_revision": 0, "title": "Approved headline", "body": "Approved narrative"})
	input := Approved{Enabled: true, Manifest: testPublicManifest()}
	input.Manifest.JobRefs = []JobRef{{Key: "selected_job", JobID: job.ID, SummaryRevision: 1}}
	input.Manifest.WorkerRefs = []WorkerRef{{Key: "selected_worker", WorkerID: f.worker, Label: "Approved worker"}}
	preview := f.prepare(t, input)
	write("PATCH", path, "linked-recovery-private-edit", map[string]any{"expected_revision": 1, "title": "PRIVATE newer title", "brief": "PRIVATE newer brief", "progress": map[string]any{"summary": "PRIVATE progress"}})
	write("PUT", path+"/summary", "linked-recovery-new-summary", map[string]any{"expected_job_revision": 2, "expected_revision": 1, "title": "PRIVATE unapproved summary", "body": "PRIVATE unapproved narrative"})
	apply := map[string]any{"expected_revision": 0, "enabled": true, "manifest": input.Manifest, "preview_sha256": preview.SHA256}
	original := write("PUT", f.base()+"/publication", "linked-recovery-apply", apply)
	first := f.public(t)
	assertApproved := func(snapshot Snapshot) {
		t.Helper()
		encoded, err := json.Marshal(snapshot)
		if err != nil || bytes.Contains(encoded, []byte("PRIVATE")) || bytes.Contains(encoded, []byte(job.ID)) || bytes.Contains(encoded, []byte(f.worker)) {
			t.Fatal("private source leaked into public projection")
		}
		if len(snapshot.Content.Progress) != 1 || snapshot.Content.Progress[0].Title != "Approved headline" || snapshot.Content.Progress[0].Description != "Approved narrative" {
			t.Fatal("pinned approved source was replaced")
		}
	}
	assertApproved(first)
	write("PATCH", path, "linked-recovery-private-only", map[string]any{"expected_revision": 2, "brief": "PRIVATE latest brief"})
	write("PUT", path+"/summary", "linked-recovery-summary-clear", map[string]any{"expected_job_revision": 3, "expected_revision": 2, "title": "", "body": ""})
	if after := f.public(t); !reflect.DeepEqual(after, first) {
		t.Fatal("private edit or current-summary clear changed approved public state or freshness")
	}
	write("PATCH", path, "linked-recovery-assignment", map[string]any{"expected_revision": 3, "worker_id": "", "status": "blocked"})
	after := f.public(t)
	assertApproved(after)
	if after.Revision != first.Revision+1 || after.Content.Progress[0].Status != "blocked" || len(after.Content.WorkerLanes) != 1 || after.Content.WorkerLanes[0].Status != "idle" || after.Content.WorkerLanes[0].Headline != "" || len(after.Content.WorkerLanes[0].Milestones) != 0 {
		t.Fatal("approved live status/assignment projection was not updated atomically")
	}
	write("POST", f.base()+"/publication/unpublish", "linked-recovery-withdraw", map[string]any{"expected_revision": 1})
	if replay := write("PUT", f.base()+"/publication", "linked-recovery-apply", apply); !bytes.Equal(replay, original) {
		t.Fatal("withdrawn exact replay did not recover original receipt")
	}
	if w := f.call(t, "GET", "/api/v1/public/projects/showcase", "", "", nil); w.Code != http.StatusNotFound {
		t.Fatal("historical apply recovery republished withdrawn content")
	}
}

func TestRetainedIdleProjectionSurvivesOrdinaryCapacityRefresh(t *testing.T) {
	f := newPublicationFixture(t)
	write := func(method, path, key string, input any) []byte {
		t.Helper()
		w := f.call(t, method, path, f.admin, key, input)
		if w.Code != http.StatusOK && w.Code != http.StatusCreated {
			t.Fatalf("synthetic write refused: %d: %s", w.Code, w.Body.String())
		}
		return w.Body.Bytes()
	}
	var job struct{ ID string }
	if err := json.Unmarshal(write("POST", f.base()+"/jobs", "capacity-job", map[string]any{"title": "Unassigned", "brief": "Fixture"}), &job); err != nil || job.ID == "" {
		t.Fatal("job setup", err)
	}
	path := f.base() + "/jobs/" + job.ID
	write("PUT", path+"/summary", "capacity-summary", map[string]any{"expected_job_revision": 1, "expected_revision": 0, "title": strings.Repeat("x", 240), "body": "Approved narrative"})
	m := testPublicManifest()
	m.JobRefs = []JobRef{{Key: "selected_job", JobID: job.ID, SummaryRevision: 1}}
	m.WorkerRefs = []WorkerRef{{Key: "idle_worker", WorkerID: f.worker, Label: "Idle worker"}}
	for i := range 34 {
		m.ProjectMap = append(m.ProjectMap, Card{Key: fmt.Sprintf("static_%d", i), Title: fmt.Sprintf("Static %d", i), Links: []Link{}})
	}
	initial, err := json.Marshal(f.prepare(t, Approved{0, true, m}).Content)
	if err != nil {
		t.Fatal(err)
	}
	remaining := MaxContentBytes - 90 - len(initial)
	for i := range m.ProjectMap {
		n := min(8000, remaining)
		m.ProjectMap[i].Description = strings.Repeat("p", n)
		remaining -= n
	}
	if remaining != 0 {
		t.Fatal("fixture item capacity insufficient")
	}
	if w := f.apply(t, Approved{0, true, m}, "capacity-publish"); w.Code != http.StatusOK {
		t.Fatalf("publication: %d %s", w.Code, w.Body.String())
	}
	before := f.public(t)
	encoded, err := json.Marshal(before.Content)
	if err != nil || len(encoded) != MaxContentBytes-90 || len(before.Content.WorkerLanes) != 1 || before.Content.WorkerLanes[0].Status != "idle" || before.Content.WorkerLanes[0].Milestones == nil {
		t.Fatalf("fixture did not publish near capacity with canonical idle array: %d, %v", len(encoded), err)
	}
	write("PATCH", path, "capacity-assignment", map[string]any{"expected_revision": 1, "worker_id": f.worker})
	var code, assigned string
	if err = f.store.DB().QueryRow(`SELECT refresh_error FROM project_publications WHERE project_id=?`, f.project).Scan(&code); err != nil || code != "projection_unavailable" {
		t.Fatalf("fixture did not reach ordinary refresh refusal: %q, %v", code, err)
	}
	if err = f.store.DB().QueryRow(`SELECT worker_id FROM jobs WHERE project_id=? AND id=?`, f.project, job.ID).Scan(&assigned); err != nil || assigned != f.worker {
		t.Fatalf("optional failure changed the authoritative assignment: %q, %v", assigned, err)
	}
	if after := f.public(t); !reflect.DeepEqual(before, after) {
		t.Fatal("optional refresh changed retained content or metadata")
	}
	if err = validatePublicationSnapshot(t, f); err != nil {
		t.Fatalf("last good idle publication refused by snapshot validation: %v", err)
	}
}

// Simulate upgrading a canonical publication written before the new-approval
// restriction on the formerly public size hint. It remains readable verbatim.
func TestRetainedLegacySizeHintDoesNotPermitNewApproval(t *testing.T) {
	f := newPublicationFixture(t)
	m := testPublicManifest()
	if w := f.apply(t, Approved{0, true, m}, "legacy-bootstrap"); w.Code != http.StatusOK {
		t.Fatalf("setup: %d", w.Code)
	}
	before := f.public(t)
	m.Presentation.SuggestedMaxPRFiles = 25
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	before.Content.Presentation.SuggestedMaxPRFiles = 25
	oldContent, err := json.Marshal(before.Content)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.store.DB().Exec(`UPDATE project_publications SET manifest_json=? WHERE project_id=?`, string(b), f.project); err != nil {
		t.Fatal(err)
	}
	if _, err = f.store.DB().Exec(`UPDATE public_project_snapshots SET content_json=? WHERE project_id=?`, string(oldContent), f.project); err != nil {
		t.Fatal(err)
	}
	if got, err := json.Marshal(f.public(t).Content); err != nil || !bytes.Equal(got, oldContent) {
		t.Fatal("anonymous retained bytes changed or refused", err)
	}
	if err = validatePublicationSnapshot(t, f); err != nil {
		t.Fatal("stored legacy publication failed validation", err)
	}
	config := f.call(t, "GET", f.base()+"/publication", f.admin, "", nil)
	if config.Code != http.StatusOK || !bytes.Contains(config.Body.Bytes(), []byte(`"suggested_max_pr_files":25`)) {
		t.Fatal("retained admin read refused", config.Code)
	}
	preview := f.call(t, "POST", f.base()+"/publication/preview", f.admin, "", Approved{1, true, m})
	if preview.Code != http.StatusBadRequest {
		t.Fatal("new approval allowed old hint", preview.Code)
	}
	if got, err := json.Marshal(f.public(t).Content); err != nil || !bytes.Equal(got, oldContent) {
		t.Fatal("refused approval changed old bytes", err)
	}
}
