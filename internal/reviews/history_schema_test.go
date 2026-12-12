package reviews

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/benhook1013/FireController/internal/core"
	"modernc.org/sqlite"
)

func historyPhysicalFixture(t *testing.T) *apiFixture {
	t.Helper()
	f := newAPIFixture(t)
	tx, err := f.store.DB().BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(t.Context(), `INSERT INTO projects(id,name,github_repository_id,repository) VALUES('history-other','Other',702,'owner/other')`); err != nil {
		t.Fatal(err)
	}
	for _, project := range []string{f.project, "history-other"} {
		revisions := []int{1, 2, 3, 4, 5}
		if project == "history-other" {
			revisions = []int{9}
		}
		for _, revision := range revisions {
			if _, err = tx.ExecContext(t.Context(), `INSERT INTO review_snapshots(project_id,snapshot_id,revision,repository_id,source,observed_at,recorded_at,payload_sha256) VALUES(?,?,?,701,'synthetic-source','','','')`, project, fmt.Sprintf("history-%s-%d", project, revision), revision); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	for _, number := range []int{1, 2} {
		historyPhysicalExec(t, f, `INSERT INTO review_pull_versions(project_id,number,version_revision,title,state,head_sha,base_ref,base_sha,ci_state,mergeability,complete,run_count,attempt_count,recent_runs_json,latest_attempts_json,metadata_json,delivery_selected) VALUES(?,?,1,'Retained','','','','','','',1,0,0,'[]','[]','{}',1)`, f.project, number)
	}
	historyPhysicalExec(t, f, `INSERT INTO review_pull_versions(project_id,number,version_revision,title,state,head_sha,base_ref,base_sha,ci_state,mergeability,complete,run_count,attempt_count,recent_runs_json,latest_attempts_json,metadata_json,delivery_selected) VALUES(?,1,3,'Changed','','','','','','',1,0,0,'[]','[]','{}',1)`, f.project)
	for _, run := range []struct {
		id, source    string
		version, pull int
	}{{"run-one", "producer-a", 1, 1}, {"run-one", "producer-a", 3, 2}, {"run-two", "producer-b", 1, 1}} {
		historyPhysicalExec(t, f, `INSERT INTO review_run_versions VALUES(?,?,?,?,?,'shared-source-id','cli','','','','completed',1,1,'','',1,1,0,1,0,'[]')`, f.project, run.id, run.version, run.pull, run.source)
	}
	for _, attempt := range []struct {
		source        string
		version, pull int
	}{{"producer-a", 1, 1}, {"producer-a", 3, 2}, {"producer-b", 1, 1}} {
		historyPhysicalExec(t, f, `INSERT INTO review_attempt_versions VALUES(?,?,'shared-attempt',?,?,'cli','','completed','','',NULL,'shared-source-id','','','')`, f.project, attempt.source, attempt.version, attempt.pull)
	}
	for _, number := range []int{8, 9} {
		historyPhysicalExec(t, f, `INSERT INTO review_retired_versions VALUES(?,?,1,'defunct')`, f.project, number)
	}
	historyPhysicalExec(t, f, `INSERT INTO review_retired_versions VALUES(?,8,3,'superseded')`, f.project)
	for _, version := range []int{1, 3} {
		pull := 1
		if version == 3 {
			pull = 2
		}
		historyPhysicalExec(t, f, `INSERT INTO review_finding_texts VALUES(?,'run-one','finding-one',?,'Title',?,'medium')`, f.project, version, fmt.Sprintf("Detail at version %d", version))
		historyPhysicalExec(t, f, `INSERT INTO review_finding_versions VALUES(?,'run-one',?,?,0,'finding-one',?,'accepted','','','','','','','null','null')`, f.project, version, pull, version)
	}
	return f
}

func historyPhysicalExec(t *testing.T, f *apiFixture, statement string, args ...any) {
	t.Helper()
	if _, err := f.store.DB().ExecContext(t.Context(), statement, args...); err != nil {
		t.Fatalf("fixture SQL: %v\n%s", err, statement)
	}
}
func historyPhysicalReject(t *testing.T, f *apiFixture, statement string, args ...any) {
	t.Helper()
	if _, err := f.store.DB().ExecContext(t.Context(), statement, args...); err == nil {
		t.Fatalf("invalid reference accepted:\n%s", statement)
	}
}

func historyPhysicalMemberships(t *testing.T, f *apiFixture) {
	t.Helper()
	for _, statement := range []string{
		`INSERT INTO review_pull_memberships VALUES(?,1,1,NULL,1,0)`,
		`INSERT INTO review_run_memberships VALUES(?,'run-one',1,NULL,1,1,0)`,
		`INSERT INTO review_attempt_memberships VALUES(?,'producer-a','shared-attempt',1,NULL,1,1,0)`,
		`INSERT INTO review_retired_memberships VALUES(?,8,1,NULL,1,0)`,
		`INSERT INTO review_current_pulls VALUES(?,1,1,0)`,
		`INSERT INTO review_current_runs VALUES(?,'run-one',1,1,0)`,
		`INSERT INTO review_current_attempts VALUES(?,'producer-a','shared-attempt',1,1,0)`,
		`INSERT INTO review_current_retired VALUES(?,8,1,0)`,
	} {
		historyPhysicalExec(t, f, statement, f.project)
	}
}

func TestHistoryPhysicalSchemaExactVersionsAndHistoricalMembership(t *testing.T) {
	f := historyPhysicalFixture(t)
	historyPhysicalMemberships(t, f)
	var schema string
	if err := f.store.DB().QueryRow(`SELECT value FROM metadata WHERE key='schema:reviews'`).Scan(&schema); err != nil || schema != fmt.Sprint(ReviewTopologySchemaVersion) {
		t.Fatal("physical declarations changed legacy schema version", schema, err)
	}
	var tables int
	if err := f.store.DB().QueryRow(`SELECT count(*) FROM sqlite_schema WHERE type='table' AND name IN ('review_pull_versions','review_run_versions','review_finding_versions','review_attempt_versions','review_retired_versions','review_pull_memberships','review_run_memberships','review_attempt_memberships','review_retired_memberships','review_current_pulls','review_current_runs','review_current_attempts','review_current_retired')`).Scan(&tables); err != nil || tables != 13 {
		t.Fatal("physical tables missing", tables, err)
	}
	// An omission closes membership but does not erase or rewrite its payload.
	for _, table := range []string{"review_pull_memberships", "review_run_memberships", "review_attempt_memberships", "review_retired_memberships"} {
		historyPhysicalExec(t, f, `UPDATE `+table+` SET end_revision=2 WHERE project_id=?`, f.project)
	}
	for _, statement := range []string{
		`INSERT INTO review_pull_memberships VALUES(?,1,4,NULL,1,7)`,
		`INSERT INTO review_run_memberships VALUES(?,'run-one',4,NULL,3,2,7)`,
		`INSERT INTO review_attempt_memberships VALUES(?,'producer-a','shared-attempt',4,NULL,3,2,7)`,
		`INSERT INTO review_retired_memberships VALUES(?,8,4,NULL,1,7)`,
	} {
		historyPhysicalExec(t, f, statement, f.project)
	}
	// Existing current references still resolve their exact old membership,
	// independently of the newer prospective intervals staged for publication.
	var version, pull, order int
	if err := f.store.DB().QueryRow(`SELECT m.version_revision,m.pull_number,m.run_order FROM review_current_runs c JOIN review_run_memberships m USING(project_id,id,start_revision,pull_number,run_order) WHERE c.project_id=?`, f.project).Scan(&version, &pull, &order); err != nil || version != 1 || pull != 1 || order != 0 {
		t.Fatal("staging changed old current reference", version, pull, order, err)
	}
	for _, test := range []struct{ revision, want int }{{1, 1}, {2, 0}, {3, 0}, {4, 1}} {
		var visible int
		if err := f.store.DB().QueryRow(`SELECT count(*) FROM review_run_memberships WHERE project_id=? AND id='run-one' AND start_revision<=? AND (end_revision IS NULL OR ?<end_revision)`, f.project, test.revision, test.revision).Scan(&visible); err != nil || visible != test.want {
			t.Fatal("gap or return visibility lost", test, visible, err)
		}
	}
	historyPhysicalExec(t, f, `UPDATE review_current_runs SET start_revision=4,pull_number=2,run_order=7 WHERE project_id=?`, f.project)
	for _, test := range []struct {
		version, pull int
		detail        string
	}{{1, 1, "Detail at version 1"}, {3, 2, "Detail at version 3"}} {
		var detail string
		err := f.store.DB().QueryRow(`SELECT t.detail FROM review_run_versions r JOIN review_finding_versions f ON f.project_id=r.project_id AND f.run_id=r.id AND f.run_version_revision=r.version_revision AND f.pull_number=r.pull_number`+historyFindingTextJoin+` WHERE r.project_id=? AND r.id='run-one' AND r.version_revision=? AND r.pull_number=?`, f.project, test.version, test.pull).Scan(&detail)
		if err != nil || detail != test.detail {
			t.Fatal("exact historical finding version lost", detail, err)
		}
	}
	rows, err := f.store.DB().Query(`PRAGMA foreign_key_check`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	if rows.Next() || rows.Err() != nil {
		t.Fatal("physical foreign key violation", rows.Err())
	}
}

func TestHistoryPhysicalSchemaRejectsForeignAndFutureReferences(t *testing.T) {
	f := historyPhysicalFixture(t)
	tests := []struct {
		name, sql string
		args      []any
	}{
		{"version-owner-project", `INSERT INTO review_pull_versions(project_id,number,version_revision,title,state,head_sha,base_ref,base_sha,ci_state,mergeability,complete,run_count,attempt_count,recent_runs_json,latest_attempts_json,metadata_json,delivery_selected) SELECT 'history-other',number,version_revision,title,state,head_sha,base_ref,base_sha,ci_state,mergeability,complete,run_count,attempt_count,recent_runs_json,latest_attempts_json,metadata_json,delivery_selected FROM review_pull_versions WHERE project_id=? AND number=1 AND version_revision=1`, []any{f.project}},
		{"version-owning-snapshot", `INSERT INTO review_retired_versions VALUES(?,10,9,'defunct')`, []any{f.project}},
		{"finding-owner-pr", `UPDATE review_finding_versions SET pull_number=2 WHERE project_id=? AND run_id='run-one' AND run_version_revision=1`, []any{f.project}},
		{"finding-exact-version", `UPDATE review_finding_versions SET run_version_revision=2 WHERE project_id=? AND run_id='run-one' AND run_version_revision=1`, []any{f.project}},
		{"finding-project", `UPDATE review_finding_versions SET project_id='history-other' WHERE project_id=? AND run_version_revision=1`, []any{f.project}},
	}
	for _, table := range []string{"review_pull_memberships", "review_run_memberships", "review_attempt_memberships", "review_retired_memberships"} {
		values := map[string]string{"review_pull_memberships": "?,1,2,NULL,3,0", "review_run_memberships": "?,'run-one',2,NULL,3,2,0", "review_attempt_memberships": "?,'producer-a','shared-attempt',2,NULL,3,2,0", "review_retired_memberships": "?,8,2,NULL,3,0"}[table]
		tests = append(tests, struct {
			name, sql string
			args      []any
		}{table + "-forward-version", `INSERT INTO ` + table + ` VALUES(` + values + `)`, []any{f.project}})
	}
	tests = append(tests,
		struct {
			name, sql string
			args      []any
		}{"run-owner-pr", `INSERT INTO review_run_memberships VALUES(?,'run-one',1,NULL,1,2,0)`, []any{f.project}},
		struct {
			name, sql string
			args      []any
		}{"attempt-owner-pr", `INSERT INTO review_attempt_memberships VALUES(?,'producer-a','shared-attempt',1,NULL,1,2,0)`, []any{f.project}},
		struct {
			name, sql string
			args      []any
		}{"attempt-producer", `INSERT INTO review_attempt_memberships VALUES(?,'unknown-producer','shared-attempt',1,NULL,1,1,0)`, []any{f.project}},
	)
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) { historyPhysicalReject(t, f, test.sql, test.args...) })
	}
}

func TestHistoryPhysicalSchemaPayloadChecksAndProducerKeys(t *testing.T) {
	f := historyPhysicalFixture(t)
	for _, statement := range []string{
		`UPDATE review_pull_versions SET complete=2 WHERE project_id=?`,
		`UPDATE review_pull_versions SET run_count=-1 WHERE project_id=?`,
		`UPDATE review_pull_versions SET attempt_count=-1 WHERE project_id=?`,
		`UPDATE review_run_versions SET attributable=2 WHERE project_id=?`,
		`UPDATE review_run_versions SET finalized=2 WHERE project_id=?`,
		`UPDATE review_run_versions SET found=-1 WHERE project_id=?`,
		`UPDATE review_attempt_versions SET duration_seconds=-1 WHERE project_id=?`,
		`UPDATE review_finding_versions SET position=-1 WHERE project_id=?`,
		`UPDATE review_retired_versions SET reason='merged' WHERE project_id=?`,
		`UPDATE review_retired_versions SET number=2147483648 WHERE project_id=?`,
		// Producer B's source ID is valid in this fixture, but cannot be
		// relabeled to producer A's already retained same-revision identity.
		`UPDATE review_run_versions SET source='producer-a' WHERE project_id=? AND id='run-two'`,
		`UPDATE review_attempt_versions SET source='producer-a' WHERE project_id=? AND source='producer-b'`,
	} {
		historyPhysicalReject(t, f, statement, f.project)
	}
	for _, statement := range []string{
		`INSERT INTO review_pull_memberships VALUES(?,1,1,NULL,1,-1)`,
		`INSERT INTO review_run_memberships VALUES(?,'run-one',1,NULL,1,1,-1)`,
		`INSERT INTO review_attempt_memberships VALUES(?,'producer-a','shared-attempt',1,NULL,1,1,-1)`,
		`INSERT INTO review_retired_memberships VALUES(?,8,1,NULL,1,-1)`,
	} {
		historyPhysicalReject(t, f, statement, f.project)
	}
}

func TestHistoryPhysicalSchemaClosureOpenUniquenessAndCurrentOwnerOrder(t *testing.T) {
	f := historyPhysicalFixture(t)
	historyPhysicalMemberships(t, f)
	for _, table := range []string{"review_pull_memberships", "review_run_memberships", "review_attempt_memberships", "review_retired_memberships"} {
		t.Run(table, func(t *testing.T) {
			for _, end := range []int{0, 1, 9} {
				historyPhysicalReject(t, f, `UPDATE `+table+` SET end_revision=? WHERE project_id=?`, end, f.project)
			}
			// A second still-open interval for the same entity is disallowed even
			// when its snapshot and exact version references are otherwise valid.
			columns := map[string]string{"review_pull_memberships": "project_id,number,3,NULL,version_revision,position", "review_run_memberships": "project_id,id,3,NULL,version_revision,pull_number,run_order", "review_attempt_memberships": "project_id,source,source_attempt_id,3,NULL,version_revision,pull_number,position", "review_retired_memberships": "project_id,number,3,NULL,version_revision,position"}[table]
			historyPhysicalReject(t, f, `INSERT INTO `+table+` SELECT `+columns+` FROM `+table+` WHERE project_id=?`, f.project)
		})
	}
	for _, table := range []string{"review_current_pulls", "review_current_runs", "review_current_attempts", "review_current_retired"} {
		order := "position"
		if table == "review_current_runs" {
			order = "run_order"
		}
		historyPhysicalReject(t, f, `UPDATE `+table+` SET `+order+`=99 WHERE project_id=?`, f.project)
		historyPhysicalReject(t, f, `UPDATE `+table+` SET start_revision=2 WHERE project_id=?`, f.project)
		historyPhysicalReject(t, f, `UPDATE `+table+` SET project_id='history-other' WHERE project_id=?`, f.project)
		if table == "review_current_runs" || table == "review_current_attempts" {
			historyPhysicalReject(t, f, `UPDATE `+table+` SET pull_number=2 WHERE project_id=?`, f.project)
		}
	}
	// Position uniqueness is enforced for otherwise valid, distinct identities.
	for _, test := range []struct{ membership, current string }{
		{`INSERT INTO review_pull_memberships VALUES(?,2,1,NULL,1,0)`, `INSERT INTO review_current_pulls VALUES(?,2,1,0)`},
		{`INSERT INTO review_run_memberships VALUES(?,'run-two',1,NULL,1,1,0)`, `INSERT INTO review_current_runs VALUES(?,'run-two',1,1,0)`},
		{`INSERT INTO review_attempt_memberships VALUES(?,'producer-b','shared-attempt',1,NULL,1,1,0)`, `INSERT INTO review_current_attempts VALUES(?,'producer-b','shared-attempt',1,1,0)`},
		{`INSERT INTO review_retired_memberships VALUES(?,9,1,NULL,1,0)`, `INSERT INTO review_current_retired VALUES(?,9,1,0)`},
	} {
		historyPhysicalExec(t, f, test.membership, f.project)
		historyPhysicalReject(t, f, test.current, f.project)
	}
}

func TestHistoryPhysicalSchemaRetainedReferencesNeverCascade(t *testing.T) {
	f := historyPhysicalFixture(t)
	historyPhysicalMemberships(t, f)
	for _, statement := range []string{
		`DELETE FROM review_snapshots WHERE project_id=? AND revision=1`,
		`DELETE FROM review_pull_versions WHERE project_id=? AND number=1 AND version_revision=1`,
		`DELETE FROM review_run_versions WHERE project_id=? AND id='run-one' AND version_revision=1`,
		`DELETE FROM review_attempt_versions WHERE project_id=? AND source='producer-a' AND version_revision=1`,
		`DELETE FROM review_retired_versions WHERE project_id=? AND number=8 AND version_revision=1`,
		`DELETE FROM review_pull_memberships WHERE project_id=? AND number=1`,
		`DELETE FROM review_run_memberships WHERE project_id=? AND id='run-one'`,
		`DELETE FROM review_attempt_memberships WHERE project_id=? AND source='producer-a'`,
		`DELETE FROM review_retired_memberships WHERE project_id=? AND number=8`,
		`DELETE FROM projects WHERE id=?`,
	} {
		historyPhysicalReject(t, f, statement, f.project)
	}
	// Every new reference declares both actions explicitly: changing an old
	// payload owner must not rewrite references under an apparent valid history.
	for _, table := range []string{"review_pull_versions", "review_run_versions", "review_finding_versions", "review_attempt_versions", "review_retired_versions", "review_pull_memberships", "review_run_memberships", "review_attempt_memberships", "review_retired_memberships", "review_current_pulls", "review_current_runs", "review_current_attempts", "review_current_retired"} {
		rows, err := f.store.DB().Query(`PRAGMA foreign_key_list("` + table + `")`)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var id, seq int
			var parent, from, to, update, del, match string
			if err := rows.Scan(&id, &seq, &parent, &from, &to, &update, &del, &match); err != nil {
				t.Fatal(err)
			}
			if update != "NO ACTION" || del != "NO ACTION" {
				t.Fatalf("retention reference cascades in %s: %s/%s", table, update, del)
			}
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			t.Fatal(err)
		}
	}
}

func TestHistoryPhysicalSchemaPageIndexes(t *testing.T) {
	f := historyPhysicalFixture(t)
	historyPhysicalMemberships(t, f)
	tests := []struct {
		name, query string
		args        []any
	}{
		{"current-run", `SELECT id FROM review_current_runs WHERE project_id=? AND pull_number=1 AND run_order<100 ORDER BY run_order DESC LIMIT 21`, []any{f.project}},
		{"current-attempt", `SELECT source_attempt_id FROM review_current_attempts WHERE project_id=? AND pull_number=1 AND position<100 ORDER BY position DESC LIMIT 21`, []any{f.project}},
		{"current-pull", `SELECT number FROM review_current_pulls WHERE project_id=? AND position> -1 ORDER BY position LIMIT 21`, []any{f.project}},
		{"current-retired", `SELECT number FROM review_current_retired WHERE project_id=? AND position> -1 ORDER BY position LIMIT 21`, []any{f.project}},
		{"historical-run", `SELECT id FROM review_run_memberships WHERE project_id=? AND pull_number=1 AND run_order<100 AND start_revision<=1 AND (end_revision IS NULL OR 1<end_revision) ORDER BY run_order DESC LIMIT 21`, []any{f.project}},
		{"historical-attempt", `SELECT source_attempt_id FROM review_attempt_memberships WHERE project_id=? AND pull_number=1 AND position<100 AND start_revision<=1 AND (end_revision IS NULL OR 1<end_revision) ORDER BY position DESC LIMIT 21`, []any{f.project}},
		{"historical-pull", `SELECT number FROM review_pull_memberships WHERE project_id=? AND position> -1 AND start_revision<=1 AND (end_revision IS NULL OR 1<end_revision) ORDER BY position LIMIT 21`, []any{f.project}},
		{"historical-retired", `SELECT number FROM review_retired_memberships WHERE project_id=? AND position> -1 AND start_revision<=1 AND (end_revision IS NULL OR 1<end_revision) ORDER BY position LIMIT 21`, []any{f.project}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			rows, err := f.store.DB().Query("EXPLAIN QUERY PLAN "+test.query, test.args...)
			if err != nil {
				t.Fatal(err)
			}
			defer rows.Close()
			var details []string
			for rows.Next() {
				var id, parent, unused int
				var detail string
				if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
					t.Fatal(err)
				}
				details = append(details, detail)
			}
			if rows.Err() != nil {
				t.Fatal(rows.Err())
			}
			plan := strings.Join(details, "\n")
			if !strings.Contains(plan, "USING INDEX") && !strings.Contains(plan, "USING COVERING INDEX") || strings.Contains(plan, "TEMP B-TREE") || strings.Contains(plan, "SCAN ") {
				t.Fatalf("page lacks indexed ordered access: %s", plan)
			}
		})
	}
}

func TestReviewSnapshotReferenceIndexes(t *testing.T) {
	type probe struct {
		table, column, index string
	}
	var probes []probe
	for _, prefix := range []string{"pull", "run", "attempt", "retired"} {
		versions := "review_" + prefix + "_versions"
		memberships := "review_" + prefix + "_memberships"
		probes = append(probes,
			probe{versions, "version_revision", versions + "_snapshot"},
			probe{memberships, "start_revision", memberships + "_snapshot_start"},
			probe{memberships, "end_revision", memberships + "_snapshot_end"},
		)
	}

	for _, existing := range []bool{false, true} {
		name := "fresh"
		if existing {
			name = "existing-v13"
		}
		t.Run(name, func(t *testing.T) {
			var f *apiFixture
			retained := map[string]historyMigrationWire{}
			if existing {
				// Build the genuine pre-index v13 migration sequence with retained
				// versions and closed/open intervals, rather than rewind a stamp.
				f = lineageFixture(t, "integrated13")
				if err := EnsureNotificationSchema(t.Context(), f.store); err != nil {
					t.Fatal(err)
				}
				var count int
				if err := f.store.DB().QueryRowContext(t.Context(), `SELECT count(*) FROM metadata WHERE key='schema:review_retention_indexes'`).Scan(&count); err != nil || count != 0 {
					t.Fatal("pre-index fixture already has the additive domain", count, err)
				}
				for _, p := range probes {
					if err := f.store.DB().QueryRowContext(t.Context(), `SELECT count(*) FROM sqlite_schema WHERE type='index' AND name=?`, p.index).Scan(&count); err != nil || count != 0 {
						t.Fatal("pre-index fixture already has index", p.index, count, err)
					}
				}
				for _, route := range []string{
					"/queue?limit=1",
					"/pulls/7?snapshot=legacy-one",
					"/pulls/8?snapshot=legacy-four",
					"/pulls/7?snapshot=legacy-nine",
				} {
					wire := historyMigrationRead(t, f, route)
					if wire.Status != 200 {
						t.Fatalf("retained fixture read %s: %d %s", route, wire.Status, wire.Body)
					}
					retained[route] = wire
				}
				var version string
				if err := f.store.DB().QueryRowContext(t.Context(), `SELECT value FROM metadata WHERE key='schema:reviews'`).Scan(&version); err != nil || version != "13" {
					t.Fatal("pre-index fixture is not reviews v13", version, err)
				}
				if err := EnsureSchema(t.Context(), f.store); err != nil {
					t.Fatal("add indexes to existing reviews v13", err)
				}
				// The current run reader requires finding texts, added after v13.
				// Production serves it only after startup completes the schema.
				historyMigrationCurrentRun(t, f, "legacy-one", runOpaqueID(f.project, "producer-a", "shared-run"), 7, true)
			} else {
				f = newAPIFixture(t)
			}

			for key, want := range map[string]string{"schema:reviews": fmt.Sprint(ReviewTopologySchemaVersion), "schema:review_retention_indexes": "1"} {
				var got string
				if err := f.store.DB().QueryRowContext(t.Context(), `SELECT value FROM metadata WHERE key=?`, key).Scan(&got); err != nil || got != want {
					t.Fatalf("%s = %q, want %q: %v", key, got, want, err)
				}
			}
			for _, p := range probes {
				t.Run(p.index, func(t *testing.T) {
					var columns string
					if err := f.store.DB().QueryRowContext(t.Context(), `SELECT group_concat(name,',') FROM (SELECT name FROM pragma_index_info(?) ORDER BY seqno)`, p.index).Scan(&columns); err != nil || columns != "project_id,"+p.column {
						t.Fatalf("index columns = %q, want project_id,%s: %v", columns, p.column, err)
					}
					// Do not force INDEXED BY: the ordinary child-FK probe must
					// naturally constrain both columns, not scan a project's history.
					rows, err := f.store.DB().QueryContext(t.Context(), `EXPLAIN QUERY PLAN SELECT rowid FROM `+p.table+` WHERE project_id=? AND `+p.column+`=?`, f.project, 1)
					if err != nil {
						t.Fatal(err)
					}
					defer rows.Close()
					var plan []string
					for rows.Next() {
						var id, parent, unused int
						var detail string
						if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
							t.Fatal(err)
						}
						plan = append(plan, detail)
					}
					if err := rows.Err(); err != nil {
						t.Fatal(err)
					}
					if len(plan) != 1 || !strings.HasPrefix(plan[0], "SEARCH "+p.table+" ") || !strings.Contains(plan[0], "INDEX "+p.index+" (") || !strings.Contains(plan[0], "(project_id=? AND "+p.column+"=?)") {
						t.Fatalf("expected full composite child-FK lookup, got %v", plan)
					}
				})
			}
			var workspaceIndexes int
			if err := f.store.DB().QueryRowContext(t.Context(), `SELECT count(*) FROM sqlite_schema WHERE type='index' AND tbl_name='review_workspace' AND sql IS NOT NULL`).Scan(&workspaceIndexes); err != nil || workspaceIndexes != 0 {
				t.Fatal("workspace needs no additional index beyond its project primary key", workspaceIndexes, err)
			}
			for route, want := range retained {
				if got := historyMigrationRead(t, f, route); !reflect.DeepEqual(got, want) {
					t.Fatalf("additive indexes changed retained read %s\nbefore=%+v\nafter=%+v", route, want, got)
				}
			}
			before := historyMigrationDatabaseDigest(t, f)
			if err := EnsureSchema(t.Context(), f.store); err != nil {
				t.Fatal("repeat startup", err)
			}
			if after := historyMigrationDatabaseDigest(t, f); after != before {
				t.Fatal("repeat startup changed schema or persisted rows")
			}
		})
	}
}

// Build each real predecessor from its migration sequence, not by merely
// changing a current database's version stamp.
func lineageFixture(t *testing.T, lineage string, configureLegacy ...func(*apiFixture)) *apiFixture {
	t.Helper()
	f, _, _, _ := historyMigrationLegacyFixture(t)
	for _, configure := range configureLegacy {
		configure(f)
	}
	migrations := append(reviewSchemaMigrations(), historyMigrationSQL(), CurrentSummarySchemaSQLV8(), CurrentRunOrderSchemaSQL(), pullMetadataMigrationSQL(), attemptReasonMigrationSQL(), channelRunCountsMigrationSQL())
	switch lineage {
	case "main10":
		migrations = append(migrations, completedChannelRunCountsMigrationSQL())
	case "slice11":
		migrations = append(migrations, completedChannelRunCountsMigrationSQL(), ExternalHostedSchemaSQL())
	case "integrated10":
		migrations = append(migrations, ExternalHostedSchemaSQL())
	case "integrated11":
		migrations = append(migrations, ExternalHostedSchemaSQL(), deliverySelectionMigrationSQL())
	case "integrated12", "integrated13", "integrated14":
		migrations = append(migrations, ExternalHostedSchemaSQL(), deliverySelectionMigrationSQL(), completedChannelRunCountsMigrationSQL())
		if lineage != "integrated12" {
			migrations = append(migrations, operationalProofMigrationSQL())
		}
		if lineage == "integrated14" {
			migrations = append(migrations, findingTextMigrationSQL())
		}
	default:
		t.Fatal("unknown fixture lineage")
	}
	if err := f.store.EnsureSchemaWithBackfill(t.Context(), "reviews", migrations, backfillCurrentReviewIndexes); err != nil {
		t.Fatal(err)
	}
	return f
}

func TestReviewSchemaLineagesConvergeWithoutChangingRetainedData(t *testing.T) {
	for _, lineage := range []string{"main10", "slice11", "integrated10", "integrated11", "integrated12", "integrated13", "integrated14"} {
		t.Run(lineage, func(t *testing.T) {
			f := lineageFixture(t, lineage)
			const selectedQuery = `SELECT json_group_array(json_array(project_id,number,version_revision)) FROM (SELECT project_id,number,version_revision FROM review_pull_versions WHERE delivery_selected=0 ORDER BY project_id,number,version_revision)`
			const frontierQuery = `SELECT json_group_array(json_array(project_id,repository_id,pull_number,cutoff_at,initialized_at)) FROM (SELECT * FROM review_hosted_discovery_state ORDER BY project_id,repository_id,pull_number)`
			wantUnselected, wantFrontiers := "[]", "[]"
			if lineage == "integrated11" || lineage == "integrated12" || lineage == "integrated13" || lineage == "integrated14" {
				if _, err := f.store.DB().Exec(`UPDATE review_pull_versions SET delivery_selected=0 WHERE rowid=(SELECT min(rowid) FROM review_pull_versions)`); err != nil {
					t.Fatal(err)
				}
				if err := f.store.DB().QueryRow(selectedQuery).Scan(&wantUnselected); err != nil || wantUnselected == "[]" {
					t.Fatal("Delivery fixture did not retain the unselected identity", err)
				}
			}
			if lineage != "main10" {
				if _, err := f.store.DB().Exec(`INSERT INTO review_hosted_discovery_state VALUES(?,701,7,'2026-01-01T00:00:00Z','2026-01-02T00:00:00Z')`, f.project); err != nil {
					t.Fatal(err)
				}
				if err := f.store.DB().QueryRow(frontierQuery).Scan(&wantFrontiers); err != nil || wantFrontiers == "[]" {
					t.Fatal("Hosted fixture did not retain its frontier", err)
				}
			}
			if lineage == "integrated14" {
				if err := f.store.EnsureSchemaWithCompatibility(t.Context(), ActivityIndexDomain, [][]string{ActivityIndexSchemaSQL()}, checkActivityIndex, backfillActivityIndex); err != nil {
					t.Fatal(err)
				}
				if err := EnsureNotificationSchema(t.Context(), f.store); err != nil {
					t.Fatal(err)
				}
				if err := f.store.EnsureSchema(t.Context(), "review_retention_indexes", SnapshotReferenceIndexSchemaSQL()); err != nil {
					t.Fatal(err)
				}
				if err := f.store.EnsureSchema(t.Context(), "review_hosted_request_times", HostedRequestTimeSchemaSQL()); err != nil {
					t.Fatal(err)
				}
			}
			var metadataBefore string
			const metadataQuery = `SELECT group_concat(hex(metadata_json),'|') FROM (SELECT metadata_json FROM review_pull_versions ORDER BY project_id,number,version_revision)`
			if err := f.store.DB().QueryRow(metadataQuery).Scan(&metadataBefore); err != nil {
				t.Fatal(err)
			}
			before := metadataLegacyRows(t, f)
			if err := EnsureSchema(t.Context(), f.store); err != nil {
				t.Fatal(err)
			}
			if lineage == "integrated14" {
				currentDigest := historyMigrationDatabaseDigest(t, f)
				if err := EnsureSchema(t.Context(), f.store); err != nil || currentDigest != historyMigrationDatabaseDigest(t, f) {
					t.Fatal("startup after all current migrations was not an exact no-op", err)
				}
			}
			if after := metadataLegacyRows(t, f); !metadataLegacyRowsEqual(before, after) {
				t.Fatal("retained data changed")
			}
			var metadataAfter string
			if err := f.store.DB().QueryRow(metadataQuery).Scan(&metadataAfter); err != nil || metadataAfter != metadataBefore {
				t.Fatal("retained metadata bodies changed", err)
			}
			var version string
			if err := f.store.DB().QueryRow(`SELECT value FROM metadata WHERE key='schema:reviews'`).Scan(&version); err != nil || version != fmt.Sprint(ReviewTopologySchemaVersion) {
				t.Fatal(version, err)
			}
			if err := f.store.DB().QueryRow(`SELECT value FROM metadata WHERE key='schema:review_hosted_request_times'`).Scan(&version); err != nil || version != "1" {
				t.Fatal("request-time schema was not installed", version, err)
			}
			var selected, frontiers string
			if err := f.store.DB().QueryRow(selectedQuery).Scan(&selected); err != nil || selected != wantUnselected {
				t.Fatal("Delivery prerequisite missing or existing identity selection changed", selected, wantUnselected, err)
			}
			if err := f.store.DB().QueryRow(frontierQuery).Scan(&frontiers); err != nil || frontiers != wantFrontiers {
				t.Fatal("discovery frontier changed", frontiers, wantFrontiers, err)
			}
			for _, validate := range []func(context.Context, HistoryQuery) error{ValidateHistoryReferences, ValidateCurrentSummaries, ValidateCurrentRunOrder, ValidateExternalHostedFrontiers} {
				if err := validate(t.Context(), f.store.DB()); err != nil {
					t.Fatal(err)
				}
			}
			digest := historyMigrationDatabaseDigest(t, f)
			if err := EnsureSchema(t.Context(), f.store); err != nil || historyMigrationDatabaseDigest(t, f) != digest {
				t.Fatal("repeat startup changed current data", err)
			}
		})
	}
}

var lineageFaultRegister sync.Once
var lineageFaultReached atomic.Bool

func TestReviewSchemaLineageRepairRollsBackWithPendingMigration(t *testing.T) {
	lineageFaultRegister.Do(func() {
		sqlite.MustRegisterScalarFunction("test_lineage_count_fault", 0, func(*sqlite.FunctionContext, []driver.Value) (driver.Value, error) {
			lineageFaultReached.Store(true)
			return nil, nil
		})
	})
	for _, lineage := range []string{"main10", "slice11"} {
		t.Run(lineage, func(t *testing.T) {
			f := lineageFixture(t, lineage)
			if _, err := f.store.DB().Exec(`CREATE TRIGGER refuse_lineage_count_update BEFORE UPDATE ON review_current_totals BEGIN SELECT test_lineage_count_fault(); SELECT RAISE(ABORT,'fixture count migration failure'); END`); err != nil {
				t.Fatal(err)
			}
			before := historyMigrationDatabaseDigest(t, f)
			lineageFaultReached.Store(false)
			if err := EnsureSchema(t.Context(), f.store); err == nil || !lineageFaultReached.Load() {
				t.Fatal("pending migration did not reach injected failure", err)
			}
			if historyMigrationDatabaseDigest(t, f) != before {
				t.Fatal("compatibility repair or version metadata escaped rollback")
			}
		})
	}
}

func TestReviewSchemaLineageUnknownShapesRefuseWithoutWrites(t *testing.T) {
	cases := []struct{ name, lineage, sql string }{
		{"partial-discovery", "integrated10", `DROP INDEX review_run_versions_external_source`},
		{"missing-discovery", "slice11", `DROP INDEX review_run_versions_external_source; DROP TABLE review_hosted_discovery_state`},
		{"changed-discovery", "integrated11", `DROP INDEX review_run_versions_external_source; CREATE INDEX review_run_versions_external_source ON review_run_versions(project_id,head_sha)`},
		{"changed-view", "main10", `DROP VIEW review_pulls; CREATE VIEW review_pulls AS SELECT 1 AS invalid`},
		{"current-missing-discovery", "integrated12", `DROP INDEX review_run_versions_external_source`},
		{"current-stamp-without-finding-text-split", "integrated13", `UPDATE metadata SET value='14' WHERE key='schema:reviews'`},
		{"current-missing-run-view", "integrated14", `DROP VIEW review_runs`},
		{"current-run-view-drift", "integrated14", `DROP VIEW review_runs; CREATE VIEW review_runs AS SELECT 1 AS invalid`},
		{"v13-stamp-without-operational-proof", "integrated12", `UPDATE metadata SET value='13' WHERE key='schema:reviews'`},
		{"v13-noncanonical-finding-view", "integrated13", `DROP VIEW review_findings; CREATE VIEW review_findings AS SELECT 1 AS invalid`},
		{"current-finding-view-drift", "integrated14", `DROP VIEW review_findings; CREATE VIEW review_findings AS SELECT 1 AS invalid`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := lineageFixture(t, tc.lineage)
			if err := f.store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error { _, err := tx.ExecContext(ctx, tc.sql); return err }); err != nil {
				t.Fatal(err)
			}
			before := historyMigrationDatabaseDigest(t, f)
			err := EnsureSchema(t.Context(), f.store)
			var failure *core.Error
			if !errors.As(err, &failure) || failure.Code != "schema_incompatible" {
				t.Fatal("unknown lineage accepted or misclassified", err)
			}
			if historyMigrationDatabaseDigest(t, f) != before {
				t.Fatal("refusal changed database")
			}
		})
	}
	t.Run("widened-layout-misstamped-eleven", func(t *testing.T) {
		f := lineageFixture(t, "integrated14")
		if err := EnsureSchema(t.Context(), f.store); err != nil {
			t.Fatal(err)
		}
		if _, err := f.store.DB().Exec(`UPDATE metadata SET value='11' WHERE key='schema:reviews'`); err != nil {
			t.Fatal(err)
		}
		before := historyMigrationDatabaseDigest(t, f)
		var failure *core.Error
		if err := EnsureSchema(t.Context(), f.store); !errors.As(err, &failure) || failure.Code != "schema_incompatible" {
			t.Fatalf("widened layout did not fail lineage classification: %v", err)
		}
		if historyMigrationDatabaseDigest(t, f) != before {
			t.Fatal("lineage refusal changed durable rows")
		}
	})
	t.Run("current-missing-Delivery", func(t *testing.T) {
		f := lineageFixture(t, "integrated12")
		if err := f.store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
			for _, q := range []string{`DROP VIEW review_pulls`, `ALTER TABLE review_pull_versions DROP COLUMN delivery_selected`, HistoryReadViewSQLV10()["review_pulls"]} {
				if _, err := tx.ExecContext(ctx, q); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		before := historyMigrationDatabaseDigest(t, f)
		if err := EnsureSchema(t.Context(), f.store); err == nil || historyMigrationDatabaseDigest(t, f) != before {
			t.Fatal("current schema guessed/repaired as an old lineage", err)
		}
	})
}

func TestReviewSchemaLineageUpgradesOriginalCompletedOnlyCounters(t *testing.T) {
	for _, lineage := range []string{"main10", "slice11"} {
		t.Run(lineage, func(t *testing.T) {
			f := lineageFixture(t, lineage, func(f *apiFixture) {
				// One legitimate failed run in the current snapshot, retained
				// alongside a completed run on the other pull.
				if _, err := f.store.DB().Exec(`UPDATE review_runs SET outcome='failed',complete=0 WHERE project_id=? AND snapshot_id='legacy-nine' AND pull_number=8`, f.project); err != nil {
					t.Fatal(err)
				}
				if _, err := f.store.DB().Exec(`UPDATE review_pulls SET recent_runs_json=json_set(recent_runs_json,'$[0].outcome','failed','$[0].complete',json('false')) WHERE project_id=? AND snapshot_id='legacy-nine' AND number=8`, f.project); err != nil {
					t.Fatal(err)
				}
			})
			pullCounts := func() (runs, completed int64) {
				t.Helper()
				if err := f.store.DB().QueryRow(`SELECT run_count,cli_run_count FROM review_current_totals WHERE project_id=? AND pull_number=8`, f.project).Scan(&runs, &completed); err != nil {
					t.Fatal(err)
				}
				return
			}
			if runs, completed := pullCounts(); runs != 1 || completed != 0 {
				t.Fatal("legacy migration did not produce original completed-only counters", runs, completed)
			}
			digest := historyMigrationDatabaseDigest(t, f)
			if err := ValidateCurrentSummaries(t.Context(), f.store.DB()); err != nil || historyMigrationDatabaseDigest(t, f) != digest {
				t.Fatal("read-only validation rejected or changed original completed-only lineage", err)
			}
			before := metadataLegacyRows(t, f)
			if err := EnsureSchema(t.Context(), f.store); err != nil {
				t.Fatal("startup rejected original completed-only lineage", err)
			}
			if err := ValidateCurrentSummaries(t.Context(), f.store.DB()); err != nil {
				t.Fatal(err)
			}
			if runs, completed := pullCounts(); runs != 1 || completed != 0 || !metadataLegacyRowsEqual(before, metadataLegacyRows(t, f)) {
				t.Fatal("completed-only upgrade changed original history or counters", runs, completed)
			}
		})
	}
}

func TestReviewSizeWitnessV15UpgradeSpansHistoryBatchesAndRollsBack(t *testing.T) {
	f := newAPIFixtureWithSchema(t, func(ctx context.Context, store *core.Store) error {
		if err := store.EnsureSchemaWithCompatibility(ctx, "reviews", reviewMigrationsThroughV15(), reconcileReviewSchemaLineage, ensureCurrentReviewIndexes); err != nil {
			return err
		}
		if err := store.EnsureSchemaWithCompatibility(ctx, ActivityIndexDomain, [][]string{ActivityIndexSchemaSQL()}, checkActivityIndex, backfillActivityIndex); err != nil {
			return err
		}
		if err := store.EnsureSchema(ctx, "review_retention_indexes", SnapshotReferenceIndexSchemaSQL()); err != nil {
			return err
		}
		if err := store.EnsureSchema(ctx, "review_hosted_request_times", HostedRequestTimeSchemaSQL()); err != nil {
			return err
		}
		return EnsureNotificationSchema(ctx, store)
	})
	pulls := make([]PullInput, 6)
	for i := range pulls {
		p := completedChannelPull()
		p.Number, p.State = int64(i+1), "open"
		for j := range p.Runs {
			p.Runs[j].SourceRunID = fmt.Sprintf("pull-%d-%s", p.Number, p.Runs[j].SourceRunID)
		}
		pulls[i] = p
	}
	pulls[0].Runs[0].Attributable = false
	first := historyObservationPost(t, f, reviewRequest(0, pulls), "true-v15-first")
	pulls[0].Runs[1].Attributable = false
	second := historyObservationPost(t, f, reviewRequest(1, pulls), "true-v15-second")
	pulls[0].Runs[1].Attributable = true
	third := historyObservationPost(t, f, reviewRequest(2, pulls), "true-v15-third")
	for want, snap := range map[int64]string{22: second.ID, 23: third.ID} {
		var count, members int64
		err := f.store.DB().QueryRow(`SELECT count(*) FROM review_runs WHERE project_id=? AND snapshot_id=? AND pull_number=1
 AND outcome='completed' AND complete=1 AND attributable=1`, f.project, snap).Scan(&count)
		if err != nil || count != want {
			t.Fatal("previous history oracle differs", count, want, err)
		}
		if err := f.store.DB().QueryRow(`SELECT count(*) FROM review_run_memberships`).Scan(&members); err != nil || members <= reviewSizeBackfillPage {
			t.Fatal("retained fixture must cross a keyset batch", members, err)
		}
	}
	if err := ReviewSizeCompletionLayout(t.Context(), f.store.DB(), false); err != nil {
		t.Fatal("v15 already has new objects", err)
	}
	historyPhysicalExec(t, f, `INSERT INTO metadata(key,value) VALUES(?, '2')`, core.ReviewHistoryFloorPrefix+f.project)
	var paddingStart int64
	var paddingRun string
	if err := f.store.DB().QueryRow(`SELECT id,start_revision FROM review_current_runs WHERE project_id=? AND pull_number=6 LIMIT 1`, f.project).Scan(&paddingRun, &paddingStart); err != nil {
		t.Fatal(err)
	}
	historyPhysicalExec(t, f, `UPDATE review_run_memberships SET end_revision=3 WHERE project_id=? AND id=? AND start_revision=?`, f.project, paddingRun, paddingStart)
	damagedBefore := historyMigrationDatabaseDigest(t, f)
	if err := EnsureSchema(t.Context(), f.store); err == nil || historyMigrationDatabaseDigest(t, f) != damagedBefore {
		t.Fatalf("v16 DDL and stamp did not roll back with inconsistent history: %v", err)
	}
	if err := ReviewSizeCompletionLayout(t.Context(), f.store.DB(), false); err != nil {
		t.Fatal("rollback left witness DDL", err)
	}
	historyPhysicalExec(t, f, `UPDATE review_run_memberships SET end_revision=NULL WHERE project_id=? AND id=? AND start_revision=?`, f.project, paddingRun, paddingStart)
	previous := historyMigrationRead(t, f, "/pulls/1?snapshot="+second.ID)
	if previous.Status != http.StatusOK {
		t.Fatalf("authentic v15 detail did not return a readable baseline: %d %s", previous.Status, previous.Body)
	}
	requireBelowFloor := func() {
		t.Helper()
		older := historyMigrationRead(t, f, "/pulls/1?snapshot="+first.ID)
		var body struct {
			Error core.Error `json:"error"`
		}
		if err := json.Unmarshal([]byte(older.Body), &body); err != nil || older.Status != http.StatusNotFound ||
			body.Error.Code != "not_found" || body.Error.Message != "The review snapshot is unavailable." {
			t.Fatalf("below-floor snapshot did not return the expected refusal: %d %s (%v)", older.Status, older.Body, err)
		}
	}
	requireBelowFloor()
	if err := EnsureSchema(t.Context(), f.store); err != nil {
		t.Fatal("v15 upgrade", err)
	}
	if got := historyMigrationRead(t, f, "/pulls/1?snapshot="+second.ID); !reflect.DeepEqual(got, previous) {
		t.Fatal("v16 migration rewrote retained wire history")
	}
	requireBelowFloor()
	for _, tc := range []struct{ pull, revision, start, count int64 }{
		{1, 2, 2, 22}, {1, 3, 3, 23}, {6, 2, 2, 24}, {6, 3, 2, 24},
	} {
		w, err := readReviewSizeCompletion(t.Context(), f.store.DB(), f.project, tc.pull, tc.revision)
		if err != nil || w.start != tc.start || w.count != tc.count {
			t.Fatalf("v15 witness %+v, %v, want %+v", w, err, tc)
		}
	}
	if err := ValidateReviewSizeCompletion(t.Context(), f.store.DB()); err != nil {
		t.Fatal("migrated projection differs from retained records", err)
	}
	beforeRestart := historyMigrationDatabaseDigest(t, f)
	if err := EnsureSchema(t.Context(), f.store); err != nil || historyMigrationDatabaseDigest(t, f) != beforeRestart {
		t.Fatal("v16 restart changed derived or historical contents", err)
	}
	// v17 must still reject an in-range count that disagrees with retained runs.
	historyPhysicalExec(t, f, `UPDATE review_size_completions SET completed_count=21 WHERE pull_number=1 AND start_revision=2`)
	wrongCount := historyMigrationDatabaseDigest(t, f)
	if err := EnsureSchema(t.Context(), f.store); err == nil || historyMigrationDatabaseDigest(t, f) != wrongCount {
		t.Fatal("v17 startup accepted or rewrote a false retained size count", err)
	}
	historyPhysicalExec(t, f, `UPDATE review_size_completions SET completed_count=22 WHERE pull_number=1 AND start_revision=2`)
	historyPhysicalExec(t, f, `CREATE TRIGGER unexpected_size_witness_program AFTER UPDATE ON review_size_completions BEGIN SELECT 1; END`)
	damagedDDL := historyMigrationDatabaseDigest(t, f)
	var wrongSchema *core.Error
	if err := EnsureSchema(t.Context(), f.store); !errors.As(err, &wrongSchema) || wrongSchema.Code != "schema_incompatible" || historyMigrationDatabaseDigest(t, f) != damagedDDL {
		t.Fatal("extra witness program was accepted or changed storage", err)
	}
	historyPhysicalExec(t, f, `DROP TRIGGER unexpected_size_witness_program`)
	beforeRestart = historyMigrationDatabaseDigest(t, f)
	var failure *core.Error
	err := f.store.EnsureSchemaWithCompatibility(t.Context(), "reviews", reviewMigrationsThroughV15(), nil, nil)
	if !errors.As(err, &failure) || failure.Code != "schema_unsupported" || historyMigrationDatabaseDigest(t, f) != beforeRestart {
		t.Fatal("v15 startup gate did not refuse or changed storage", err)
	}
}

func TestReviewSizeCompletionLayoutReservesNamesCaseInsensitively(t *testing.T) {
	f := newAPIFixtureWithSchema(t, func(ctx context.Context, store *core.Store) error {
		return store.EnsureSchemaWithCompatibility(ctx, "reviews", reviewMigrationsThroughV15(), reconcileReviewSchemaLineage, ensureCurrentReviewIndexes)
	})
	if err := ReviewSizeCompletionLayout(t.Context(), f.store.DB(), false); err != nil {
		t.Fatalf("v15 with no completion objects: %v", err)
	}
	for _, fixture := range []struct{ create, drop string }{
		{`CREATE TABLE REVIEW_SIZE_COMPLETIONS (unused INTEGER)`, `DROP TABLE REVIEW_SIZE_COMPLETIONS`},
		{`CREATE INDEX REVIEW_SIZE_COMPLETIONS_OPEN ON projects(id)`, `DROP INDEX REVIEW_SIZE_COMPLETIONS_OPEN`},
	} {
		historyPhysicalExec(t, f, fixture.create)
		var refused *core.Error
		if err := ReviewSizeCompletionLayout(t.Context(), f.store.DB(), false); !errors.As(err, &refused) || refused.Code != "schema_incompatible" {
			t.Fatalf("unavailable reserved completion name accepted: %v", err)
		}
		historyPhysicalExec(t, f, fixture.drop)
	}
}

func TestReviewSizeWitnessV16UpgradeRefusesCorruptPredecessor(t *testing.T) {
	f := newAPIFixtureWithSchema(t, func(ctx context.Context, store *core.Store) error {
		migrations := append(reviewMigrationsThroughV15(), ReviewSizeCompletionSchemaSQL())
		return store.EnsureSchemaWithCompatibility(ctx, "reviews", migrations, reconcileReviewSchemaLineage, ensureCurrentReviewIndexes)
	})
	p := nativePull(1)
	p.State = "open"
	f.observe(t, reviewRequest(0, []PullInput{p}), "size-v16-source")
	if err := ValidateReviewSizeCompletion(t.Context(), f.store.DB()); err != nil {
		t.Fatal("fixture must start with a canonical v16 witness", err)
	}
	if err := ReviewTopologyLayout(t.Context(), f.store.DB(), false); err != nil {
		t.Fatal("fixture unexpectedly has topology", err)
	}
	historyPhysicalExec(t, f, `UPDATE review_size_completions SET completed_count=1 WHERE project_id=? AND pull_number=1`, f.project)
	beforeFailure := historyMigrationDatabaseDigest(t, f)
	var refused *core.Error
	if err := EnsureSchema(t.Context(), f.store); !errors.As(err, &refused) || refused.Code != "storage_unavailable" {
		t.Fatalf("accepted a corrupt v16 completion witness: %v", err)
	}
	if historyMigrationDatabaseDigest(t, f) != beforeFailure {
		t.Fatal("refusal changed schema stamp, retained history or witness")
	}
	if err := ReviewTopologyLayout(t.Context(), f.store.DB(), false); err != nil {
		t.Fatal("failed migration installed topology", err)
	}
	historyPhysicalExec(t, f, `UPDATE review_size_completions SET completed_count=0 WHERE project_id=? AND pull_number=1`, f.project)
	if err := EnsureSchema(t.Context(), f.store); err != nil {
		t.Fatal("valid v16 upgrade must still succeed", err)
	}
	var version string
	if err := f.store.DB().QueryRow(`SELECT value FROM metadata WHERE key='schema:reviews'`).Scan(&version); err != nil || version != fmt.Sprint(ReviewTopologySchemaVersion) {
		t.Fatal("valid upgrade did not advance the stamp", version, err)
	}
	w, err := readReviewSizeCompletion(t.Context(), f.store.DB(), f.project, 1, 1)
	if err != nil || w.start != 1 || w.count != 0 || w.end.Valid {
		t.Fatal("valid upgrade rewrote the retained witness", w, err)
	}
}
