package backup

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestReservationScopeBackupRestoreAndPhysicalGuards(t *testing.T) {
	f := newRestoreFixture(t)
	var version int
	if err := f.store.DB().QueryRow(`SELECT value FROM metadata WHERE key='schema:review_execution'`).Scan(&version); err != nil || version != 12 {
		t.Fatalf("reservation schema not current: %d %v", version, err)
	}
	before := backupRows(t, f.store.DB())
	bundle := restoreBundle(t, f)
	if _, err := Inspect(t.Context(), bundle.Path); err != nil {
		t.Fatal("canonical scoped reservation refused", err)
	}
	destination := filepath.Join(t.TempDir(), "inactive")
	if _, err := Restore(t.Context(), bundle.Path, destination); err != nil {
		t.Fatal(err)
	}
	db, err := openSnapshot(t.Context(), filepath.Join(destination, "firecontroller.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	after := backupRows(t, db)
	for _, table := range []string{"review_execution_reservations", "review_execution_attempts", "review_operations", "review_execution_transitions", "review_hosted_allowance_queries", "receipts"} {
		if before[table] != after[table] {
			t.Fatal("inactive restore changed native identity", table)
		}
	}
	for name, statement := range map[string]string{
		"legacy cli one-slot guard":  `CREATE UNIQUE INDEX review_reservations_cli_account ON review_execution_reservations(provider,account,action_class) WHERE action_class='cli' AND execution_ended_at=''`,
		"missing hosted guard":       `DROP INDEX review_reservations_hosted_account_repository`,
		"global hosted guard":        `DROP INDEX review_reservations_hosted_account_repository; CREATE UNIQUE INDEX review_reservations_hosted_account_repository ON review_execution_reservations(provider,account,action_class) WHERE action_class='hosted'`,
		"disabled hosted guard":      `DROP INDEX review_reservations_hosted_account_repository; CREATE UNIQUE INDEX review_reservations_hosted_account_repository ON review_execution_reservations(provider,account,repository_id,action_class) WHERE action_class='unused'`,
		"widened cli guard":          `CREATE UNIQUE INDEX review_reservations_cli_account ON review_execution_reservations(provider,account,repository_id,action_class) WHERE action_class='cli' AND execution_ended_at=''`,
		"extra unique index":         `CREATE UNIQUE INDEX unexpected_reservation_account ON review_execution_reservations(account)`,
		"changed primary key target": `PRAGMA foreign_keys=OFF; CREATE TABLE altered_reservations(provider TEXT NOT NULL,repository_id INTEGER NOT NULL,pull_number INTEGER NOT NULL,action_class TEXT NOT NULL,account TEXT NOT NULL,attempt_id TEXT NOT NULL UNIQUE REFERENCES review_execution_attempts(id),execution_ended_at TEXT NOT NULL DEFAULT '',PRIMARY KEY(provider,account,repository_id,pull_number,action_class)); INSERT INTO altered_reservations SELECT provider,repository_id,pull_number,action_class,account,attempt_id,execution_ended_at FROM review_execution_reservations; DROP TABLE review_execution_reservations; ALTER TABLE altered_reservations RENAME TO review_execution_reservations; CREATE INDEX review_reservations_cli_live ON review_execution_reservations(provider,account) WHERE action_class='cli' AND execution_ended_at=''; CREATE UNIQUE INDEX review_reservations_hosted_account_repository ON review_execution_reservations(provider,account,repository_id,action_class) WHERE action_class='hosted'`,
		"nullable attempt":           `PRAGMA foreign_keys=OFF; CREATE TABLE altered_reservations(provider TEXT NOT NULL,repository_id INTEGER NOT NULL,pull_number INTEGER NOT NULL,action_class TEXT NOT NULL,account TEXT NOT NULL,attempt_id TEXT UNIQUE REFERENCES review_execution_attempts(id),execution_ended_at TEXT NOT NULL DEFAULT '',PRIMARY KEY(provider,repository_id,pull_number,action_class)); INSERT INTO altered_reservations SELECT provider,repository_id,pull_number,action_class,account,attempt_id,execution_ended_at FROM review_execution_reservations; DROP TABLE review_execution_reservations; ALTER TABLE altered_reservations RENAME TO review_execution_reservations; CREATE INDEX review_reservations_cli_live ON review_execution_reservations(provider,account) WHERE action_class='cli' AND execution_ended_at=''; CREATE UNIQUE INDEX review_reservations_hosted_account_repository ON review_execution_reservations(provider,account,repository_id,action_class) WHERE action_class='hosted'`,
	} {
		t.Run(name, func(t *testing.T) {
			damaged := restoreModifiedBundle(t, bundle, statement)
			before := restoreTree(t, damaged)
			if _, err := Inspect(t.Context(), damaged); err == nil {
				t.Fatal("rehashed bundle lost reservation safety")
			}
			destination := filepath.Join(t.TempDir(), "inactive")
			if _, err := Restore(t.Context(), damaged, destination); err == nil {
				t.Fatal("Restore accepted damaged reservation guards")
			}
			if _, err := os.Lstat(destination); !os.IsNotExist(err) {
				t.Fatal("rejected restore created a destination", err)
			}
			if !reflect.DeepEqual(before, restoreTree(t, damaged)) {
				t.Fatal("rejection changed retained bundle data")
			}
		})
	}
}

// rewindReservationExecutionV12Fixture restores the predecessor index and
// removes only empty v12-only execution scaffolding from synthetic fixtures.
func rewindReservationExecutionV12Fixture(t *testing.T, f *restoreFixture) {
	t.Helper()
	tx, err := f.store.DB().BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for _, domain := range []string{"review_intent_rebindings", "review_selection_decision_history", "review_hosted_continuations", "review_source_retries"} {
		var records bool
		if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM " + domain + ")").Scan(&records); err != nil || records {
			t.Fatal("predecessor fixture contains later records", domain, err)
		}
		if _, err := tx.Exec("DROP TABLE " + domain); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec("DELETE FROM metadata WHERE key=?", "schema:"+domain); err != nil {
			t.Fatal(err)
		}
	}
	var retained bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM review_operations WHERE intent_predecessor_id IS NOT NULL)`).Scan(&retained); err != nil || retained {
		t.Fatal("predecessor fixture contains rebound intent", err)
	}
	for _, statement := range []string{
		`ALTER TABLE review_operations DROP COLUMN intent_predecessor_id`,
		`DROP INDEX review_reservations_cli_live`,
		`CREATE UNIQUE INDEX review_reservations_cli_account ON review_execution_reservations(provider,account,action_class) WHERE action_class='cli' AND execution_ended_at=''`,
	} {
		if _, err := tx.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func TestReservationScopeV10BackupRestoreAndPhysicalGuards(t *testing.T) {
	f := newRestoreFixture(t)
	rewindReservationExecutionV12Fixture(t, f)
	// The predecessor used the same index name, but its predicate did not
	// distinguish CLI rows that no longer occupy a live slot.
	if _, err := f.store.DB().Exec(`
DROP INDEX review_reservations_cli_account;
ALTER TABLE review_execution_reservations DROP COLUMN execution_ended_at;
CREATE UNIQUE INDEX review_reservations_cli_account ON review_execution_reservations(provider,account,action_class) WHERE action_class='cli';
UPDATE metadata SET value='10' WHERE key='schema:review_execution';
`); err != nil {
		t.Fatal("reconstruct execution schema ten", err)
	}
	before := backupRows(t, f.store.DB())
	bundle := restoreBundle(t, f)
	if _, err := Inspect(t.Context(), bundle.Path); err != nil {
		t.Fatal("canonical scoped reservation refused", err)
	}
	destination := filepath.Join(t.TempDir(), "inactive")
	if _, err := Restore(t.Context(), bundle.Path, destination); err != nil {
		t.Fatal(err)
	}
	db, err := openSnapshot(t.Context(), filepath.Join(destination, "firecontroller.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	after := backupRows(t, db)
	for _, table := range []string{"review_execution_reservations", "review_execution_attempts", "review_operations", "review_execution_transitions", "review_hosted_allowance_queries", "receipts"} {
		if before[table] != after[table] {
			t.Fatal("inactive restore changed native identity", table)
		}
	}
	for name, statement := range map[string]string{
		"missing cli guard":          `DROP INDEX review_reservations_cli_account`,
		"missing hosted guard":       `DROP INDEX review_reservations_hosted_account_repository`,
		"global hosted guard":        `DROP INDEX review_reservations_hosted_account_repository; CREATE UNIQUE INDEX review_reservations_hosted_account_repository ON review_execution_reservations(provider,account,action_class) WHERE action_class='hosted'`,
		"disabled hosted guard":      `DROP INDEX review_reservations_hosted_account_repository; CREATE UNIQUE INDEX review_reservations_hosted_account_repository ON review_execution_reservations(provider,account,repository_id,action_class) WHERE action_class='unused'`,
		"widened cli guard":          `DROP INDEX review_reservations_cli_account; CREATE UNIQUE INDEX review_reservations_cli_account ON review_execution_reservations(provider,account,repository_id,action_class) WHERE action_class='cli'`,
		"extra unique index":         `CREATE UNIQUE INDEX unexpected_reservation_account ON review_execution_reservations(account)`,
		"changed primary key target": `PRAGMA foreign_keys=OFF; CREATE TABLE altered_reservations(provider TEXT NOT NULL,repository_id INTEGER NOT NULL,pull_number INTEGER NOT NULL,action_class TEXT NOT NULL,account TEXT NOT NULL,attempt_id TEXT NOT NULL UNIQUE REFERENCES review_execution_attempts(id),PRIMARY KEY(provider,account,repository_id,pull_number,action_class)); INSERT INTO altered_reservations SELECT provider,repository_id,pull_number,action_class,account,attempt_id FROM review_execution_reservations; DROP TABLE review_execution_reservations; ALTER TABLE altered_reservations RENAME TO review_execution_reservations; CREATE UNIQUE INDEX review_reservations_cli_account ON review_execution_reservations(provider,account,action_class) WHERE action_class='cli'; CREATE UNIQUE INDEX review_reservations_hosted_account_repository ON review_execution_reservations(provider,account,repository_id,action_class) WHERE action_class='hosted'`,
		"nullable attempt":           `PRAGMA foreign_keys=OFF; CREATE TABLE altered_reservations(provider TEXT NOT NULL,repository_id INTEGER NOT NULL,pull_number INTEGER NOT NULL,action_class TEXT NOT NULL,account TEXT NOT NULL,attempt_id TEXT UNIQUE REFERENCES review_execution_attempts(id),PRIMARY KEY(provider,repository_id,pull_number,action_class)); INSERT INTO altered_reservations SELECT provider,repository_id,pull_number,action_class,account,attempt_id FROM review_execution_reservations; DROP TABLE review_execution_reservations; ALTER TABLE altered_reservations RENAME TO review_execution_reservations; CREATE UNIQUE INDEX review_reservations_cli_account ON review_execution_reservations(provider,account,action_class) WHERE action_class='cli'; CREATE UNIQUE INDEX review_reservations_hosted_account_repository ON review_execution_reservations(provider,account,repository_id,action_class) WHERE action_class='hosted'`,
	} {
		t.Run(name, func(t *testing.T) {
			damaged := restoreModifiedBundle(t, bundle, statement)
			before := restoreTree(t, damaged)
			if _, err := Inspect(t.Context(), damaged); err == nil {
				t.Fatal("rehashed bundle lost reservation safety")
			}
			destination := filepath.Join(t.TempDir(), "inactive")
			if _, err := Restore(t.Context(), damaged, destination); err == nil {
				t.Fatal("Restore accepted damaged reservation guards")
			}
			if _, err := os.Lstat(destination); !os.IsNotExist(err) {
				t.Fatal("rejected restore created a destination", err)
			}
			if !reflect.DeepEqual(before, restoreTree(t, damaged)) {
				t.Fatal("rejection changed retained bundle data")
			}
		})
	}
}

func TestReservationScopeV11BackupRestore(t *testing.T) {
	f := newRestoreFixture(t)
	rewindReservationExecutionV12Fixture(t, f)
	if _, err := f.store.DB().Exec(`UPDATE metadata SET value='11' WHERE key='schema:review_execution'`); err != nil {
		t.Fatal("reconstruct execution schema eleven", err)
	}
	before := backupRows(t, f.store.DB())
	bundle := restoreBundle(t, f)
	destination := filepath.Join(t.TempDir(), "inactive")
	if _, err := Restore(t.Context(), bundle.Path, destination); err != nil {
		t.Fatal(err)
	}
	db, err := openSnapshot(t.Context(), filepath.Join(destination, "firecontroller.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var version int
	if err := db.QueryRow(`SELECT value FROM metadata WHERE key='schema:review_execution'`).Scan(&version); err != nil || version != 11 {
		t.Fatal("restore did not retain execution schema eleven", version, err)
	}
	if got := backupRows(t, db)["review_execution_reservations"]; got != before["review_execution_reservations"] {
		t.Fatal("inactive restore changed v11 reservations")
	}
}

func TestAttemptIndexPhysicalGuardsRejectRehashedBundles(t *testing.T) {
	f := newRestoreFixture(t)
	bundle := restoreBundle(t, f)
	for name, statement := range map[string]string{
		"missing-live":                `DROP INDEX review_attempts_live_operation`,
		"missing-lookup":              `DROP INDEX review_attempts_operation`,
		"nonunique-live":              `DROP INDEX review_attempts_live_operation; CREATE INDEX review_attempts_live_operation ON review_execution_attempts(operation_id) WHERE state IN ('preparing','posting','active','uncertain')`,
		"wrong-live-column":           `DROP INDEX review_attempts_live_operation; CREATE UNIQUE INDEX review_attempts_live_operation ON review_execution_attempts(id) WHERE state IN ('preparing','posting','active','uncertain')`,
		"missing-uncertain":           `DROP INDEX review_attempts_live_operation; CREATE UNIQUE INDEX review_attempts_live_operation ON review_execution_attempts(operation_id) WHERE state IN ('preparing','posting','active')`,
		"full-live":                   `DROP INDEX review_attempts_live_operation; CREATE UNIQUE INDEX review_attempts_live_operation ON review_execution_attempts(operation_id)`,
		"wrong-lookup-order":          `DROP INDEX review_attempts_operation; CREATE INDEX review_attempts_operation ON review_execution_attempts(id,operation_id)`,
		"unique-lookup":               `DROP INDEX review_attempts_operation; CREATE UNIQUE INDEX review_attempts_operation ON review_execution_attempts(operation_id,id)`,
		"unique-operation-constraint": `CREATE UNIQUE INDEX legacy_attempt_operation_unique ON review_execution_attempts(operation_id)`,
		"partial-lookup":              `DROP INDEX review_attempts_operation; CREATE INDEX review_attempts_operation ON review_execution_attempts(operation_id,id) WHERE state='active'`,
		"collation-lookup":            `DROP INDEX review_attempts_operation; CREATE INDEX review_attempts_operation ON review_execution_attempts(operation_id COLLATE NOCASE,id)`,
	} {
		t.Run(name, func(t *testing.T) {
			damaged := restoreModifiedBundle(t, bundle, statement)
			if _, err := Inspect(t.Context(), damaged); err == nil {
				t.Error("Inspect accepted damaged attempt indexes")
			}
			destination := filepath.Join(t.TempDir(), "inactive")
			if _, err := Restore(t.Context(), damaged, destination); err == nil {
				t.Error("Restore accepted damaged attempt indexes")
			}
			if _, err := os.Stat(destination); !os.IsNotExist(err) {
				t.Fatal("rejected restore created a destination", err)
			}
		})
	}
}

func TestWaitPhysicalGuardsRejectRehashedBundles(t *testing.T) {
	f := newRestoreFixture(t)
	bundle := restoreBundle(t, f)
	var canonical string
	if err := f.store.DB().QueryRow(`SELECT sql FROM sqlite_schema WHERE name='review_operation_waits'`).Scan(&canonical); err != nil {
		t.Fatal(err)
	}
	for name, mutation := range map[string][2]string{
		"missing primary key":    {"operation_id TEXT PRIMARY KEY", "operation_id TEXT"},
		"changed operation type": {"operation_id TEXT", "operation_id INTEGER"},
		"changed baseline type":  {"baseline_attempt_id TEXT", "baseline_attempt_id INTEGER"},
		"changed retry type":     {"retry_not_before TEXT", "retry_not_before INTEGER"},
		"changed paused type":    {"paused INTEGER", "paused TEXT"},
		"nullable retry":         {"retry_not_before TEXT NOT NULL", "retry_not_before TEXT"},
		"nullable paused":        {"paused INTEGER NOT NULL", "paused INTEGER"},
		"missing retry default":  {"DEFAULT ''", ""},
		"changed retry default":  {"DEFAULT ''", "DEFAULT 'later'"},
		"missing paused default": {"DEFAULT 0", ""},
		"changed paused default": {"DEFAULT 0", "DEFAULT 1"},
		"missing paused check":   {"CHECK(paused IN(0,1))", ""},
		"weakened paused check":  {"CHECK(paused IN(0,1))", "CHECK(paused IN(0,1,2))"},
		"missing paired check":   {",CHECK((baseline_attempt_id IS NULL AND retry_not_before='') OR (baseline_attempt_id IS NOT NULL AND retry_not_before<>''))", ""},
		"weakened paired check":  {"baseline_attempt_id IS NULL AND retry_not_before=''", "baseline_attempt_id IS NULL"},
	} {
		t.Run(name, func(t *testing.T) {
			altered := strings.Replace(canonical, mutation[0], mutation[1], 1)
			if altered == canonical {
				t.Fatal("mutation did not change canonical schema")
			}
			const retryIndex = `CREATE INDEX review_waits_live_retry ON review_operation_waits(rtrim(retry_not_before,'Z') DESC,operation_id,baseline_attempt_id) WHERE retry_not_before<>''`
			damaged := restoreModifiedBundle(t, bundle, "DROP TABLE review_operation_waits; "+altered+"; "+retryIndex)
			before := restoreTree(t, damaged)
			if _, err := Inspect(t.Context(), damaged); err == nil {
				t.Error("Inspect accepted damaged wait constraints")
			}
			destination := filepath.Join(t.TempDir(), "inactive")
			if _, err := Restore(t.Context(), damaged, destination); err == nil {
				t.Error("Restore accepted damaged wait constraints")
			}
			if _, err := os.Stat(destination); !os.IsNotExist(err) {
				t.Fatal("rejected restore created a destination", err)
			}
			if !reflect.DeepEqual(before, restoreTree(t, damaged)) {
				t.Fatal("rejection changed retained bundle data")
			}
		})
	}
}
