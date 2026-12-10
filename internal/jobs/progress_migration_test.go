package jobs

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/benhook1013/FireController/internal/core"
)

func oldProgressStore(t *testing.T) *core.Store {
	t.Helper()
	return oldProgressStoreWithEncoding(t, "")
}

func oldProgressStoreWithEncoding(t *testing.T, encoding string) *core.Store {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "old-jobs")
	if encoding != "" {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, "firecontroller.sqlite")
		db, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		_, initErr := db.ExecContext(t.Context(), "PRAGMA encoding='"+encoding+"'; CREATE TABLE fixture_encoding(x); DROP TABLE fixture_encoding")
		if err := db.Close(); initErr != nil || err != nil {
			t.Fatal(initErr, err)
		}
		if err := os.Chmod(path, 0600); err != nil {
			t.Fatal(err)
		}
	}
	s, err := core.Open(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	if encoding != "" {
		var got string
		if err := s.DB().QueryRowContext(t.Context(), "PRAGMA encoding").Scan(&got); err != nil || got != encoding {
			t.Fatalf("created SQLite fixture encoding %q; want %q: %v", got, encoding, err)
		}
	}
	if err = s.EnsureSchema(t.Context(), "jobs", schemaMigrations()[:7]...); err != nil {
		t.Fatal(err)
	}
	if _, err = s.DB().Exec(`INSERT INTO projects VALUES('project_old','Old',991,'synthetic/old');INSERT INTO jobs VALUES('project_old','job_old','Original title','Original brief',NULL,'active',4,'2026-01-01T00:00:00Z','2026-01-01T00:00:10Z');INSERT INTO jobs VALUES('project_old','job_empty','Empty','No old progress',NULL,'parked',2,'2026-01-01T00:00:00Z','2026-01-01T00:00:10Z');INSERT INTO job_history VALUES('project_old','job_old',1,'original-actor','{"original":"immutable legacy audit"}','2026-01-01T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	return s
}
func seedLegacyCheckpoint(t *testing.T, s *core.Store, id, summary, next, blocker, at string) {
	t.Helper()
	if _, err := s.DB().Exec(`INSERT INTO job_checkpoints(id,project_id,job_id,job_revision,actor_id,worker_id,done,next,blocker,evidence_json,created_at) VALUES(?,'project_old','job_old',2,'checkpoint-actor','',?,?,?,'[]',?)`, id, summary, next, blocker, at); err != nil {
		t.Fatal(err)
	}
}
func seedLegacyUpdate(t *testing.T, s *core.Store, id, body, refs, at string) {
	t.Helper()
	if _, err := s.DB().Exec(`INSERT INTO job_updates(id,project_id,job_id,job_revision,actor_id,worker_id,body,evidence_json,created_at) VALUES(?,'project_old','job_old',3,'update-actor','',?,?,?)`, id, body, refs, at); err != nil {
		t.Fatal(err)
	}
}
func progressSourceRows(t *testing.T, s *core.Store, additionalTables ...string) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, table := range append([]string{"jobs", "job_history", "job_checkpoints", "job_updates"}, additionalTables...) {
		rows, err := s.DB().Query(`SELECT * FROM ` + table + ` ORDER BY rowid`)
		if err != nil {
			t.Fatal(err)
		}
		cols, _ := rows.Columns()
		var records [][]any
		for rows.Next() {
			v := make([]any, len(cols))
			dest := make([]any, len(cols))
			for i := range v {
				dest[i] = &v[i]
			}
			if err = rows.Scan(dest...); err != nil {
				t.Fatal(err)
			}
			records = append(records, v)
		}
		if err = rows.Err(); err != nil {
			t.Fatal(err)
		}
		rows.Close()
		raw, _ := json.Marshal(records)
		out[table] = string(raw)
	}
	return out
}
func validateProgressStore(t *testing.T, s *core.Store) {
	t.Helper()
	tx, err := s.DB().BeginTx(t.Context(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := ValidateProgressSnapshot(t.Context(), tx); err != nil {
		t.Fatal(err)
	}
}
func TestUnifiedProgressMigrationReplaysActualTimesAndPreservesArchives(t *testing.T) {
	s := oldProgressStore(t)
	seedLegacyCheckpoint(t, s, "checkpoint-new", "checkpoint summary", "next unchanged", "blocker unchanged", "2026-01-01T00:00:02Z")
	seedLegacyCheckpoint(t, s, "checkpoint-old", "earlier", "earlier next", "earlier blocker", "2026-01-01T01:00:01+01:00")
	seedLegacyUpdate(t, s, "update-final", "new narrative", "[\"original-ref\"]", "2026-01-01T00:00:03Z")
	// The predecessor wrote authenticated worker identities unchanged.
	if _, err := s.DB().Exec(`UPDATE job_checkpoints SET worker_id='legacy/worker';
		UPDATE job_updates SET worker_id='retained worker'`); err != nil {
		t.Fatal(err)
	}
	before := progressSourceRows(t, s)
	if err := EnsureSchema(t.Context(), s); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before, progressSourceRows(t, s)) {
		t.Fatal("migration rewrote source archives/job identity/history")
	}
	got, rev, err := readProgress(t.Context(), s.DB(), "project_old", "job_old", 4)
	if err != nil || got.Summary != "new narrative" || got.Next != "next unchanged" || got.Blocker != "blocker unchanged" || !reflect.DeepEqual(got.Evidence, []string{"original-ref"}) || rev != 3 {
		t.Fatal("migration lost latest composite progress", got, rev, err)
	}
	empty, rev, err := readProgress(t.Context(), s.DB(), "project_old", "job_empty", 2)
	if err != nil || !reflect.DeepEqual(empty, emptyProgress()) || rev != 2 {
		t.Fatal("empty current migration fabricated progress", err)
	}
	var count, emptyCount int
	if err := s.DB().QueryRow(`SELECT count(*) FROM job_progress_history`).Scan(&count); err != nil || count != 3 {
		t.Fatal(count, err)
	}
	if err := s.DB().QueryRow(`SELECT count(*) FROM job_progress_history WHERE job_id='job_empty'`).Scan(&emptyCount); err != nil || emptyCount != 0 {
		t.Fatal("fabricated empty history", err)
	}
	var firstSummary string
	if err := s.DB().QueryRow(`SELECT summary FROM job_progress_history ORDER BY sequence LIMIT 1`).Scan(&firstSummary); err != nil || firstSummary != "earlier" {
		t.Fatal("timezone/input sequence selected wrong chronological source", firstSummary, err)
	}
	var checkpointWorker, updateWorker string
	if err := s.DB().QueryRow(`SELECT
		(SELECT worker_id FROM job_progress_history WHERE summary='checkpoint summary'),
		(SELECT worker_id FROM job_progress_history WHERE summary='new narrative')`).Scan(&checkpointWorker, &updateWorker); err != nil ||
		checkpointWorker != "legacy/worker" || updateWorker != "retained worker" {
		t.Fatal("conversion lost exact predecessor worker attribution", checkpointWorker, updateWorker, err)
	}
	validateProgressStore(t, s)
	if err := EnsureSchema(t.Context(), s); err != nil {
		t.Fatal(err)
	}
	var again int
	s.DB().QueryRow(`SELECT count(*) FROM job_progress_history`).Scan(&again)
	if again != count {
		t.Fatal("restart duplicated conversion")
	}
}
func TestUnifiedProgressMigrationOverflowRetainsWholeNewestRecord(t *testing.T) {
	s := oldProgressStore(t)
	next, blocker := strings.Repeat("n", 8192), strings.Repeat("b", 4096)
	seedLegacyCheckpoint(t, s, "checkpoint-large", "old summary", next, blocker, "2026-01-01T00:00:01Z")
	body := strings.Repeat("u", 8192)
	refs := []string{strings.Repeat("r", 1024)}
	raw, _ := json.Marshal(refs)
	seedLegacyUpdate(t, s, "update-large", body, string(raw), "2026-01-01T00:00:02Z")
	before := progressSourceRows(t, s)
	if err := EnsureSchema(t.Context(), s); err != nil {
		t.Fatal(err)
	}
	got, _, err := readProgress(t.Context(), s.DB(), "project_old", "job_old", 4)
	if err != nil || got.Summary != body || got.Next != "" || got.Blocker != "" || !reflect.DeepEqual(got.Evidence, refs) {
		t.Fatal("overflow shortened or combined unbounded newest record", err)
	}
	var priorNext, priorBlocker string
	if err := s.DB().QueryRow(`SELECT next,blocker FROM job_progress_history ORDER BY sequence LIMIT 1`).Scan(&priorNext, &priorBlocker); err != nil || priorNext != next || priorBlocker != blocker {
		t.Fatal("fallback lost earlier full canonical progress", err)
	}
	if !reflect.DeepEqual(before, progressSourceRows(t, s)) {
		t.Fatal("overflow conversion rewrote original archives")
	}
	validateProgressStore(t, s)
}
func TestUnifiedProgressMigrationMalformedSourceRollsBackSchemaAndRetries(t *testing.T) {
	s := oldProgressStore(t)
	seedLegacyUpdate(t, s, "bad-update", "valid old body", "null", "2026-01-01T00:00:02Z")
	before := progressSourceRows(t, s)
	if err := EnsureSchema(t.Context(), s); err == nil {
		t.Fatal("malformed original accepted")
	}
	var version string
	if err := s.DB().QueryRow(`SELECT value FROM metadata WHERE key='schema:jobs'`).Scan(&version); err != nil {
		t.Fatal(err)
	}
	var tables int
	if err := s.DB().QueryRow(`SELECT count(*) FROM sqlite_schema WHERE name IN ('job_progress','job_progress_history')`).Scan(&tables); err != nil {
		t.Fatal(err)
	}
	if version != "7" || tables != 0 || !reflect.DeepEqual(before, progressSourceRows(t, s)) {
		t.Fatal("failed migration partially upgraded or rewrote source", version, tables)
	}
	if _, err := s.DB().Exec(`UPDATE job_updates SET evidence_json='[]'`); err != nil {
		t.Fatal(err)
	}
	if err := EnsureSchema(t.Context(), s); err != nil {
		t.Fatal("retry after retained source repair failed", err)
	}
	validateProgressStore(t, s)
}

func TestUnifiedProgressMigrationRefusesNonPositiveSourceSequences(t *testing.T) {
	for _, table := range []string{"job_checkpoints", "job_updates"} {
		t.Run(table, func(t *testing.T) {
			s := oldProgressStore(t)
			seedLegacyCheckpoint(t, s, "checkpoint", "legacy", "next", "", "2026-01-01T00:00:01Z")
			seedLegacyUpdate(t, s, "update", "legacy", "[]", "2026-01-01T00:00:02Z")
			if _, err := s.DB().Exec(`UPDATE ` + table + ` SET sequence=-1`); err != nil {
				t.Fatal(err)
			}
			before := progressSourceRows(t, s)
			if err := EnsureSchema(t.Context(), s); err == nil {
				t.Fatal("non-positive source sequence was silently skipped")
			}
			var version string
			if err := s.DB().QueryRow(`SELECT value FROM metadata WHERE key='schema:jobs'`).Scan(&version); err != nil {
				t.Fatal(err)
			}
			if version != "7" || !reflect.DeepEqual(before, progressSourceRows(t, s)) {
				t.Fatal("failed migration changed retained rows or schema version")
			}
		})
	}
}

func TestUnifiedProgressMigrationPagesLegacyArchiveWithoutDroppingEntries(t *testing.T) {
	s := oldProgressStore(t)
	for i := 0; i < 65; i++ {
		seedLegacyCheckpoint(t, s, fmt.Sprintf("checkpoint-%03d", i), fmt.Sprint("state-", i), "next", "", "2026-01-01T00:00:01Z")
	}
	if err := EnsureSchema(t.Context(), s); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := s.DB().QueryRow(`SELECT count(*) FROM job_progress_history`).Scan(&count); err != nil || count != 65 {
		t.Fatal("conversion lost archive page", count, err)
	}
	current, _, err := readProgress(t.Context(), s.DB(), "project_old", "job_old", 4)
	if err != nil || current.Summary != "state-64" {
		t.Fatal("deterministic equal-time source ordering lost", current, err)
	}
	validateProgressStore(t, s)
}

func TestUnifiedProgressSnapshotRejectsMalformedJobKeyBeforePaging(t *testing.T) {
	s := oldProgressStore(t)
	if err := EnsureSchema(t.Context(), s); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB().Exec(`INSERT INTO projects VALUES('','Malformed',992,'synthetic/malformed');INSERT INTO jobs VALUES('','','Title','Brief',NULL,'active',1,'2026-01-01T00:00:00Z','2026-01-01T00:00:00Z');INSERT INTO job_progress VALUES('','',1,'','','','[]')`); err != nil {
		t.Fatal(err)
	}
	tx, err := s.DB().BeginTx(t.Context(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := ValidateProgressSnapshot(t.Context(), tx); err == nil {
		t.Fatal("malformed empty job key was skipped by maintenance paging")
	}
}

func TestUnifiedProgressMigrationRejectsInvalidJobKeyWithoutStamping(t *testing.T) {
	for _, tc := range []struct{ name, project, job string }{
		{"empty keys precede cursor", "''", "''"},
		{"blob project", "X'70726f6a'", "'job'"},
		{"blob job", "'extra_project'", "X'6a6f62'"},
		{"noncanonical job", "'extra_project'", "'bad key'"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := oldProgressStore(t)
			seedLegacyCheckpoint(t, s, "legacy", "retained", "next", "blocker", "2026-01-01T00:00:02Z")
			if _, err := s.DB().Exec(`INSERT INTO projects VALUES(` + tc.project + `,'Extra',992,'synthetic/extra'); INSERT INTO jobs VALUES(` + tc.project + `,` + tc.job + `,'Title','Brief',NULL,'active',1,'2026-01-01T00:00:00Z','2026-01-01T00:00:00Z')`); err != nil {
				t.Fatal(err)
			}
			before := progressSourceRows(t, s)
			if err := EnsureSchema(t.Context(), s); err == nil {
				t.Fatal("startup accepted malformed retained job identity")
			}
			var stamp string
			if err := s.DB().QueryRow(`SELECT value FROM metadata WHERE key='schema:jobs'`).Scan(&stamp); err != nil || stamp != "7" {
				t.Fatalf("failed migration advanced the schema: stamp=%q err=%v", stamp, err)
			}
			var progressTables int
			if err := s.DB().QueryRow(`SELECT count(*) FROM sqlite_schema WHERE name IN ('job_progress','job_progress_history')`).Scan(&progressTables); err != nil || progressTables != 0 || !reflect.DeepEqual(before, progressSourceRows(t, s)) {
				t.Fatalf("failed migration rewrote retained source or installed progress: tables=%d err=%v", progressTables, err)
			}
		})
	}
}

func TestUnifiedProgressMigrationChronologyAcrossUTCYearAndPrecision(t *testing.T) {
	s := oldProgressStore(t)
	// Insert out of time order. Three records share a real instant despite
	// differing offsets and fraction text; checkpoint IDs then update kind
	// are the existing deterministic tiebreakers.
	seedLegacyUpdate(t, s, "latest-update", "latest update", "[]", "9999-12-31T23:30:00.1-01:00")
	seedLegacyCheckpoint(t, s, "checkpoint-z", "tie z", "keep this next", "keep blocker", "9999-12-31T23:00:00.000Z")
	seedLegacyCheckpoint(t, s, "zero-year", "year zero", "old", "old", "0000-01-01T00:00:00+01:00")
	seedLegacyUpdate(t, s, "tie-update", "tie update", "[]", "9999-12-31T22:00:00-01:00")
	seedLegacyCheckpoint(t, s, "checkpoint-a", "tie a", "older next", "older blocker", "9999-12-31T23:00:00Z")
	seedLegacyUpdate(t, s, "earlier-update", "earlier update", "[]", "9999-12-31T23:30:00-01:00")
	before := progressSourceRows(t, s)
	if err := EnsureSchema(t.Context(), s); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before, progressSourceRows(t, s)) {
		t.Fatal("source history changed")
	}
	rows, err := s.DB().Query(`SELECT summary,created_at FROM job_progress_history WHERE job_id='job_old' ORDER BY sequence`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var history [][2]string
	for rows.Next() {
		var row [2]string
		if err := rows.Scan(&row[0], &row[1]); err != nil {
			t.Fatal(err)
		}
		history = append(history, row)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	want := [][2]string{
		{"year zero", "0000-01-01T00:00:00+01:00"},
		{"tie a", "9999-12-31T23:00:00Z"},
		{"tie z", "9999-12-31T23:00:00.000Z"},
		{"tie update", "9999-12-31T22:00:00-01:00"},
		{"earlier update", "9999-12-31T23:30:00-01:00"},
		{"latest update", "9999-12-31T23:30:00.1-01:00"},
	}
	if !reflect.DeepEqual(history, want) {
		t.Fatalf("wrong chronological history or altered stored timestamps: %v; want %v", history, want)
	}
	current, rev, err := readProgress(t.Context(), s.DB(), "project_old", "job_old", 4)
	if err != nil || rev != 3 || current.Summary != "latest update" || current.Next != "keep this next" || current.Blocker != "keep blocker" {
		t.Fatalf("wrong derived progress after chronological migration: %+v rev=%d err=%v", current, rev, err)
	}
	validateProgressStore(t, s)
}

func TestJobsV8ToCurrentPreservesAuthoredProgressAndHistory(t *testing.T) {
	s := oldProgressStore(t)
	seedLegacyCheckpoint(t, s, "legacy-checkpoint", "legacy summary", "legacy next", "legacy blocker", "2026-01-01T00:00:02Z")
	if err := s.EnsureSchemaWithBackfill(t.Context(), "jobs", schemaMigrations()[:8], migrateProgress); err != nil {
		t.Fatal(err)
	}
	if err := s.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
		err := storeProgress(ctx, tx, job{ProjectID: "project_old", ID: "job_old", Revision: 4}, progress{Summary: "New authored progress, not legacy replay", Next: "new action", Blocker: "new blocker", Evidence: []string{"new-evidence"}}, "job_progress_authored", "modern-actor", "", "2026-01-01T00:00:05Z")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	snapshot := func() map[string]string {
		out := progressSourceRows(t, s)
		for _, table := range []string{"job_progress", "job_progress_history"} {
			rows, err := s.DB().Query(`SELECT * FROM ` + table + ` ORDER BY rowid`)
			if err != nil {
				t.Fatal(err)
			}
			columns, _ := rows.Columns()
			var records [][]any
			for rows.Next() {
				values := make([]any, len(columns))
				targets := make([]any, len(values))
				for i := range values {
					targets[i] = &values[i]
				}
				if err := rows.Scan(targets...); err != nil {
					t.Fatal(err)
				}
				records = append(records, values)
			}
			if err := rows.Err(); err != nil {
				t.Fatal(err)
			}
			rows.Close()
			body, _ := json.Marshal(records)
			out[table] = string(body)
		}
		return out
	}
	before := snapshot()
	for i := 0; i < 2; i++ {
		if err := EnsureSchema(t.Context(), s); err != nil {
			t.Fatal("populated v8 upgrade/restart failed", err)
		}
		if !reflect.DeepEqual(before, snapshot()) {
			t.Fatal("upgrade rewrote authored progress/history or legacy source")
		}
		validateProgressStore(t, s)
	}
	var version string
	if err := s.DB().QueryRow(`SELECT value FROM metadata WHERE key='schema:jobs'`).Scan(&version); err != nil || version != "10" {
		t.Fatal(version, err)
	}
	var blockers int
	if err := s.DB().QueryRow(`SELECT count(*) FROM job_blockers`).Scan(&blockers); err != nil || blockers != 0 {
		t.Fatal("v9 schema missing", blockers, err)
	}
}

func TestPreparedProgressKeepsChronologyAcrossUTCYearBoundary(t *testing.T) {
	s := oldProgressStore(t)
	if err := EnsureSchema(t.Context(), s); err != nil {
		t.Fatal(err)
	}
	snapshot := PreparedJob{
		SourceKey: "chronological import", SourceRevision: 2, Title: "Historical job", Status: "parked",
		CreatedAt: "2026-01-01T00:00:00Z", UpdatedAt: "2026-01-01T00:00:01Z",
		Checkpoints: []PreparedCheckpoint{
			{SourceKey: "later", ActorID: "original-actor", Done: "Later", Next: "latest next", CreatedAt: "9999-12-31T23:59:59-01:00"},
			{SourceKey: "earlier", ActorID: "original-actor", Done: "Earlier", Next: "older next", CreatedAt: "9999-12-31T23:00:00Z"},
		},
	}
	ids := []string{"cp-z-later", "cp-a-earlier"}
	tx, err := s.DB().BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := InsertPreparedJob(t.Context(), tx, "project_old", "job_imported", snapshot, ids); err != nil {
		t.Fatal(err)
	}
	got, _, err := readProgress(t.Context(), tx, "project_old", "job_imported", 1)
	if err != nil || got.Summary != "Later" || got.Next != "latest next" {
		t.Fatalf("prepared import derived progress from the wrong instant: %+v, %v", got, err)
	}
	if err := ValidatePreparedSnapshot(t.Context(), tx, "project_old", "job_imported", snapshot, ids); err != nil {
		t.Fatal("the prepared original and its archive order must validate", err)
	}
}

func TestJobsV9UpgradeAddsIndexesWithoutRewritingProgress(t *testing.T) {
	s := oldProgressStore(t)
	seedLegacyCheckpoint(t, s, "job-v9-checkpoint", "old summary", "next", "", "2026-01-01T00:00:01Z")
	if err := s.EnsureSchemaWithBackfill(t.Context(), "jobs", schemaMigrations()[:9], migrateProgress); err != nil {
		t.Fatal(err)
	}
	before := progressSourceRows(t, s, "job_progress", "job_progress_history")
	original, found, err := readProgress(t.Context(), s.DB(), "project_old", "job_old", 4)
	if err != nil || found <= 0 {
		t.Fatal("missing progress in canonical v9 predecessor", err)
	}
	for i := 0; i < 2; i++ {
		if err := EnsureSchema(t.Context(), s); err != nil {
			t.Fatal("v9 upgrade/restart", err)
		}
		actual, found, err := readProgress(t.Context(), s.DB(), "project_old", "job_old", 4)
		if err != nil || found <= 0 || !reflect.DeepEqual(original, actual) || !reflect.DeepEqual(before, progressSourceRows(t, s, "job_progress", "job_progress_history")) {
			t.Fatal("index-only migration rewrote predecessor job or progress", err)
		}
	}
	var version, ddl string
	if err := s.DB().QueryRow(`SELECT value FROM metadata WHERE key='schema:jobs'`).Scan(&version); err != nil || version != "10" {
		t.Fatal(version, err)
	}
	if err := s.DB().QueryRow(`SELECT sql FROM sqlite_schema WHERE name=?`, workerStatusIndexName).Scan(&ddl); err != nil || ddl != WorkerStatusIndexSQL {
		t.Fatal("canonical combined index missing after migration", ddl, err)
	}
	if err := s.DB().QueryRow(`SELECT sql FROM sqlite_schema WHERE name='job_progress_history_retention'`).Scan(&ddl); err != nil || ddl != ProgressRetentionIndexSQL {
		t.Fatal("canonical progress retention index missing after migration", ddl, err)
	}
}

func TestCombinedJobListSeeksWorkerStatusAndContinuation(t *testing.T) {
	s := oldProgressStore(t)
	if err := EnsureSchema(t.Context(), s); err != nil {
		t.Fatal(err)
	}
	if jobsListSource("", "blocked") != "jobs" || jobsListSource("worker", "") != "jobs" {
		t.Fatal("single-filter lists unexpectedly require the combined index")
	}
	for _, after := range []string{"", "job_cursor"} {
		query, args, err := jobsListQuery("project", "worker", "blocked", after, 3)
		if err != nil {
			t.Fatal(err)
		}
		rows, err := s.DB().Query("EXPLAIN QUERY PLAN "+query, args...)
		if err != nil {
			t.Fatal(err)
		}
		var plan []string
		for rows.Next() {
			var id, parent, unused int
			var detail string
			if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
				rows.Close()
				t.Fatal(err)
			}
			plan = append(plan, detail)
		}
		err = rows.Err()
		rows.Close()
		want := "SEARCH jobs USING INDEX " + workerStatusIndexName + " (project_id=? AND worker_id=? AND status=? AND id>?)"
		var jobSeeks []string
		for _, step := range plan {
			if strings.HasPrefix(step, "SCAN jobs") {
				t.Fatalf("exact status list scans jobs: %v", plan)
			}
			if strings.HasPrefix(step, "SEARCH jobs ") {
				jobSeeks = append(jobSeeks, step)
			}
		}
		if err != nil || len(jobSeeks) != 1 || jobSeeks[0] != want {
			t.Fatalf("combined filters did not use one ordered index seek: %v (want %q): %v", plan, want, err)
		}
	}
}

// This is the complete query used by listJobs, including the union, progress
// join and final ordering, not a manually reconstructed status branch.
func TestOpenJobListSeeksExactContinuation(t *testing.T) {
	s := oldProgressStore(t)
	if err := EnsureSchema(t.Context(), s); err != nil {
		t.Fatal(err)
	}
	for _, worker := range []string{"", "worker"} {
		t.Run(fmt.Sprintf("worker=%q", worker), func(t *testing.T) {
			for _, continuation := range []struct {
				after    string
				branches int
				seeks    int
			}{{"", 3, 0}, {`["blocked","job_cursor"]`, 2, 1}} {
				query, args, err := jobsListQuery("project_old", worker, "open", continuation.after, 2)
				if err != nil {
					t.Fatal(err)
				}
				rows, err := s.DB().QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+query, args...)
				if err != nil {
					t.Fatal(err)
				}
				var plan []string
				for rows.Next() {
					var id, parent, unused int
					var detail string
					if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
						rows.Close()
						t.Fatal(err)
					}
					plan = append(plan, detail)
				}
				err = rows.Err()
				rows.Close()
				if err != nil {
					t.Fatal(err)
				}
				branches, seeks := 0, 0
				for _, detail := range plan {
					if strings.Contains(detail, "SCAN jobs") {
						t.Fatalf("open list scans jobs: %v", plan)
					}
					if !strings.Contains(detail, "SEARCH jobs ") {
						continue
					}
					branches++
					if !strings.Contains(detail, "project_id=?") || !strings.Contains(detail, "status=?") ||
						(worker != "" && (!strings.Contains(detail, workerStatusIndexName) || !strings.Contains(detail, "worker_id=?"))) {
						t.Fatalf("open list branch did not seek the selected scope: %v", plan)
					}
					if strings.Contains(detail, "id>?") {
						seeks++
					}
				}
				if branches != continuation.branches || seeks != continuation.seeks {
					t.Fatalf("open list plan contains %d branches and %d continuation seeks, want %d and %d: %v",
						branches, seeks, continuation.branches, continuation.seeks, plan)
				}
			}
		})
	}
}

func TestProgressConversionPreservesValidTextAcrossSQLiteEncodings(t *testing.T) {
	for _, encoding := range []string{"UTF-8", "UTF-16le", "UTF-16be"} {
		t.Run(encoding, func(t *testing.T) {
			s := oldProgressStoreWithEncoding(t, encoding)
			ctx := t.Context()
			const at = "2026-01-01T00:00:02Z"
			done, next, blocker := strings.Repeat("d", 8192), strings.Repeat("n", maxCheckpointAggregate-8192-2500), strings.Repeat("b", 2500)
			update := strings.Repeat("u", 8192)
			seedLegacyCheckpoint(t, s, "legacy-encoded-checkpoint", done, next, blocker, at)
			seedLegacyUpdate(t, s, "legacy-encoded-update", update, "[]", "2026-01-01T00:00:03Z")
			if err := EnsureSchema(ctx, s); err != nil {
				t.Fatal("convert legacy archive", err)
			}
			converted, _, err := readProgress(ctx, s.DB(), "project_old", "job_old", 4)
			if err != nil || converted.Summary != update || converted.Next != next || converted.Blocker != blocker {
				t.Fatal("converted progress did not preserve exact text", err)
			}
			var checkpointSummary string
			if err := s.DB().QueryRowContext(ctx, `SELECT summary FROM job_progress_history WHERE job_id='job_old' AND job_revision=2`).Scan(&checkpointSummary); err != nil || checkpointSummary != done {
				t.Fatal("checkpoint history did not preserve exact text", err)
			}
			tx, err := s.DB().BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			item := PreparedJob{SourceKey: "encoded-job", SourceRevision: 1, Title: "Prepared job", Brief: strings.Repeat("b", maxBrief), Status: "active", CreatedAt: at, UpdatedAt: at,
				Checkpoints: []PreparedCheckpoint{{SourceKey: "encoded-checkpoint", ActorID: "original-actor", Done: done, Next: next, Blocker: blocker, CreatedAt: at}}}
			if err := InsertPreparedJob(ctx, tx, "project_old", "job_prepared", item, []string{"prepared-encoded-checkpoint"}); err != nil {
				t.Fatal("import valid prepared checkpoint", err)
			}
			imported, _, err := readProgress(ctx, tx, "project_old", "job_prepared", 1)
			if err != nil || imported.Summary != done || imported.Next != next || imported.Blocker != blocker {
				t.Fatal("prepared progress did not preserve exact text", err)
			}
			if err := ValidatePreparedSnapshot(ctx, tx, "project_old", "job_prepared", item, []string{"prepared-encoded-checkpoint"}); err != nil {
				t.Fatal("maximum admitted ASCII brief and aggregate checkpoint did not validate", err)
			}

		})
	}
}

// The retained project identity is not an API path selector. UUID-shaped IDs
// are common, but an older store may have a different opaque identity.
func TestProgressMigrationPreservesOpaqueProjectAndEncodedPrimaryID(t *testing.T) {
	s := oldProgressStoreWithEncoding(t, "UTF-16le")
	const at = "2026-01-01T00:00:02Z"
	project := "retained imported project " + strings.Repeat("p", 120)
	id := "job_" + strings.Repeat("j", 70)
	if _, err := s.DB().Exec(`INSERT INTO projects VALUES(?,'Retained imported project',992,'synthetic/imported')`, project); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB().Exec(`INSERT INTO jobs VALUES(?,?,'Prior job','Original brief',NULL,'active',1,?,?)`, project, id, at, at); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB().Exec(`INSERT INTO job_checkpoints(id,project_id,job_id,job_revision,actor_id,worker_id,done,next,blocker,evidence_json,created_at) VALUES('retained-cp',?,?,1,'original-actor','','Original result','Continue carefully','','[]',?)`, project, id, at); err != nil {
		t.Fatal(err)
	}
	before := progressSourceRows(t, s)
	if err := EnsureSchema(t.Context(), s); err != nil {
		t.Fatal("upgrade must retain existing opaque and UTF-16 job identities", err)
	}
	if !reflect.DeepEqual(before, progressSourceRows(t, s)) {
		t.Fatal("upgrade changed original jobs or checkpoints")
	}
	got, rev, err := readProgress(t.Context(), s.DB(), project, id, 1)
	if err != nil || rev != 1 || got.Summary != "Original result" || got.Next != "Continue carefully" {
		t.Fatalf("progress did not attach to exact retained keys: %+v %d %v", got, rev, err)
	}
	validateProgressStore(t, s)
}
