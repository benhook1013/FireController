package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

func TestMigrateCreatesSchemaAndIsIdempotent(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "data")
	for round := 0; round < 2; round++ {
		var stdout, stderr bytes.Buffer
		if code := run(t.Context(), []string{"migrate", "--data-dir", dir}, &stdout, &stderr); code != 0 {
			t.Fatalf("round %d: code %d diagnostics %s", round, code, stderr.String())
		}
		var result map[string]string
		if err := json.Unmarshal(stdout.Bytes(), &result); err != nil || result["state"] != "migrated" || result["quick_check"] != "ok" {
			t.Fatalf("round %d: unexpected result %q %v", round, stdout.String(), err)
		}
	}
	db, err := sql.Open("sqlite", filepath.Join(dir, "firecontroller.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	// Spot-check domains created by different packages in the shared sequence.
	for _, table := range []string{"jobs", "review_scheduling", "tracking_items", "operator_variable_history"} {
		var n int
		if err = db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type='table' AND name=?`, table).Scan(&n); err != nil || n != 1 {
			t.Fatalf("table %s missing after migrate: %v", table, err)
		}
	}
}

func TestMigrateRejectsInvalidArguments(t *testing.T) {
	for _, args := range [][]string{{"migrate"}, {"migrate", "--data-dir", ""}, {"migrate", "--data-dir", t.TempDir(), "extra"}, {"migrate", "--data-dir", t.TempDir(), "--timeout", "0"}} {
		var stdout, stderr bytes.Buffer
		if code := run(t.Context(), args, &stdout, &stderr); code != 2 || stdout.Len() != 0 {
			t.Fatalf("%v: code %d stdout %q", args, code, stdout.String())
		}
	}
}

func TestMigrateValidateSourceCatchesStartupRefusal(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "data")
	migrate := func() (int, map[string]string) {
		var stdout, stderr bytes.Buffer
		code := run(t.Context(), []string{"migrate", "--data-dir", dir, "--domain-timeout", "30s", "--validate-source"}, &stdout, &stderr)
		var result map[string]string
		_ = json.Unmarshal(stdout.Bytes(), &result)
		return code, result
	}
	if code, result := migrate(); code != 0 || result["source_validation"] != "ok" {
		t.Fatalf("clean database: code %d result %v", code, result)
	}
	// A record the startup validator refuses (as on 4 Dec 2026) must stop the
	// rehearsal instead of passing it.
	db, err := sql.Open("sqlite", filepath.Join(dir, "firecontroller.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(`INSERT INTO metadata(key,value) VALUES('retention:last_pass','{"unknown_key":1}')`); err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if code, result := migrate(); code == 0 {
		t.Fatalf("refused source passed: %v", result)
	}
	// The rehearsal must leave no daemon boot, even when validation fails.
	var boots int
	if err := db.QueryRow(`SELECT count(*) FROM instance_boots`).Scan(&boots); err != nil || boots != 0 {
		t.Fatalf("migration recorded a boot: count %d error %v", boots, err)
	}

	args := []string{"--data-dir", dir, "--listen", "127.0.0.1:0",
		"--backup-destination", filepath.Join(t.TempDir(), "backups"), "--backup-interval", "24h", "--backup-keep", "2"}
	for attempt := 1; attempt <= 3; attempt++ {
		var stdout, stderr bytes.Buffer
		code := run(t.Context(), args, &stdout, &stderr)
		if code != 3 || !strings.Contains(stderr.String(), `"code":"backup_invalid"`) || stdout.Len() != 0 {
			t.Fatalf("attempt %d: code %d stdout %q diagnostics %q", attempt, code, stdout.String(), stderr.String())
		}
	}
	if err := db.QueryRow(`SELECT count(*) FROM instance_boots WHERE clean_shutdown=0`).Scan(&boots); err != nil || boots != 3 {
		t.Fatalf("failed startup records: count %d error %v", boots, err)
	}
	if _, err := db.Exec(`DELETE FROM metadata WHERE key='retention:last_pass'`); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	stdout := &output{ready: make(chan struct{})}
	var stderr bytes.Buffer
	done := make(chan int, 1)
	go func() { done <- run(ctx, args, stdout, &stderr) }()
	select {
	case <-stdout.ready:
	case code := <-done:
		t.Fatalf("recovery stopped before serving: code %d diagnostics %s", code, stderr.String())
	case <-time.After(10 * time.Second):
		t.Fatal("recovery did not start serving")
	}
	cancel()
	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("recovery shutdown: code %d diagnostics %s", code, stderr.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("recovered daemon did not shut down")
	}
	var severity, detail string
	err = db.QueryRow(`SELECT severity,detail FROM instance_health_issues WHERE kind='unclean_restart' AND state='open'`).Scan(&severity, &detail)
	if err != nil || severity != "critical" || !strings.Contains(detail, "managed backup startup validation") || !strings.Contains(detail, "3 unclean starts") {
		t.Fatalf("restart issue: severity %q detail %q error %v", severity, detail, err)
	}
	if err := db.QueryRow(`SELECT count(*) FROM instance_boots WHERE clean_shutdown=1`).Scan(&boots); err != nil || boots != 1 {
		t.Fatalf("orderly shutdown records: count %d error %v", boots, err)
	}
}
