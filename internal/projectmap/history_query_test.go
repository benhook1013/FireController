package projectmap

import (
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/benhook1013/FireController/internal/core"
	"github.com/benhook1013/FireController/internal/jobs"
	"modernc.org/sqlite"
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
	_, err = readImportRecord(ctx, tx, "project", wantRecord.SourceKey, 2)
	var missingRevision *core.Error
	if !errors.As(err, &missingRevision) || missingRevision.Code != "not_found" {
		t.Fatalf("unissued exact revision with an intact current pointer: %v", err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO project_map_import_history VALUES('project',?,3,?,?,?,?)`,
		wantRecord.SourceKey, inBound, wantRecord.ActorID, wantRecord.WorkerID, wantRecord.CreatedAt); err != nil {
		t.Fatal(err)
	}
	_, err = readImportRecord(ctx, tx, "project", wantRecord.SourceKey, 2)
	if !errors.As(err, &missingRevision) || missingRevision.Code != "storage_unavailable" {
		t.Fatalf("retained later revision did not classify a known gap: %v", err)
	}
	_, err = readImportRecord(ctx, tx, "project", wantRecord.SourceKey, 4)
	if !errors.As(err, &missingRevision) || missingRevision.Code != "not_found" {
		t.Fatalf("revision above both current and retained history: %v", err)
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM project_map_import_sources WHERE source_key=?`, wantRecord.SourceKey); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		key      string
		revision int64
		want     string
	}{{wantRecord.SourceKey, 0, "storage_unavailable"}, {"missing", 0, "not_found"}} {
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
			projectSeek := false
			for _, step := range plans {
				if strings.HasPrefix(step, "SEARCH ") && strings.Contains(step, "project_map_entries_editorial_order") && strings.Contains(step, "(project_id=?") && (query.seek == "" || strings.Contains(step, query.seek)) {
					projectSeek = true
				}
			}
			if !projectSeek || strings.Contains(plan, "TEMP B-TREE") {
				t.Fatal("editorial page lacks an index, required seek, or sort-free plan", plan)
			}
		})
	}
}

func TestProjectMapStartupRejectsPreSectionTableWithCanonicalIndex(t *testing.T) {
	for _, version := range []string{"8", "9", "10", "11", "12"} {
		t.Run(version, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.Chmod(dir, 0700); err != nil {
				t.Fatal(err)
			}
			store, err := core.Open(t.Context(), dir)
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			if err := jobs.EnsureSchema(t.Context(), store); err != nil {
				t.Fatal(err)
			}
			if err := EnsureSchema(t.Context(), store); err != nil {
				t.Fatal(err)
			}
			db := store.DB()
			if _, err := db.ExecContext(t.Context(), `DROP TABLE project_map_entries;`+mapEntriesVersionOneDDL+editorialIndexDDL); err != nil {
				t.Fatal(err)
			}
			if version != "12" {
				if _, err := db.ExecContext(t.Context(), `DROP TABLE project_map_import_latest_occurrences;
 UPDATE metadata SET value=? WHERE key='schema:project_map'`, version); err != nil {
					t.Fatal(err)
				}
			}
			if version != "11" && version != "12" {
				drop := "DROP INDEX project_map_import_membership_source_revision; DROP TABLE project_map_import_initial_captures"
				if version != "10" {
					drop += "; DROP TABLE project_map_import_first_captures"
				}
				if version == "8" {
					drop += "; DROP TABLE project_map_import_source_proofs"
				}
				if _, err := db.ExecContext(t.Context(), drop); err != nil {
					t.Fatal(err)
				}
			}
			var failure *core.Error
			if err := EnsureSchema(t.Context(), store); !errors.As(err, &failure) || failure.Code != "schema_invalid" {
				t.Fatalf("v%s startup accepted the pre-section CHECK: %v", version, err)
			}
			var stamp string
			if err := db.QueryRowContext(t.Context(), `SELECT value FROM metadata WHERE key='schema:project_map'`).Scan(&stamp); err != nil || stamp != version {
				t.Fatalf("failed startup changed v%s stamp to %q: %v", version, stamp, err)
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
	exact := `{"position":7,"description":"` + strings.Repeat("x", maxEntryBytes-len(`{"position":7,"description":""}`)) + `"}`
	oversized := `{"position":7,"description":"` + strings.Repeat("界", maxEntryBytes/3) + `"}`
	if len(oversized) <= maxEntryBytes || len([]rune(oversized)) >= maxEntryBytes {
		t.Fatal("fixture must distinguish a byte bound from a character bound")
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for _, v := range []struct{ id, body string }{{"exact", exact}, {"normal", normal}, {"oversized", oversized}} {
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
				{"exact", sql.NullString{String: exact, Valid: true}},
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

var ValidateImportSnapshotForTest = validateImportSnapshot

func TestImportSQLProjectionsDoNotReturnOversizeBodies(t *testing.T) {
	ctx := t.Context()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `
CREATE TABLE project_map_import_sources(project_id,source_key,revision,record_json);
CREATE TABLE project_map_import_history(project_id,source_key,revision,actor_id,worker_id,created_at,record_json);
CREATE TABLE project_map_entry_history(project_id,entry_id,revision,state_json,actor_id,created_at);`); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		key, importBody, entryBody string
		visible                    bool
	}{
		{"boundary", strings.Repeat("x", MaxImportRecordBytes), strings.Repeat("x", maxEntryBytes), true},
		{"oversize", strings.Repeat("界", MaxImportRecordBytes/3+1), strings.Repeat("界", maxEntryBytes/3+1), false},
	} {
		for _, stmt := range []struct{ query, body string }{
			{`INSERT INTO project_map_import_sources VALUES('p',?,1,?)`, tc.importBody},
			{`INSERT INTO project_map_import_history VALUES('p',?,1,'actor','worker','stamp',?)`, tc.importBody},
			{`INSERT INTO project_map_entry_history VALUES('p',?,1,?,'actor','stamp')`, tc.entryBody},
		} {
			if _, err := tx.ExecContext(ctx, stmt.query, tc.key, stmt.body); err != nil {
				t.Fatal(err)
			}
		}
		for _, rev := range []int64{0, 1} {
			var raw sql.NullString
			var rowRevision int64
			var actor, worker, stamp string
			err := importRecordRow(ctx, tx, "p", tc.key, rev).Scan(&rowRevision, &raw, &actor, &worker, &stamp)
			if err != nil || rowRevision != 1 || actor != "actor" || worker != "worker" || stamp != "stamp" ||
				raw.Valid != tc.visible || (raw.Valid && raw.String != tc.importBody) {
				t.Fatalf("import projection %s revision %d: row=%d visible=%t bytes=%d err=%v", tc.key, rev, rowRevision, raw.Valid, len(raw.String), err)
			}
		}
		var raw sql.NullString
		var actor, created string
		var revision int64
		err := capturedEntryRevisionRow(ctx, tx, "p", tc.key, 1).Scan(&revision, &actor, &created, &raw)
		if err != nil || revision != 1 || actor != "actor" || created != "stamp" || raw.Valid != tc.visible || (raw.Valid && raw.String != tc.entryBody) {
			t.Fatalf("captured entry projection %s: visible=%t bytes=%d err=%v", tc.key, raw.Valid, len(raw.String), err)
		}
	}
}

func TestCapturedEntryPredecessorRequiresMeaningfulPhasePreservingEdit(t *testing.T) {
	ctx := t.Context()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	db.SetMaxOpenConns(1)
	if _, err := db.ExecContext(ctx, `CREATE TABLE project_map_entry_history (
		project_id TEXT, entry_id TEXT, revision INTEGER, actor_id TEXT,
		created_at TEXT, state_json TEXT, PRIMARY KEY(project_id,entry_id,revision))`); err != nil {
		t.Fatal(err)
	}
	const project = "project-fixture"
	const at = "2026-11-01T00:00:00Z"
	id := "map_entry_" + strings.Repeat("a", 32)
	before := Editable{
		Kind: "workstream", Title: "Original entry", Phases: []Phase{{ID: "first", Name: "First"}, {ID: "second", Name: "Second"}}, Links: []Link{},
	}
	raw, err := json.Marshal(entry(before, project, id, 1, at, at))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO project_map_entry_history VALUES(?,?,1,'manual-editor',?,?)`, project, id, at, string(raw)); err != nil {
		t.Fatal(err)
	}
	m := ImportMapping{EntryID: id, EntryRevision: 2}
	valid := before
	valid.Title = "Revised entry"
	if err := verifyCapturedEntryPredecessor(ctx, db, project, m, entry(valid, project, id, 2, at, at)); err != nil {
		t.Fatal("ordinary meaningful update must retain a manual predecessor", err)
	}
	lostPhase := valid
	lostPhase.Phases = lostPhase.Phases[:1]
	for _, next := range []Editable{before, lostPhase} {
		var classified *core.Error
		if err := verifyCapturedEntryPredecessor(ctx, db, project, m, entry(next, project, id, 2, at, at)); !errors.As(err, &classified) || classified.Code != "storage_unavailable" {
			t.Fatal("a claimed write must change content and retain existing phases", err)
		}
	}
}

func TestImportFingerprintIsolatesProjectAndInstance(t *testing.T) {
	record, err := decodeImportRecord(prePositionImportRecord)
	if err != nil {
		t.Fatal(err)
	}
	scope := core.Scope{ProjectID: "project-original", PrincipalID: "principal-same", WorkerID: "worker-same"}
	const instance = "instance-original"
	baseline, err := importFingerprint(instance, scope, record.Document, record.Revision)
	if err != nil {
		t.Fatal(err)
	}
	newProject := scope
	newProject.ProjectID = "project-next"
	for _, tc := range []struct {
		name, instance string
		scope          core.Scope
	}{
		{"instance", "instance-next", scope},
		{"project", instance, newProject},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := importFingerprint(tc.instance, tc.scope, record.Document, record.Revision)
			if err != nil || got == baseline {
				t.Fatal("preview fingerprint did not bind changed "+tc.name, err)
			}
		})
	}
}

// Retained bytes emitted by the ordinary predecessor v2 writer at 37d4e7dc
// before position was added. In this synthetic project all IDs are fixtures.
const prePositionImportRecord = `{"source_key":"selected-history","revision":1,"document":{"version":1,"source":{"key":"selected-history","repository_id":1,"kind":"prepared","snapshot":"snapshot-one","collected_at":"2026-10-17T00:00:00Z","transformation_version":1,"scope":"Two deliberately selected sources"},"entries":[{"source_key":"track-one","expected_revision":0,"entry":{"kind":"workstream","title":"Selected track","description":"private description\n\t\u003cliteral\u003e","state":"editorial custom state","where":"where","next":"next","trigger":"","phases":[{"id":"phase_one","name":"Phase One","state":"in progress","archived":false},{"id":"phase_two","name":"Phase Two","state":"","archived":false}],"links":[{"label":"reference","url":"https://example.test/private?q=1\u0026x=2"}],"archived":false},"provenance":{"references":["https://example.invalid/source#section"],"inferred":true,"confidence":"medium","uncertainty":"Private inferred proposal, not verified completion \u003cliteral\u003e"}}]},"mappings":[{"source_key":"track-one","entry_id":"map_entry_518d532e88aaf319f7e3937ca659d8e5","entry_revision":1,"source_revision":1}],"actor_id":"principal_e1549905bbf9d6a4bfd422139e900881","worker_id":"worker_c1493f20f6cd354555121befbf0952db","created_at":"2026-12-02T18:13:49.768682856Z"}`

func TestImportRecordReadsAuthenticV2Encoding(t *testing.T) {
	record, err := decodeImportRecord(prePositionImportRecord)
	if err != nil {
		t.Fatal(err)
	}
	if record.Document.Entries[0].Entry.Position != 0 {
		t.Fatal("legacy record did not use default position")
	}
	encoded, err := json.Marshal(record)
	if err != nil || string(encoded) != prePositionImportRecord {
		t.Fatal("predecessor bytes changed on read", err)
	}
}

var CapturedEntryRevisionRowForTest = capturedEntryRevisionRow
var ImportRecordRowForTest = importRecordRow
var DecodeImportRecordForTest = decodeImportRecord

func TestImportBindingDuplicateScanRequiresExactStartupWitness(t *testing.T) {
	canonical := ImportIdentitySchemaSQL()
	altered := strings.Replace(canonical, "UNIQUE(project_id,entry_id)", "UNIQUE(project_id,source_key,entry_id)", 1)
	if altered == canonical {
		t.Fatal("fixture must change the indexed identity scope")
	}
	for _, tc := range []struct {
		name, ddl          string
		startup, duplicate bool
		wantScan           bool
	}{
		{"canonical startup", canonical, true, false, false},
		{"canonical backup", canonical, false, true, true},
		{"weaker uniqueness at startup", altered, true, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, err := sql.Open("sqlite", ":memory:")
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			conn, err := db.Conn(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			if _, err := conn.ExecContext(t.Context(), tc.ddl+
				`CREATE TABLE project_map_import_items(project_id TEXT NOT NULL, source_key TEXT NOT NULL, item_key TEXT NOT NULL, entry_id TEXT NOT NULL, PRIMARY KEY(project_id,source_key,item_key));`); err != nil {
				t.Fatal(err)
			}
			entry := "other"
			if tc.duplicate {
				entry = "shared"
			}
			if _, err := conn.ExecContext(t.Context(), `INSERT INTO project_map_import_items VALUES('project','source-one','item','shared'),('project','source-two','item',?)`, entry); err != nil {
				t.Fatal(err)
			}
			readCatalog := false
			if err := conn.Raw(func(driverConn any) error {
				return driverConn.(sqlite.AuthorizerRegisterer).RegisterAuthorizer(func(action sqlite.AuthorizerActionCode, arg1, _, _, _ string) sqlite.AuthorizerReturnCode {
					if action == sqlite.AuthRead && arg1 == "project_map_import_items" {
						readCatalog = true
					}
					return sqlite.AuthorizerOK
				})
			}); err != nil {
				t.Fatal(err)
			}
			err = validateImportBindingUniqueness(t.Context(), conn, tc.startup)
			if tc.duplicate {
				var classified *core.Error
				if !errors.As(err, &classified) || classified.Code != "storage_unavailable" {
					t.Fatalf("duplicate binding lost storage refusal: %v", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if readCatalog != tc.wantScan {
				t.Fatalf("catalog read=%t, want %t", readCatalog, tc.wantScan)
			}
		})
	}
}

func TestFirstApprovalForEntryRevisionSeeksExactIndexPrefix(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := t.Context()
	if _, err := db.ExecContext(ctx, ImportApprovalHistorySchemaSQL()+";"+ImportApprovalEntryRevisionIndexSchemaSQL()); err != nil {
		t.Fatal(err)
	}
	rows, err := db.QueryContext(ctx, "EXPLAIN QUERY PLAN "+firstApprovalForEntryRevisionSQL, importApprovalEntryIDBytes, "project", "source", "item", 2)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plans []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		plans = append(plans, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	plan := strings.Join(plans, "; ")
	if !strings.Contains(plan, "USING INDEX project_map_approval_entry_revision") ||
		!strings.Contains(plan, "project_id=? AND source_key=? AND item_key=? AND entry_revision=?") ||
		strings.Contains(plan, "TEMP B-TREE") {
		t.Fatalf("first-capture lookup did not seek the exact entry revision: %s", plan)
	}
}

// Exercise the boundary and independent evidence predicate without building a
// damaged Project Map snapshot.
func TestImportRevisionEvidenceUsesIndependentIndexedWitnesses(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	store, err := core.Open(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := jobs.EnsureSchema(t.Context(), store); err != nil {
		t.Fatal(err)
	}
	if err := EnsureSchema(t.Context(), store); err != nil {
		t.Fatal(err)
	}
	for _, query := range []string{importWitnessAfterSQL, importWitnessAtOrAfterSQL} {
		rows, err := store.DB().QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+query, "project", "source", 2)
		if err != nil {
			t.Fatal(err)
		}
		var parts []string
		for rows.Next() {
			var id, parent, unused int
			var detail string
			if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
				rows.Close()
				t.Fatal(err)
			}
			parts = append(parts, detail)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			t.Fatal(err)
		}
		plan := strings.Join(parts, "; ")
		for _, want := range []string{
			"SEARCH project_map_import_source_proofs USING COVERING INDEX sqlite_autoindex_project_map_import_source_proofs_1 (project_id=? AND source_key=? AND revision>?)",
			"USING COVERING INDEX project_map_approval_source_revision (project_id=? AND source_key=? AND source_revision>?)",
			"USING COVERING INDEX project_map_latest_approval_source_revision (project_id=? AND source_key=? AND source_revision>?)",
			"USING COVERING INDEX project_map_first_capture_source_revision (project_id=? AND source_key=? AND source_revision>?)",
			"USING COVERING INDEX project_map_initial_capture_source_revision (project_id=? AND source_key=? AND source_revision>?)",
			"USING COVERING INDEX project_map_import_item_source_revision (project_id=? AND source_key=? AND source_revision>?)",
			"USING COVERING INDEX project_map_import_membership_source_revision (project_id=? AND source_key=? AND source_revision>?)",
			"USING COVERING INDEX project_map_import_latest_occurrence_source_revision (project_id=? AND source_key=? AND source_revision>?)",
		} {
			if !strings.Contains(plan, want) {
				t.Fatalf("missing scoped witness seek %q: %s", want, plan)
			}
		}
		if strings.Contains(plan, "SCAN project_map_") {
			t.Fatalf("witness lookup scans retained rows: %s", plan)
		}
	}
	// Keep the boundary behavior independent of the planner: both > and >=
	// can choose the same index plan.
	ctx := t.Context()
	db := store.DB()
	if _, err := db.ExecContext(ctx, `INSERT INTO projects(id,name,github_repository_id,repository)
		VALUES('project','Fixture',1,'owner/repo');
		INSERT INTO project_map_import_sources(project_id,source_key,revision,record_json)
		VALUES('project','source',2,'{}')`); err != nil {
		t.Fatal(err)
	}
	mustExec := func(t *testing.T, query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	mustExec(t, `INSERT INTO project_map_entries VALUES('project','entry','workstream','title','',0,2,'{}');
		INSERT INTO project_map_entry_history VALUES('project','entry',2,'actor','{}','2026-01-01T00:00:00Z');
		INSERT INTO project_map_import_identities VALUES('project','source','item','entry');
		INSERT INTO project_map_import_history VALUES
			('project','source',2,'actor','worker','{}','2026-01-01T00:00:00Z'),
			('project','source',3,'actor','worker','{}','2026-01-01T00:00:00Z');`)
	for _, fixture := range []struct {
		table, insert string
		argument      func(int) []any
		evidence      importRevisionEvidence
	}{
		{"project_map_import_source_proofs", `INSERT INTO project_map_import_source_proofs VALUES('project','source',?,?)`,
			func(r int) []any { return []any{r, importSourceProof("{}", "actor", "worker", "2026-01-01T00:00:00Z")} }, importRevisionEvidence{sourceProof: true}},
		{"project_map_import_approval_history", `INSERT INTO project_map_import_approval_history VALUES('project','source','item',?,'entry',2)`,
			func(r int) []any { return []any{r} }, importRevisionEvidence{historicalApproval: true}},
		{"project_map_import_approvals", `INSERT INTO project_map_import_approvals VALUES('project','source','item','entry',2,?)`,
			func(r int) []any { return []any{r} }, importRevisionEvidence{latestApproval: true}},
		{"project_map_import_first_captures", `INSERT INTO project_map_import_first_captures VALUES('project','source','item',2,'entry',?)`,
			func(r int) []any { return []any{r} }, importRevisionEvidence{firstCapture: true}},
		{"project_map_import_items", `INSERT INTO project_map_import_items VALUES('project','source','item','entry',2,?)`,
			func(r int) []any { return []any{r} }, importRevisionEvidence{liveMapping: true}},
		{"project_map_import_latest_occurrences", `INSERT INTO project_map_import_latest_occurrences VALUES('project','source','item',?)`,
			func(r int) []any { return []any{r} }, importRevisionEvidence{latestOccurrence: true}},
	} {
		t.Run(fixture.table, func(t *testing.T) {
			check := func(boundary bool, want importRevisionEvidence) {
				t.Helper()
				got, err := importRevisionWitnesses(ctx, db, "project", "source", 2, boundary)
				if err != nil || got != want || got.any() != (want != (importRevisionEvidence{})) {
					t.Fatalf("witnesses at revision 2 (inclusive=%t): got %+v, want %+v: %v", boundary, got, want, err)
				}
			}
			check(false, importRevisionEvidence{})
			check(true, importRevisionEvidence{})
			mustExec(t, fixture.insert, fixture.argument(2)...)
			check(false, importRevisionEvidence{})
			check(true, fixture.evidence)
			mustExec(t, "DELETE FROM "+fixture.table)
			mustExec(t, fixture.insert, fixture.argument(3)...)
			check(false, fixture.evidence)
			check(true, fixture.evidence)
			mustExec(t, "DELETE FROM "+fixture.table)
		})
	}
	// This duplicate arises through ordinary journal semantics, without a
	// damaged snapshot: only the first verified writer may install the row.
	m := ImportMapping{SourceKey: "item", EntryID: "entry", EntryRevision: 2, SourceRevision: 2}
	if err := insertImportFirstCapture(ctx, db, "project", "source", m); err != nil {
		t.Fatal(err)
	}
	m.SourceRevision = 3 // Also retained: a duplicate failure must not overwrite revision 2.
	if err := insertImportFirstCapture(ctx, db, "project", "source", m); err == nil {
		t.Fatal("second first-capture insertion succeeded")
	}
	var revision, count int
	if err := db.QueryRowContext(ctx, "SELECT MIN(source_revision),COUNT(*) FROM project_map_import_first_captures").Scan(&revision, &count); err != nil || revision != 2 || count != 1 {
		t.Fatalf("duplicate first insertion changed the retained result: revision=%d count=%d err=%v", revision, count, err)
	}
}

func TestProjectMapSchemaDefinitionComparisonPreservesOperatorsAndQuotes(t *testing.T) {
	const canonical = `CREATE TABLE x (name TEXT CHECK(length(name)=64 AND name<>'a  b'))`
	if !SchemaDefinitionsMatch(`CREATE TABLE x (name   TEXT CHECK ( length(name) = 64 AND name <> 'a  b' ));`, canonical) {
		t.Fatal("rejected equivalent ASCII formatting")
	}
	for _, changed := range []string{
		`CREATE TABLE x (name TEXT CHECK(length(name)>=64 AND name<>'a  b'))`,
		`CREATE TABLE x (name TEXT CHECK(length(name)=64 AND name< >'a  b'))`,
		`CREATE TABLE x (name TEXT CHECK(length(name)=64 AND name<>'a b'))`,
	} {
		if SchemaDefinitionsMatch(changed, canonical) {
			t.Fatalf("accepted changed comparison operator or literal: %s", changed)
		}
	}
}

func TestProjectMapRevisionEvidenceIncludesInitialCapture(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := t.Context()
	// Use a synthetic catalog independent of the restore or write paths.
	// Three assertion points prove both revision bounds and source scoping.
	for _, ddl := range []string{
		ImportSourceProofSchemaSQL(), ImportApprovalHistorySchemaSQL(), ImportApprovalRevisionIndexSchemaSQL(),
		ImportApprovalSchemaSQL(), ImportLatestApprovalSourceRevisionIndexSchemaSQL(),
		ImportFirstCaptureSchemaSQL(), ImportFirstCaptureSourceRevisionIndexSchemaSQL(),
		ImportInitialCaptureSchemaSQL(), ImportInitialCaptureSourceRevisionIndexSchemaSQL(),
		mapImportItemsVersionTwoDDL, ImportItemSourceRevisionIndexSchemaSQL(),
		ImportMembershipSchemaSQL(), ImportMembershipSourceRevisionIndexSchemaSQL(),
		ImportLatestOccurrenceSchemaSQL(), ImportLatestOccurrenceSourceRevisionIndexSchemaSQL(),
	} {
		if _, err := db.ExecContext(ctx, ddl); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO project_map_import_initial_captures
  (project_id,source_key,item_key,entry_id,entry_revision,source_revision)
  VALUES('p','source','item','entry',1,3)`); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		source                string
		revision              int64
		includeBoundary, want bool
	}{
		{"source", 2, false, true}, {"source", 3, false, false},
		{"source", 3, true, true}, {"source", 4, true, false}, {"other", 2, false, false},
	} {
		witness, err := importRevisionWitnesses(ctx, db, "p", tt.source, tt.revision, tt.includeBoundary)
		if err != nil || witness.initialCapture != tt.want || witness.any() != tt.want {
			t.Fatalf("revision evidence for %#v: %#v, %v", tt, witness, err)
		}
	}
}

// Keep the latest-occurrence witness aggregation independent of any planner,
// database layout, or simultaneous retained witness.
func TestImportRevisionEvidenceLatestOccurrenceAlone(t *testing.T) {
	if !(importRevisionEvidence{latestOccurrence: true}).any() {
		t.Fatal("a retained latest occurrence did not count as a revision witness")
	}
}
