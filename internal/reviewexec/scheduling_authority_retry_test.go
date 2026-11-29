package reviewexec

import (
	"testing"
	"time"
)

func TestAutomaticHostedSourceRetryRequiresOriginalSchedulingRevision(t *testing.T) {
	f, original := sourceRetryFixture(t)
	scope := selectionScope(t, f, attemptProject, f.writer, "write")
	revision, enabled := int64(1), true
	if _, err := f.e.ConfigureScheduling(t.Context(), scope, "retry-enable-unrelated-cli", SchedulingRequest{ExpectedRevision: &revision, AutomaticHosted: &enabled, AutomaticCLI: &enabled}); err != nil {
		t.Fatal(err)
	}
	if retrySourceDirect(t, f, original, time.Now()) {
		t.Fatal("settings edit shortened the original retry backoff")
	}
	ageSourceRetry(t, f, original.ID)
	if retrySourceDirect(t, f, original, time.Now()) {
		t.Fatal("older completed retry passed the shared scheduling revision guard")
	}
	retained := selectionRead(t, f, original.ID)
	if retained.State != original.State || retained.Revision != original.Revision || retained.OperationID != "" {
		t.Fatal("refusal changed the original source hold", retained)
	}
	if attemptCount(t, f.store, `SELECT count(*) FROM review_operations`) != 0 {
		t.Fatal("refused older retry created an operation")
	}
}

func TestSchedulingWriterKeepsAuthorityGenerationSeparateFromLaneRearm(t *testing.T) {
	f := schedulingFixtureWithQueue(t, []int64{2})
	schedulingEnable(t, f, 0, true)
	scope := selectionScope(t, f, attemptProject, f.writer, "write")
	revision, on := int64(1), true
	if _, err := f.e.ConfigureScheduling(t.Context(), scope, "authority-generation-unrelated-lane", SchedulingRequest{ExpectedRevision: &revision, AutomaticHosted: &on, AutomaticCLI: &on}); err != nil {
		t.Fatal(err)
	}
	schedulingEnable(t, f, 2, true)
	admissionSQL(t, f, `INSERT INTO workers VALUES(?,'replacement-worker','Replacement manager')`, attemptProject)
	continuityConfigure(t, f, 3, true, true)
	schedulingEnable(t, f, 4, true)
	want := []struct{ generation, basis int64 }{{1, 1}, {1, 1}, {1, 3}, {4, 4}, {5, 5}}
	rows, err := f.store.DB().Query(`SELECT json_extract(w.payload_json,'$.generation'),json_extract(s.payload_json,'$.hosted_basis_revision')
 FROM events w JOIN events s ON s.project_id=w.project_id AND s.resource_id=w.resource_id AND s.revision=w.revision AND s.actor_id=w.actor_id AND s.sequence<w.sequence
 WHERE w.project_id=? AND w.event_type=? AND s.event_type='review.scheduling_updated' ORDER BY w.revision`, attemptProject, schedulingAuthorityBoundEvent)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	i := 0
	for rows.Next() {
		var generation, basis int64
		if err := rows.Scan(&generation, &basis); err != nil {
			t.Fatal(err)
		}
		if i >= len(want) || generation != want[i].generation || basis != want[i].basis {
			t.Fatalf("revision %d generation=%d hosted basis=%d", i+1, generation, basis)
		}
		i++
	}
	if rows.Err() != nil || i != len(want) {
		t.Fatal(i, rows.Err())
	}
}
