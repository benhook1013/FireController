package backup

import (
	"context"
	"database/sql"
	"encoding/json"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/benhook1013/FireController/internal/core"
	"github.com/benhook1013/FireController/internal/reviewexec"
	"github.com/benhook1013/FireController/internal/reviewprovider"
)

type selectionInventoryReader struct {
	state   string
	entered chan struct{}
	once    sync.Once
	calls   atomic.Int64
}

func (r *selectionInventoryReader) Repository(ctx context.Context, id int64) (reviewprovider.Repository, error) {
	r.calls.Add(1)
	if r.state == "selecting" {
		r.once.Do(func() { close(r.entered) })
		<-ctx.Done()
		return reviewprovider.Repository{}, ctx.Err()
	}
	return reviewprovider.Repository{ID: id, FullName: "synthetic/restore", DefaultBranch: "main"}, nil
}
func (r *selectionInventoryReader) Pull(_ context.Context, _ string, n int64) (reviewprovider.Pull, error) {
	r.calls.Add(1)
	state := "open"
	merged := r.state == "empty"
	if merged {
		state = "closed"
	}
	return reviewprovider.Pull{Number: n, RepositoryID: 991, State: state, Merged: merged, HeadSHA: strings.Repeat("a", 40), BaseSHA: strings.Repeat("b", 40), BaseRef: "main", ChangedFiles: 1}, nil
}
func selectionInventoryEngine(t *testing.T, s *core.Store) *reviewexec.Engine {
	t.Helper()
	e, err := reviewexec.New(s, []reviewexec.Capability{{ID: "restore-cap", Provider: "coderabbit", Account: "fixture-account", Channels: []string{"hosted"}, Fingerprint: strings.Repeat("f", 64)}, {ID: "selection-cli", Provider: "coderabbit", Account: "selection-account", Channels: []string{"cli"}}})
	if err != nil {
		t.Fatal(err)
	}
	return e
}

// The real source worker chooses and atomically links an ordinary operation;
// no SQL fixture manufactures a selected child or captured completion credit.
func selectionInventoryFixture(t *testing.T, state string) (*restoreFixture, string) {
	t.Helper()
	f := newRestoreFixture(t)
	e := selectionInventoryEngine(t, f.store)
	scope := routePolicyInventoryScope(t, f)
	one := int64(1)
	if _, err := e.Configure(t.Context(), scope, "selection-inventory-config", reviewexec.Configuration{ExpectedRevision: &one, CapabilityID: "selection-cli", Mode: "independent", Queue: []int64{4}, Channels: []string{"cli"}}); err != nil {
		t.Fatal(err)
	}
	input := reviewexec.RunRequest{Channel: "cli"}
	if state == "held" {
		other := int64(99)
		input.ExpectedPullNumber = &other
	}
	raw, err := e.EnqueueRun(t.Context(), scope, "selection-inventory-run", input)
	if err != nil {
		t.Fatal(err)
	}
	var receipt reviewexec.Receipt
	if json.Unmarshal(raw, &receipt) != nil {
		t.Fatal("invalid selection receipt")
	}
	if state != "queued" {
		reader := &selectionInventoryReader{state: state, entered: make(chan struct{})}
		ctx, cancel := context.WithCancel(t.Context())
		done, err := e.StartReviewRuns(ctx, map[string]reviewexec.TargetReader{"selection-cli": reader})
		if err != nil {
			cancel()
			t.Fatal(err)
		}
		t.Cleanup(cancel)
		if state == "selecting" {
			select {
			case <-reader.entered:
			case <-time.After(5 * time.Second):
				cancel()
				t.Fatal("source reader not reached")
			}
		} else {
			bounded, stop := context.WithTimeout(t.Context(), 5*time.Second)
			r, complete, err := e.WaitRun(bounded, scope, receipt.ID, 5)
			stop()
			if err != nil || !complete || r.State != state {
				cancel()
				t.Fatal("actual selection state mismatch", r.State, err)
			}
		}
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("owned selection worker did not join")
		}
	}
	r, err := e.ReadRun(t.Context(), scope, receipt.ID)
	if err != nil || r.State != state {
		t.Fatal("retained selection mismatch", err)
	}
	if (state == "selected") != (r.OperationID != "") {
		t.Fatal("selection child shape incorrect")
	}
	if err = reviewexec.ValidateSelectionSnapshot(t.Context(), f.store.DB()); err != nil {
		t.Fatal("genuine selection failed validation", err)
	}
	return f, receipt.ID
}
func TestSelectionInventoryRealRunRoundTrip(t *testing.T) {
	for _, state := range []string{"queued", "selecting", "selected", "held", "empty"} {
		t.Run(state, func(t *testing.T) {
			f, _ := selectionInventoryFixture(t, state)
			before := backupRows(t, f.store.DB())
			bundle := restoreBundle(t, f)
			immutable := restoreTree(t, bundle.Path)
			if _, err := Inspect(t.Context(), bundle.Path); err != nil {
				t.Fatal(err)
			}
			destination := filepath.Join(t.TempDir(), "inactive-selection")
			if _, err := Restore(t.Context(), bundle.Path, destination); err != nil {
				t.Fatal(err)
			}
			db, err := openSnapshot(t.Context(), filepath.Join(destination, "firecontroller.sqlite"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if err = reviewexec.ValidateSelectionSnapshot(t.Context(), db); err != nil {
				t.Fatal(err)
			}
			status, err := readRecoveryStatus(t.Context(), db)
			if err != nil || status.State != "inactive" || !status.ProvidersHeld {
				t.Fatal("restored selection gained provider authority", status, err)
			}
			var activeCredentials int
			if err := db.QueryRow(`SELECT count(*) FROM credentials WHERE revoked<>1`).Scan(&activeCredentials); err != nil || activeCredentials != 0 {
				t.Fatal("restored credentials remained active", activeCredentials, err)
			}
			after := backupRows(t, db)
			for table, hash := range before {
				if table != "metadata" && table != "credentials" && after[table] != hash {
					t.Fatalf("restore changed retained table %s", table)
				}
			}
			if !reflect.DeepEqual(before, backupRows(t, f.store.DB())) || !reflect.DeepEqual(immutable, restoreTree(t, bundle.Path)) {
				t.Fatal("backup/inspect/restore mutated source or bundle")
			}
		})
	}
}
func TestSelectionInventoryResealedCorruptionRefused(t *testing.T) {
	for _, tc := range []struct{ name, query string }{
		{"missing-configuration", `UPDATE review_selections SET configuration_revision=999`},
		{"missing-policy", `UPDATE review_selections SET policy_revision=999`},
		{"foreign-child", `UPDATE review_selections SET operation_id=(SELECT id FROM review_operations WHERE id<>review_selections.operation_id LIMIT 1)`},
		{"invalid-state", `PRAGMA ignore_check_constraints=ON; UPDATE review_selections SET state='invented'`},
		{"zero-revision", `PRAGMA ignore_check_constraints=ON; UPDATE review_selections SET revision=0`},
		{"blob-revision", `UPDATE review_selections SET revision=CAST(revision AS BLOB)`},
		{"noncanonical-configuration", `UPDATE review_execution_config SET body_json='{"unexpected":true,'||substr(body_json,2) WHERE (project_id,revision) IN (SELECT project_id,configuration_revision FROM review_selections)`},
		{"empty-key", `UPDATE review_selections SET id=''`},
		{"blob-key", `UPDATE review_selections SET id=CAST(id AS BLOB)`},
		{"unknown-actor", `UPDATE review_selections SET actor_id='unretained-actor'`},
		{"wrong-worker", `UPDATE review_selections SET worker_id='unretained-worker'`},
		{"wrong-channel", `UPDATE review_selections SET channel='hosted'`},
		{"wrong-expectation", `UPDATE review_selections SET expected_pull_number=3`},
		{"false-policy", `UPDATE review_selections SET capability_fingerprint=replace(capability_fingerprint,'a','0')||'x'`},
		{"invalid-time", `UPDATE review_selections SET updated_at='unknown'`},
		{"false-child-actor", `UPDATE review_operations SET actor_id='another-principal' WHERE id=(SELECT operation_id FROM review_selections)`},
		{"blob-child-binding", `UPDATE review_operations SET capability_fingerprint=CAST(capability_fingerprint AS BLOB) WHERE id=(SELECT operation_id FROM review_selections)`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, _ := selectionInventoryFixture(t, "selected")
			before := backupRows(t, f.store.DB())
			bundle := restoreBundle(t, f)
			mutateBundleSQL(t, bundle.Path, tc.query)
			assertCurrentSummaryInventoryRefused(t, bundle, tc.name != "missing-configuration" && tc.name != "missing-policy")
			if !reflect.DeepEqual(before, backupRows(t, f.store.DB())) {
				t.Fatal("corrupt bundle changed source")
			}
		})
	}
}
func TestSelectionInventorySchemaAndPredecessor(t *testing.T) {
	for _, query := range []string{
		`DROP INDEX review_selections_pending_channel`,
		`DROP INDEX review_selections_pending; CREATE INDEX review_selections_pending ON review_selections(id)`,
		`CREATE INDEX invented_selection_credit ON review_selections(operation_id)`,
		`ALTER TABLE review_selections ADD COLUMN native_credit INTEGER`,
	} {
		t.Run("corrupt-schema", func(t *testing.T) {
			f := newRestoreFixture(t)
			bundle := restoreBundle(t, f)
			mutateBundleSQL(t, bundle.Path, query)
			assertCurrentSummaryInventoryRefused(t, bundle, false)
		})
	}
	t.Run("nullable-id", func(t *testing.T) {
		f := newRestoreFixture(t)
		bundle := restoreBundle(t, f)
		var statements []string
		for _, s := range reviewexec.SelectionSchemaSQL() {
			statements = append(statements, strings.Replace(s, "id TEXT NOT NULL PRIMARY KEY", "id TEXT PRIMARY KEY", 1))
		}
		mutateBundleSQL(t, bundle.Path, "DROP TABLE review_selections;"+strings.Join(statements, ";"))
		assertCurrentSummaryInventoryRefused(t, bundle, false)
	})
	t.Run("absent-optional-domain", func(t *testing.T) {
		f := newRestoreFixture(t)
		var count int
		if err := f.store.DB().QueryRow(`SELECT count(*) FROM review_selections`).Scan(&count); err != nil || count != 0 {
			t.Fatal("predecessor domain not empty", err)
		}
		dropSelectionPredecessorDomains(t, f.store.DB())
		bundle := restoreBundle(t, f)
		if _, err := Inspect(t.Context(), bundle.Path); err != nil {
			t.Fatal(err)
		}
	})
}

// The newer scheduling and front-cache domains must be absent from a
// predecessor snapshot along with selection. Scheduling references selections
// directly, so leaving it installed would not describe a valid predecessor.
func dropSelectionPredecessorDomains(t *testing.T, db *sql.DB) {
	t.Helper()
	if _, err := db.Exec(`DROP TABLE review_selection_quarantine; DROP TABLE review_automatic_selections; DROP TABLE review_pull_scheduling; DROP TABLE review_scheduling; DROP TABLE review_front_frames; DROP TABLE review_selections; DELETE FROM metadata WHERE key IN ('schema:review_scheduling','schema:review_fronts','schema:review_selection')`); err != nil {
		t.Fatal(err)
	}
}

// Removing the optional selection, scheduling, and front domains models an
// archive where those domains are absent, not an exact parent checkout.
func TestSelectionInventoryReinstallsAbsentOptionalDomainsWithoutChangingRows(t *testing.T) {
	f := newRestoreFixture(t)
	db := f.store.DB()
	dropSelectionPredecessorDomains(t, db)
	before := backupRows(t, db)
	schema := restoreRows(t, db, `SELECT type,name,tbl_name,sql FROM sqlite_schema WHERE name NOT LIKE 'sqlite_%' ORDER BY type,name`)
	metadata := restoreRows(t, db, `SELECT key,value FROM metadata ORDER BY key`)
	for domain, version := range map[string]string{"reviews": "11", "review_execution": "10", "review_policy": "1", "review_rounds": "5"} {
		var got string
		if err := db.QueryRow(`SELECT value FROM metadata WHERE key=?`, "schema:"+domain).Scan(&got); err != nil || got != version {
			t.Fatal("parent domain changed", domain, got, err)
		}
	}
	bundle := restoreBundle(t, f)
	if _, err := Inspect(t.Context(), bundle.Path); err != nil {
		t.Fatal("archive with absent optional selection/front domains refused", err)
	}
	destination := filepath.Join(t.TempDir(), "inactive-parent")
	if _, err := Restore(t.Context(), bundle.Path, destination); err != nil {
		t.Fatal(err)
	}
	if err := reviewexec.EnsureSchema(t.Context(), f.store); err != nil {
		t.Fatal(err)
	}
	after := backupRows(t, db)
	for table, hash := range before {
		if table != "metadata" && after[table] != hash {
			t.Fatal("upgrade changed business bytes", table)
		}
	}
	if got := restoreRows(t, db, `SELECT type,name,tbl_name,sql FROM sqlite_schema WHERE name NOT LIKE 'sqlite_%' AND tbl_name NOT IN ('review_selection_quarantine','review_selections','review_scheduling','review_pull_scheduling','review_automatic_selections','review_front_frames') ORDER BY type,name`); !reflect.DeepEqual(schema, got) {
		t.Fatal("upgrade changed predecessor physical SQL")
	}
	if got := restoreRows(t, db, `SELECT key,value FROM metadata WHERE key NOT IN ('schema:review_selection','schema:review_scheduling','schema:review_fronts') ORDER BY key`); !reflect.DeepEqual(metadata, got) {
		t.Fatal("upgrade changed parent metadata")
	}
	var count int
	if err := db.QueryRow(`SELECT count(*) FROM review_selections`).Scan(&count); err != nil || count != 0 {
		t.Fatal("upgrade manufactured selection activity", count, err)
	}
	var version string
	if err := db.QueryRow(`SELECT value FROM metadata WHERE key='schema:review_selection'`).Scan(&version); err != nil || version != "2" {
		t.Fatal("selection domain version", version, err)
	}
	if len(after) != len(before)+6 {
		t.Fatal("upgrade did not reinstall the newer optional domains", len(before), len(after))
	}
	for domain, version := range map[string]string{"review_selection": "2", "review_scheduling": "2", "review_fronts": "1"} {
		var got string
		if err := db.QueryRow(`SELECT value FROM metadata WHERE key=?`, "schema:"+domain).Scan(&got); err != nil || got != version {
			t.Fatal("reinstalled domain version", domain, got, err)
		}
	}
	if err := db.QueryRow(`SELECT count(*) FROM sqlite_schema WHERE type='table' AND name IN ('review_selection_quarantine','review_selections','review_scheduling','review_pull_scheduling','review_automatic_selections','review_front_frames')`).Scan(&count); err != nil || count != 6 {
		t.Fatal("new optional domain tables were not reinstalled", count, err)
	}
	if err := db.QueryRow(`SELECT count(*) FROM sqlite_schema WHERE name='review_pr_followers'`).Scan(&count); err != nil || count != 0 {
		t.Fatal("unexpected deferred domain installed", count, err)
	}
	for _, table := range []string{"review_scheduling", "review_pull_scheduling", "review_automatic_selections", "review_front_frames"} {
		if err := db.QueryRow(`SELECT count(*) FROM ` + table).Scan(&count); err != nil || count != 0 {
			t.Fatal("upgrade manufactured optional-domain activity", table, count, err)
		}
	}
	if err := reviewexec.ValidateSelectionSnapshot(t.Context(), db); err != nil {
		t.Fatal(err)
	}
}

func TestSelectionQuarantineInventoryRetainsInertMissingLink(t *testing.T) {
	f, id := selectionInventoryFixture(t, "queued")
	ctx := t.Context()
	// Exercise only the canonical post-recovery representation; this does
	// not manufacture an invalid pending row, grant, or executing child.
	err := f.store.BackgroundWrite(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE review_selections SET state='held',
		  reason='linked_selection_quarantined',revision=2 WHERE id=?`, id); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO review_selection_quarantine
		  (selection_id,project_id,original_operation_id,original_state,observed_revision)
		  VALUES(?,?,'review_operation_absent_fixture','queued',1)`, id, f.project)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	const diagnostics = `SELECT selection_id,project_id,original_operation_id,original_state,observed_revision
	  FROM review_selection_quarantine`
	const children = `SELECT * FROM review_operations ORDER BY id`
	before, kept := restoreRows(t, f.store.DB(), diagnostics), restoreRows(t, f.store.DB(), children)
	bundle := restoreBundle(t, f)
	destination := filepath.Join(t.TempDir(), "inactive-with-diagnostic")
	if _, err := Restore(ctx, bundle.Path, destination); err != nil {
		t.Fatal(err)
	}
	db, err := openSnapshot(ctx, filepath.Join(destination, "firecontroller.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if len(before) != 1 || !reflect.DeepEqual(before, restoreRows(t, db, diagnostics)) || !reflect.DeepEqual(kept, restoreRows(t, db, children)) {
		t.Fatal("inert diagnostic or unchanged child state lost")
	}
	testBundle := restoreBundle(t, f)
	mutateBundleSQL(t, testBundle.Path, `UPDATE review_selection_quarantine SET observed_revision=2`)
	assertCurrentSummaryInventoryRefused(t, testBundle, false)
}

func TestSelectionQuarantineInventoryKeepsV1Restore(t *testing.T) {
	f, _ := selectionInventoryFixture(t, "queued")
	if _, err := f.store.DB().Exec(`DROP TABLE review_selection_quarantine;
	  UPDATE metadata SET value='1' WHERE key='schema:review_selection'`); err != nil {
		t.Fatal(err)
	}
	bundle := restoreBundle(t, f)
	destination := filepath.Join(t.TempDir(), "inactive-v1-selection")
	if _, err := Restore(t.Context(), bundle.Path, destination); err != nil {
		t.Fatal(err)
	}
	db, err := openSnapshot(t.Context(), filepath.Join(destination, "firecontroller.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var version string
	if err := db.QueryRow(`SELECT value FROM metadata WHERE key='schema:review_selection'`).Scan(&version); err != nil || version != "1" {
		t.Fatal("offline restore migrated the previous snapshot", version, err)
	}
	mutateBundleSQL(t, bundle.Path, `UPDATE review_selections
	   SET state='held',reason='linked_selection_quarantined',revision=2`)
	assertCurrentSummaryInventoryRefused(t, bundle, false)
}

func TestSelectionQuarantineInventoryRefusesV1NameCollision(t *testing.T) {
	f, _ := selectionInventoryFixture(t, "queued")
	if _, err := f.store.DB().Exec(`DROP TABLE review_selection_quarantine;
	  UPDATE metadata SET value='1' WHERE key='schema:review_selection'`); err != nil {
		t.Fatal(err)
	}
	bundle := restoreBundle(t, f)
	mutateBundleSQL(t, bundle.Path, `CREATE INDEX Review_Selection_Quarantine ON projects(id)`)
	assertCurrentSummaryInventoryRefused(t, bundle, false)
}

func TestSelectionQuarantineInventoryRetainsAutomaticChildWithoutAuthority(t *testing.T) {
	f, _, _ := schedulingBackupFixture(t)
	ctx := t.Context()
	const children = `SELECT * FROM review_operations ORDER BY id`
	const authors = `SELECT * FROM review_automatic_selections ORDER BY selection_id`
	const journal = `SELECT * FROM events ORDER BY sequence`
	beforeChildren, beforeAuthors, beforeJournal := restoreRows(t, f.store.DB(), children), restoreRows(t, f.store.DB(), authors), restoreRows(t, f.store.DB(), journal)
	var selection, operation string
	var revision int64
	if err := f.store.DB().QueryRow(`SELECT s.id,s.operation_id,s.revision FROM review_selections s JOIN review_automatic_selections a ON a.selection_id=s.id WHERE a.pull_number<>0`).Scan(&selection, &operation, &revision); err != nil {
		t.Fatal(err)
	}
	// Construct only the canonical post-hold metadata for a normal synthetic
	// selection. No inconsistent queued binding or provider dispatch is staged.
	if err := f.store.BackgroundWrite(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO review_selection_quarantine
		(selection_id,project_id,original_operation_id,original_state,observed_revision) VALUES(?,?,?,'selecting',?)`, selection, f.project, operation, revision); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE review_selections SET state='held',reason='linked_selection_quarantined',
		  revision=revision+1,operation_id=NULL WHERE id=?`, selection)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	bundle := restoreBundle(t, f)
	destination := filepath.Join(t.TempDir(), "inactive-custody")
	if _, err := Restore(ctx, bundle.Path, destination); err != nil {
		t.Fatal(err)
	}
	db, err := openSnapshot(ctx, filepath.Join(destination, "firecontroller.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if !reflect.DeepEqual(beforeChildren, restoreRows(t, db, children)) ||
		!reflect.DeepEqual(beforeAuthors, restoreRows(t, db, authors)) ||
		!reflect.DeepEqual(beforeJournal, restoreRows(t, db, journal)) {
		t.Fatal("restoring forensic custody changed the child, origin, or event history")
	}
	var got string
	if err := db.QueryRow(`SELECT original_operation_id FROM review_selection_quarantine WHERE selection_id=?`, selection).Scan(&got); err != nil || got != operation {
		t.Fatal("original automatic operation identity was not retained", got, err)
	}
	var state, reason string
	var heldRevision int64
	var link sql.NullString
	if err := db.QueryRow(`SELECT state,reason,revision,operation_id FROM review_selections WHERE id=? AND project_id=?`, selection, f.project).
		Scan(&state, &reason, &heldRevision, &link); err != nil || state != "held" || reason != "linked_selection_quarantined" || heldRevision != revision+1 || link.Valid {
		t.Fatal("restore changed the held, unlinked selection", state, reason, heldRevision, link.Valid, err)
	}
}

func TestSelectionQuarantineInventoryRejectsDanglingEmptyV2Marker(t *testing.T) {
	f, _ := selectionInventoryFixture(t, "queued")
	bundle := restoreBundle(t, f)
	mutateBundleSQL(t, bundle.Path, `UPDATE review_selections
	   SET state='held',reason='linked_selection_quarantined',revision=2`)
	assertCurrentSummaryInventoryRefused(t, bundle, false)
}

// A physical v1 database can already contain selected runs and front frames.
func TestSelectionV1UpgradePreservesSelectedRunAndFront(t *testing.T) {
	f, id := selectionInventoryFixture(t, "selected")
	db := f.store.DB()
	var count int
	if err := db.QueryRow(`SELECT count(*) FROM review_selections WHERE id=? AND state='selected'`, id).Scan(&count); err != nil || count != 1 {
		t.Fatal("missing selected predecessor", count, err)
	}
	if err := db.QueryRow(`SELECT count(*) FROM review_front_frames`).Scan(&count); err != nil || count < 1 {
		t.Fatal("missing predecessor front frame", count, err)
	}
	if _, err := db.Exec(`DROP TABLE review_selection_quarantine;
		UPDATE metadata SET value='1' WHERE key='schema:review_selection'`); err != nil {
		t.Fatal(err)
	}
	before := backupRows(t, db)
	const schema = `SELECT type,name,tbl_name,sql FROM sqlite_schema
		WHERE name NOT LIKE 'sqlite_%' AND tbl_name<>'review_selection_quarantine' ORDER BY type,name`
	physical := restoreRows(t, db, schema)
	const metadata = `SELECT key,value FROM metadata WHERE key<>'schema:review_selection' ORDER BY key`
	parentMetadata := restoreRows(t, db, metadata)
	bundle := restoreBundle(t, f)
	if _, err := Inspect(t.Context(), bundle.Path); err != nil {
		t.Fatal(err)
	}
	if _, err := Restore(t.Context(), bundle.Path, filepath.Join(t.TempDir(), "inactive-selection-v1")); err != nil {
		t.Fatal(err)
	}
	if err := reviewexec.EnsureSchema(t.Context(), f.store); err != nil {
		t.Fatal(err)
	}
	after := backupRows(t, db)
	for table, hash := range before {
		if table != "metadata" && after[table] != hash {
			t.Fatal("upgrade changed retained rows", table)
		}
	}
	if len(after) != len(before)+1 || !reflect.DeepEqual(physical, restoreRows(t, db, schema)) ||
		!reflect.DeepEqual(parentMetadata, restoreRows(t, db, metadata)) {
		t.Fatal("upgrade changed unrelated schema or metadata")
	}
	if err := db.QueryRow(`SELECT count(*) FROM review_selection_quarantine`).Scan(&count); err != nil || count != 0 {
		t.Fatal("upgrade manufactured quarantine records", count, err)
	}
	var version string
	if err := db.QueryRow(`SELECT value FROM metadata WHERE key='schema:review_selection'`).Scan(&version); err != nil || version != "2" {
		t.Fatal("wrong upgraded selection version", version, err)
	}
}
