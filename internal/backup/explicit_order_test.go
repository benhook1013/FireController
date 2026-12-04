package backup

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/benhook1013/FireController/internal/reviewexec"
)

func TestReviewOrderInventoryCurrentSchema(t *testing.T) {
	f := newRestoreFixture(t)
	if err := validateReviewOrderPhysicalSchema(t.Context(), f.store.DB(), 8); err != nil {
		t.Fatal("current review order schema", err)
	}
	if err := validateReviewOrderRows(t.Context(), f.store.DB(), 8); err != nil {
		t.Fatal("current review order rows", err)
	}
}

// Keep the retained Hosted request on PR2 intact. Flag round trips use a
// separately configured synthetic target instead of bypassing duplicate intent.
func configureReviewOrderTarget(t *testing.T, f *restoreFixture, e *reviewexec.Engine) {
	t.Helper()
	one := int64(1)
	if _, err := e.Configure(t.Context(), routePolicyInventoryScope(t, f), "flag-test-target", reviewexec.Configuration{ExpectedRevision: &one, CapabilityID: "restore-cap", Mode: "independent", Queue: []int64{2, 4}, Channels: []string{"hosted"}}); err != nil {
		t.Fatal(err)
	}
}

func reviewOrderFixture(t *testing.T, allow bool) *restoreFixture {
	t.Helper()
	f := newRestoreFixture(t)
	if !allow {
		return f
	}
	e, err := reviewexec.New(f.store, []reviewexec.Capability{{ID: "restore-cap", Provider: "coderabbit", Account: "fixture-account", Channels: []string{"hosted"}, Fingerprint: strings.Repeat("f", 64)}})
	if err != nil {
		t.Fatal(err)
	}
	configureReviewOrderTarget(t, f, e)
	if _, err = e.Enqueue(t.Context(), routePolicyInventoryScope(t, f), "explicit-order-backup", reviewexec.Request{ExpectedConfigurationRevision: 2, PullNumber: 4, Channel: "hosted", HeadSHA: strings.Repeat("a", 40), AllowOutOfOrder: true}); err != nil {
		t.Fatal("enqueue explicit operation", err)
	}
	return f
}

func TestReviewOrderInventoryRoundTripRetainsExplicitChoice(t *testing.T) {
	f := reviewOrderFixture(t, true)
	before := backupRows(t, f.store.DB())
	bundle := restoreBundle(t, f)
	immutable := restoreTree(t, bundle.Path)
	if _, err := Inspect(t.Context(), bundle.Path); err != nil {
		t.Fatal(err)
	}
	destination := filepath.Join(t.TempDir(), "inactive-explicit-order")
	if _, err := Restore(t.Context(), bundle.Path, destination); err != nil {
		t.Fatal(err)
	}
	db, err := openSnapshot(t.Context(), filepath.Join(destination, "firecontroller.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var explicit int
	if err = db.QueryRow(`SELECT allow_out_of_order FROM review_operations WHERE allow_out_of_order=1`).Scan(&explicit); err != nil || explicit != 1 {
		t.Fatal("explicit order choice not retained", explicit, err)
	}
	retained := backupRows(t, db)
	for table, rows := range before {
		if table != "metadata" && table != "credentials" && retained[table] != rows {
			t.Fatalf("restore changed %s", table)
		}
	}
	if !reflect.DeepEqual(before, backupRows(t, f.store.DB())) || !reflect.DeepEqual(immutable, restoreTree(t, bundle.Path)) {
		t.Fatal("backup round trip changed source or sealed bundle")
	}
}

func TestReviewOrderInventoryAuthenticV6RemainsSupported(t *testing.T) {
	f := reviewOrderFixture(t, false)
	if _, err := f.store.DB().Exec(`DROP INDEX IF EXISTS review_reservations_cli_live; ALTER TABLE review_execution_reservations DROP COLUMN execution_ended_at; CREATE UNIQUE INDEX review_reservations_cli_account ON review_execution_reservations(provider,account,action_class) WHERE action_class='cli'; DROP TABLE review_hosted_continuations; DELETE FROM metadata WHERE key='schema:review_hosted_continuations'; DROP TABLE review_source_retries; DELETE FROM metadata WHERE key='schema:review_source_retries'; DROP TABLE review_operation_waits; DROP INDEX review_transitions_exhaustion_time; DROP INDEX review_transitions_exhaustion_attempt; UPDATE metadata SET value='2' WHERE key='schema:review_execution_indexes'; ALTER TABLE review_operations DROP COLUMN override_file_limit; ALTER TABLE review_operations DROP COLUMN allow_out_of_order; UPDATE metadata SET value='6' WHERE key='schema:review_execution'`); err != nil {
		t.Fatal(err)
	}
	restoreOrderPredecessorAttempts(t, f)
	before := backupRows(t, f.store.DB())
	bundle := restoreBundle(t, f)
	immutable := restoreTree(t, bundle.Path)
	if _, err := Inspect(t.Context(), bundle.Path); err != nil {
		t.Fatal("genuine v6 refused", err)
	}
	destination := filepath.Join(t.TempDir(), "inactive-v6")
	if _, err := Restore(t.Context(), bundle.Path, destination); err != nil {
		t.Fatal(err)
	}
	db, err := openSnapshot(t.Context(), filepath.Join(destination, "firecontroller.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var count int
	if err = db.QueryRow(`SELECT count(*) FROM pragma_table_xinfo('review_operations') WHERE name='allow_out_of_order'`).Scan(&count); err != nil || count != 0 {
		t.Fatal("v6 was migrated during restore", count, err)
	}
	if !reflect.DeepEqual(before, backupRows(t, f.store.DB())) || !reflect.DeepEqual(immutable, restoreTree(t, bundle.Path)) {
		t.Fatal("v6 backup operations changed source or bundle")
	}
}

func TestReviewOrderInventoryAutomaticSelectionChildRoundTrip(t *testing.T) {
	f, selectionID := selectionInventoryFixture(t, "selected")
	var explicit int
	if err := f.store.DB().QueryRow(`SELECT o.allow_out_of_order FROM review_selections s JOIN review_operations o ON o.id=s.operation_id WHERE s.id=?`, selectionID).Scan(&explicit); err != nil || explicit != 0 {
		t.Fatal("automatic child gained caller-only explicit-order intent", explicit, err)
	}
	bundle := restoreBundle(t, f)
	if _, err := Inspect(t.Context(), bundle.Path); err != nil {
		t.Fatal(err)
	}
	destination := filepath.Join(t.TempDir(), "inactive-automatic-child")
	if _, err := Restore(t.Context(), bundle.Path, destination); err != nil {
		t.Fatal(err)
	}
	db, err := openSnapshot(t.Context(), filepath.Join(destination, "firecontroller.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err = db.QueryRow(`SELECT o.allow_out_of_order FROM review_selections s JOIN review_operations o ON o.id=s.operation_id WHERE s.id=?`, selectionID).Scan(&explicit); err != nil || explicit != 0 {
		t.Fatal("restored automatic child gained caller-only explicit-order intent", explicit, err)
	}
}

func TestReviewOrderInventoryRejectsForgedAutomaticSelectionChild(t *testing.T) {
	f, selectionID := selectionInventoryFixture(t, "selected")
	bundle := restoreBundle(t, f)
	mutateBundleSQL(t, bundle.Path, `UPDATE review_operations SET allow_out_of_order=1 WHERE id=(SELECT operation_id FROM review_selections WHERE id=?)`, selectionID)
	assertCurrentSummaryInventoryRefused(t, bundle, true)
}

func TestReviewOrderInventoryRejectsResealedInvalidStorage(t *testing.T) {
	// One source and bundle per test; each case damages its own bundle copy.
	f := reviewOrderFixture(t, true)
	sealed := restoreBundle(t, f)
	for _, tc := range []struct{ name, value string }{
		{"text", `'bad'`},
		{"blob", `x'01'`},
		{"real", `0.5`},
		{"out-of-range", `2`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bundle := bundleCopy(t, sealed)
			mutateBundleSQL(t, bundle.Path, `PRAGMA ignore_check_constraints=ON; UPDATE review_operations SET allow_out_of_order=`+tc.value+` WHERE allow_out_of_order=1`)
			assertCurrentSummaryInventoryRefused(t, bundle, true)
		})
	}
}

func TestReviewOrderInventoryRejectsResealedInvalidColumnContract(t *testing.T) {
	// One source and bundle per test; each case damages its own bundle copy.
	f := reviewOrderFixture(t, false)
	sealed := restoreBundle(t, f)
	for _, tc := range []struct{ name, old, replacement string }{
		{"type", "allow_out_of_order INTEGER", "allow_out_of_order TEXT"},
		{"nullable", "allow_out_of_order INTEGER NOT NULL", "allow_out_of_order INTEGER"},
		{"default", "allow_out_of_order INTEGER NOT NULL DEFAULT 0", "allow_out_of_order INTEGER NOT NULL DEFAULT 1"},
		{"check", " CHECK(allow_out_of_order IN (0,1))", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bundle := bundleCopy(t, sealed)
			mutateBundleSQL(t, bundle.Path, `PRAGMA writable_schema=ON; UPDATE sqlite_schema SET sql=replace(sql,?,?) WHERE type='table' AND name='review_operations'; PRAGMA writable_schema=OFF`, tc.old, tc.replacement)
			assertCurrentSummaryInventoryRefused(t, bundle, false)
		})
	}
}

func TestReviewOrderInventoryRejectsResealedNullStorage(t *testing.T) {
	f := reviewOrderFixture(t, false)
	bundle := restoreBundle(t, f)
	const canonical = "allow_out_of_order INTEGER NOT NULL DEFAULT 0"
	const nullable = "allow_out_of_order INTEGER DEFAULT 0"
	mutateBundleSQL(t, bundle.Path, `PRAGMA writable_schema=ON; UPDATE sqlite_schema SET sql=replace(sql,?,?) WHERE type='table' AND name='review_operations'; PRAGMA writable_schema=OFF`, canonical, nullable)
	mutateBundleSQL(t, bundle.Path, `UPDATE review_operations SET allow_out_of_order=NULL`)
	mutateBundleSQL(t, bundle.Path, `PRAGMA writable_schema=ON; UPDATE sqlite_schema SET sql=replace(sql,?,?) WHERE type='table' AND name='review_operations'; PRAGMA writable_schema=OFF`, nullable, canonical)
	assertCurrentSummaryInventoryRefused(t, bundle, true)
	if _, err := os.Lstat(filepath.Join(bundle.Path, "firecontroller.sqlite")); err != nil {
		t.Fatal(err)
	}
}

func TestReviewFileLimitOverrideBackupRoundTripAndInvalidFlags(t *testing.T) {
	f := reviewOrderFixture(t, false)
	e, err := reviewexec.New(f.store, []reviewexec.Capability{{ID: "restore-cap", Provider: "coderabbit", Account: "fixture-account", Channels: []string{"hosted"}, Fingerprint: strings.Repeat("f", 64)}})
	if err != nil {
		t.Fatal(err)
	}
	configureReviewOrderTarget(t, f, e)
	_, err = e.Enqueue(t.Context(), routePolicyInventoryScope(t, f), "override", reviewexec.Request{ExpectedConfigurationRevision: 2, PullNumber: 4, Channel: "hosted", HeadSHA: strings.Repeat("a", 40), OverrideFileLimit: true})
	if err != nil {
		t.Fatal(err)
	}
	bundle := restoreBundle(t, f)
	destination := filepath.Join(t.TempDir(), "override-restored")
	if _, err := Restore(t.Context(), bundle.Path, destination); err != nil {
		t.Fatal("restore", err)
	}
	db, err := openSnapshot(t.Context(), filepath.Join(destination, "firecontroller.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var flag int
	if err = db.QueryRow(`SELECT override_file_limit FROM review_operations WHERE override_file_limit=1`).Scan(&flag); err != nil || flag != 1 {
		t.Fatal("override lost", flag, err)
	}
	mutateBundleSQL(t, bundle.Path, `PRAGMA ignore_check_constraints=ON;UPDATE review_operations SET override_file_limit=2 WHERE override_file_limit=1`)
	assertCurrentSummaryInventoryRefused(t, bundle, true)
}
func TestReviewFileLimitOverrideAuthenticV7Backup(t *testing.T) {
	f := reviewOrderFixture(t, true)
	if _, err := f.store.DB().Exec(`DROP INDEX IF EXISTS review_reservations_cli_live; ALTER TABLE review_execution_reservations DROP COLUMN execution_ended_at; CREATE UNIQUE INDEX review_reservations_cli_account ON review_execution_reservations(provider,account,action_class) WHERE action_class='cli'; DROP TABLE review_hosted_continuations; DELETE FROM metadata WHERE key='schema:review_hosted_continuations'; DROP TABLE review_source_retries; DELETE FROM metadata WHERE key='schema:review_source_retries'; DROP TABLE review_operation_waits; DROP INDEX review_transitions_exhaustion_time; DROP INDEX review_transitions_exhaustion_attempt; UPDATE metadata SET value='2' WHERE key='schema:review_execution_indexes'; ALTER TABLE review_operations DROP COLUMN override_file_limit; UPDATE metadata SET value='7' WHERE key='schema:review_execution'`); err != nil {
		t.Fatal(err)
	}
	restoreOrderPredecessorAttempts(t, f)
	bundle := restoreBundle(t, f)
	if _, err := Inspect(t.Context(), bundle.Path); err != nil {
		t.Fatal("authentic v7 refused", err)
	}
}
func TestReviewFileLimitOverrideRejectsAutomaticSelectionChild(t *testing.T) {
	f, id := selectionInventoryFixture(t, "selected")
	bundle := restoreBundle(t, f)
	mutateBundleSQL(t, bundle.Path, `UPDATE review_operations SET override_file_limit=1 WHERE id=(SELECT operation_id FROM review_selections WHERE id=?)`, id)
	assertCurrentSummaryInventoryRefused(t, bundle, true)
}

// v6/v7 retained the owner migration's unconditional per-operation
// uniqueness. Restore that DDL while preserving the fixture's real attempt.
func restoreOrderPredecessorAttempts(t *testing.T, f *restoreFixture) {
	t.Helper()
	ctx := t.Context()
	conn, err := f.store.DB().Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err = conn.ExecContext(ctx, "PRAGMA foreign_keys=OFF"); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if _, err := conn.ExecContext(ctx, "PRAGMA foreign_keys=ON"); err != nil {
			t.Error(err)
		}
	}()
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	const oldDDL = `CREATE TABLE review_execution_attempts(id TEXT PRIMARY KEY,operation_id TEXT NOT NULL UNIQUE REFERENCES review_operations(id),project_id TEXT NOT NULL REFERENCES projects(id),provider TEXT NOT NULL,account TEXT NOT NULL,state TEXT NOT NULL,revision INTEGER NOT NULL,anchor_json TEXT NOT NULL,intent TEXT NOT NULL,external_id TEXT NOT NULL)`
	statements := []string{
		`CREATE TEMP TABLE predecessor_attempts AS SELECT id,operation_id,project_id,provider,account,state,revision,anchor_json,intent,external_id FROM review_execution_attempts`,
		"DROP TABLE review_execution_attempts", oldDDL,
		"INSERT INTO review_execution_attempts SELECT * FROM predecessor_attempts", "DROP TABLE predecessor_attempts",
	}
	for _, statement := range reviewexec.ComparisonSchemaSQL() {
		if strings.HasPrefix(statement, "CREATE TRIGGER ") && strings.Contains(statement, " ON review_execution_attempts ") {
			statements = append(statements, statement)
		}
	}
	for _, statement := range statements {
		if _, err = tx.ExecContext(ctx, statement); err != nil {
			t.Fatal(err)
		}
	}
	var n int
	if err = tx.QueryRowContext(ctx, `SELECT count(*) FROM pragma_index_list('review_execution_attempts') i JOIN pragma_index_info(i.name) c WHERE i.[unique]=1 AND i.partial=0 AND c.name='operation_id'`).Scan(&n); err != nil || n != 1 {
		t.Fatal("missing predecessor attempt uniqueness", n, err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
}
