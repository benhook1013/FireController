package server_test

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/benhook1013/FireController/internal/core"
	"github.com/benhook1013/FireController/internal/presentation"
	"github.com/benhook1013/FireController/internal/server"
)

func TestCoreWorkerDisplayIndexStartupPreservesBothCursorKinds(t *testing.T) {
	f := setup(t)
	project := f.project(t, "owner/one")
	ids := []string{f.worker(t, project, "one"), f.worker(t, project, "two"), f.worker(t, project, "three")}
	slices.Sort(ids)
	if _, err := f.store.DB().ExecContext(t.Context(), `UPDATE workers SET name=CASE id WHEN ? THEN 'Middle' WHEN ? THEN 'Zulu' ELSE 'Alpha' END WHERE project_id=?`, ids[0], ids[1], project); err != nil {
		t.Fatal(err)
	}
	path := "/api/v1/projects/" + project + "/workers"
	r := httptest.NewRequest(http.MethodGet, path, nil)
	r.SetPathValue("project_id", project)
	r.Header.Set("Authorization", "Bearer "+f.admin)
	scope, err := f.store.Scope(r, "read")
	if err != nil {
		t.Fatal(err)
	}
	display := f.store.Cursor(scope, presentation.WorkerOrderCursorKind("workers", "[]"), ids[2])
	legacy := f.store.Cursor(scope, "workers", ids[0])
	if _, err := f.store.DB().ExecContext(t.Context(), `DROP INDEX workers_project_display_name; DELETE FROM metadata WHERE key='schema:worker_display_order'`); err != nil {
		t.Fatal(err)
	}
	if err := f.store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := core.Open(t.Context(), f.dir)
	if err != nil {
		t.Fatal(err)
	}
	f.store = reopened
	mux := server.New(f.store)
	for _, tc := range []struct{ cursor, expected string }{
		{"", ids[2]}, {display, ids[0]}, {legacy, ids[1]},
	} {
		query := path + "?limit=1"
		if tc.cursor != "" {
			query += "&cursor=" + url.QueryEscape(tc.cursor)
		}
		result := require(t, request(mux, http.MethodGet, query, f.admin, "", "", ""), http.StatusOK)
		if item := result["items"].([]any)[0].(map[string]any); item["id"] != tc.expected {
			t.Fatalf("startup changed worker page order, got %v want %s", item, tc.expected)
		}
		if tc.cursor == legacy {
			next, _ := result["cursor"].(string)
			if result["has_more"] != true || next == "" {
				t.Fatalf("legacy cursor ended before the last worker: %+v", result)
			}
			last := require(t, request(mux, http.MethodGet, path+"?limit=1&cursor="+url.QueryEscape(next), f.admin, "", "", ""), http.StatusOK)
			if items := last["items"].([]any); len(items) != 1 || items[0].(map[string]any)["id"] != ids[2] || last["has_more"] != false {
				t.Fatalf("legacy cursor did not continue in ID order: %+v", last)
			}
		}
	}
}

func TestWorkerDisplayOrderWithoutPresentationRowSkipsEmptyRetainedID(t *testing.T) {
	f := setup(t)
	project := f.project(t, "owner/one")
	alpha := f.worker(t, project, "Alpha")
	zulu := f.worker(t, project, "Zulu")
	middle := f.worker(t, project, "Middle")
	if err := presentation.EnsureSchema(t.Context(), f.store); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := f.store.DB().QueryRowContext(t.Context(), `SELECT count(*) FROM project_presentations WHERE project_id=?`, project).Scan(&count); err != nil || count != 0 {
		t.Fatalf("expected implicit presentation, got %d rows: %v", count, err)
	}
	// Retained predecessors can contain an empty worker ID. "After" would
	// then be the empty sentinel if the alphabetic page used it as an anchor.
	if _, err := f.store.DB().ExecContext(t.Context(), `INSERT INTO workers(project_id,id,name) VALUES(?,'','Beta')`, project); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.DB().ExecContext(t.Context(), `INSERT INTO worker_retirements(project_id,worker_id,retired_at,actor_id) VALUES(?,?,?,'test')`, project, middle, "2026-12-05T21:58:00Z"); err != nil {
		t.Fatal(err)
	}
	path := "/api/v1/projects/" + project + "/workers"
	for _, tc := range []struct {
		query string
		ids   []string
	}{{"limit=1", []string{alpha, zulu}}, {"limit=1&include_retired=true", []string{alpha, middle, zulu}}} {
		t.Run(tc.query, func(t *testing.T) {
			cursor := ""
			for i, id := range tc.ids {
				query := path + "?" + tc.query
				if cursor != "" {
					query += "&cursor=" + url.QueryEscape(cursor)
				}
				result := require(t, request(f.handler, http.MethodGet, query, f.admin, "", "", ""), http.StatusOK)
				items := result["items"].([]any)
				if len(items) != 1 || items[0].(map[string]any)["id"] != id ||
					items[0].(map[string]any)["retired"] == true != (id == middle) {
					t.Fatalf("page %d was %v, want %s (retired=%v)", i+1, items, id, id == middle)
				}
				cursor, _ = result["cursor"].(string)
				more := i+1 < len(tc.ids)
				if result["has_more"] != more || (cursor != "") != more {
					t.Fatalf("page %d cursor/has_more inconsistent (want more=%v): %v", i+1, more, result)
				}
			}
		})
	}
}

func TestWorkerDisplayCursorContinuesLongRetainedID(t *testing.T) {
	f := setup(t)
	project := f.project(t, "owner/one")
	longID := strings.Repeat("w", 2840)
	next := f.worker(t, project, "Zulu")
	if _, err := f.store.DB().ExecContext(t.Context(), `INSERT INTO workers(project_id,id,name) VALUES(?,?,'Alpha')`, project, longID); err != nil {
		t.Fatal(err)
	}
	path := "/api/v1/projects/" + project + "/workers"
	requestScope := httptest.NewRequest(http.MethodGet, path, nil)
	requestScope.SetPathValue("project_id", project)
	requestScope.Header.Set("Authorization", "Bearer "+f.admin)
	scope, err := f.store.Scope(requestScope, "read")
	if err != nil {
		t.Fatal(err)
	}
	if legacy := f.store.Cursor(scope, "workers", longID); len(legacy) > 4096 {
		t.Fatal("fixture must be within the existing cursor budget before display-filter overhead")
	}
	first := require(t, request(f.handler, http.MethodGet, path+"?limit=1", f.admin, "", "", ""), http.StatusOK)
	cursor, _ := first["cursor"].(string)
	if items := first["items"].([]any); len(items) != 1 || items[0].(map[string]any)["id"] != longID || first["has_more"] != true || len(cursor) <= 4096 {
		t.Fatalf("first page did not yield the expected long display cursor (length %d)", len(cursor))
	}
	second := require(t, request(f.handler, http.MethodGet, path+"?limit=1&cursor="+url.QueryEscape(cursor), f.admin, "", "", ""), http.StatusOK)
	if items := second["items"].([]any); len(items) != 1 || items[0].(map[string]any)["id"] != next || second["has_more"] != false {
		t.Fatalf("display cursor did not continue at next worker: %+v", second)
	}
}
