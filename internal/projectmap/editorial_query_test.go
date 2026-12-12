package projectmap

import (
	"database/sql"
	"os"
	"strings"
	"testing"

	"github.com/FireController-FireDevOps/FireController/internal/core"
	"github.com/FireController-FireDevOps/FireController/internal/jobs"
)

func TestEditorialPageUsesPositionIndexWithoutSortingBodies(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	store, err := core.Open(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err = jobs.EnsureSchema(t.Context(), store); err != nil {
		t.Fatal(err)
	}
	if err = EnsureSchema(t.Context(), store); err != nil {
		t.Fatal(err)
	}
	for _, query := range []struct {
		name, sql, seek string
		args            []any
	}{
		{"first page", editorialFirstPageQuery, "", []any{maxEntryBytes, "project", 6}},
		{"same position", editorialSamePositionQuery, "id>?", []any{maxEntryBytes, "project", 7, "map_entry_00000000000000000000000000000000", 6}},
		{"later positions", editorialLaterPositionQuery, "<expr>>?", []any{maxEntryBytes, "project", 7, 6}},
	} {
		t.Run(query.name, func(t *testing.T) {
			rows, err := store.DB().QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+query.sql, query.args...)
			if err != nil {
				t.Fatal(err)
			}
			defer rows.Close()
			var plans []string
			for rows.Next() {
				var id, parent, unused int
				var detail string
				if err = rows.Scan(&id, &parent, &unused, &detail); err != nil {
					t.Fatal(err)
				}
				plans = append(plans, detail)
			}
			if err = rows.Err(); err != nil {
				t.Fatal(err)
			}
			plan := strings.Join(plans, "\n")
			t.Log(plan)
			if !strings.Contains(plan, "project_map_entries_editorial_order") || (query.seek != "" && !strings.Contains(plan, query.seek)) || strings.Contains(plan, "TEMP B-TREE") {
				t.Fatal("editorial page lacks an index, required seek, or sort-free plan", plan)
			}
		})
	}
}

func TestEditorialPageSQLProjectionBoundsBodiesBeforeDecoding(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := t.Context()
	if _, err = db.ExecContext(ctx, `CREATE TABLE projects(id TEXT PRIMARY KEY); INSERT INTO projects VALUES ('project');`+mapEntriesVersionOneDDL); err != nil {
		t.Fatal(err)
	}
	const normal = `{"position":7,"description":"retained intact"}`
	oversized := `{"position":7,"description":"` + strings.Repeat("界", maxEntryBytes/3) + `"}`
	if len(oversized) <= maxEntryBytes || len([]rune(oversized)) >= maxEntryBytes {
		t.Fatal("fixture must distinguish a byte bound from a character bound")
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for _, v := range []struct{ id, body string }{{"normal", normal}, {"oversized", oversized}} {
		if _, err := tx.ExecContext(ctx, `INSERT INTO project_map_entries VALUES('project',?,'workstream','title','',0,1,?)`, v.id, v.body); err != nil {
			t.Fatal(err)
		}
	}
	for _, query := range []struct {
		name, sql string
		args      []any
	}{
		{"first page", editorialFirstPageQuery, []any{maxEntryBytes, "project", 3}},
		{"same position", editorialSamePositionQuery, []any{maxEntryBytes, "project", 7, "before", 3}},
		{"later position", editorialLaterPositionQuery, []any{maxEntryBytes, "project", 6, 3}},
	} {
		t.Run(query.name, func(t *testing.T) {
			rows, err := tx.QueryContext(t.Context(), query.sql, query.args...)
			if err != nil {
				t.Fatal(err)
			}
			defer rows.Close()
			for _, want := range []struct {
				id   string
				body sql.NullString
			}{
				{"normal", sql.NullString{String: normal, Valid: true}},
				{"oversized", sql.NullString{}},
			} {
				if !rows.Next() {
					t.Fatalf("missing %s row: %v", want.id, rows.Err())
				}
				var summary Summary
				var body sql.NullString
				var position int64
				if err := rows.Scan(&summary.ID, &summary.Kind, &summary.Title, &summary.State, &summary.Archived, &summary.Revision, &body, &position); err != nil {
					t.Fatal(err)
				}
				if summary.ID != want.id || body != want.body || position != 7 {
					t.Fatalf("projection for %s returned id=%s, %d bytes, non-null=%v, position=%d", want.id, summary.ID, len(body.String), body.Valid, position)
				}
			}
			if rows.Next() || rows.Err() != nil {
				t.Fatalf("unexpected editorial projection tail: %v", rows.Err())
			}
		})
	}
}
