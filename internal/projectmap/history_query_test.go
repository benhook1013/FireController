package projectmap

import (
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/FireController-FireDevOps/FireController/internal/core"
	"github.com/FireController-FireDevOps/FireController/internal/jobs"
)

func TestHistoryContinuationUsesRevisionIndexRange(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	store, err := core.Open(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err = jobs.EnsureSchema(t.Context(), store); err != nil {
		t.Fatal(err)
	}
	if err = EnsureSchema(t.Context(), store); err != nil {
		t.Fatal(err)
	}
	for name, queryFor := range map[string]func(string, string, int64, int) (string, []any){
		"entry": entryHistoryQuery, "association": associationHistoryQuery,
	} {
		t.Run(name, func(t *testing.T) {
			// Explain the exact construction used by the HTTP handler, against
			// the installed domain schema. A continuation must seek below its
			// cursor rather than visit all newer rows in the scoped history.
			query, args := queryFor("project", "record", 50, 26)
			rows, err := store.DB().QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+query, args...)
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
			if !strings.Contains(plan, "revision<?") || strings.Contains(plan, "USE TEMP B-TREE") {
				t.Fatalf("history continuation lacks a revision index range: %s", plan)
			}
		})
	}
}

func TestImportRecordSQLProjectionBoundsStoredBytesBeforeDecoding(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := t.Context()
	// Only the SQL projection is under test. Keep rows even when their JSON
	// is deliberately out of bounds, and compare each exact read path.
	if _, err = db.ExecContext(ctx, `
	CREATE TABLE project_map_import_sources(project_id TEXT,source_key TEXT,revision INTEGER,record_json TEXT,PRIMARY KEY(project_id,source_key));
	CREATE TABLE project_map_import_history(project_id TEXT,source_key TEXT,revision INTEGER,record_json TEXT,actor_id TEXT,worker_id TEXT,created_at TEXT,PRIMARY KEY(project_id,source_key,revision));`); err != nil {
		t.Fatal(err)
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	wantRecord, err := decodeImportRecord(prePositionImportRecord)
	if err != nil {
		t.Fatal(err)
	}
	inBound := prePositionImportRecord
	oversized := `{"value":"` + strings.Repeat("界", MaxImportRecordBytes/3) + `"}`
	if len(oversized) <= MaxImportRecordBytes || utf8.RuneCountInString(oversized) >= MaxImportRecordBytes {
		t.Fatal("fixture does not distinguish SQL byte and character lengths")
	}
	for _, tc := range []struct {
		source, body string
		inBounds     bool
	}{{wantRecord.SourceKey, inBound, true}, {"wide", oversized, false}} {
		if _, err = tx.ExecContext(ctx, `INSERT INTO project_map_import_sources VALUES('project',?,1,?)`, tc.source, tc.body); err != nil {
			t.Fatal(err)
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO project_map_import_history VALUES('project',?,1,?,?,?,?)`, tc.source, tc.body, wantRecord.ActorID, wantRecord.WorkerID, wantRecord.CreatedAt); err != nil {
			t.Fatal(err)
		}
		for _, revision := range []int64{0, 1} {
			var rowRevision int64
			var raw, actor, worker, at sql.NullString
			err = importRecordRow(ctx, tx, "project", tc.source, revision).Scan(&rowRevision, &raw, &actor, &worker, &at)
			if err != nil || rowRevision != 1 || raw.Valid != tc.inBounds || (raw.Valid && raw.String != tc.body) {
				t.Fatalf("source %s revision %d: SQL returned %d bytes, non-null %v: %v", tc.source, revision, len(raw.String), raw.Valid, err)
			}
		}
	}
	// A missing current pointer with historical records is storage damage,
	// but the explicitly requested retained revision still reads its row.
	if _, err = tx.ExecContext(ctx, `DELETE FROM project_map_import_sources WHERE source_key=?`, wantRecord.SourceKey); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		key      string
		revision int64
		want     string
	}{{wantRecord.SourceKey, 0, "storage_unavailable"}, {"missing", 0, "not_found"}, {wantRecord.SourceKey, 2, "not_found"}} {
		_, err := readImportRecord(ctx, tx, "project", tc.key, tc.revision)
		var failure *core.Error
		if !errors.As(err, &failure) || failure.Code != tc.want {
			t.Fatalf("source %s revision %d got %v, want %s", tc.key, tc.revision, err, tc.want)
		}
	}
	captured, err := readImportRecord(ctx, tx, "project", wantRecord.SourceKey, 1)
	if err != nil {
		t.Fatal(err)
	}
	got, err := json.Marshal(captured)
	if err != nil || string(got) != inBound {
		t.Fatal("exact historical record changed after removing its current pointer", err)
	}
}
