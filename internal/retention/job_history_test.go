package retention

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/benhook1013/FireController/internal/core"
	"github.com/benhook1013/FireController/internal/inbox"
	"github.com/benhook1013/FireController/internal/jobs"
	_ "modernc.org/sqlite"
)

func legacyJobHistoryWhere(s jobHistoryPolicy) string {
	// Progress may contain many entries per owning revision. DENSE_RANK
	// assigns one rank to every row in a revision; windows also detect
	// recent peers and the current projection evidence without rescanning
	// a large owner's history separately for each of its revisions.
	if s.table == "job_progress_history" {
		return fmt.Sprintf(`rowid IN (
			WITH ranked AS (
				SELECT sequence,job_revision,
					DENSE_RANK() OVER (PARTITION BY project_id,job_id ORDER BY job_revision DESC) AS rank,
					MAX(sequence) OVER (PARTITION BY project_id,job_id) AS current_sequence,
					MAX(sequence) OVER (PARTITION BY project_id,job_id,job_revision) AS last_sequence,
					MAX(CASE WHEN %s<(?,?) THEN 0 ELSE 1 END)
						OVER (PARTITION BY project_id,job_id,job_revision) AS protect_window
				FROM job_progress_history
			)
			SELECT sequence FROM ranked
			WHERE rank>%d AND job_revision>1 AND protect_window=0 AND last_sequence<>current_sequence
		)`, historyTimeTuple("created_at"), retainedJobHistoryRevisions)
	}

	return s.where()
}

func TestJobHistoryEligibility(t *testing.T) {
	cutoff := time.Date(2026, 10, 20, 12, 8, 9, 500, time.UTC)
	for _, spec := range jobHistoryPolicies {
		t.Run(spec.table, func(t *testing.T) {
			db, err := sql.Open("sqlite", ":memory:")
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			columns := fmt.Sprintf("project_id TEXT, %s TEXT, %s INTEGER, %s TEXT", spec.owner, spec.revision, spec.timestamp)
			if spec.table == "job_progress_history" {
				columns += ", sequence INTEGER PRIMARY KEY"
			}
			if _, err := db.Exec("CREATE TABLE " + spec.table + "(" + columns + ")"); err != nil {
				t.Fatal(err)
			}
			put := func(project, owner string, revision int, at time.Time) {
				t.Helper()
				values := []any{project, owner, revision, at.Format(time.RFC3339Nano)}
				placeholders := "?,?,?,?"
				if spec.table == "job_progress_history" {
					placeholders += ",NULL"
				}
				if _, err := db.Exec("INSERT INTO "+spec.table+" VALUES("+placeholders+")", values...); err != nil {
					t.Fatal(err)
				}
			}
			zone := time.FixedZone("ahead", 3600)
			for i := 1; i <= 28; i++ {
				at := cutoff.Add(-time.Hour)
				switch i {
				case 3:
					at = cutoff
				case 4:
					at = cutoff.Add(time.Nanosecond)
				case 5:
					at = cutoff.Add(-time.Nanosecond).In(zone)
				case 6:
					at = cutoff.Add(time.Hour)
				}
				put("one", "owner", i, at)
			}
			put("other", "owner", 2, cutoff.Add(-time.Hour))
			put("one", "other", 2, cutoff.Add(-time.Hour))
			want := "2,5,7,8"
			if spec.table == "job_progress_history" {
				// Rev 9 is the oldest of twenty distinct revisions, while
				// rev 8 is immediately outside. Append repeats after newer
				// revisions to test ordering by owning revision, not sequence.
				for range 4 {
					put("one", "owner", 1, cutoff.Add(-time.Hour))
					put("one", "owner", 8, cutoff.Add(-time.Hour))
					put("one", "owner", 9, cutoff.Add(-time.Hour))
				}
				put("one", "owner", 2, cutoff.Add(time.Nanosecond))
				// The append head can refer to a nonmonotonic revision
				// and remains the evidence of the live current projection.
				put("one", "owner", 7, cutoff.Add(-time.Hour))
				want = "5,8,8,8,8,8"
			}
			match := func() string {
				t.Helper()
				var ids string
				q := "SELECT COALESCE(group_concat(r, ','),'') FROM (SELECT " + spec.revision +
					" r FROM " + spec.table + " WHERE " + legacyJobHistoryWhere(spec) + " ORDER BY " + spec.revision + ")"
				if err := db.QueryRow(q, cutoff.Unix(), cutoff.Nanosecond()).Scan(&ids); err != nil {
					t.Fatal(err)
				}
				return ids
			}
			if spec.table == "job_progress_history" {
				installProgressRetentionTestIndexes(t, db)
				_, ids, err := readProgressRetentionPage(t.Context(), db, 0, 100, cutoff)
				if err != nil || fmt.Sprint(ids) != "[5 8 32 35 38 41]" {
					t.Fatalf("indexed selection: %v, %v", ids, err)
				}
			}
			if got := match(); got != want {
				t.Fatalf("eligible revisions = %q; want %q", got, want)
			}
			if _, err := db.Exec("DELETE FROM "+spec.table+" WHERE "+legacyJobHistoryWhere(spec), cutoff.Unix(), cutoff.Nanosecond()); err != nil {
				t.Fatal(err)
			}
			if got := match(); got != "" {
				t.Fatalf("second pass still has eligible revisions: %s", got)
			}
		})
	}
}

// Exercise the exact worker helper against a database large enough to cross a
// batch boundary; live schema and restore compatibility are tested separately.
func installProgressRetentionTestIndexes(t *testing.T, db *sql.DB) {
	t.Helper()
	for _, ddl := range []string{jobs.ProgressSchemaSQL()[2], jobs.ProgressRetentionIndexSQL} {
		if _, err := db.Exec(ddl); err != nil {
			t.Fatal(err)
		}
	}
}

func TestJobHistoryPassDryRunAndIdempotence(t *testing.T) {
	ctx := t.Context()
	store, err := core.Open(ctx, filepath.Join(t.TempDir(), "state"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	const rowCount = BatchRows + 25
	cutoff := time.Date(2026, 10, 20, 0, 0, 0, 0, time.UTC)
	for _, spec := range jobHistoryPolicies {
		columns := fmt.Sprintf("project_id TEXT, %s TEXT, %s INTEGER, %s TEXT", spec.owner, spec.revision, spec.timestamp)
		fields, values := "project_id,"+spec.owner+","+spec.revision+","+spec.timestamp, "'one','owner',n,?"
		if spec.table == "job_progress_history" {
			columns += ", sequence INTEGER PRIMARY KEY"
		}
		db := store.DB()
		if _, err := db.ExecContext(ctx, "CREATE TABLE "+spec.table+"("+columns+")"); err != nil {
			t.Fatal(err)
		}
		if spec.table == "job_progress_history" {
			installProgressRetentionTestIndexes(t, db)
		}
		populate := "WITH RECURSIVE revisions(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM revisions WHERE n<?) INSERT INTO " +
			spec.table + "(" + fields + ") SELECT " + values + " FROM revisions"
		if _, err := db.ExecContext(ctx, populate, rowCount, cutoff.Add(-time.Hour).Format(time.RFC3339Nano)); err != nil {
			t.Fatal(err)
		}
	}
	// One archive can reject deletion without fencing unrelated histories.
	if _, err := store.DB().ExecContext(ctx, `CREATE TRIGGER fail_progress_retention BEFORE DELETE ON job_progress_history
		BEGIN SELECT RAISE(ABORT,'private progress retention failure'); END`); err != nil {
		t.Fatal(err)
	}
	probe := &pass{store: store, deleted: map[string]int64{}, yield: time.Millisecond}
	if err := pruneJobHistory(ctx, probe, cutoff); err == nil || probe.deleted["job_summary_history"] == 0 || probe.deleted["note_revisions"] == 0 || probe.deleted["job_progress_history"] != 0 {
		t.Fatalf("table-local failure blocked healthy archive or removed failed rows: deleted=%v err=%v", probe.deleted, err)
	}
	if _, err := store.DB().ExecContext(ctx, `DROP TRIGGER fail_progress_retention`); err != nil {
		t.Fatal(err)
	}
	// Refill the deleted rows for the dry-run and idempotence cases below.
	for _, spec := range jobHistoryPolicies {
		if spec.table == "job_progress_history" {
			continue
		}
		fill := fmt.Sprintf(`WITH RECURSIVE rev(n) AS (SELECT 2 UNION ALL SELECT n+1 FROM rev WHERE n<?)
			INSERT INTO %s(project_id,%s,%s,%s) SELECT 'one','owner',n,? FROM rev`, spec.table, spec.owner, spec.revision, spec.timestamp)
		if _, err := store.DB().ExecContext(ctx, fill, rowCount-retainedJobHistoryRevisions, cutoff.Add(-time.Hour).Format(time.RFC3339Nano)); err != nil {
			t.Fatal(err)
		}
	}

	for _, test := range []struct {
		dry            bool
		deleted, alive int
	}{
		{true, rowCount - retainedJobHistoryRevisions - 1, rowCount},
		{false, rowCount - retainedJobHistoryRevisions - 1, retainedJobHistoryRevisions + 1},
		{false, 0, retainedJobHistoryRevisions + 1},
	} {
		pass := &pass{store: store, dryRun: test.dry, deleted: map[string]int64{}, yield: time.Millisecond}
		if err := pruneJobHistory(ctx, pass, cutoff); err != nil {
			t.Fatal(err)
		}
		for _, spec := range jobHistoryPolicies {
			var n int
			if err := store.DB().QueryRowContext(ctx, "SELECT count(*) FROM "+spec.table).Scan(&n); err != nil {
				t.Fatal(err)
			}
			if pass.deleted[spec.table] != int64(test.deleted) || n != test.alive {
				t.Fatalf("dryRun=%t %s: selected/deleted=%d retained=%d; want %d/%d", test.dry,
					spec.table, pass.deleted[spec.table], n, test.deleted, test.alive)
			}
		}
	}
}

func TestJobSummaryRetentionKeepsEnabledPublicationSelectionOnly(t *testing.T) {
	ctx := t.Context()
	s, err := core.Open(ctx, filepath.Join(t.TempDir(), "state"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := s.DB().ExecContext(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`CREATE TABLE project_publications(project_id TEXT PRIMARY KEY,enabled INTEGER,manifest_json TEXT)`)
	exec(`INSERT INTO project_publications VALUES
		('one',1,'{"job_refs":[{"key":"approved","job_id":"selected","summary_revision":2}]}'),
		('off',0,'{"job_refs":[{"key":"approved","job_id":"selected","summary_revision":2}]}')`)
	cutoff := time.Date(2026, 10, 20, 0, 0, 0, 0, time.UTC)
	for _, spec := range jobHistoryPolicies {
		columns := fmt.Sprintf("project_id TEXT, %s TEXT, %s INTEGER, %s TEXT", spec.owner, spec.revision, spec.timestamp)
		if spec.table == "job_progress_history" {
			columns += ", sequence INTEGER PRIMARY KEY"
		}
		exec("CREATE TABLE " + spec.table + "(" + columns + ")")
	}
	installProgressRetentionTestIndexes(t, s.DB())
	for _, owner := range [][2]string{{"one", "selected"}, {"one", "other"}, {"off", "selected"}, {"other", "selected"}} {
		exec(`WITH RECURSIVE revisions(n) AS (VALUES(1) UNION ALL SELECT n+1 FROM revisions WHERE n<23)
			INSERT INTO job_summary_history(project_id,job_id,revision,created_at) SELECT ?,?,n,? FROM revisions`, owner[0], owner[1], stamp(cutoff.Add(-time.Hour)))
	}
	run := func(dry bool) int64 {
		t.Helper()
		p := &pass{store: s, dryRun: dry, deleted: map[string]int64{}}
		if err := pruneJobHistory(ctx, p, cutoff); err != nil {
			t.Fatal(err)
		}
		return p.deleted["job_summary_history"]
	}
	if n := run(true); n != 7 {
		t.Fatalf("dry run selected %d, want 7", n)
	}
	if n := run(false); n != 7 {
		t.Fatalf("deleted %d, want 7", n)
	}
	var retained string
	if err = s.DB().QueryRowContext(ctx, `SELECT COALESCE(group_concat(project_id||'/'||job_id),'') FROM job_summary_history WHERE revision=2`).Scan(&retained); err != nil || retained != "one/selected" {
		t.Fatalf("exact published pins remaining: %q, %v", retained, err)
	}
	exec(`UPDATE project_publications SET enabled=0 WHERE project_id='one'`)
	if n := run(false); n != 1 {
		t.Fatalf("withdrawn selection deletions=%d, want 1", n)
	}
}

func TestJobHistoryProgressPageSpendsBoundOnExaminedRows(t *testing.T) {
	ctx := t.Context()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err = db.Exec(query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec("CREATE TABLE job_progress_history(sequence INTEGER PRIMARY KEY, project_id TEXT, job_id TEXT, job_revision INTEGER, created_at TEXT)")
	installProgressRetentionTestIndexes(t, db)
	cutoff := time.Date(2026, 10, 20, 12, 8, 9, 500, time.UTC)
	old := stamp(cutoff.Add(-time.Nanosecond))
	exec(`WITH RECURSIVE n(v) AS (VALUES(1) UNION ALL SELECT v+1 FROM n WHERE v<?) INSERT INTO job_progress_history SELECT v,'p','j',1,? FROM n`, BatchRows, old)
	exec(`INSERT INTO job_progress_history VALUES (?, 'p', 'j', 2, ?), (?, 'p', 'j', 3, ?)`, BatchRows+1, old, BatchRows+2, old)
	exec(`WITH RECURSIVE n(v) AS (VALUES(4) UNION ALL SELECT v+1 FROM n WHERE v<24) INSERT INTO job_progress_history(project_id,job_id,job_revision,created_at) SELECT 'p','j',v,? FROM n`, old)
	end := int64(BatchRows + 23)
	cursor, ids, err := readProgressRetentionPage(ctx, db, 0, end, cutoff)
	if err != nil || cursor != BatchRows || len(ids) != 0 {
		t.Fatalf("first page cursor=%d eligible=%v: %v", cursor, ids, err)
	}
	// Appended after this pass's upper sequence bound; it is still eligible
	// to protect peers but isn't itself considered a candidate this pass.
	exec(`INSERT INTO job_progress_history(project_id,job_id,job_revision,created_at) VALUES ('p','j',2,?), ('p','j',24,?)`, stamp(cutoff), old)
	cursor, ids, err = readProgressRetentionPage(ctx, db, cursor, end, cutoff)
	if err != nil || cursor != end || fmt.Sprint(ids) != fmt.Sprint([]int64{BatchRows + 2, BatchRows + 3}) {
		t.Fatalf("second page cursor=%d eligible=%v: %v", cursor, ids, err)
	}
}

func TestLateArchiveEligibleAfterProtectedPage(t *testing.T) {
	ctx := t.Context()
	store, err := core.Open(ctx, filepath.Join(t.TempDir(), "state"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if _, err := store.DB().ExecContext(ctx, `CREATE TABLE note_revisions(
        project_id TEXT, note_id TEXT, revision INTEGER, recorded_at TEXT,
        PRIMARY KEY(project_id,note_id,revision))`); err != nil {
		t.Fatal(err)
	}
	cutoff := time.Date(2026, 10, 20, 0, 0, 0, 0, time.UTC)
	old := stamp(cutoff.Add(-time.Hour))
	for _, ins := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO note_revisions(rowid,project_id,note_id,revision,recorded_at) VALUES(-7,'p','negative',1,?)`, []any{old}},
		{`WITH RECURSIVE rows(i) AS (VALUES (1) UNION ALL SELECT i+1 FROM rows WHERE i<?)
          INSERT INTO note_revisions(rowid,project_id,note_id,revision,recorded_at)
          SELECT i,'p','new-note-'||i,1,? FROM rows`, []any{BatchRows, old}},
		{`WITH RECURSIVE rows(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM rows WHERE i<22)
          INSERT INTO note_revisions(project_id,note_id,revision,recorded_at)
          SELECT 'p','late',i,? FROM rows`, []any{old}},
	} {
		if _, err := store.DB().ExecContext(ctx, ins.sql, ins.args...); err != nil {
			t.Fatal(err)
		}
	}
	spec := jobHistoryPolicies[3]
	for _, tc := range []struct {
		dry            bool
		count, remains int64
	}{{true, 1, 1}, {false, 1, 0}, {false, 0, 0}} {
		p := &pass{store: store, dryRun: tc.dry, deleted: map[string]int64{}, yield: time.Millisecond}
		if err := pruneArchiveHistory(ctx, p, spec.table, spec.where(), cutoff); err != nil {
			t.Fatal(err)
		}
		var remains, protected int64
		if err := store.DB().QueryRowContext(ctx, `SELECT COUNT(*) FILTER (WHERE note_id='late' AND revision=2),
             COUNT(*) FILTER (WHERE revision=1) FROM note_revisions`).Scan(&remains, &protected); err != nil {
			t.Fatal(err)
		}
		if p.deleted[spec.table] != tc.count || remains != tc.remains || protected != BatchRows+2 {
			t.Fatalf("dry=%t count=%d remains=%d protected=%d", tc.dry, p.deleted[spec.table], remains, protected)
		}
	}
}

func TestPositiveLegacyAssignmentHistoryRetention(t *testing.T) {
	ctx := t.Context()
	store, err := core.Open(ctx, filepath.Join(t.TempDir(), "state"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	cutoff := time.Date(2026, 10, 20, 0, 0, 0, 0, time.UTC)
	old := stamp(cutoff.Add(-time.Hour))
	exec := func(q string, a ...any) {
		t.Helper()
		if _, err := store.DB().ExecContext(ctx, q, a...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO projects(id,name,github_repository_id,repository) VALUES('p','Project',1,'test/retention');
 INSERT INTO workers(project_id,id,name) VALUES('p','w1','First'),('p','w2','Second')`)
	// A valid legacy assignment is part of the immutable prefix when Jobs upgrades.
	exec(`INSERT INTO events(project_id,event_type,resource_id,revision,actor_id,payload_json,created_at)
 VALUES('p','job.assigned','j',3,'actor','{"recipient_worker_id":"w1"}',?)`, old)
	if err := jobs.EnsureSchema(ctx, store); err != nil {
		t.Fatal(err)
	}
	if err := inbox.EnsureSchema(ctx, store); err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO jobs(project_id,id,title,brief,worker_id,status,revision,created_at,updated_at)
 VALUES('p','j','Job','','w2','active',5,?,?)`, old, old)
	exec(`WITH RECURSIVE rev(n) AS (VALUES(1) UNION ALL SELECT n+1 FROM rev WHERE n<25)
 INSERT INTO job_history(project_id,job_id,revision,actor_id,state_json,created_at)
 SELECT 'p','j',n,'actor',json_object('project_id','p','id','j','revision',n,
      'worker_id',CASE WHEN n<3 THEN '' WHEN n<5 THEN 'w1' ELSE 'w2' END), ? FROM rev`, old)
	// These ordinary native notices are accepted only with their exact witness.
	exec(`INSERT INTO job_assignment_provenance(project_id,job_id,revision,actor_principal_id,previous_worker_id,next_worker_id)
 VALUES('p','j',5,'actor','w1','w2')`)
	exec(`INSERT INTO events(project_id,event_type,resource_id,revision,actor_id,payload_json,created_at)
 VALUES('p','job.unassigned','j',5,'actor','{"recipient_worker_id":"w1"}',?),
       ('p','job.assigned','j',5,'actor','{"recipient_worker_id":"w2"}',?)`, old, old)
	exec("UPDATE jobs SET revision=25 WHERE project_id='p' AND id='j'")
	validate := func() {
		t.Helper()
		tx, err := store.DB().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if err := inbox.ValidateSnapshot(ctx, tx, inbox.WorkerCreationSchemaVersion); err != nil {
			t.Fatal(err)
		}
	}
	validate()
	for _, step := range []struct {
		dry     bool
		deleted int64
		remain  string
	}{
		{true, 2, "1,2,3,4,5"}, {false, 2, "1,2,3"}, {false, 0, "1,2,3"},
	} {
		p := &pass{store: store, dryRun: step.dry, deleted: map[string]int64{}, yield: time.Millisecond}
		if err := pruneJobHistory(ctx, p, cutoff); err != nil {
			t.Fatal(err)
		}
		var remaining string
		if err := store.DB().QueryRowContext(ctx, `SELECT group_concat(revision) FROM
      (SELECT revision FROM job_history WHERE revision<6 ORDER BY revision)`).Scan(&remaining); err != nil {
			t.Fatal(err)
		}
		if p.deleted["job_history"] != step.deleted || remaining != step.remain {
			t.Fatalf("dry=%t deleted=%d remaining=%s, want %d %s", step.dry, p.deleted["job_history"], remaining, step.deleted, step.remain)
		}
		validate()
	}
}
