package backup

import (
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/FireController-FireDevOps/FireController/internal/core"
	"github.com/FireController-FireDevOps/FireController/internal/instancehealth"
	"github.com/FireController-FireDevOps/FireController/internal/jobs"
)

func TestBackupIntakeCurrentSchemaFloor(t *testing.T) {
	t.Run("current installed and absent optional domains", func(t *testing.T) {
		ctx := t.Context()
		source := filepath.Join(t.TempDir(), "source")
		store, err := core.Open(ctx, source)
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()
		if err := jobs.EnsureSchema(ctx, store); err != nil {
			t.Fatal(err)
		}
		if err := instancehealth.EnsureSchema(ctx, store); err != nil {
			t.Fatal(err)
		}
		versions, err := validateSchema(ctx, store.DB(), false)
		if err != nil || versions["jobs"] != 14 || versions[instancehealth.Domain] != 5 || versions["reviews"] != 0 {
			t.Fatalf("expected current jobs and health and no reviews marker, got %v, %v", versions, err)
		}
		if err := ValidateSource(ctx, source); err != nil {
			t.Fatal(err)
		}
		bundle, err := Create(ctx, store, source, filepath.Join(t.TempDir(), "bundles"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := Inspect(ctx, bundle.Path); err != nil {
			t.Fatal(err)
		}
		result, err := Restore(ctx, bundle.Path, filepath.Join(t.TempDir(), "inactive"))
		if err != nil || result.State != "inactive" {
			t.Fatalf("expected inactive restore, got %v, %v", result.State, err)
		}
		relabelled := restoreModifiedBundle(t, bundle, `UPDATE metadata SET value='12' WHERE key='schema:jobs'`)
		_, err = Inspect(ctx, relabelled)
		backupCode(t, err, "backup_invalid")
	})

	t.Run("published jobs 12 and health 3 survive full local recovery", proveBackupFloorPredecessor)

	t.Run("authentic older base source fails read only", func(t *testing.T) {
		ctx := t.Context()
		fixture, db := preFloorReceiptOriginSource(t, 3)
		var version int
		if err := db.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&version); err != nil || version != 3 {
			t.Fatalf("expected base 3, got %d, %v", version, err)
		}
		if _, err := validateSchemaLayout(ctx, db, false, 1, nil); err != nil {
			t.Fatalf("physical validation rejected authentic base 3: %v", err)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		before := backupFloorSourceTree(t, fixture.dir)
		backupCode(t, ValidateSource(ctx, fixture.dir), "backup_invalid")
		if !maps.Equal(before, backupFloorSourceTree(t, fixture.dir)) {
			t.Fatal("source preflight changed the old base tree")
		}
	})

	t.Run("authentic older domain source and bundle fail read only", func(t *testing.T) {
		ctx := t.Context()
		source := filepath.Join(t.TempDir(), "source")
		store, err := core.Open(ctx, source)
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()
		bundle, err := Create(ctx, store, source, filepath.Join(t.TempDir(), "bundles"))
		if err != nil {
			t.Fatal(err)
		}

		// Build the published review v3 schema over the same source identity.
		// Install that complete physical snapshot in the test bundle and reseal it.
		if err := installLegacyReviewInventorySchema(ctx, store, 3); err != nil {
			t.Fatal(err)
		}
		var base int
		if err := store.DB().QueryRowContext(ctx, `PRAGMA user_version`).Scan(&base); err != nil || base != 7 {
			t.Fatalf("expected current base 7, got %d, %v", base, err)
		}
		versions, err := validateSchemaLayout(ctx, store.DB(), false, 1, nil)
		if err != nil || versions["reviews"] != 3 {
			t.Fatalf("physical validation of old review schema failed: %v, %v", versions, err)
		}
		stage := filepath.Join(t.TempDir(), "stage")
		if err := os.Mkdir(stage, 0700); err != nil {
			t.Fatal(err)
		}
		snapshot := filepath.Join(stage, "snapshot.sqlite")
		if err := store.Snapshot(ctx, snapshot); err != nil {
			t.Fatal(err)
		}
		if err := store.Close(); err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(snapshot)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(bundle.Path, "firecontroller.sqlite"), data, 0600); err != nil {
			t.Fatal(err)
		}
		resealBundle(t, bundle.Path, nil)
		if _, err := inspectBundleIntegrity(ctx, bundle.Path); err != nil {
			t.Fatalf("predecessor fixture did not pass bundle integrity: %v", err)
		}

		beforeSource := backupFloorSourceTree(t, source)
		beforeBundle := restoreTree(t, bundle.Path)
		backupCode(t, ValidateSource(ctx, source), "backup_invalid")
		_, err = Inspect(ctx, bundle.Path)
		backupCode(t, err, "backup_invalid")
		// An existing destination would report a collision if restore reached
		// destination handling before validating the bundle.
		_, err = Restore(ctx, bundle.Path, t.TempDir())
		backupCode(t, err, "backup_invalid")
		destination := filepath.Join(t.TempDir(), "must-not-create")
		_, err = Restore(ctx, bundle.Path, destination)
		backupCode(t, err, "backup_invalid")
		if _, err := os.Lstat(destination); !os.IsNotExist(err) {
			t.Fatalf("old bundle reached destination writes: %v", err)
		}
		if !maps.Equal(beforeSource, backupFloorSourceTree(t, source)) || !maps.Equal(beforeBundle, restoreTree(t, bundle.Path)) {
			t.Fatal("backup intake changed the old source or sealed bundle tree")
		}
	})
}

func proveBackupFloorPredecessor(t *testing.T) {
	ctx := t.Context()
	fixture := newRestoreFixture(t)
	// Jobs 13 adds only the empty enrollment table. A wake location created
	// without enrollment belongs to the published v12 layout.
	fixture.request(t, "PUT", "/api/v1/projects/"+fixture.project+"/workers/"+fixture.worker+"/wake-location",
		map[string]any{"kind": "codex", "host": "fixture-host", "target": "fixture-thread"})
	if _, err := fixture.store.DB().ExecContext(ctx, `DROP TABLE worker_launches; DROP TABLE worker_host_wake_claims; UPDATE metadata SET value='12' WHERE key='schema:jobs'`); err != nil {
		t.Fatal(err)
	}
	if err := fixture.store.EnsureSchema(ctx, instancehealth.Domain, instancehealth.SchemaSQL(3), nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.store.DB().ExecContext(ctx, `INSERT INTO instance_health_issues VALUES
		('fixture-health-issue','controller_fault','fixture-subject','warning','open','2026-12-09T00:00:00Z','2026-12-09T00:00:00Z',1,'fixture retained issue','','','',0,'','','')`); err != nil {
		t.Fatal(err)
	}
	wakeSQL := `SELECT * FROM worker_wake_locations ORDER BY project_id,worker_id`
	healthSQL := `SELECT * FROM instance_health_issues ORDER BY id`
	wantWake := restoreRows(t, fixture.store.DB(), wakeSQL)
	wantHealth := restoreRows(t, fixture.store.DB(), healthSQL)
	if len(wantWake) != 1 || len(wantHealth) != 1 {
		t.Fatal("predecessor fixture must have retained rows for both domains")
	}
	beforeSource := backupRows(t, fixture.store.DB())
	if err := ValidateSource(ctx, fixture.dir); err != nil {
		t.Fatal(err)
	}
	bundle, err := Create(ctx, fixture.store, fixture.dir, filepath.Join(t.TempDir(), "bundles"))
	if err != nil {
		t.Fatal(err)
	}
	beforeBundle := restoreTree(t, bundle.Path)
	if _, err := Inspect(ctx, bundle.Path); err != nil {
		t.Fatal(err)
	}
	destination := filepath.Join(t.TempDir(), "inactive")
	restored, err := Restore(ctx, bundle.Path, destination)
	if err != nil || restored.State != "inactive" {
		t.Fatalf("expected inactive restore, got %v, %v", restored.State, err)
	}
	token := filepath.Join(t.TempDir(), "fresh.token")
	if err := writePrivate(token, []byte("fixture-fresh-activation-token-1234567890")); err != nil {
		t.Fatal(err)
	}
	activated, err := Activate(ctx, destination, ActivationRequest{
		ExpectedInstanceID:  restored.InstanceID,
		FencedPredecessorID: restored.SourceInstanceID,
		AdminTokenFile:      token,
	})
	if err != nil || activated.State != "coordination_active" || !activated.ProvidersHeld {
		t.Fatalf("expected coordination active under hold, got %v, %v", activated, err)
	}
	resumed, err := ResumeProviders(ctx, destination, ProviderResumptionRequest{
		ExpectedInstanceID:     restored.InstanceID,
		FencedPredecessorID:    restored.SourceInstanceID,
		ProviderEffectsSettled: true,
		AbandonRetainedWork:    true,
		Reason:                 "Synthetic recovery after retained effects were checked",
		EvidenceReference:      "operator-owned://synthetic-proof",
	})
	if err != nil || resumed.State != "coordination_active" || resumed.ProvidersHeld || resumed.Counts.Attempts != 1 {
		t.Fatalf("expected release with one abandoned attempt, got %v, %v", resumed, err)
	}
	markers := generationRead(t, destination, `SELECT key,value FROM metadata WHERE key IN ('schema:jobs','schema:instance_health') ORDER BY key`)
	if !reflect.DeepEqual(markers, [][]any{{"schema:instance_health", "3"}, {"schema:jobs", "12"}}) ||
		!reflect.DeepEqual(wantWake, generationRead(t, destination, wakeSQL)) ||
		!reflect.DeepEqual(wantHealth, generationRead(t, destination, healthSQL)) {
		t.Fatal("local recovery migrated or rewrote predecessor domain state")
	}
	if !maps.Equal(beforeSource, backupRows(t, fixture.store.DB())) || !maps.Equal(beforeBundle, restoreTree(t, bundle.Path)) {
		t.Fatal("local recovery changed source rows or sealed bundle bytes")
	}
}

func backupFloorSourceTree(t *testing.T, source string) map[string]string {
	t.Helper()
	files := restoreTree(t, source)
	// An SQLite WAL reader can materialize the shared-memory index and an
	// empty WAL at open. Keep the main database and any WAL data in the check.
	delete(files, "firecontroller.sqlite-shm")
	if files["firecontroller.sqlite-wal"] == "" {
		delete(files, "firecontroller.sqlite-wal")
	}
	return files
}
