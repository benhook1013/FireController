package reviewexec

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// A ready front is not a promise of automatic selection. The read separates
// lanes planning will pick from ones it already consumed or never runs.
func TestFrontsReadySelectionDistinguishesAutomaticRetainedAndManual(t *testing.T) {
	f := frontFixture(t)
	reader := &refreshTestReader{}
	frontClose(t, f, 2, "cli", "front-selection-close-cli-two")
	expected := int64(99)
	r, _ := selectionEnqueue(t, f, "front-selection-cli", "cli", &expected)
	selectionNext(t, f, reader)
	cli := frontChannel(t, frontRead(t, f), "cli")
	if cli.State != "ready" || cli.PullNumber != 4 || cli.Selection != "manual" {
		t.Fatal("automatic-off lane should be ready to request", cli)
	}
	laneSelectionMatches(t, f, 4, "manual")
	if hosted := frontChannel(t, frontRead(t, f), "hosted"); hosted.State == "ready" && hosted.Selection != "manual" {
		t.Fatal("hosted lane should follow its own automatic setting", hosted)
	}
	schedulingCLIEnable(t, f, 0, true)
	if cli = frontChannel(t, frontRead(t, f), "cli"); cli.State != "ready" || cli.Selection != "automatic" {
		t.Fatal("enabled automatic lane should be up next", cli)
	}
	laneSelectionMatches(t, f, 4, "automatic")
	// An earlier automatic selection on this exact PR state consumes the intent.
	var basis string
	if err := f.store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
		var err error
		if basis, err = automaticPullBasisChannel(ctx, tx, attemptProject, 4, "cli"); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO review_automatic_selections(selection_id,project_id,scheduling_revision,basis_sha256,pull_number,pull_basis_sha256,actor_id,worker_id,credential_id) VALUES(?,?,1,?,4,?,'actor','selection-worker','credential')`, r.ID, attemptProject, basis, basis)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if cli = frontChannel(t, frontRead(t, f), "cli"); cli.State != "ready" || cli.Selection != "retained" {
		t.Fatal("consumed automatic intent should not read as up next", cli)
	}
	laneSelectionMatches(t, f, 4, "retained")
}

// The lane diagnostic reports the browser front's selection only on explicit
// opt-in, so strict older clients keep reading the original shape.
func laneSelectionMatches(t *testing.T, f *attemptFixture, pull int64, want string) {
	t.Helper()
	scope := selectionScope(t, f, attemptProject, f.writer, "read")
	selection := func(out LaneDiagnostic) string {
		for _, c := range out.Candidates {
			if c.PullNumber == pull {
				if c.LocalState != "locally_ready" {
					t.Fatal("candidate not locally ready", c)
				}
				return c.Selection
			}
		}
		t.Fatal("missing candidate", pull)
		return ""
	}
	plain, err := f.e.ReadLaneDiagnostic(t.Context(), scope, "cli")
	if err != nil || selection(plain) != "" {
		t.Fatal("default diagnostic gained selection", plain, err)
	}
	opted, err := f.e.ReadLaneDiagnosticSelection(t.Context(), scope, "cli")
	if err != nil || selection(opted) != want {
		t.Fatal("opt-in diagnostic selection", want, opted, err)
	}
	mux := http.NewServeMux()
	f.e.Register(mux)
	path := "/api/v1/projects/" + attemptProject + "/reviews/lanes/cli/diagnostics"
	w := runHTTPCall(t, f, mux, "GET", path, "", "", "")
	if w.Code != 200 || strings.Contains(w.Body.String(), `"selection"`) {
		t.Fatal("default HTTP shape changed", w.Code, w.Body.String())
	}
	w = runHTTPCall(t, f, mux, "GET", path+"?include_selection=true", "", "", "")
	var out LaneDiagnostic
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &out) != nil || selection(out) != want {
		t.Fatal("opt-in HTTP selection", w.Code, w.Body.String())
	}
	for _, query := range []string{"?include_selection=false", "?include_selection=true&include_selection=true"} {
		if w = runHTTPCall(t, f, mux, "GET", path+query, "", "", ""); w.Code != 400 {
			t.Fatal("bad opt-in accepted", query, w.Code)
		}
	}
}
