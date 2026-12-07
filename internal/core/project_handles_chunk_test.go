package core

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRetainedProjectHandleStopsAtCompletePrefix(t *testing.T) {
	calls := 0
	got, err := readProjectHandleChunks("retained", nil, func(offset int64, size int) ([]byte, error) {
		calls++
		if offset != 1 || size > 4096 {
			t.Fatalf("read past completed handle: offset=%d size=%d", offset, size)
		}
		return []byte(strings.Repeat("A", size)), nil
	})
	if err != nil || calls != 1 || got != strings.Repeat("a", maxProjectHandleBytes) {
		t.Fatalf("unexpected bounded derivation: calls=%d handle=%q err=%v", calls, got, err)
	}
}

func TestRetainedProjectHandleChunkPreservesSQLTextSemantics(t *testing.T) {
	for _, enc := range []string{"UTF-8", "UTF-16le", "UTF-16be"} {
		t.Run(enc, func(t *testing.T) {
			ctx := t.Context()
			db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "handles.sqlite"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if _, err := db.ExecContext(ctx, "PRAGMA encoding = '"+enc+"'; CREATE TABLE projects(id TEXT PRIMARY KEY, name)"); err != nil {
				t.Fatal(err)
			}
			prefix := projectHandleChunkBytes - 2
			if enc != "UTF-8" {
				prefix = projectHandleChunkBytes/2 - 2
			}
			names := []any{
				"A" + strings.Repeat(" ", prefix) + "K\x00\u00e9\u2603 B2",
				"A" + strings.Repeat(" ", prefix) + "B",
				[]byte("A" + strings.Repeat(" ", 4094) + "K\x00B"),
			}
			for _, name := range names {
				if _, err := db.ExecContext(ctx, `INSERT OR REPLACE INTO projects VALUES('retained',?)`, name); err != nil {
					t.Fatal(err)
				}
				verifyProjectHandleChunkParity(t, db, enc)
			}
			// The supplementary character crosses the byte boundary of the
			// first chunk when written as ordinary text in all three encodings.
			// Assert storage, not just parity against whatever SQLite returned.
			splitName := "A" + strings.Repeat(" ", prefix) + "😀 B"
			if _, err := db.ExecContext(ctx, `INSERT OR REPLACE INTO projects VALUES('retained',?)`, splitName); err != nil {
				t.Fatal(err)
			}
			start, want := projectHandleChunkBytes, "F09F9880"
			switch enc {
			case "UTF-16le":
				start, want = projectHandleChunkBytes-1, "3DD800DE"
			case "UTF-16be":
				start, want = projectHandleChunkBytes-1, "D83DDE00"
			}
			var stored string
			if err := db.QueryRowContext(ctx, `SELECT hex(substr(CAST(name AS BLOB),?,4)) FROM projects WHERE id='retained'`, start).Scan(&stored); err != nil || stored != want {
				t.Fatalf("fixture did not store a character across the chunk boundary: got %s, want %s (%v)", stored, want, err)
			}
			verifyProjectHandleChunkParity(t, db, enc)
		})
	}
}

func verifyProjectHandleChunkParity(t *testing.T, db *sql.DB, encoding string) {
	t.Helper()
	var intact, typ string
	if err := db.QueryRowContext(t.Context(), `SELECT name,typeof(name) FROM projects WHERE id='retained'`).Scan(&intact, &typ); err != nil {
		t.Fatal(err)
	}
	id := "retained"
	var rowID int64
	if err := db.QueryRowContext(t.Context(), `SELECT _rowid_ FROM projects WHERE id=?`, id).Scan(&rowID); err != nil {
		t.Fatal(err)
	}
	for _, locator := range []retainedProjectLocator{{rowID: rowID}, {id: &id}} {
		d, err := wideProjectHandleDerivation(t.Context(), db, locator, typ, encoding)
		got := d.value(id)
		if want := derivedProjectHandle(intact, id); err != nil || got != want {
			t.Fatalf("bounded derivation = %q, want intact derivation %q (%v)", got, want, err)
		}
	}
}

func TestProjectHandleStartupScansLargeRetainedNameWithinBudget(t *testing.T) {
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "private")
	store, err := Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	// The only handle character follows a large run of separators, so
	// startup must visit the whole name rather than stopping at a prefix.
	const separators = 32*1024*1024 - 1
	if _, err = store.DB().ExecContext(ctx, `DROP TABLE project_handles;
		DELETE FROM metadata WHERE key='schema:project_handles';
		INSERT INTO projects(id,name,github_repository_id,repository)
		VALUES('retained',printf('%.*c',?,' ')||'A',1,'owner/retained')`, separators); err != nil {
		_ = store.Close()
		t.Fatal(err)
	}
	if err = store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = Open(ctx, dir, WithSchemaMigrationTimeout(8*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if handle, err := store.ProjectHandle(ctx, "retained"); err != nil || handle != "a" {
		t.Fatalf("large retained name produced %q: %v", handle, err)
	}
}

func TestProjectHandleStartupValidatesUnstampedPublicationAliases(t *testing.T) {
	for _, tc := range []struct {
		name, slug                        string
		dropHandles, sameOwner, uppercase bool
	}{
		{name: "predecessor ID conflict", slug: "shared", dropHandles: true},
		{name: "uppercase unstamped predecessor ID conflict", slug: "shared", dropHandles: true, uppercase: true},
		{name: "uppercase unstamped same-owner alias", slug: "shared", dropHandles: true, sameOwner: true, uppercase: true},
		{name: "current ID conflict", slug: "shared"},
		{name: "current handle conflict", slug: "one"},
		{name: "predecessor same owner", slug: "shared", dropHandles: true, sameOwner: true},
		{name: "current same owner handle", slug: "one", sameOwner: true},
		{name: "current same owner ID", slug: "shared", sameOwner: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			dir := filepath.Join(t.TempDir(), "private")
			store, err := Open(ctx, dir)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = store.Close() })
			if _, err = store.DB().ExecContext(ctx, `INSERT INTO projects VALUES
				('shared','One',1,'owner/one'),('project-two','Two',2,'owner/two');
				INSERT INTO project_handles VALUES('shared','one'),('project-two','two');
				CREATE TABLE project_publications(project_id TEXT PRIMARY KEY REFERENCES projects(id),slug TEXT NOT NULL UNIQUE,enabled INTEGER NOT NULL CHECK(enabled IN (0,1)))`); err != nil {
				t.Fatal(err)
			}
			if tc.uppercase {
				if _, err = store.DB().ExecContext(ctx, `ALTER TABLE project_publications RENAME TO retained_publications;
				 ALTER TABLE retained_publications RENAME TO "PROJECT_PUBLICATIONS"`); err != nil {
					t.Fatal(err)
				}
			}
			owner := "project-two"
			if tc.sameOwner {
				owner = "shared"
			}
			if _, err = store.DB().ExecContext(ctx, `INSERT INTO project_publications VALUES(?,?,1)`, owner, tc.slug); err != nil {
				t.Fatal(err)
			}
			if tc.dropHandles {
				if _, err = store.DB().ExecContext(ctx, `DROP TABLE project_handles; DELETE FROM metadata WHERE key='schema:project_handles'`); err != nil {
					t.Fatal(err)
				}
			}
			if err = store.Close(); err != nil {
				t.Fatal(err)
			}
			reopened, err := Open(ctx, dir)
			if reopened != nil {
				defer reopened.Close()
			}
			if tc.sameOwner {
				if err != nil {
					t.Fatal(err)
				}
				if got, err := reopened.ResolveProjectID(ctx, tc.slug); err != nil || got != owner {
					t.Fatalf("same-owner alias resolved to %q: %v", got, err)
				}
				if !tc.dropHandles {
					var storedOwner, storedSlug string
					var enabled int
					err := reopened.DB().QueryRowContext(ctx, `SELECT project_id,slug,enabled FROM project_publications WHERE project_id=?`, owner).Scan(&storedOwner, &storedSlug, &enabled)
					if err != nil || storedOwner != owner || storedSlug != tc.slug || enabled != 1 {
						t.Fatalf("current same-owner publication changed: %q/%q/%d, %v", storedOwner, storedSlug, enabled, err)
					}
				}
				return
			}
			browserCoreCode(t, err, "schema_invalid")
		})
	}
}

func TestProjectHandleStartupRetriesAfterDurableBaseCommit(t *testing.T) {
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "private")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "firecontroller.sqlite")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	writer, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	// Use the real base initializer without the domain migrations in Open.
	// Reset journal mode to represent interruption before WAL was enabled.
	base := &Store{writer: writer}
	if err = base.initialize(ctx, dir); err != nil {
		t.Fatal(err)
	}
	var mode string
	var version int
	var hasHandles bool
	if err = writer.QueryRowContext(ctx, "PRAGMA journal_mode=DELETE").Scan(&mode); err != nil || mode != "delete" {
		t.Fatalf("pre-WAL state: %q, %v", mode, err)
	}
	if err = writer.QueryRowContext(ctx, `SELECT (SELECT user_version FROM pragma_user_version),
		EXISTS(SELECT 1 FROM sqlite_schema WHERE name='project_handles') OR
		EXISTS(SELECT 1 FROM metadata WHERE key='schema:project_handles')`).Scan(&version, &hasHandles); err != nil || version != schemaVersion || hasHandles {
		t.Fatalf("expected current base without handles: %d, %t, %v", version, hasHandles, err)
	}
	if err = writer.Close(); err != nil {
		t.Fatal(err)
	}
	store, err := Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	var stamp string
	if err = store.DB().QueryRowContext(ctx, `SELECT value FROM metadata WHERE key='schema:project_handles'`).Scan(&stamp); err != nil || stamp != "1" {
		t.Fatalf("retry did not install handles: %q, %v", stamp, err)
	}
}

func TestProjectHandleBackfillKeepsWideProjectIdentitiesAndSuffixes(t *testing.T) {
	for _, enc := range []string{"UTF-8", "UTF-16le", "UTF-16be"} {
		t.Run(enc, func(t *testing.T) {
			ctx := t.Context()
			db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "wide.sqlite"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			conn, err := db.Conn(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			if _, err := conn.ExecContext(ctx, "PRAGMA encoding = '"+enc+"'; CREATE TABLE projects(id TEXT PRIMARY KEY,name TEXT NOT NULL); "+projectHandleSchema[0][0]); err != nil {
				t.Fatal(err)
			}
			// The surrogate begins at the final complete unit of the first
			// UTF-16 chunk. The next wide ID is consecutive in key order.
			wideB := "b" + strings.Repeat("q", 2046) + "😀\x00" + strings.Repeat("x", 12000)
			wideC := "c" + strings.Repeat("世", 12000)
			for _, p := range [][2]string{{"z", "last"}, {wideC, "发布"}, {wideB, "Collision"}, {"a", "Collision"}} {
				if _, err := conn.ExecContext(ctx, `INSERT INTO projects(id,name) VALUES(?,?)`, p[0], p[1]); err != nil {
					t.Fatal(err)
				}
			}
			if valid, err := StoredProjectIDsValid(ctx, conn); err != nil || !valid {
				t.Fatal("valid wide predecessor IDs refused", valid, err)
			}
			if err := backfillProjectHandles(ctx, conn); err != nil {
				t.Fatal(err)
			}
			for _, p := range [][2]string{
				{"a", "collision"},
				{wideB, suffixedProjectHandle("collision", wideB, 0)},
				{wideC, derivedProjectHandle("发布", wideC)},
				{"z", "last"},
			} {
				var got string
				if err := conn.QueryRowContext(ctx, `SELECT handle FROM project_handles WHERE project_id=?`, p[0]).Scan(&got); err != nil || got != p[1] {
					t.Fatalf("length %d: got %q want %q: %v", len(p[0]), got, p[1], err)
				}
			}
		})
	}
}

func TestProjectHandleStartupKeepsLargeOpaqueIdentityInSQLite(t *testing.T) {
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "private")
	store, err := Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = store.DB().ExecContext(ctx, `DROP TABLE project_handles;
 DELETE FROM metadata WHERE key='schema:project_handles';
 INSERT INTO projects(id,name,github_repository_id,repository)
 VALUES(printf('%.*c',?,'q')||'b','Wide',1,'owner/wide')`, 8*1024*1024); err != nil {
		store.Close()
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(ctx, dir, WithSchemaMigrationTimeout(8*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	var found bool
	if err := reopened.DB().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM project_handles h JOIN projects p ON h.project_id=p.id
 WHERE length(CAST(h.project_id AS BLOB))=? AND h.handle='wide')`, 8*1024*1024+1).Scan(&found); err != nil || !found {
		t.Fatal("large opaque ID was not preserved by the normal startup", err)
	}
}

func TestProjectHandleBackfillReservesUnstampedUppercasePublicationSlug(t *testing.T) {
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "private")
	st, err := Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := st.DB().ExecContext(ctx, `INSERT INTO projects VALUES
 ('a','One',1,'owner/one'),('b','Two',2,'owner/two');
 CREATE TABLE "PROJECT_PUBLICATIONS"(project_id TEXT PRIMARY KEY REFERENCES projects(id),slug TEXT NOT NULL UNIQUE,enabled INTEGER NOT NULL CHECK(enabled IN (0,1)));
 INSERT INTO project_publications VALUES('b','one',1);
 DROP TABLE project_handles; DELETE FROM metadata WHERE key='schema:project_handles';`); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	st, err = Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if got, err := st.ProjectHandle(ctx, "a"); got != suffixedProjectHandle("one", "a", 0) || err != nil {
		t.Fatal("project stole the retained alias during handle backfill", got, err)
	}
	if got, err := st.ResolveProjectID(ctx, "one"); got != "b" || err != nil {
		t.Fatal("uppercase publication did not retain its resolver alias", got, err)
	}
}

// Use SQLite for real projection and assignment, but fail if the manageable
// identity workload ever issues an ordinal lookup.
type retainedKeysetTestConn struct {
	*sql.Conn
	t             *testing.T
	pages, chunks int
}

func (c *retainedKeysetTestConn) check(query string) {
	c.t.Helper()
	if strings.Contains(query, "OFFSET") {
		c.t.Fatalf("indexed project identities must not use an ordinal lookup: %s", query)
	}
}

func (c *retainedKeysetTestConn) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	c.check(query)
	if strings.Contains(query, "WITH RECURSIVE offsets") {
		c.chunks++
		if !strings.Contains(query, "WHERE id=?1") && !strings.Contains(query, "WHERE _rowid_=?1") {
			c.t.Fatalf("wide name chunks must select the exact indexed key: %s", query)
		}
	} else if strings.Contains(query, "ORDER BY p.id LIMIT ?") {
		c.pages++
		if c.pages > 1 && !strings.Contains(query, "WHERE p.id>?") &&
			!strings.Contains(query, "WHERE p.id>(SELECT id FROM projects WHERE _rowid_=?)") {
			c.t.Fatalf("later page did not use bounded keyset continuation: %s", query)
		}
	}
	return c.Conn.QueryContext(ctx, query, args...)
}

func (c *retainedKeysetTestConn) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	c.check(query)
	return c.Conn.QueryRowContext(ctx, query, args...)
}

func (c *retainedKeysetTestConn) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	c.check(query)
	return c.Conn.ExecContext(ctx, query, args...)
}

func TestProjectHandleBackfillWideNamesKeepBoundedIDsOnKeysetPath(t *testing.T) {
	for _, enc := range []string{"UTF-8", "UTF-16le", "UTF-16be"} {
		t.Run(enc, func(t *testing.T) {
			ctx := t.Context()
			db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "wide-names.sqlite"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			conn, err := db.Conn(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			if _, err := conn.ExecContext(ctx, "PRAGMA encoding = '"+enc+"'; CREATE TABLE projects(id TEXT PRIMARY KEY,name TEXT NOT NULL); "+projectHandleSchema[0][0]); err != nil {
				t.Fatal(err)
			}
			const count = projectHandleBackfillBatchSize + 3
			name := strings.Repeat(" ", projectHandleChunkBytes+1) + "Shared label"
			projectID := func(i int) string {
				id := fmt.Sprintf("p-%04d", i)
				if i == 0 {
					return id + "\x00雪"
				}
				return id
			}
			// Reverse insertion makes the winning unsuffixed assignment check
			// SQLite identity order, not row insertion order.
			for i := count - 1; i >= 0; i-- {
				if _, err := conn.ExecContext(ctx, `INSERT INTO projects(id,name) VALUES(?,?)`, projectID(i), name); err != nil {
					t.Fatal(err)
				}
			}
			observed := &retainedKeysetTestConn{Conn: conn, t: t}
			if err := backfillProjectHandlesOn(ctx, observed); err != nil {
				t.Fatal(err)
			}
			if observed.pages != 2 || observed.chunks != count {
				t.Fatalf("expected two keyset pages and one bounded name query per project; got %d pages and %d name queries", observed.pages, observed.chunks)
			}
			for _, i := range []int{0, count - 1} {
				id := projectID(i)
				want := "shared-label"
				if i != 0 {
					want = suffixedProjectHandle(want, id, 0)
				}
				var handle string
				if err := conn.QueryRowContext(ctx, `SELECT handle FROM project_handles WHERE project_id=?`, id).Scan(&handle); err != nil || handle != want {
					t.Fatalf("project %q: got %q want %q (%v)", id, handle, want, err)
				}
			}
		})
	}
}

func TestProjectHandleOversizedIDsUseCanonicalRowid(t *testing.T) {
	for _, fixture := range []struct {
		name string
	}{
		{name: "UTF-16le"}, {name: "UTF-16be"},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			ctx := t.Context()
			db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "oversized.sqlite"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			conn, err := db.Conn(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			if _, err := conn.ExecContext(ctx, "PRAGMA encoding = '"+fixture.name+"'; "+schema[1]+"; "+projectHandleSchema[0][0]); err != nil {
				t.Fatal(err)
			}
			wide := func(prefix string) string {
				return prefix + strings.Repeat("q", 2046) + "😀\x00" + strings.Repeat("雪", 1700)
			}
			ids := []string{"z", wide("c"), wide("b"), "a"}
			for i, id := range ids {
				if _, err := conn.ExecContext(ctx, `INSERT INTO projects(id,name,github_repository_id,repository) VALUES(?,?,?,?)`, id, "Collision", i+1, "owner/repo"); err != nil {
					t.Fatal(err)
				}
			}
			connStats := func() (int, int) {
				var changes, tempTables int
				if err := conn.QueryRowContext(ctx, `SELECT total_changes(),(SELECT count(*) FROM sqlite_temp_schema)`).Scan(&changes, &tempTables); err != nil {
					t.Fatal(err)
				}
				return changes, tempTables
			}
			before, tempBefore := connStats()
			if _, err := conn.ExecContext(ctx, `PRAGMA query_only=ON`); err != nil {
				t.Fatal(err)
			}
			observed := &retainedKeysetTestConn{Conn: conn, t: t}
			if valid, err := StoredProjectIDsValid(ctx, observed); err != nil || !valid {
				t.Fatal("query-only retained identity check failed", valid, err)
			}
			if after, tempAfter := connStats(); after != before || tempAfter != tempBefore {
				t.Fatal("read-only validation changed durable or temporary rows")
			}
			if _, err := conn.ExecContext(ctx, `PRAGMA query_only=OFF`); err != nil {
				t.Fatal(err)
			}
			observed = &retainedKeysetTestConn{Conn: conn, t: t}
			if err := backfillProjectHandlesOn(ctx, observed); err != nil {
				t.Fatal(err)
			}
			for _, id := range ids {
				want := "collision"
				if id != "a" {
					want = suffixedProjectHandle(want, id, 0)
				}
				var got string
				if err := conn.QueryRowContext(ctx, `SELECT handle FROM project_handles WHERE project_id=?`, id).Scan(&got); err != nil || got != want {
					t.Fatalf("project %q: got %q want %q (%v)", id[:1], got, want, err)
				}
			}
			{
				p := retainedProjectPosition{rowID: sql.NullInt64{Int64: 2, Valid: true}}
				tail, args := p.seek()
				rows, err := conn.QueryContext(ctx, `EXPLAIN QUERY PLAN SELECT p._rowid_`+tail, append(args, 128)...)
				if err != nil {
					t.Fatal(err)
				}
				defer rows.Close()
				var access []string
				for rows.Next() {
					var a, b, c int
					var detail string
					if err := rows.Scan(&a, &b, &c, &detail); err != nil {
						t.Fatal(err)
					}
					access = append(access, detail)
				}
				if err := rows.Err(); err != nil {
					t.Fatal(err)
				}
				plan := strings.Join(access, " | ")
				t.Log(plan)
				if !strings.Contains(plan, "id>?") || !strings.Contains(plan, "INTEGER PRIMARY KEY (rowid=?)") {
					t.Fatalf("expected hidden-rowid point lookup and identity range seek: %s", plan)
				}
			}
		})
	}
}

func TestProjectHandlePredecessorRefusesUnavailableRowid(t *testing.T) {
	for _, f := range []struct{ name, columns, suffix string }{
		{name: "without-rowid", suffix: " WITHOUT ROWID"},
		{name: "shadowed-rowid", columns: `, "_RoWiD_" TEXT`},
	} {
		t.Run(f.name, func(t *testing.T) {
			ctx := t.Context()
			db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "projects.sqlite"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			conn, err := db.Conn(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			if _, err := conn.ExecContext(ctx, `CREATE TABLE projects(id TEXT PRIMARY KEY, name TEXT NOT NULL`+f.columns+`)`+f.suffix+`;
				INSERT INTO projects(id,name) VALUES('existing','Existing')`); err != nil {
				t.Fatal(err)
			}
			if err := validateProjectHandleLayout(ctx, conn, 0); err == nil {
				t.Fatal("startup accepted a noncanonical projects layout")
			} else if failure := (*Error)(nil); !errors.As(err, &failure) || failure.Code != "schema_invalid" {
				t.Fatalf("startup guard returned %v, want schema_invalid", err)
			}
			if valid, err := StoredProjectHandlePredecessorValid(ctx, conn); err != nil || valid {
				t.Fatalf("backup predecessor check: valid=%v, err=%v", valid, err)
			}
			if err := backfillProjectHandles(ctx, conn); err == nil {
				t.Fatal("direct backfill did not refuse the projects layout")
			} else if failure := (*Error)(nil); !errors.As(err, &failure) || failure.Code != "schema_invalid" {
				t.Fatalf("backfill guard returned %v, want schema_invalid", err)
			}
		})
	}
}
