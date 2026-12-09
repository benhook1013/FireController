package server_test

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/benhook1013/FireController/internal/presentation"
)

func TestWorkerCursorValidationPrecedesAppearanceRead(t *testing.T) {
	f := setup(t)
	project := f.project(t, "owner/one")
	f.worker(t, project, "Alpha")
	f.worker(t, project, "Beta")
	if err := presentation.EnsureSchema(t.Context(), f.store); err != nil {
		t.Fatal(err)
	}
	path := "/api/v1/projects/" + project + "/workers?limit=1"
	first := require(t, request(f.handler, http.MethodGet, path, f.admin, "", "", ""), http.StatusOK)
	cursor, ok := first["cursor"].(string)
	if !ok || cursor == "" {
		t.Fatalf("fixture did not return a display cursor: %v", first)
	}
	if _, err := f.store.DB().ExecContext(t.Context(), `INSERT INTO project_presentations(project_id,revision,state_json) VALUES(?,1,?)`, project, strings.Repeat(" ", 256<<10)); err != nil {
		t.Fatal(err)
	}
	require(t, request(f.handler, http.MethodGet, path+"&cursor=invalid", f.admin, "", "", ""), http.StatusBadRequest)
	require(t, request(f.handler, http.MethodGet, path+"&cursor="+url.QueryEscape(cursor), f.admin, "", "", ""), http.StatusServiceUnavailable)
}
