package core

import (
	"slices"
	"testing"
)

func TestConnectorActsAsGrantedWorkersOnly(t *testing.T) {
	s, _ := multiConnectorFixture(t, 2)
	if _, err := s.DB().Exec(`INSERT INTO workers VALUES('project-00','third','Third')`); err != nil {
		t.Fatal(err)
	}
	tx, err := s.writer.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, step := range []func() error{
		func() error { return BindConnectorCredential(t.Context(), tx, "connector", "project-00", "worker") },
		func() error { return BindConnectorCredential(t.Context(), tx, "connector", "project-01", "worker") },
		func() error { return GrantConnectorWorker(t.Context(), tx, "connector", "project-00", "other-worker") },
	} {
		if err := step(); err != nil {
			t.Fatal(err)
		}
	}
	if err := GrantConnectorWorker(t.Context(), tx, "connector", "project-00", "worker"); err == nil {
		t.Fatal("granted the bound worker twice")
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	access := multiConnectorAccess(t, s)
	if !access.MultiProject || !access.MultiWorker || !slices.Equal(access.Bindings[0].Workers, []string{"worker", "other-worker"}) || !slices.Equal(access.Bindings[1].Workers, []string{"worker"}) {
		t.Fatalf("access = %+v", access)
	}
	for _, tc := range []struct {
		project, worker string
		ok              bool
	}{
		{"project-00", "worker", true},
		{"project-00", "other-worker", true},
		{"project-00", "third", false},
		{"project-01", "other-worker", false},
	} {
		_, err := s.Scope(multiConnectorRequest(s, tc.project, tc.worker), "write")
		if (err == nil) != tc.ok {
			t.Errorf("%s as %s: err=%v, want ok=%v", tc.project, tc.worker, err, tc.ok)
		}
	}

	// A retired additional worker can no longer be acted as.
	if _, err := s.DB().Exec(`INSERT INTO worker_retirements VALUES('project-00','other-worker','2026-12-04T00:00:00Z','admin')`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Scope(multiConnectorRequest(s, "project-00", "other-worker"), "read"); err == nil {
		t.Fatal("retired additional worker still accepted")
	}
	if access := multiConnectorAccess(t, s); access.MultiWorker {
		t.Fatalf("retired worker still listed: %+v", access)
	}
}
