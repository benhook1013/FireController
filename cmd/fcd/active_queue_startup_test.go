package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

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
 UPDATE metadata SET value='2' WHERE key='schema:review_active_queue_projection'`); err != nil {
		t.Fatal(err)
	}
	stamp(store, "2")
	const project = "project-review-test"
	const queuePath = "/api/v1/projects/" + project + "/reviews/queue/active?limit=1"
	if _, err := store.DB().Exec(`INSERT INTO projects(id,name,github_repository_id,repository) VALUES('project-review-test','Review test',701,'owner/reviews'); INSERT INTO project_handles VALUES('project-review-test','project-review-test')`); err != nil {
		t.Fatal(err)
	}
	bootstrap, err := os.ReadFile(filepath.Join(dir, "bootstrap-admin.token"))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	initial := int64(0)
	raw, err := json.Marshal(reviews.ObservationRequest{
		ExpectedRevision: &initial, RepositoryID: 701, Source: "restore-test", ObservedAt: now,
		Queue: []reviews.PullInput{
			{Number: 5, Title: "Merged", State: "merged", HeadSHA: strings.Repeat("a", 40), BaseRef: "main", CIState: "success", Mergeability: "mergeable", Complete: true, MergedAt: now},
			{Number: 29, Title: "First", State: "open", HeadSHA: strings.Repeat("b", 40), BaseRef: "main", CIState: "success", Mergeability: "mergeable"},
			{Number: 17, Title: "Second", State: "open", HeadSHA: strings.Repeat("c", 40), BaseRef: "main", CIState: "success", Mergeability: "mergeable"},
		},
		Retired: []reviews.RetiredPull{},
	})
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	reviews.Register(mux, store)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/projects/"+project+"/reviews/observations", bytes.NewReader(raw))
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(bootstrap)))
	req.Header.Set("Idempotency-Key", "restore-pinned-observation")
	recorded := httptest.NewRecorder()
	mux.ServeHTTP(recorded, req)
	if recorded.Code != http.StatusCreated {
		t.Fatalf("record ordinary flat restore observation: %d %s", recorded.Code, recorded.Body)
	}
	var wantSnapshot string
	var wantRevision int64
	if err := store.DB().QueryRow("SELECT snapshot_id,revision FROM review_workspace WHERE project_id=?", project).Scan(&wantSnapshot, &wantRevision); err != nil {
		t.Fatal(err)
	}
	if _, err := store.DB().Exec(`DROP INDEX review_active_queue_snapshot_revision;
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
	if restored.State != "inactive" {
		t.Fatalf("expected inactive restore, got %q", restored.State)
	}
	tokenFile := filepath.Join(t.TempDir(), "admin.token")
	const testToken = "startup-projection-activation-test-token-12345678"
	if err := os.WriteFile(tokenFile, []byte(testToken+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	activation, err := backup.Activate(ctx, target, backup.ActivationRequest{ExpectedInstanceID: restored.InstanceID, FencedPredecessorID: restored.SourceInstanceID, AdminTokenFile: tokenFile})
	if err != nil || !activation.ProvidersHeld {
		t.Fatalf("activate disposable restore with providers held: %+v (%v)", activation, err)
	}

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	stdout, stderr := &output{ready: make(chan struct{})}, &output{ready: make(chan struct{})}
	done := make(chan int, 1)
	joined := false
	t.Cleanup(func() {
		cancel()
		if !joined {
			select {
			case <-done:
			case <-time.After(6 * time.Second):
				t.Error("restored daemon did not stop")
			}
		}
	})
	go func() { done <- run(runCtx, []string{"--data-dir", target, "--listen", "127.0.0.1:0"}, stdout, stderr) }()
	started := awaitDaemonListening(t, cancel, stdout, stderr, done, &joined)
	if started["event"] != "listening" || started["instance_id"] != restored.InstanceID {
		t.Fatalf("unexpected restored daemon identity: %+v", started)
	}
	client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	readPage := func(path string, number int64, position int, hasMore bool) reviews.ActiveQueueResponse {
		t.Helper()
		req, err := http.NewRequestWithContext(runCtx, http.MethodGet, "http://"+started["address"]+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+testToken)
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var page reviews.ActiveQueueResponse
		if err := json.NewDecoder(res.Body).Decode(&page); err != nil || res.StatusCode != http.StatusOK {
			t.Fatalf("read restored queue: %d (%v)", res.StatusCode, err)
		}
		if !page.Configured || page.ProjectID != project || page.SnapshotID != wantSnapshot || page.Revision != wantRevision || len(page.Items) != 1 || page.Items[0].Number != number || page.Items[0].Position != position || page.HasMore != hasMore || (page.Cursor != "") != hasMore {
			t.Fatalf("unexpected restored queue page: %+v", page)
		}
		return page
	}
	first := readPage(queuePath, 29, 1, true)
	readPage(queuePath+"&cursor="+url.QueryEscape(first.Cursor), 17, 2, false)
	cancel()
	select {
	case code := <-done:
		joined = true
		if code != 0 {
			t.Fatalf("restored daemon stopped with code %d: %s", code, stderr.String())
		}
	case <-time.After(6 * time.Second):
		t.Fatal("restored daemon did not stop")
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
