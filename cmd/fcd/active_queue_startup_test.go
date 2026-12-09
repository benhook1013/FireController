package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/benhook1013/FireController/internal/backup"
	"github.com/benhook1013/FireController/internal/core"
	"github.com/benhook1013/FireController/internal/reviews"
)

func TestDaemonMigratesOnlyInstalledActiveQueueProjection(t *testing.T) {
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "source")
	occupied, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer occupied.Close()
	// All schema work must finish before attempting to bind.
	start := func(path, want string) {
		t.Helper()
		var stdout, stderr bytes.Buffer
		code := run(ctx, []string{"--data-dir", path, "--listen", occupied.Addr().String()}, &stdout, &stderr)
		var diagnostic struct{ Error struct{ Code string } }
		if err := json.Unmarshal(stderr.Bytes(), &diagnostic); err != nil || code != 3 || stdout.Len() != 0 || diagnostic.Error.Code != want {
			t.Fatalf("startup code %d, want diagnostic %s, got %s (%v)", code, want, stderr.String(), err)
		}
	}
	open := func(path string) *core.Store {
		t.Helper()
		store, err := core.Open(ctx, path)
		if err != nil {
			t.Fatal(err)
		}
		return store
	}
	stamp := func(store *core.Store, want string) {
		t.Helper()
		var current string
		err := store.DB().QueryRow("SELECT value FROM metadata WHERE key='schema:review_active_queue_projection'").Scan(&current)
		if want == "" && err != sql.ErrNoRows || want != "" && (err != nil || current != want) {
			t.Fatalf("wanted projection version %q, got %q (%v)", want, current, err)
		}
		if err := reviews.ValidateActiveQueueProjectionLayout(ctx, store.DB(), want != ""); err != nil {
			t.Fatal(err)
		}
	}

	start(dir, "listen_failed")
	start(dir, "listen_failed")
	store := open(dir)
	stamp(store, "")
	if err := backup.ValidateSource(ctx, dir); err != nil {
		t.Fatal("untouched source validation", err)
	}
	if err := reviews.EnsureActiveQueueProjectionSchema(ctx, store); err != nil {
		t.Fatal(err)
	}
	if _, err := store.DB().Exec(`DROP TABLE review_active_queue_node_gc;
 DROP TABLE review_active_queue_roots;
 DROP TABLE review_active_queue_nodes;
 DROP INDEX review_active_queue_snapshot_revision;
 ALTER TABLE review_active_queue_snapshots DROP COLUMN snapshot_revision;
 UPDATE metadata SET value='1' WHERE key='schema:review_active_queue_projection'`); err != nil {
		t.Fatal(err)
	}
	stamp(store, "1")
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	bundle, err := backup.CreateFromDirectory(ctx, dir, filepath.Join(t.TempDir(), "bundles"))
	if err != nil {
		t.Fatal("create genuine v1 backup", err)
	}
	if _, err := backup.Inspect(ctx, bundle.Path); err != nil {
		t.Fatal("inspect genuine v1 backup", err)
	}
	targetParent := filepath.Join(t.TempDir(), "private")
	if err := os.Mkdir(targetParent, 0700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(targetParent, "restored")
	restored, err := backup.Restore(ctx, bundle.Path, target)
	if err != nil {
		t.Fatal("restore genuine v1 backup", err)
	}
	tokenFile := filepath.Join(t.TempDir(), "admin.token")
	if err := os.WriteFile(tokenFile, []byte("startup-projection-activation-test-token-12345678\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := backup.Activate(ctx, target, backup.ActivationRequest{ExpectedInstanceID: restored.InstanceID, FencedPredecessorID: restored.SourceInstanceID, AdminTokenFile: tokenFile}); err != nil {
		t.Fatal("activate disposable restore", err)
	}
	for _, path := range []string{dir, target} {
		start(path, "listen_failed")
		start(path, "listen_failed")
		store := open(path)
		stamp(store, "3")
		if err := store.Close(); err != nil {
			t.Fatal(err)
		}
	}
}
