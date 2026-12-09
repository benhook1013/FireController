package jobs

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/benhook1013/FireController/internal/core"
	"github.com/benhook1013/FireController/internal/inbox"
	"github.com/benhook1013/FireController/internal/server"
)

func TestJobContextHelperSQLiteLocksRemainRetryable(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "private")
	store, err := core.Open(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err = EnsureSchema(t.Context(), store); err != nil {
		t.Fatal(err)
	}
	if err = inbox.EnsureSchema(t.Context(), store); err != nil {
		t.Fatal(err)
	}
	token, err := os.ReadFile(filepath.Join(dir, "bootstrap-admin.token"))
	if err != nil {
		t.Fatal(err)
	}
	mux := server.New(store, server.WithRepositoryResolver(func(context.Context, string) (server.RepositoryIdentity, error) {
		return server.RepositoryIdentity{ID: 991, FullName: "synthetic/context"}, nil
	}))
	Register(mux, store)
	inbox.Register(mux, store)
	request := func(path string, body any) string {
		t.Helper()
		data, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest("POST", path, bytes.NewReader(data))
		r.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
		r.Header.Set("Idempotency-Key", core.NewID("fixture"))
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		if w.Code < 200 || w.Code > 299 {
			t.Fatalf("fixture setup status=%d", w.Code)
		}
		var receipt struct {
			ID string `json:"id"`
		}
		if err = json.Unmarshal(w.Body.Bytes(), &receipt); err != nil || receipt.ID == "" {
			t.Fatal("fixture identity unavailable")
		}
		return receipt.ID
	}
	project := request("/api/v1/projects", map[string]any{"name": "Context storage", "repository": "synthetic/context"})
	worker := request("/api/v1/projects/"+project+"/workers", map[string]any{"name": "Context reader"})
	job := request("/api/v1/projects/"+project+"/jobs", map[string]any{"title": "Retained context", "brief": "Literal selected job", "worker_id": worker})
	r := httptest.NewRequest("GET", "/", nil)
	r.SetPathValue("project_id", project)
	r.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
	r.Header.Set("X-FC-Worker", worker)
	scope, err := store.Scope(r, "read")
	if err != nil {
		t.Fatal(err)
	}
	// A temporary view routes just one helper table to an attached disposable
	// SQLite database. An actual exclusive file lock blocks that helper while
	// the selected job and authorization continue to read from the main DB.
	// No driver fake or production injection seam is needed.
	store.DB().SetMaxOpenConns(1)
	store.DB().SetMaxIdleConns(1)
	read := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest("GET", "/api/v1/projects/"+project+"/jobs/"+job+"/context", nil)
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
		req.Header.Set("X-FC-Instance", store.InstanceID())
		req.Header.Set("X-FC-Worker", worker)
		result := httptest.NewRecorder()
		mux.ServeHTTP(result, req)
		return result
	}
	for _, table := range []string{"job_checkpoints", "job_checklists", "worker_primary_jobs", "worker_pause_state"} {
		t.Run(table, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "helper.sqlite")
			if _, err := store.DB().Exec(`ATTACH DATABASE ? AS context_locked`, path); err != nil {
				t.Fatal(err)
			}
			defer store.DB().Exec(`DETACH DATABASE context_locked`)
			if _, err := store.DB().Exec("CREATE TABLE context_locked." + table + " AS SELECT * FROM main." + table); err != nil {
				t.Fatal(err)
			}
			if _, err := store.DB().Exec("CREATE TEMP VIEW " + table + " AS SELECT * FROM context_locked." + table); err != nil {
				t.Fatal(err)
			}
			defer store.DB().Exec("DROP VIEW temp." + table)
			if result := read(); result.Code != 200 {
				t.Fatalf("unlocked helper fixture status=%d", result.Code)
			}
			locker, err := sql.Open("sqlite", path)
			if err != nil {
				t.Fatal(err)
			}
			defer locker.Close()
			locker.SetMaxOpenConns(1)
			if _, err = locker.Exec("BEGIN EXCLUSIVE"); err != nil {
				t.Fatal(err)
			}
			defer locker.Exec("ROLLBACK")
			// Confirm this is a real driver busy code and that the selected job still
			// reads successfully before exercising the complete public context route.
			var n int
			err = store.DB().QueryRow("SELECT count(*) FROM " + table).Scan(&n)
			var coded interface{ Code() int }
			if !errors.As(err, &coded) || coded.Code()&255 != 5 {
				t.Fatalf("fixture did not produce SQLite busy: %T", err)
			}
			err = store.Read(t.Context(), scope, func(ctx context.Context, tx *sql.Tx) error { _, err := readJob(ctx, tx, project, job); return err })
			if err != nil {
				t.Fatal("helper lock blocked initial job/auth reads", err)
			}
			result := read()
			var failure struct {
				Error core.Error `json:"error"`
			}
			if err = json.Unmarshal(result.Body.Bytes(), &failure); err != nil {
				t.Fatal(err)
			}
			if result.Code != http.StatusServiceUnavailable || failure.Error.Code != "overloaded" {
				t.Fatalf("helper lock status=%d code=%s; wanted retryable overloaded", result.Code, failure.Error.Code)
			}
			if _, err = locker.Exec("ROLLBACK"); err != nil {
				t.Fatal(err)
			}
			if result = read(); result.Code != 200 {
				t.Fatalf("context did not recover after helper lock release: status=%d", result.Code)
			}
		})
	}
}

func TestAssignmentAttentionFitsRetainedOwnerEnvelope(t *testing.T) {
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "private")
	store, err := core.Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err = EnsureSchema(ctx, store); err != nil {
		t.Fatal(err)
	}
	if err = inbox.EnsureSchema(ctx, store); err != nil {
		t.Fatal(err)
	}
	token, err := os.ReadFile(filepath.Join(dir, "bootstrap-admin.token"))
	if err != nil {
		t.Fatal(err)
	}
	mux := server.New(store, server.WithRepositoryResolver(func(context.Context, string) (server.RepositoryIdentity, error) {
		return server.RepositoryIdentity{ID: 991, FullName: "synthetic/context"}, nil
	}))
	Register(mux, store)
	inbox.Register(mux, store)
	request := func(method, path, bearer, worker, key string, body any, want int) receipt {
		t.Helper()
		data, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest(method, path, bytes.NewReader(data))
		r.Header.Set("Authorization", "Bearer "+bearer)
		r.Header.Set("Idempotency-Key", key)
		if worker != "" {
			r.Header.Set("X-FC-Worker", worker)
		}
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("request %s %s: status=%d, want %d: %s", method, path, w.Code, want, w.Body.String())
		}
		var result receipt
		if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil || result.ID == "" {
			t.Fatalf("fixture receipt missing: %v", err)
		}
		return result
	}
	admin := strings.TrimSpace(string(token))
	project := request("POST", "/api/v1/projects", admin, "", "new-project", map[string]any{"name": "Handoff", "repository": "synthetic/context"}, 200).ID
	path := "/api/v1/projects/" + project
	dispatcher := request("POST", path+"/workers", admin, "", "new-dispatcher", map[string]any{"name": "Dispatcher"}, 200).ID
	receiver := request("POST", path+"/workers", admin, "", "new-owner", map[string]any{"name": "Receiver"}, 200).ID
	dispatcherBearer := core.NewID("fixture")
	digest := sha256.Sum256([]byte(dispatcherBearer))
	request("POST", path+"/credentials", admin, "", "grant-dispatcher", map[string]any{
		"token_sha256": hex.EncodeToString(digest[:]), "permissions": []string{"read", "write"},
	}, http.StatusOK)
	owner := strings.Repeat("a", 4045)
	db := store.DB()
	// Retained worker records intentionally keep opaque exact IDs. Use the
	// native job create/edit routes once that valid retained worker exists.
	if _, err := db.ExecContext(ctx, `INSERT INTO workers(project_id,id,name) VALUES(?,?,'Retained owner')`, project, owner); err != nil {
		t.Fatal(err)
	}
	original := request("POST", path+"/jobs", admin, "", "create-with-retained-owner", map[string]any{"title": "Handoff", "worker_id": owner}, 201)
	if ordinary := assignmentAttentionSender(dispatcher, "", receiver); ordinary != dispatcher {
		t.Fatalf("ordinary assignment changed representable sender: %q", ordinary)
	}
	edit := map[string]any{"expected_revision": original.Revision, "worker_id": receiver}
	first := request("PATCH", path+"/jobs/"+original.ID, dispatcherBearer, dispatcher, "bound-worker-handoff", edit, 200)
	if replay := request("PATCH", path+"/jobs/"+original.ID, dispatcherBearer, dispatcher, "bound-worker-handoff", edit, 200); replay != first || first.Revision != original.Revision+1 {
		t.Fatalf("handoff retry changed the durable receipt: %v, %v", first, replay)
	}
	authenticatedPrincipal := func(bearer, worker string) string {
		t.Helper()
		r := httptest.NewRequest(http.MethodGet, path+"/jobs/"+first.ID, nil)
		r.SetPathValue("project_id", project)
		r.Header.Set("Authorization", "Bearer "+bearer)
		if worker != "" {
			r.Header.Set("X-FC-Worker", worker)
		}
		scope, err := store.Scope(r, "write")
		if err != nil || scope.PrincipalID == "" || scope.WorkerID != worker {
			t.Fatalf("fixture did not resolve the expected authenticated scope: %v", err)
		}
		return scope.PrincipalID
	}
	creationPrincipal := authenticatedPrincipal(admin, "")
	handoffPrincipal := authenticatedPrincipal(dispatcherBearer, dispatcher)
	if creationPrincipal == handoffPrincipal {
		t.Fatal("fixture did not exercise two authenticated principals")
	}
	var prior, next, priorActor, nextActor string
	if err := db.QueryRowContext(ctx, `SELECT json_extract(p.state_json,'$.worker_id'),json_extract(n.state_json,'$.worker_id'),p.actor_id,n.actor_id
		FROM job_history p JOIN job_history n USING(project_id,job_id)
		WHERE p.project_id=? AND p.job_id=? AND p.revision=? AND n.revision=?`, project, first.ID, original.Revision, first.Revision).
		Scan(&prior, &next, &priorActor, &nextActor); err != nil || prior != owner || next != receiver || priorActor != creationPrincipal || nextActor != handoffPrincipal {
		t.Fatalf("handoff lost exact retained owner or actors: %v", err)
	}
	for kind, id := range map[string]string{"job.unassigned": owner, "job.assigned": receiver} {
		var count int
		if err := db.QueryRowContext(ctx, `SELECT count(*) FROM events WHERE project_id=? AND resource_id=? AND revision=?
			AND event_type=? AND length(CAST(payload_json AS BLOB))<=? AND json_extract(payload_json,'$.recipient_worker_id')=?
			AND json_type(payload_json,'$.sender_worker_id') IS NULL AND actor_id=?`,
			project, first.ID, first.Revision, kind, core.MaxEventPayloadBytes, id, nextActor).Scan(&count); err != nil || count != 1 {
			t.Fatalf("handoff failed exact bounded %s attribution: count=%d err=%v", kind, count, err)
		}
	}
	if err := inbox.ValidateSnapshot(ctx, db, inbox.WorkerCreationSchemaVersion); err != nil {
		t.Fatal("native handoff did not produce restorable replay history:", err)
	}
}
