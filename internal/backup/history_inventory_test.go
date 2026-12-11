package backup

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/benhook1013/FireController/internal/core"
	"github.com/benhook1013/FireController/internal/reviews"
	"github.com/benhook1013/FireController/internal/server"
)

// Every current fixture uses the actual owning startup migration. Canonical-layout
// and roundtrip proof must not silently fall back to hand-installed future DDL.
func historyInventoryFixture(t *testing.T) (*core.Store, string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "source")
	store, err := core.Open(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	if err = reviews.EnsureSchema(t.Context(), store); err != nil {
		t.Fatal(err)
	}
	var version string
	if err = store.DB().QueryRow(`SELECT value FROM metadata WHERE key='schema:reviews'`).Scan(&version); err != nil || version != fmt.Sprint(reviews.ReviewTopologySchemaVersion) {
		t.Fatal("owning startup must install the current review schema", version, err)
	}
	return store, dir
}

func TestHistoryInventoryV6CanonicalEmptySchemaIsReadOnly(t *testing.T) {
	store, dir := historyInventoryFixture(t)
	before := backupRows(t, store.DB())
	versions, err := validateSchema(t.Context(), store.DB(), false)
	if err != nil || versions["reviews"] != reviews.ReviewTopologySchemaVersion {
		t.Fatal("canonical history schema refused", versions, err)
	}
	// The five/six-column groups are checked independently of exact DDL too.
	for _, table := range []string{"review_current_runs", "review_current_attempts", "review_attempt_memberships", "review_current_run_order"} {
		if err = validateForeignKeys(t.Context(), store.DB(), table); err != nil {
			t.Fatalf("canonical grouped FK refused %s: %v", table, err)
		}
	}
	bundle, err := Create(t.Context(), store, dir, filepath.Join(t.TempDir(), "bundles"))
	if err != nil {
		t.Fatal(err)
	}
	immutable := restoreTree(t, bundle.Path)
	if _, err = Inspect(t.Context(), bundle.Path); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before, backupRows(t, store.DB())) || !reflect.DeepEqual(immutable, restoreTree(t, bundle.Path)) {
		t.Fatal("inspection or schema validation changed canonical state")
	}
}

func historyTableDefinition(t *testing.T, name string) string {
	t.Helper()
	definitions := append(reviews.HistorySchemaSQL(), reviews.CurrentRunOrderSchemaSQL()...)
	for _, statement := range definitions {
		if strings.HasPrefix(statement, "CREATE TABLE "+name+" (") {
			return statement
		}
	}
	t.Fatal("missing canonical test table", name)
	return ""
}

func TestHistoryInventoryV6RehashedSchemaViewsAndIndexesRefused(t *testing.T) {
	tests := []struct{ name, sql string }{
		{"unknown-view", `CREATE VIEW private_dump AS SELECT * FROM credentials`},
		{"missing-view", `DROP VIEW review_findings`},
		{"changed-view", `DROP VIEW review_findings; CREATE VIEW review_findings AS SELECT 1 AS detail`},
		{"oversized-view", `DROP VIEW review_findings; CREATE VIEW review_findings AS SELECT 1 AS detail /*` + strings.Repeat("x", 16384) + `*/`},
		{"writable-view", `CREATE TRIGGER writable_history INSTEAD OF INSERT ON review_pulls BEGIN SELECT 1; END`},
		{"unknown-trigger", `CREATE TRIGGER unknown_history BEFORE INSERT ON review_current_pulls BEGIN SELECT 1; END`},
		{"missing-open-index", `DROP INDEX review_run_memberships_open`},
		{"changed-open-index", `DROP INDEX review_run_memberships_open; CREATE UNIQUE INDEX review_run_memberships_open ON review_run_memberships(project_id,id)`},
		{"unknown-index", `CREATE INDEX unknown_history_index ON review_current_runs(project_id,id)`},
		{"extra-column", `ALTER TABLE review_run_versions ADD COLUMN ignored TEXT`},
		{"missing-table", `DROP TABLE review_current_attempts`},
		{"missing-run-order-table", `DROP TABLE review_current_run_order`},
		{"missing-finding-text-table", `DROP TABLE review_finding_texts`},
		{"missing-run-order-index", `DROP INDEX review_current_run_order_eligible`},
		{"wrong-run-order-index", `DROP INDEX review_current_run_order_eligible; CREATE INDEX review_current_run_order_eligible ON review_current_run_order(project_id,pull_number,channel,run_order ASC) WHERE outcome='completed' AND finalized=1`},
		{"wrong-run-order-predicate", `DROP INDEX review_current_run_order_eligible; CREATE INDEX review_current_run_order_eligible ON review_current_run_order(project_id,pull_number,channel,run_order DESC) WHERE outcome='completed'`},
		{"wrong-version", `UPDATE metadata SET value='3' WHERE key='schema:reviews'`},
		{"prior-version-stamp-with-widened-shape", `DROP TABLE review_topology_claims; DROP TABLE review_size_completions; UPDATE metadata SET value='14' WHERE key='schema:reviews'`},
		{"future-version", fmt.Sprintf(`UPDATE metadata SET value='%d' WHERE key='schema:reviews'`, reviews.ReviewTopologySchemaVersion+1)},
	}
	for _, test := range []struct{ name, table, old, new string }{
		{"missing-order-check", "review_current_pulls", "CHECK (position >= 0)", "CHECK (position >= -1)"},
		{"changed-order-unique", "review_current_pulls", "UNIQUE (project_id,position)", "UNIQUE (project_id,number,position)"},
		{"changed-primary-key", "review_current_retired", "PRIMARY KEY (project_id,number)", "PRIMARY KEY (project_id,number,start_revision)"},
		{"changed-six-column-fk", "review_current_attempts", "ON UPDATE NO ACTION", "ON UPDATE CASCADE"},
		{"changed-default", "review_finding_versions", "DEFAULT 'null'", "DEFAULT '{}'"},
		{"changed-run-order-check", "review_current_run_order", "CHECK(finalized IN(0,1))", "CHECK(finalized IN(0,1,2))"},
		{"changed-run-order-cascade", "review_current_run_order", "ON DELETE CASCADE", "ON DELETE NO ACTION"},
		{"changed-text-key", "review_finding_texts", "PRIMARY KEY (project_id,run_id,source_finding_id,text_revision)", "PRIMARY KEY (project_id,run_id,source_finding_id)"},
		{"changed-text-revision-check", "review_finding_versions", "text_revision <= run_version_revision", "text_revision >= 1"},
	} {
		definition := historyTableDefinition(t, test.table)
		changed := strings.Replace(definition, test.old, test.new, 1)
		if changed == definition {
			t.Fatal("unchanged malformed fixture", test.name)
		}
		tests = append(tests, struct{ name, sql string }{test.name, `PRAGMA foreign_keys=OFF; DROP TABLE ` + test.table + `; ` + changed})
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			store, dir := historyInventoryFixture(t)
			bundle, err := Create(t.Context(), store, dir, filepath.Join(t.TempDir(), "bundles"))
			if err != nil {
				t.Fatal(err)
			}
			mutateBundleSQL(t, bundle.Path, test.sql)
			immutable := restoreTree(t, bundle.Path)
			_, err = Inspect(t.Context(), bundle.Path)
			backupCode(t, err, "backup_invalid")
			destination := filepath.Join(t.TempDir(), "must-not-create")
			_, err = Restore(t.Context(), bundle.Path, destination)
			backupCode(t, err, "backup_invalid")
			if _, err = os.Lstat(destination); !os.IsNotExist(err) {
				t.Fatal("invalid v6 schema reached restore writes")
			}
			if !reflect.DeepEqual(immutable, restoreTree(t, bundle.Path)) {
				t.Fatal("rejection modified retained bundle")
			}
		})
	}
}

func TestHistoryInventoryLegacyVersionsRejectViews(t *testing.T) {
	for _, version := range []int{1, 2, 3} {
		t.Run(fmt.Sprint(version), func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "source")
			store, err := core.Open(t.Context(), dir)
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			if err = installLegacyReviewInventorySchema(t.Context(), store, version); err != nil {
				t.Fatal(err)
			}
			bundle, err := Create(t.Context(), store, dir, filepath.Join(t.TempDir(), "bundles"))
			if err != nil {
				t.Fatal(err)
			}
			mutateBundleSQL(t, bundle.Path, `CREATE VIEW extra_legacy_view AS SELECT 1`)
			_, err = Inspect(t.Context(), bundle.Path)
			backupCode(t, err, "backup_invalid")
			if version >= 2 {
				bundle, err = Create(t.Context(), store, dir, filepath.Join(t.TempDir(), "bundles"))
				if err != nil {
					t.Fatal(err)
				}
				mutateBundleSQL(t, bundle.Path, `DROP TRIGGER review_runs_snapshot_revision_insert; CREATE TRIGGER review_runs_snapshot_revision_insert BEFORE INSERT ON review_runs BEGIN SELECT 1; END`)
				_, err = Inspect(t.Context(), bundle.Path)
				backupCode(t, err, "backup_invalid")
			}
		})
	}
}

func historyInventorySeedPull(t *testing.T, store *core.Store) {
	t.Helper()
	if _, err := store.DB().Exec(`INSERT INTO projects VALUES('history-private','Private sentinel',701,'owner/history');
 INSERT INTO project_handles(project_id,handle) VALUES('history-private','private-sentinel');
 INSERT INTO review_snapshots VALUES('history-private','review_snapshot_11111111111111111111111111111111',1,701,'synthetic-import','','','');
 INSERT INTO review_workspace VALUES('history-private',1,'review_snapshot_11111111111111111111111111111111');
 INSERT INTO review_pull_versions(project_id,number,version_revision,title,state,head_sha,base_ref,base_sha,ci_state,mergeability,complete,run_count,attempt_count,recent_runs_json,latest_attempts_json,metadata_json) VALUES('history-private',7,1,'Retained merged PR','merged','','main','','success','mergeable',1,0,0,'[]','[]','{}');
 INSERT INTO review_pull_memberships VALUES('history-private',7,1,NULL,1,0);
 INSERT INTO review_current_pulls VALUES('history-private',7,1,0);
 INSERT INTO review_size_completions VALUES('history-private',7,1,NULL,0);
 INSERT INTO review_current_totals(project_id,pull_number,run_count,attempt_count,incomplete_run_count) VALUES('history-private',7,0,0,0)`); err != nil {
		t.Fatal(err)
	}
}

func TestHistoryInventoryV6RehashedReferenceGraphRefused(t *testing.T) {
	for _, test := range []struct{ name, sql string }{
		{"missing-current", `DELETE FROM review_current_totals; DELETE FROM review_current_pulls`},
		{"missing-workspace", `DELETE FROM review_workspace`},
		{"wrong-workspace-revision", `UPDATE review_workspace SET revision=2`},
		{"uncommitted-future-snapshot", `INSERT INTO review_snapshots VALUES('history-private','review_snapshot_22222222222222222222222222222222',2,701,'synthetic-import','','','')`},
	} {
		t.Run(test.name, func(t *testing.T) {
			store, dir := historyInventoryFixture(t)
			historyInventorySeedPull(t, store)
			bundle, err := Create(t.Context(), store, dir, filepath.Join(t.TempDir(), "bundles"))
			if err != nil {
				t.Fatal(err)
			}
			mutateBundleSQL(t, bundle.Path, test.sql)
			before := restoreTree(t, bundle.Path)
			_, err = Inspect(t.Context(), bundle.Path)
			backupCode(t, err, "backup_invalid")
			if !reflect.DeepEqual(before, restoreTree(t, bundle.Path)) {
				t.Fatal("reference validation wrote bundle")
			}
		})
	}
}

func TestHistoryInventoryV6InstalledSchemaCreateInspectRestore(t *testing.T) {
	store, dir := historyInventoryFixture(t)
	// Source initialization uses the actual owner migration, then real bundle IO.
	historyInventorySeedPull(t, store)
	original := backupRows(t, store.DB())
	var signing string
	var sourceCredentials int
	if err := store.DB().QueryRow(`SELECT value,(SELECT count(*) FROM credentials) FROM metadata WHERE key='signing_key'`).Scan(&signing, &sourceCredentials); err != nil || sourceCredentials < 1 {
		t.Fatal("source identity/access fixture unavailable", err)
	}
	bundle, err := Create(t.Context(), store, dir, filepath.Join(t.TempDir(), "bundles"))
	if err != nil {
		t.Fatal(err)
	}
	immutable := restoreTree(t, bundle.Path)
	if _, err = Inspect(t.Context(), bundle.Path); err != nil {
		t.Fatal(err)
	}
	destination := filepath.Join(t.TempDir(), "inactive")
	restored, err := Restore(t.Context(), bundle.Path, destination)
	if err != nil || restored.State != "inactive" || restored.SourceInstanceID != store.InstanceID() || restored.InstanceID == store.InstanceID() {
		t.Fatal(restored, err)
	}
	db, err := openSnapshot(t.Context(), filepath.Join(destination, "firecontroller.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	retained := backupRows(t, db)
	var instance, nextSigning, state string
	var activeCredentials, retainedCredentials int
	if err := db.QueryRow(`SELECT (SELECT value FROM metadata WHERE key='instance_id'),(SELECT value FROM metadata WHERE key='signing_key'),(SELECT value FROM metadata WHERE key='restore:state'),(SELECT count(*) FROM credentials WHERE revoked!=1),(SELECT count(*) FROM credentials)`).Scan(&instance, &nextSigning, &state, &activeCredentials, &retainedCredentials); err != nil || instance != restored.InstanceID || nextSigning == signing || nextSigning == "" || state != "inactive" || activeCredentials != 0 || retainedCredentials != sourceCredentials {
		t.Fatal("inactive restore identity/access/provider hold changed", err)
	}
	for _, table := range []string{"projects", "review_snapshots", "review_workspace", "review_pull_versions", "review_pull_memberships", "review_current_pulls"} {
		got := retained[table]
		if got != original[table] {
			t.Fatalf("restoration changed %s", table)
		}
	}
	if !reflect.DeepEqual(immutable, restoreTree(t, bundle.Path)) {
		t.Fatal("roundtrip changed source bundle")
	}
}

// This exercises the actual owner APIs and transactional projection helpers.
// A synthetic PublishNative call proves projection preservation, not captured
// execution credit; the raw journal/capture roundtrip has separate fixtures.
func historyInventoryAPIFixture(t *testing.T) *restoreFixture {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "source")
	store, err := core.Open(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	if err = reviews.EnsureSchema(t.Context(), store); err != nil {
		t.Fatal(err)
	}
	tokenBody, err := os.ReadFile(filepath.Join(dir, "bootstrap-admin.token"))
	if err != nil {
		t.Fatal(err)
	}
	f := &restoreFixture{dir: dir, store: store, token: strings.TrimSpace(string(tokenBody))}
	f.handler = server.New(store, server.WithRepositoryResolver(func(context.Context, string) (server.RepositoryIdentity, error) {
		return server.RepositoryIdentity{ID: 991, FullName: "synthetic/history"}, nil
	}))
	reviews.Register(f.handler.(*http.ServeMux), store)
	f.project = f.request(t, http.MethodPost, "/api/v1/projects", map[string]any{"name": "Private historical fixture", "repository": "synthetic/history"})["id"].(string)
	if err = store.DB().QueryRow(`SELECT principal_id FROM credentials WHERE is_admin=1`).Scan(&f.principal); err != nil {
		t.Fatal(err)
	}
	return f
}

func TestHistoryInventoryV6MixedHistoryReadsAndAdjudicationSurviveRestore(t *testing.T) {
	f := historyInventoryAPIFixture(t)
	prefix := "/api/v1/projects/" + f.project + "/reviews"
	read := func(handler http.Handler, store *core.Store, token, route string, status int) []byte {
		t.Helper()
		r := httptest.NewRequest(http.MethodGet, prefix+route, nil)
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("X-FC-Instance", store.InstanceID())
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("read %s: status %d, want%d: %s", route, w.Code, status, w.Body.String())
		}
		return bytes.Clone(w.Body.Bytes())
	}
	decode := func(raw []byte, to any) {
		t.Helper()
		if err := json.Unmarshal(raw, to); err != nil {
			t.Fatal(err)
		}
	}
	duration := int64(60)
	finding := reviews.Finding{SourceFindingID: "shared-finding", Title: "Retained literal <finding>", Detail: "IMPORTED_PRIVATE_TEXT", Severity: "high", Disposition: "accepted", DecisionReason: "Retained import decision", Actor: "Import author", DecidedAt: "2026-01-01T00:02:00Z", FixSHA: strings.Repeat("d", 40), ProofNote: "Imported exact fix", ResolvedAt: "2026-01-01T00:03:00Z"}
	imported := reviews.RunInput{SourceRunID: "shared-source-run", Channel: "manual", HeadSHA: strings.Repeat("a", 40), Reviewer: "Historical reviewer", Scope: "Exact imported comparison", Outcome: "completed", Attributable: true, Complete: true, StartedAt: "2026-01-01T00:00:00Z", FinishedAt: "2026-01-01T00:01:00Z", Found: 1, Accepted: 1, Finalized: true, CoverageLimits: []string{"Historical coverage remains imported"}, Findings: []reviews.Finding{finding}}
	pull := reviews.PullInput{Number: 11, Title: "Merged history remains visible", State: "merged", HeadSHA: strings.Repeat("a", 40), BaseRef: "main", BaseSHA: strings.Repeat("b", 40), CIState: "success", Mergeability: "mergeable", Complete: true, Runs: []reviews.RunInput{imported}, Attempts: []reviews.Attempt{{SourceAttemptID: "shared-attempt", Channel: "manual", HeadSHA: strings.Repeat("a", 40), State: "completed", StartedAt: imported.StartedAt, FinishedAt: imported.FinishedAt, DurationSeconds: &duration, SourceRunID: imported.SourceRunID}}}
	other := pull
	other.Number = 12
	other.Title = "Other retained PR"
	other.Runs = nil
	other.Attempts = nil
	var revision int64
	if err := f.store.DB().QueryRow(`SELECT COALESCE((SELECT revision FROM review_workspace WHERE project_id=?),0)`, f.project).Scan(&revision); err != nil {
		t.Fatal(err)
	}
	observed := f.request(t, http.MethodPost, prefix+"/observations", reviews.ObservationRequest{ExpectedRevision: &revision, RepositoryID: 991, Source: "historical-producer", ObservedAt: time.Now().UTC().Format(time.RFC3339Nano), Queue: []reviews.PullInput{pull, other}, Retired: []reviews.RetiredPull{}})
	importedSnapshot := observed["id"].(string)
	var queue reviews.QueueResponse
	decode(read(f.handler, f.store, f.token, "/queue?limit=1", 200), &queue)
	if queue.SnapshotID != importedSnapshot || !queue.HasMore || queue.Cursor == "" {
		t.Fatal("missing genuine pinned queue cursor")
	}
	queueContinuation := "/queue?limit=1&cursor=" + url.QueryEscape(queue.Cursor)
	pinnedQueueNext := read(f.handler, f.store, f.token, queueContinuation, 200)
	var importedRuns reviews.RunsResponse
	decode(read(f.handler, f.store, f.token, "/pulls/11/runs?snapshot="+importedSnapshot, 200), &importedRuns)
	importedDetailRoute := "/runs/" + importedRuns.Items[0].ID + "?snapshot=" + importedSnapshot
	importedDetail := read(f.handler, f.store, f.token, importedDetailRoute, 200)
	// Matching external IDs in distinct producers must remain distinct identities.
	native := imported
	native.Channel = "cli"
	native.Reviewer = "Synthetic native projection"
	native.Finalized = false
	native.Accepted = 0
	native.CoverageLimits = []string{"Projection fixture; no capture authority claim"}
	native.Findings = []reviews.Finding{{SourceFindingID: "shared-finding", Title: "Native literal finding", Detail: "NATIVE_IMMUTABLE_TEXT", Severity: "high", Disposition: "unadjudicated"}}
	metadata := pull
	metadata.Runs = nil
	metadata.Attempts = nil
	attempt := reviews.Attempt{SourceAttemptID: "shared-attempt", Channel: "cli", HeadSHA: native.HeadSHA, State: "completed", StartedAt: native.StartedAt, FinishedAt: native.FinishedAt, DurationSeconds: &duration, SourceRunID: native.SourceRunID}
	scope := core.Scope{ProjectID: f.project, PrincipalID: f.principal, WorkerID: f.worker}
	var beforeDecision reviews.Receipt
	err := f.store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
		var err error
		beforeDecision, err = reviews.PublishNative(ctx, tx, scope, reviews.NativePublication{Pull: metadata, Run: &native, Attempt: &attempt})
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	var nativeRuns reviews.RunsResponse
	decode(read(f.handler, f.store, f.token, "/pulls/11/runs", 200), &nativeRuns)
	if len(nativeRuns.Items) != 2 || nativeRuns.Items[0].Source != "native-executor" || nativeRuns.Items[1].Source != "historical-producer" || nativeRuns.Items[0].ID == nativeRuns.Items[1].ID {
		t.Fatal("mixed producer identity lost", nativeRuns)
	}
	nativeID := nativeRuns.Items[0].ID
	oldNativeRoute := "/runs/" + nativeID + "?snapshot=" + beforeDecision.ID
	oldNative := read(f.handler, f.store, f.token, oldNativeRoute, 200)
	var afterDecision reviews.Receipt
	note := "Verified hosted configuration update, no code commit."
	operational := &reviews.OperationalProof{Digest: fmt.Sprintf("%x", sha256.Sum256([]byte(note))), Note: note, ActorID: f.principal, RecordedAt: "2026-01-01T00:06:00Z"}
	err = f.store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
		var changed bool
		var err error
		afterDecision, changed, err = reviews.UpdateNativeAdjudication(ctx, tx, scope, reviews.NativeAdjudication{SourceRunID: native.SourceRunID, Finalized: true, FrozenCounts: &reviews.NativeCounts{Found: 1, Accepted: 1}, Findings: []reviews.NativeFindingUpdate{{SourceFindingID: "shared-finding", Disposition: "accepted", DecisionReason: "Native final decision", Actor: "Native adjudicator", DecidedAt: "2026-01-01T00:05:00Z", OperationalProof: operational}}})
		if err == nil && !changed {
			t.Fatal("native adjudication did not append a version")
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if afterDecision.Revision != beforeDecision.Revision+1 {
		t.Fatal("adjudication did not advance once")
	}
	if !bytes.Equal(pinnedQueueNext, read(f.handler, f.store, f.token, queueContinuation, 200)) || !bytes.Equal(importedDetail, read(f.handler, f.store, f.token, importedDetailRoute, 200)) || !bytes.Equal(oldNative, read(f.handler, f.store, f.token, oldNativeRoute, 200)) {
		t.Fatal("later publication changed pinned historical response")
	}
	routes := []string{"/queue", "/pulls/11", "/pulls/11?snapshot=" + importedSnapshot, "/pulls/11/runs?snapshot=" + beforeDecision.ID, "/pulls/11/attempts?snapshot=" + beforeDecision.ID, importedDetailRoute, oldNativeRoute, "/runs/" + nativeID, "/pulls/11/attempts?limit=1"}
	responses := make(map[string][]byte, len(routes))
	for _, route := range routes {
		responses[route] = read(f.handler, f.store, f.token, route, 200)
	}
	var latest reviews.RunDetailResponse
	decode(responses["/runs/"+nativeID], &latest)
	if !latest.Run.Finalized || latest.Run.Fixed != 1 || latest.Findings[0].Detail != "NATIVE_IMMUTABLE_TEXT" || latest.Findings[0].FixSHA != "" || !reflect.DeepEqual(latest.Findings[0].OperationalProof, operational) {
		t.Fatal("adjudicated proof missing")
	}
	var indexedRuns, eligibleRuns int
	if err = f.store.DB().QueryRow(`SELECT count(*),sum(CASE WHEN channel='cli' AND outcome='completed' AND finalized=1 THEN 1 ELSE 0 END) FROM review_current_run_order WHERE project_id=?`, f.project).Scan(&indexedRuns, &eligibleRuns); err != nil || indexedRuns != 2 || eligibleRuns != 1 {
		t.Fatal("mixed source/current adjudication cache was not retained", indexedRuns, eligibleRuns, err)
	}
	original := backupRows(t, f.store.DB())
	bundle := restoreBundle(t, f)
	immutable := restoreTree(t, bundle.Path)
	if _, err = Inspect(t.Context(), bundle.Path); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(original, backupRows(t, f.store.DB())) {
		t.Fatal("backup/inspection changed live source")
	}
	destination := filepath.Join(t.TempDir(), "inactive")
	restored, err := Restore(t.Context(), bundle.Path, destination)
	if err != nil || restored.State != "inactive" {
		t.Fatal(restored, err)
	}
	db, err := openSnapshot(t.Context(), filepath.Join(destination, "firecontroller.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	retained := backupRows(t, db)
	db.Close()
	for table, before := range original {
		if table != "metadata" && table != "credentials" && retained[table] != before {
			t.Fatalf("inactive restore changed retained table %s", table)
		}
	}
	// Fresh explicit coordination activation rotates access; it must not reactivate
	// predecessor cursors or create execution authority from projection labels.
	token := "synthetic-history-activation-token-1234567890"
	tokenFile := filepath.Join(t.TempDir(), "fresh-admin.token")
	if err = os.WriteFile(tokenFile, []byte(token+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = Activate(t.Context(), destination, ActivationRequest{ExpectedInstanceID: restored.InstanceID, FencedPredecessorID: restored.SourceInstanceID, AdminTokenFile: tokenFile}); err != nil {
		t.Fatal(err)
	}
	reopened := activationOpen(t, destination)
	mux := http.NewServeMux()
	reviews.Register(mux, reopened)
	read(mux, reopened, token, queueContinuation, 400)
	normalize := func(raw []byte) string {
		t.Helper()
		var value map[string]any
		decode(raw, &value)
		delete(value, "cursor")
		body, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		return string(body)
	}
	for _, route := range routes {
		if normalize(responses[route]) != normalize(read(mux, reopened, token, route, 200)) {
			t.Fatalf("restored response changed %s", route)
		}
	}
	var page reviews.AttemptsResponse
	decode(read(mux, reopened, token, "/pulls/11/attempts?limit=1&snapshot="+beforeDecision.ID, 200), &page)
	if !page.HasMore || page.Cursor == "" || page.Items[0].Source != "native-executor" {
		t.Fatal("restored archive first page lost source or continuation")
	}
	var page2 reviews.AttemptsResponse
	decode(read(mux, reopened, token, "/pulls/11/attempts?limit=1&cursor="+url.QueryEscape(page.Cursor), 200), &page2)
	if page2.SnapshotID != beforeDecision.ID || len(page2.Items) != 1 || page2.Items[0].Source != "historical-producer" || page2.HasMore {
		t.Fatal("restored archive continuation lost original producer")
	}
	if !reflect.DeepEqual(immutable, restoreTree(t, bundle.Path)) {
		t.Fatal("restore/activation modified original bundle")
	}
}

func TestHistoryInventoryV6RehashedOwningPullVisibilityDamageRefused(t *testing.T) {
	for _, kind := range []string{"run", "attempt"} {
		for _, damage := range []string{"missing-parent", "historical-parent-gap"} {
			t.Run(kind+"/"+damage, func(t *testing.T) {
				f := historyInventoryAPIFixture(t)
				pull := reviews.PullInput{Number: 7, Title: "Owning PR", State: "merged", HeadSHA: strings.Repeat("a", 40), BaseRef: "main", BaseSHA: strings.Repeat("b", 40), CIState: "success", Mergeability: "mergeable", Complete: true}
				if kind == "run" {
					pull.Runs = []reviews.RunInput{{SourceRunID: "owning-parent-run", Channel: "cli", HeadSHA: pull.HeadSHA, Reviewer: "Synthetic retained reviewer", Scope: "Exact source", Outcome: "completed", Attributable: true, Complete: true, Finalized: true, StartedAt: "2026-01-01T00:00:00Z", FinishedAt: "2026-01-01T00:01:00Z", CoverageLimits: []string{}, Findings: []reviews.Finding{}}}
				} else {
					pull.Attempts = []reviews.Attempt{{SourceAttemptID: "owning-parent-attempt", Channel: "cli", HeadSHA: pull.HeadSHA, State: "prepared", StartedAt: "2026-01-01T00:00:00Z"}}
				}
				// Change only the PR body three times: the retained child remains visible
				// across all three contiguous parent versions. This valid source must back up.
				for revision := int64(0); revision < 3; revision++ {
					pull.Title = fmt.Sprintf("Owning PR body%d", revision)
					f.request(t, http.MethodPost, "/api/v1/projects/"+f.project+"/reviews/observations", reviews.ObservationRequest{ExpectedRevision: &revision, RepositoryID: 991, Source: "parent-visibility-source", ObservedAt: time.Now().UTC().Format(time.RFC3339Nano), Queue: []reviews.PullInput{pull}, Retired: []reviews.RetiredPull{}})
				}
				beforeSource := backupRows(t, f.store.DB())
				bundle := restoreBundle(t, f)
				if _, err := Inspect(t.Context(), bundle.Path); err != nil {
					t.Fatal("contiguous changed parent rejected", err)
				}
				if damage == "missing-parent" {
					mutateBundleSQL(t, bundle.Path, `DELETE FROM review_current_totals; DELETE FROM review_current_pulls; DELETE FROM review_pull_memberships`)
				} else {
					mutateBundleSQL(t, bundle.Path, `DELETE FROM review_pull_memberships WHERE start_revision=2`)
				}
				// Resealing repairs all file/manifest hashes. Exact physical layout and all
				// SQLite FKs must remain valid, isolating the cross-family visibility fault.
				db, err := openSnapshot(t.Context(), filepath.Join(bundle.Path, "firecontroller.sqlite"))
				if err != nil {
					t.Fatal(err)
				}
				if _, err = validateSchema(t.Context(), db, false); err != nil {
					db.Close()
					t.Fatal("damage must preserve canonical physical schema", err)
				}
				rows, err := db.QueryContext(t.Context(), `PRAGMA foreign_key_check`)
				if err != nil {
					db.Close()
					t.Fatal(err)
				}
				if rows.Next() {
					rows.Close()
					db.Close()
					t.Fatal("damage must preserve ordinary foreign keys")
				}
				if err = rows.Err(); err != nil {
					rows.Close()
					db.Close()
					t.Fatal(err)
				}
				rows.Close()
				db.Close()
				immutable := restoreTree(t, bundle.Path)
				_, err = Inspect(t.Context(), bundle.Path)
				backupCode(t, err, "backup_invalid")
				destination := filepath.Join(t.TempDir(), "must-not-create")
				_, err = Restore(t.Context(), bundle.Path, destination)
				backupCode(t, err, "backup_invalid")
				if _, err = os.Lstat(destination); !os.IsNotExist(err) {
					t.Fatal("invalid ownership graph reached restore writes")
				}
				if !reflect.DeepEqual(immutable, restoreTree(t, bundle.Path)) {
					t.Fatal("rejected inspection/restore modified damaged bundle")
				}
				if !reflect.DeepEqual(beforeSource, backupRows(t, f.store.DB())) {
					t.Fatal("negative proof modified valid source")
				}
			})
		}
	}
}

// Reconstruct only the truthful older derived schema in an exclusively owned
// fixture; no retained source/history bytes or IDs are rewritten or migrated by
// backup creation, inspection or inactive restore.
func TestHistoryInventoryV4ThroughV9RemainSupportedWithoutFutureMetadata(t *testing.T) {
	for _, version := range []int{4, 5, 6, 7, 8, 9} {
		t.Run(fmt.Sprint(version), func(t *testing.T) {
			f := historyInventoryRunOrderFixture(t)
			reconstructReviewVersionElevenForFixture(t, f.store)

			// Current startup installs an empty Hosted identity domain, which
			// did not exist at these predecessor versions. Remove only the
			// empty optional layout; a retained identity is never discarded.
			ctx := t.Context()
			if err := f.store.BackgroundWrite(ctx, func(ctx context.Context, tx *sql.Tx) error {
				var identities int
				if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM review_external_hosted_identities`).Scan(&identities); err != nil {
					return err
				}
				if identities != 0 {
					return fmt.Errorf("predecessor fixture unexpectedly has %d Hosted identities", identities)
				}
				if _, err := tx.ExecContext(ctx, `DROP TABLE review_external_hosted_identities`); err != nil {
					return err
				}
				_, err := tx.ExecContext(ctx, `DELETE FROM metadata WHERE key=?`, "schema:"+reviews.ExternalHostedIdentityDomain)
				return err
			}); err != nil {
				t.Fatal(err)
			}

			if _, err := f.store.DB().Exec(`DROP INDEX review_run_versions_external_source; DROP TABLE review_hosted_discovery_state`); err != nil {
				t.Fatal(err)
			}
			if version < 9 {
				removeChannelRunCountsForLegacyFixture(t, f.store)
			} else {
				// Schema nine counted every retained outcome, including this
				// fixture's unfinished Hosted round. Reconstruct its original
				// aggregate rather than retaining schema twelve's completed count.
				if _, err := f.store.DB().Exec(`UPDATE review_current_totals AS t SET (hosted_run_count,cli_run_count,subagent_run_count,manual_run_count)=(
 SELECT coalesce(sum(v.channel='hosted'),0),coalesce(sum(v.channel='cli'),0),coalesce(sum(v.channel='subagent'),0),coalesce(sum(v.channel='manual'),0)
 FROM review_current_runs r
 CROSS JOIN review_run_memberships m ON m.project_id=r.project_id AND m.id=r.id AND m.start_revision=r.start_revision AND m.pull_number=r.pull_number AND m.run_order=r.run_order
 CROSS JOIN review_run_versions v ON v.project_id=m.project_id AND v.id=m.id AND v.version_revision=m.version_revision AND v.pull_number=m.pull_number
 WHERE r.project_id=t.project_id AND r.pull_number=t.pull_number)`); err != nil {
					t.Fatal(err)
				}
			}
			if version < 6 {
				if _, err := f.store.DB().Exec(`DROP TABLE review_current_run_order`); err != nil {
					t.Fatal(err)
				}
			}
			if version == 4 {
				if _, err := f.store.DB().Exec(`DROP TABLE review_current_attempt_order; DROP TABLE review_current_totals`); err != nil {
					t.Fatal(err)
				}
			}
			var changes []string
			if version < 8 {
				changes = append(changes, `DROP VIEW review_attempts`, `ALTER TABLE review_attempt_versions DROP COLUMN reason`, reviews.HistoryReadViewSQLV7()["review_attempts"])
			}
			if version < 7 {
				changes = append(changes, `DROP VIEW review_pulls`, `ALTER TABLE review_pull_versions DROP COLUMN metadata_json`, reviews.HistoryReadViewSQLV6()["review_pulls"])
			}
			for _, statement := range changes {
				if _, err := f.store.DB().Exec(statement); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := f.store.DB().Exec(`UPDATE metadata SET value=? WHERE key='schema:reviews'`, fmt.Sprint(version)); err != nil {
				t.Fatal(err)
			}
			before := backupRows(t, f.store.DB())
			bundle := restoreBundle(t, f)
			immutable := restoreTree(t, bundle.Path)
			if _, err := Inspect(t.Context(), bundle.Path); err != nil {
				t.Fatal("supported older bundle refused", err)
			}
			target := filepath.Join(t.TempDir(), "inactive")
			restored, err := Restore(t.Context(), bundle.Path, target)
			if err != nil || restored.State != "inactive" {
				t.Fatal(restored, err)
			}
			db, err := openSnapshot(t.Context(), filepath.Join(target, "firecontroller.sqlite"))
			if err != nil {
				t.Fatal(err)
			}
			after := backupRows(t, db)
			var installed int
			err = db.QueryRow(`SELECT count(*) FROM sqlite_schema WHERE name='review_current_run_order'`).Scan(&installed)
			var restoredVersion int
			if err == nil {
				err = db.QueryRow(`SELECT value FROM metadata WHERE key='schema:reviews'`).Scan(&restoredVersion)
			}
			db.Close()
			if err != nil || (installed == 1) != (version >= 6) || restoredVersion != version {
				t.Fatal("inspection/restore installed a future cache", err)
			}
			for table, hash := range before {
				if table != "metadata" && table != "credentials" && after[table] != hash {
					t.Fatal("old retained rows changed", table)
				}
			}
			if !reflect.DeepEqual(before, backupRows(t, f.store.DB())) || !reflect.DeepEqual(immutable, restoreTree(t, bundle.Path)) {
				t.Fatal("older source/bundle mutated")
			}
		})
	}
}

func historyInventoryRunOrderFixture(t *testing.T) *restoreFixture {
	t.Helper()
	f := historyInventoryAPIFixture(t)
	var revision int64
	f.request(t, http.MethodPost, "/api/v1/projects/"+f.project+"/reviews/observations", reviews.ObservationRequest{
		ExpectedRevision: &revision, RepositoryID: 991, Source: "original-cache-source", ObservedAt: "2026-01-01T00:00:00Z",
		Queue: []reviews.PullInput{{Number: 7, Title: "Retained current run metadata", State: "merged", CIState: "unknown", Mergeability: "unknown", Runs: []reviews.RunInput{
			{SourceRunID: "eligible-source-run", Channel: "cli", Scope: "retained selected evidence", Outcome: "completed", Complete: true, Finalized: true, StartedAt: "2026-01-01T00:00:00Z", FinishedAt: "2026-01-01T00:01:00Z"},
			{SourceRunID: "ineligible-source-run", Channel: "hosted", Scope: "retained unknown outcome", Outcome: "unknown"},
		}}},
	})
	return f
}

func historyInventoryCompletionFixture(t *testing.T) *restoreFixture {
	t.Helper()
	f := historyInventoryAPIFixture(t)
	sha := strings.Repeat("a", 40)
	counted := reviews.PullInput{
		Number: 11, Title: "Completed review history", State: "merged", HeadSHA: sha,
		BaseRef: "main", CIState: "success", Mergeability: "mergeable", Complete: true,
	}
	empty := counted
	empty.Number = 12
	empty.Title = "Visible pull whose completed count is zero"
	for revision := int64(0); revision < 2; revision++ {
		counted.Runs = append(counted.Runs, reviews.RunInput{
			SourceRunID: fmt.Sprintf("completed-witness-%d", revision), Channel: "cli", HeadSHA: sha,
			Reviewer: "Synthetic reviewer", Scope: "Retained comparison", Outcome: "completed",
			Attributable: true, Complete: true, Finalized: true,
			StartedAt: "2026-01-01T00:00:00Z", FinishedAt: "2026-01-01T00:01:00Z",
		})
		f.request(t, http.MethodPost, "/api/v1/projects/"+f.project+"/reviews/observations", reviews.ObservationRequest{
			ExpectedRevision: &revision, RepositoryID: 991, Source: "completion-witness-history",
			ObservedAt: time.Now().UTC().Format(time.RFC3339Nano),
			Queue:      []reviews.PullInput{counted, empty}, Retired: []reviews.RetiredPull{},
		})
	}
	var witnessCount int
	if err := f.store.DB().QueryRow(`SELECT count(*) FROM review_size_completions WHERE project_id=? AND
		((pull_number=11 AND start_revision=1 AND end_revision=2 AND completed_count=1)
		OR (pull_number=11 AND start_revision=2 AND end_revision IS NULL AND completed_count=2)
		OR (pull_number=12 AND start_revision=1 AND end_revision IS NULL AND completed_count=0))`, f.project).Scan(&witnessCount); err != nil || witnessCount != 3 {
		t.Fatal("fixture must exercise a genuine historical change and a visible zero", witnessCount, err)
	}
	return f
}

// Exercise the real owner APIs, including retirement of a still-retained
// pull, a title-only edit, and a same-ref fork.
func historyInventoryTopologyFixture(t *testing.T) *restoreFixture {
	t.Helper()
	f := historyInventoryAPIFixture(t)
	prefix := "/api/v1/projects/" + f.project + "/reviews"
	seed := func(number int64) reviews.PullInput {
		return reviews.PullInput{Number: number, Title: fmt.Sprintf("Local pull %d", number), State: "open",
			HeadSHA: strings.Repeat("a", 40), BaseRef: "main", BaseSHA: strings.Repeat("b", 40)}
	}
	pulls := []reviews.PullInput{seed(7), seed(14), seed(23), seed(37)}
	for i := range pulls {
		pulls[i].CIState, pulls[i].Mergeability = "unknown", "unknown"
	}
	revision := int64(0)
	f.request(t, http.MethodPost, prefix+"/observations", reviews.ObservationRequest{ExpectedRevision: &revision,
		RepositoryID: 991, Source: "ordinary-topology-history", ObservedAt: time.Now().UTC().Format(time.RFC3339Nano), Queue: pulls})
	left, unknown, fork, merged := seed(7), seed(14), seed(23), seed(37)
	left.Branches = &reviews.PullBranches{HeadRepositoryID: 991, HeadRef: "feature", DeliveryRef: "develop"}
	unknown.State, unknown.Branches = "unknown", left.Branches
	fork.Branches = &reviews.PullBranches{HeadRepositoryID: 992, HeadRef: "feature", DeliveryRef: "feature"}
	merged.State, merged.MergedAt = "merged", "2021-01-01T00:00:00Z"
	merged.Branches = &reviews.PullBranches{HeadRepositoryID: 991, HeadRef: "terminal", DeliveryRef: "develop"}
	publish := func(want int64, values ...reviews.PullInput) {
		t.Helper()
		numbers := make([]int64, 0, len(values))
		for _, value := range values {
			numbers = append(numbers, value.Number)
		}
		err := f.store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
			pins, err := reviews.PinSourceMetadata(ctx, tx, f.project, numbers)
			if err != nil {
				return err
			}
			observed, err := reviews.PublishSourceMetadata(ctx, tx, core.Scope{ProjectID: f.project, PrincipalID: f.principal}, 991, pins, values)
			if err == nil && observed.Revision != want {
				return fmt.Errorf("source observation revision %d, want %d", observed.Revision, want)
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	publish(2, left, unknown, fork, merged)
	left.Title = "Title edit only"
	publish(3, left)
	unknown.State = "open"
	publish(4, unknown)
	revision = 4
	retired := f.request(t, http.MethodPost, prefix+"/queue/edits", reviews.QueueEditRequest{ExpectedRevision: &revision,
		RepositoryID: 991, Source: "ordinary-topology-retirement", Queue: []reviews.QueuePullInput{}, Retired: []reviews.RetiredPull{{Number: 7, Reason: "superseded"}}})
	if retired["revision"] != float64(5) {
		t.Fatal("retirement did not advance exactly once", retired)
	}
	return f
}

func TestReviewTopologyBackupKeepsOrdinaryIntervals(t *testing.T) {
	f := historyInventoryTopologyFixture(t)
	ctx := t.Context()
	want := [][]any{
		{"all_head", int64(991), "feature", int64(2), int64(5), int64(2), int64(21)},
		{"all_head", int64(991), "feature", int64(5), nil, int64(1), int64(14)},
		{"all_head", int64(991), "terminal", int64(2), nil, int64(1), int64(37)},
		{"all_head", int64(992), "feature", int64(2), nil, int64(1), int64(23)},
		{"delivery", int64(0), "develop", int64(2), int64(5), int64(2), int64(0)},
		{"delivery", int64(0), "develop", int64(5), nil, int64(1), int64(0)},
		{"delivery", int64(0), "feature", int64(2), nil, int64(1), int64(0)},
		{"head", int64(991), "feature", int64(2), int64(4), int64(2), int64(7)},
		{"head", int64(991), "feature", int64(4), int64(5), int64(2), int64(21)},
		{"head", int64(991), "feature", int64(5), nil, int64(1), int64(14)},
		{"head", int64(992), "feature", int64(2), nil, int64(1), int64(23)},
	}
	const topologyRows = `SELECT kind,repository_id,ref,start_revision,end_revision,claims,sum_open_pull_numbers
 FROM review_topology_claims ORDER BY kind,repository_id,ref,start_revision`
	if got := restoreRows(t, f.store.DB(), topologyRows); !reflect.DeepEqual(got, want) {
		t.Fatal("ordinary journal did not retain the expected intervals", got)
	}
	original := backupRows(t, f.store.DB())
	bundle := restoreBundle(t, f)
	immutable := restoreTree(t, bundle.Path)
	if _, err := Inspect(ctx, bundle.Path); err != nil {
		t.Fatal("ordinary topology backup was refused", err)
	}
	destination := filepath.Join(t.TempDir(), "inactive")
	result, err := Restore(ctx, bundle.Path, destination)
	if err != nil || result.State != "inactive" {
		t.Fatal(result, err)
	}
	db, err := openSnapshot(ctx, filepath.Join(destination, "firecontroller.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var version int
	if err := db.QueryRowContext(ctx, `SELECT value FROM metadata WHERE key='schema:reviews'`).Scan(&version); err != nil || version != reviews.ReviewTopologySchemaVersion {
		t.Fatal("restore changed the topology schema", version, err)
	}
	if got := restoreRows(t, db, topologyRows); !reflect.DeepEqual(got, want) {
		t.Fatal("restore changed topology intervals", got)
	}
	if !reflect.DeepEqual(original, backupRows(t, f.store.DB())) || !reflect.DeepEqual(immutable, restoreTree(t, bundle.Path)) {
		t.Fatal("backup operation modified its source")
	}
}

func TestReviewTopologyBackupRefusesResealedTerminalBranchClaim(t *testing.T) {
	f := historyInventoryTopologyFixture(t)
	bundle := restoreBundle(t, f)
	mutateBundleSQL(t, bundle.Path, `UPDATE review_topology_claims SET sum_open_pull_numbers=38
 WHERE kind='all_head' AND ref='terminal'`)
	// The changed representative obeys every DDL constraint; only independent
	// replay of the canonical pull/retirement boundaries can disprove it.
	_, err := Inspect(t.Context(), bundle.Path)
	backupCode(t, err, "backup_invalid")
	destination := filepath.Join(t.TempDir(), "must-not-create")
	_, err = Restore(t.Context(), bundle.Path, destination)
	backupCode(t, err, "backup_invalid")
	if _, err := os.Stat(destination); !os.IsNotExist(err) {
		t.Fatal("invalid branch proof created a restore destination", err)
	}
}

// A predecessor without a run-order basis cannot have the current nonworker
// front installed; backup inspection rejects that combination.
const removeNonworkerFrontFixtureSQL = `DROP TABLE review_nonworker_run_front;
 DROP TABLE review_nonworker_front_pulls;
 DELETE FROM metadata WHERE key='schema:review_current_nonworker_front';`

// Drop topology and its later derived projections when reconstructing v15.
const downgradeReviewSizeCompletionToV15FixtureSQL = removeNonworkerFrontFixtureSQL + `DROP TABLE review_topology_claims;
 DROP TABLE review_run_order_bases; DROP TABLE review_run_order_transitions; DROP TABLE review_worker_run_front; DROP TABLE review_worker_run_totals; DROP TABLE review_delivery_child_candidates;
 DELETE FROM metadata WHERE key='schema:review_run_order_basis';
 UPDATE metadata SET value='15' WHERE key='schema:reviews';`

// Match the supported v16 writer immediately before this slice: it owns the
// size witness, Run Order and Current Nonworker Front but not the new topology,
// cache epoch or Hosted identity layout. The completion fixture has no Hosted
// identity; refuse to drop retained evidence even in this local fixture.
func prepareReviewSizeCompletionV16Fixture(t *testing.T, store *core.Store) {
	t.Helper()
	var hostedIdentities int
	if err := store.DB().QueryRow(`SELECT count(*) FROM review_external_hosted_identities`).Scan(&hostedIdentities); err != nil || hostedIdentities != 0 {
		t.Fatal("v16 fixture must not contain retained Hosted identities", hostedIdentities, err)
	}
	for _, ddl := range reviews.QueueWindowCacheSchemaSQL() {
		fields := strings.Fields(ddl)
		if len(fields) < 3 || fields[0] != "CREATE" || fields[1] != "TRIGGER" {
			t.Fatal("unexpected cache trigger DDL", ddl)
		}
		if _, err := store.DB().Exec("DROP TRIGGER " + fields[2]); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.DB().Exec(`DROP TABLE review_external_hosted_identities; DROP TABLE review_topology_claims;
 DELETE FROM metadata WHERE key IN (?,?, 'review:queue_window_epoch');
 UPDATE metadata SET value='16' WHERE key='schema:reviews';`,
		"schema:"+reviews.ExternalHostedIdentityDomain, "schema:"+reviews.QueueWindowCacheDomain); err != nil {
		t.Fatal(err)
	}
}

func TestReviewSizeCompletionInventoryVersionsRoundTripWithoutMigration(t *testing.T) {
	for _, version := range []int{15, reviews.ReviewSizeCompletionSchemaVersion, reviews.ReviewTopologySchemaVersion} {
		t.Run(fmt.Sprint(version), func(t *testing.T) {
			f := historyInventoryCompletionFixture(t)
			if _, err := f.store.DB().Exec(`INSERT INTO metadata(key,value) VALUES(?,'2')`, core.ReviewHistoryFloorPrefix+f.project); err != nil {
				t.Fatal(err)
			}
			if version == 15 {
				// Removing the additive v16/v17 tables (and their owned indexes)
				// reconstructs the labelled layout, not a stamp-only downgrade.
				if _, err := f.store.DB().Exec(downgradeReviewSizeCompletionToV15FixtureSQL + ` DROP TABLE review_size_completions;`); err != nil {
					t.Fatal(err)
				}
			} else if version == reviews.ReviewSizeCompletionSchemaVersion {
				prepareReviewSizeCompletionV16Fixture(t, f.store)
			}
			original := backupRows(t, f.store.DB())
			bundle := restoreBundle(t, f)
			immutable := restoreTree(t, bundle.Path)
			if _, err := Inspect(t.Context(), bundle.Path); err != nil {
				t.Fatal(err)
			}
			destination := filepath.Join(t.TempDir(), "inactive")
			restored, err := Restore(t.Context(), bundle.Path, destination)
			if err != nil || restored.State != "inactive" {
				t.Fatal(restored, err)
			}
			db, err := openSnapshot(t.Context(), filepath.Join(destination, "firecontroller.sqlite"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			var persisted int
			if err = db.QueryRow(`SELECT value FROM metadata WHERE key='schema:reviews'`).Scan(&persisted); err != nil || persisted != version {
				t.Fatal("restore migrated the retained schema", persisted, err)
			}
			after := backupRows(t, db)
			if original["review_size_completions"] != after["review_size_completions"] {
				t.Fatal("restored completion witness changed, including the zero crossing the retention floor")
			}
			if version == reviews.ReviewSizeCompletionSchemaVersion {
				inventory, err := validateSchema(t.Context(), db, true)
				if err != nil || inventory[reviews.RunOrderBasisDomain] != 1 || inventory[reviews.CurrentNonworkerFrontDomain] != 1 || inventory[reviews.QueueWindowCacheDomain] != 0 || inventory[reviews.ExternalHostedIdentityDomain] != 0 {
					t.Fatal("restore changed the v16 predecessor domains", inventory, err)
				}
				for _, table := range []string{"review_run_order_bases", "review_run_order_transitions", "review_worker_run_front", "review_worker_run_totals", "review_delivery_child_candidates", "review_nonworker_front_pulls", "review_nonworker_run_front"} {
					if want, ok := original[table]; !ok || after[table] != want {
						t.Fatal("restore changed a retained v16 ordering table", table)
					}
				}
			}
			if !reflect.DeepEqual(original, backupRows(t, f.store.DB())) || !reflect.DeepEqual(immutable, restoreTree(t, bundle.Path)) {
				t.Fatal("backup inspection or restore modified the source")
			}
		})
	}
}

func TestReviewSizeCompletionInventoryResealedInvalidWitnessRefused(t *testing.T) {
	definitions := reviews.ReviewSizeCompletionSchemaSQL()
	wrongFK := strings.Replace(definitions[0], "ON DELETE CASCADE", "ON DELETE NO ACTION", 1)
	if wrongFK == definitions[0] {
		t.Fatal("canonical witness FK fixture did not change")
	}
	for _, tc := range []struct {
		name, sql string
		physical  bool
	}{
		{"missing-table", `DROP TABLE review_size_completions`, true},
		{"missing-index", `DROP INDEX review_size_completions_ended`, true},
		{"extra-index", `CREATE INDEX extra_completion_index ON review_size_completions(completed_count)`, true},
		{"foreign-key", `DROP TABLE review_size_completions;` + wrongFK + strings.Join(definitions[1:], ""), true},
		{"v15-containing-v16", downgradeReviewSizeCompletionToV15FixtureSQL, true},
		{"v15-reserved-index-without-table", downgradeReviewSizeCompletionToV15FixtureSQL + ` DROP TABLE review_size_completions; CREATE INDEX review_size_completions_open ON projects(id)`, true},
		{"v15-mixed-case-reserved-table", downgradeReviewSizeCompletionToV15FixtureSQL + ` DROP TABLE review_size_completions; CREATE TABLE REVIEW_SIZE_COMPLETIONS (unused INTEGER)`, true},
		{"v15-mixed-case-reserved-index", downgradeReviewSizeCompletionToV15FixtureSQL + ` DROP TABLE review_size_completions; CREATE INDEX REVIEW_SIZE_COMPLETIONS_OPEN ON projects(id)`, true},
		{"wrong-historical-count", `UPDATE review_size_completions SET completed_count=0 WHERE pull_number=11 AND end_revision IS NOT NULL`, false},
		{"omitted-visible-zero", `DELETE FROM review_size_completions WHERE pull_number=12`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := historyInventoryCompletionFixture(t)
			bundle := restoreBundle(t, f)
			mutateBundleSQL(t, bundle.Path, tc.sql)
			if !tc.physical {
				db, err := openSnapshot(t.Context(), filepath.Join(bundle.Path, "firecontroller.sqlite"))
				if err != nil {
					t.Fatal(err)
				}
				_, schemaErr := validateSchema(t.Context(), db, false)
				historyErr := reviews.ValidateHistoryReferences(t.Context(), db)
				db.Close()
				if schemaErr != nil || historyErr != nil {
					t.Fatal("witness-only damage changed the canonical layout or authoritative history", schemaErr, historyErr)
				}
			}
			immutable := restoreTree(t, bundle.Path)
			_, err := Inspect(t.Context(), bundle.Path)
			backupCode(t, err, "backup_invalid")
			destination := filepath.Join(t.TempDir(), "must-not-create")
			_, err = Restore(t.Context(), bundle.Path, destination)
			backupCode(t, err, "backup_invalid")
			if _, err = os.Lstat(destination); !os.IsNotExist(err) {
				t.Fatal("invalid review-size witness reached restore writes", err)
			}
			if !reflect.DeepEqual(immutable, restoreTree(t, bundle.Path)) {
				t.Fatal("refused inspection or restore modified the bundle")
			}
		})
	}
}

func TestHistoryInventoryV6RehashedCurrentRunOrderDamageRefused(t *testing.T) {
	for _, damage := range []struct{ name, sql string }{
		{"missing", `DELETE FROM review_current_run_order WHERE channel='cli'`},
		{"channel", `UPDATE review_current_run_order SET channel='manual' WHERE channel='cli'`},
		{"outcome", `UPDATE review_current_run_order SET outcome='failed' WHERE channel='cli'`},
		{"finalized", `UPDATE review_current_run_order SET finalized=0 WHERE channel='cli'`},
		{"order", `UPDATE review_current_run_order SET run_order=run_order+10 WHERE channel='cli'`},
		{"owner", `UPDATE review_current_run_order SET pull_number=8 WHERE channel='cli'`},
	} {
		t.Run(damage.name, func(t *testing.T) {
			f := historyInventoryRunOrderFixture(t)
			source := backupRows(t, f.store.DB())
			bundle := restoreBundle(t, f)
			mutateBundleSQL(t, bundle.Path, damage.sql)
			// Exact physical layout and the full retained reference graph remain valid;
			// the new derived cache is the only damaged data, not source authority.
			db, err := openSnapshot(t.Context(), filepath.Join(bundle.Path, "firecontroller.sqlite"))
			if err != nil {
				t.Fatal(err)
			}
			versions, err := validateSchema(t.Context(), db, false)
			if err != nil || versions["reviews"] != reviews.ReviewTopologySchemaVersion {
				t.Fatal("logical fixture changed canonical physical layout", versions, err)
			}
			fk, err := db.QueryContext(t.Context(), `PRAGMA foreign_key_check`)
			if err != nil {
				t.Fatal(err)
			}
			hasFK := fk.Next()
			fkErr := fk.Err()
			fk.Close()
			if hasFK || fkErr != nil {
				t.Fatal("logical fixture broke physical FK", fkErr)
			}
			if err = reviews.ValidateHistoryReferences(t.Context(), db); err != nil {
				t.Fatal("logical fixture changed retained source", err)
			}
			if err = reviews.ValidateCurrentSummaries(t.Context(), db); err != nil {
				t.Fatal("logical fixture changed old caches", err)
			}
			if err = reviews.ValidateCurrentRunOrder(t.Context(), db); err == nil {
				t.Fatal("derived current cache damage accepted")
			}
			db.Close()
			before := restoreTree(t, bundle.Path)
			_, err = Inspect(t.Context(), bundle.Path)
			backupCode(t, err, "backup_invalid")
			target := filepath.Join(t.TempDir(), "must-not-create")
			_, err = Restore(t.Context(), bundle.Path, target)
			backupCode(t, err, "backup_invalid")
			if _, err = os.Lstat(target); !os.IsNotExist(err) {
				t.Fatal("corrupt derived cache reached restore writes")
			}
			if !reflect.DeepEqual(before, restoreTree(t, bundle.Path)) || !reflect.DeepEqual(source, backupRows(t, f.store.DB())) {
				t.Fatal("corruption refusal mutated source or sealed bundle")
			}
		})
	}
}

func TestHistoryInventoryV6ExtraUnreferencedCacheRowRefused(t *testing.T) {
	f := historyInventoryRunOrderFixture(t)
	bundle := restoreBundle(t, f)
	// A literal surplus row cannot retain its current-run FK when every current
	// run already owns exactly one cache row. This case deliberately tests that
	// physical refusal separately from FK-valid field/missing-row damage above.
	mutateBundleSQL(t, bundle.Path, `INSERT INTO review_current_run_order SELECT project_id,'review_run_ffffffffffffffffffffffffffffffff',pull_number,channel,outcome,finalized,run_order FROM review_current_run_order LIMIT 1`)
	before := restoreTree(t, bundle.Path)
	_, err := Inspect(t.Context(), bundle.Path)
	backupCode(t, err, "backup_invalid")
	target := filepath.Join(t.TempDir(), "must-not-create")
	_, err = Restore(t.Context(), bundle.Path, target)
	backupCode(t, err, "backup_invalid")
	if _, err = os.Lstat(target); !os.IsNotExist(err) || !reflect.DeepEqual(before, restoreTree(t, bundle.Path)) {
		t.Fatal("extra row refusal changed destination/bundle")
	}
}

func TestHistoryInventoryV6LiveCacheCorruptionRefusesCreateAndRetries(t *testing.T) {
	f := historyInventoryRunOrderFixture(t)
	if _, err := f.store.DB().Exec(`UPDATE review_current_run_order SET finalized=0 WHERE channel='cli'`); err != nil {
		t.Fatal(err)
	}
	corrupt := backupRows(t, f.store.DB())
	root := filepath.Join(t.TempDir(), "bundles")
	_, err := Create(t.Context(), f.store, f.dir, root)
	backupCode(t, err, "backup_invalid")
	if !reflect.DeepEqual(corrupt, backupRows(t, f.store.DB())) {
		t.Fatal("failed creation repaired current cache")
	}
	entries, err := os.ReadDir(root)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatal("failed validation published a bundle")
	}
	// Restore the exact fixture value; ordinary creation then retries normally.
	if _, err = f.store.DB().Exec(`UPDATE review_current_run_order SET finalized=1 WHERE channel='cli'`); err != nil {
		t.Fatal(err)
	}
	bundle, err := Create(t.Context(), f.store, f.dir, root)
	if err != nil {
		t.Fatal("corrected fixture could not retry", err)
	}
	if _, err = Inspect(t.Context(), bundle.Path); err != nil {
		t.Fatal(err)
	}
}

// A slice-v11 backup predates the Delivery column but includes Hosted
// discovery; the integrated v11 variant includes both. Neither read migrates.
func TestHistoryInventoryBothV11LineagesRetainExactTablesOnRestore(t *testing.T) {
	for _, selected := range []bool{false, true} {
		t.Run(fmt.Sprintf("delivery=%t", selected), func(t *testing.T) {
			// This fixture retains one completed CLI run and one unknown
			// Hosted run. Only the integrated v11 counter includes the latter.
			f := historyInventoryRunOrderFixture(t)
			store, dir := f.store, f.dir
			reconstructReviewV11LineageForFixture(t, store, selected)
			wantHosted := 0
			if selected {
				wantHosted = 1
			}
			if _, err := store.DB().Exec(`UPDATE review_current_totals SET hosted_run_count=? WHERE project_id=? AND pull_number=7`, wantHosted, f.project); err != nil {
				t.Fatal(err)
			}
			if selected {
				if _, err := store.DB().Exec(`UPDATE review_pull_versions SET delivery_selected=0 WHERE number=7`); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := store.DB().Exec(`UPDATE metadata SET value='11' WHERE key='schema:reviews'`); err != nil {
				t.Fatal(err)
			}
			before := backupRows(t, store.DB())
			bundle, err := Create(t.Context(), store, dir, filepath.Join(t.TempDir(), "bundles"))
			if err != nil {
				t.Fatal(err)
			}
			immutable := restoreTree(t, bundle.Path)
			if _, err := Inspect(t.Context(), bundle.Path); err != nil {
				t.Fatal(err)
			}
			destination := filepath.Join(t.TempDir(), "inactive")
			restored, err := Restore(t.Context(), bundle.Path, destination)
			if err != nil || restored.State != "inactive" {
				t.Fatal(restored, err)
			}
			db, err := openSnapshot(t.Context(), filepath.Join(destination, "firecontroller.sqlite"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			after := backupRows(t, db)
			for _, table := range []string{"review_pull_versions", "review_pull_memberships", "review_hosted_discovery_state", "review_current_totals"} {
				if after[table] != before[table] {
					t.Fatal("restored lineage changed", table)
				}
			}
			var hosted, cli int
			if err := db.QueryRow(`SELECT hosted_run_count,cli_run_count FROM review_current_totals WHERE project_id=? AND pull_number=7`, f.project).Scan(&hosted, &cli); err != nil || hosted != wantHosted || cli != 1 {
				t.Fatalf("restored lineage counters: Hosted=%d (want %d), CLI=%d (want 1): %v", hosted, wantHosted, cli, err)
			}
			var version, delivery int
			err = db.QueryRow(`SELECT value FROM metadata WHERE key='schema:reviews'`).Scan(&version)
			if err != nil || version != 11 {
				t.Fatal("inactive restore changed version", version, err)
			}
			err = db.QueryRow(`SELECT count(*) FROM pragma_table_info('review_pull_versions') WHERE name='delivery_selected'`).Scan(&delivery)
			if err != nil || (delivery == 1) != selected {
				t.Fatal("inactive restore changed selected lineage", delivery, err)
			}
			if selected {
				var retained, unselected int
				if err := db.QueryRow(`SELECT count(*), coalesce(sum(delivery_selected=0),0) FROM review_pull_versions WHERE number=7`).Scan(&retained, &unselected); err != nil || retained == 0 || unselected != retained {
					t.Fatal("inactive restore changed retained Delivery selection", retained, unselected, err)
				}
			}
			if !reflect.DeepEqual(before, backupRows(t, store.DB())) || !reflect.DeepEqual(immutable, restoreTree(t, bundle.Path)) {
				t.Fatal("source or bundle was modified")
			}
		})
	}
}

func TestActivityIndexSignedSnapshotPreservesLegacyAndRejectsDrift(t *testing.T) {
	f := historyInventoryAPIFixture(t)
	const finish = "2026-01-01T00:01:00.000000001Z"
	pull := reviews.PullInput{Number: 7, Title: "Review activity fixture", State: "open", HeadSHA: strings.Repeat("a", 40), BaseRef: "main", BaseSHA: strings.Repeat("b", 40), CIState: "unknown", Mergeability: "unknown", Complete: true,
		Runs: []reviews.RunInput{
			{SourceRunID: "dated-run", Channel: "cli", Scope: "Exact retained comparison", Outcome: "completed", Complete: true, Attributable: true, StartedAt: "2026-01-01T00:00:00Z", FinishedAt: finish},
			{SourceRunID: "undated-run", Channel: "hosted", Scope: "Unknown finish", Outcome: "unknown"}},
		Attempts: []reviews.Attempt{{SourceAttemptID: "undated-attempt", Channel: "hosted", State: "held"}},
	}
	revision := int64(0)
	f.request(t, http.MethodPost, "/api/v1/projects/"+f.project+"/reviews/observations", reviews.ObservationRequest{ExpectedRevision: &revision, RepositoryID: 991, Source: "synthetic-review", ObservedAt: "2026-01-01T00:02:00Z", Queue: []reviews.PullInput{pull}})
	snapshotDir := filepath.Join(t.TempDir(), "bundles")
	bundle, err := Create(t.Context(), f.store, f.dir, snapshotDir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Inspect(t.Context(), bundle.Path); err != nil {
		t.Fatal(err)
	}
	restoredPath := filepath.Join(t.TempDir(), "current-inactive")
	if _, err := Restore(t.Context(), bundle.Path, restoredPath); err != nil {
		t.Fatal(err)
	}
	db, err := openSnapshot(t.Context(), filepath.Join(restoredPath, "firecontroller.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	tx, err := db.BeginTx(t.Context(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		db.Close()
		t.Fatal(err)
	}
	err = reviews.ValidateActivityIndex(t.Context(), tx)
	tx.Rollback()
	db.Close()
	if err != nil {
		t.Fatal(err)
	}
	mutateBundleSQL(t, bundle.Path, `UPDATE review_activity_undated SET count=count+1 WHERE pull_number=0 AND kind='run'`)
	if _, err := Inspect(t.Context(), bundle.Path); err == nil {
		t.Fatal("inspection trusted inaccurate undated count")
	} else {
		backupCode(t, err, "backup_invalid")
	}
	if _, err := f.store.DB().Exec(`DROP TABLE review_activity_current; DROP TABLE review_activity_undated; DELETE FROM metadata WHERE key='schema:review_activity_index'`); err != nil {
		t.Fatal(err)
	}
	legacy, err := Create(t.Context(), f.store, f.dir, snapshotDir)
	if err != nil {
		t.Fatal(err)
	}
	legacyBefore := restoreTree(t, legacy.Path)
	legacyPath := filepath.Join(t.TempDir(), "legacy-inactive")
	if _, err := Restore(t.Context(), legacy.Path, legacyPath); err != nil {
		t.Fatal(err)
	}
	old, err := openSnapshot(t.Context(), filepath.Join(legacyPath, "firecontroller.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	var installed bool
	if err := old.QueryRow(`SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE name='review_activity_current')`).Scan(&installed); err != nil || installed {
		t.Fatal("inactive restore migrated the legacy index", installed, err)
	}
	if !reflect.DeepEqual(legacyBefore, restoreTree(t, legacy.Path)) {
		t.Fatal("restore modified the legacy artifact")
	}
}

func removeChannelRunCountsForLegacyFixture(t *testing.T, store *core.Store) {
	t.Helper()
	if _, err := store.DB().Exec(`DROP INDEX IF EXISTS review_run_versions_external_source; DROP TABLE IF EXISTS review_hosted_discovery_state`); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"hosted_run_count", "cli_run_count", "subagent_run_count", "manual_run_count"} {
		if _, err := store.DB().Exec(`ALTER TABLE review_current_totals DROP COLUMN ` + name); err != nil {
			t.Fatal(err)
		}
	}
}

func removeFindingTextsForLegacyFixture(t *testing.T, store *core.Store) {
	t.Helper()
	// The independently versioned activity projection depends on reviews
	// schema fourteen. Reconstructed predecessors never had it; leave no
	// future derived tables or stamp behind after downgrading this fixture.
	if _, err := store.DB().Exec(`DROP TABLE IF EXISTS review_activity_current;
		DROP TABLE IF EXISTS review_activity_undated;
		DELETE FROM metadata WHERE key=?`, "schema:"+reviews.ActivityIndexDomain); err != nil {
		t.Fatal("remove future activity projection from legacy fixture", err)
	}
	var split int
	if err := store.DB().QueryRow("SELECT count(*) FROM sqlite_schema WHERE type='table' AND name='review_finding_texts'").Scan(&split); err != nil {
		t.Fatal(err)
	}
	if split == 0 {
		return
	}
	var legacy string
	for _, statement := range reviews.HistorySchemaSQLV13() {
		if strings.HasPrefix(statement, "CREATE TABLE review_finding_versions ") {
			legacy = statement
		}
	}
	for _, statement := range []string{`DROP VIEW review_findings`, `ALTER TABLE review_finding_versions RENAME TO split_review_finding_versions`, legacy,
		`INSERT INTO review_finding_versions(project_id,run_id,run_version_revision,pull_number,position,source_finding_id,title,detail,severity,disposition,decision_reason,actor,decided_at,fix_sha,proof_note,resolved_at,route_json,operational_proof_json)
 SELECT f.project_id,f.run_id,f.run_version_revision,f.pull_number,f.position,f.source_finding_id,t.title,t.detail,t.severity,f.disposition,f.decision_reason,f.actor,f.decided_at,f.fix_sha,f.proof_note,f.resolved_at,f.route_json,f.operational_proof_json
 FROM split_review_finding_versions f JOIN review_finding_texts t ON t.project_id=f.project_id AND t.run_id=f.run_id AND t.source_finding_id=f.source_finding_id AND t.text_revision=f.text_revision ORDER BY f.rowid`,
		`DROP TABLE split_review_finding_versions`, `DROP TABLE review_finding_texts`, reviews.HistoryReadViewSQLV13()["review_findings"]} {
		if _, err := store.DB().Exec(statement); err != nil {
			t.Fatal("finding text legacy fixture", err)
		}
	}
}

func removeOperationalProofForLegacyFixture(t *testing.T, store *core.Store) {
	t.Helper()
	removeFindingTextsForLegacyFixture(t, store)
	var columns int
	if err := store.DB().QueryRow("SELECT count(*) FROM pragma_table_info('review_finding_versions') WHERE name='operational_proof_json'").Scan(&columns); err != nil {
		t.Fatal(err)
	}
	if columns == 0 {
		return
	}
	for _, stmt := range []string{`DROP VIEW review_findings`, `ALTER TABLE review_finding_versions DROP COLUMN operational_proof_json`, reviews.HistoryReadViewSQLV12()["review_findings"]} {
		if _, err := store.DB().Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
}

func reconstructReviewVersionElevenForFixture(t *testing.T, store *core.Store) {
	t.Helper()
	reconstructReviewV11LineageForFixture(t, store, false)
}

func reconstructReviewV11LineageForFixture(t *testing.T, store *core.Store, delivery bool) {
	t.Helper()
	if _, err := store.DB().Exec("DROP TABLE IF EXISTS review_topology_claims; DROP TABLE IF EXISTS review_size_completions"); err != nil {
		t.Fatal("remove future topology and completion witnesses from legacy fixture", err)
	}
	removeOperationalProofForLegacyFixture(t, store)
	statements := []string{`DROP VIEW review_pulls`, `ALTER TABLE review_pull_versions DROP COLUMN delivery_selected`,
		`ALTER TABLE review_pull_versions ADD COLUMN metadata_legacy_json TEXT NOT NULL DEFAULT '{}' CHECK (length(CAST(metadata_legacy_json AS BLOB)) <= 512)`,
		`UPDATE review_pull_versions SET metadata_legacy_json=metadata_json`,
		`ALTER TABLE review_pull_versions DROP COLUMN metadata_json`,
		`ALTER TABLE review_pull_versions RENAME COLUMN metadata_legacy_json TO metadata_json`}
	if delivery {
		statements = append(statements, `ALTER TABLE review_pull_versions ADD COLUMN delivery_selected INTEGER NOT NULL DEFAULT 1 CHECK (delivery_selected IN (0,1))`,
			reviews.HistoryReadViewSQLV12()["review_pulls"])
	} else {
		statements = append(statements, reviews.HistoryReadViewSQLV10()["review_pulls"])
	}
	statements = append(statements,
		`DROP TABLE IF EXISTS review_activity_current; DROP TABLE IF EXISTS review_activity_undated; DROP TABLE IF EXISTS review_pr_followers; DROP TABLE IF EXISTS review_hosted_request_times`,
		removeNonworkerFrontFixtureSQL,
		`DROP TABLE review_run_order_bases`, `DROP TABLE review_run_order_transitions`,
		`DROP TABLE review_worker_run_front`,
		`DROP TABLE review_worker_run_totals`,
		`DROP TABLE review_delivery_child_candidates`,
		`DELETE FROM metadata WHERE key='schema:review_run_order_basis'`,
		`DELETE FROM metadata WHERE key IN ('schema:review_activity_index','schema:review_pr_followers','schema:review_notifications','schema:review_hosted_request_times','schema:review_retention_indexes')`)
	for _, q := range statements {
		if _, err := store.DB().Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	for _, ddl := range reviews.SnapshotReferenceIndexSchemaSQL() {
		fields := strings.Fields(ddl)
		if len(fields) < 3 || fields[0] != "CREATE" || fields[1] != "INDEX" {
			t.Fatal("unexpected index DDL", ddl)
		}
		if _, err := store.DB().Exec("DROP INDEX " + fields[2]); err != nil {
			t.Fatal(err)
		}
	}
}

func TestSignedReviewBackupRequiresIndexedProjectionRevision(t *testing.T) {
	f := historyInventoryRunOrderFixture(t)
	ctx := t.Context()
	revision := int64(1)
	f.request(t, http.MethodPost, "/api/v1/projects/"+f.project+"/reviews/observations", reviews.ObservationRequest{
		ExpectedRevision: &revision, RepositoryID: 991, Source: "projection-signed-v3", ObservedAt: "2026-01-01T00:01:00Z",
		Queue: []reviews.PullInput{
			{Number: 7, Title: "Existing pull omitted from active queue", State: "merged", CIState: "unknown", Mergeability: "unknown"},
			{Number: 8, Title: "Active tree proof", State: "open", CIState: "unknown", Mergeability: "unknown"},
		},
	})

	if err := reviews.EnsureActiveQueueProjectionSchema(ctx, f.store); err != nil {
		t.Fatal(err)
	}
	bundle := restoreBundle(t, f)
	if _, err := Inspect(ctx, bundle.Path); err != nil {
		t.Fatal("canonical indexed projection refused", err)
	}
	if _, err := Restore(ctx, bundle.Path, filepath.Join(t.TempDir(), "verified-v3")); err != nil {
		t.Fatal("valid V3 projection could not restore", err)
	}
	for _, statement := range []string{
		`DROP INDEX review_active_queue_snapshot_revision`,
		`UPDATE review_active_queue_snapshots SET snapshot_revision=snapshot_revision+100`,
		`UPDATE review_active_queue_nodes SET contents=zeroblob(length(contents)) WHERE left_id IS NULL AND right_id IS NULL`,
		`UPDATE review_active_queue_roots SET root_id=NULL WHERE root_id IS NOT NULL`,
	} {
		candidate := restoreBundle(t, f)
		mutateBundleSQL(t, candidate.Path, statement)
		if _, err := Inspect(ctx, candidate.Path); err == nil {
			t.Fatal("accepted noncanonical projection revision", statement)
		}
	}
}

func TestSignedReviewBackupRefusesNonIntegerPendingProjectionPositions(t *testing.T) {
	f := historyInventoryRunOrderFixture(t)
	ctx := t.Context()
	if err := reviews.EnsureActiveQueueProjectionSchema(ctx, f.store); err != nil {
		t.Fatal(err)
	}
	// Recreate the exact supported predecessor shape, with valid V2 position
	// rows independently projected from retained historical facts.
	for _, ddl := range []string{
		`INSERT OR IGNORE INTO review_active_queue_positions(project_id,version_id,position,number)
		SELECT a.project_id,a.version_id,p.position,p.number FROM review_active_queue_snapshots a
		JOIN review_pulls p USING(project_id,snapshot_id)
		WHERE p.state='open' AND p.delivery_selected=1 AND NOT EXISTS (
		 SELECT 1 FROM review_retired_pulls r WHERE (r.project_id,r.snapshot_id,r.number)=(p.project_id,p.snapshot_id,p.number))`,
		`DROP TABLE review_active_queue_node_gc`,
		`DROP TABLE review_active_queue_roots`,
		`DELETE FROM review_active_queue_nodes`,
		`DROP TABLE review_active_queue_nodes`,
		`UPDATE metadata SET value='2' WHERE key='schema:review_active_queue_projection'`,
	} {
		if _, err := f.store.DB().Exec(ddl); err != nil {
			t.Fatal(err)
		}
	}

	id := strings.Repeat("9", 64)
	if err := f.store.BackgroundWrite(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO review_active_queue_versions(project_id,id,member_count,gc_pending) VALUES(?,?,2,1)`, f.project, id); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO review_active_queue_positions(project_id,version_id,position,number) VALUES(?,?,0,3)`, f.project, id)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	control := restoreBundle(t, f)
	if _, err := Inspect(ctx, control.Path); err != nil {
		t.Fatal("legitimate unlinked pending survivor refused", err)
	}
	if _, err := Restore(ctx, control.Path, filepath.Join(t.TempDir(), "valid")); err != nil {
		t.Fatal("legitimate unlinked pending survivor could not restore", err)
	}
	for _, column := range []string{"position", "number"} {
		t.Run(column, func(t *testing.T) {
			bundle := restoreBundle(t, f)
			// INTEGER affinity alone doesn't reject a fractional REAL satisfying the CHECK.
			mutateBundleSQL(t, bundle.Path, "UPDATE review_active_queue_positions SET "+column+"=1.5 WHERE project_id=? AND version_id=?", f.project, id)
			_, err := Inspect(ctx, bundle.Path)
			backupCode(t, err, "backup_invalid")
			dest := filepath.Join(t.TempDir(), "must-not-create")
			_, err = Restore(ctx, bundle.Path, dest)
			backupCode(t, err, "backup_invalid")
			if _, err := os.Stat(dest); !os.IsNotExist(err) {
				t.Fatal("invalid pending position created a restore destination", err)
			}
		})
	}
}

func TestHistoryInventoryWidePullMetadataSurvivesSignedRestore(t *testing.T) {
	f := historyInventoryAPIFixture(t)
	rev := int64(0)
	pull := reviews.PullInput{Number: 1, Title: "Wide pull metadata", State: "open", HeadSHA: strings.Repeat("a", 40),
		BaseRef: "main", BaseSHA: strings.Repeat("b", 40), CIState: "unknown", Mergeability: "unknown"}
	f.request(t, http.MethodPost, "/api/v1/projects/"+f.project+"/reviews/observations", reviews.ObservationRequest{
		ExpectedRevision: &rev, RepositoryID: 991, Source: "wide-metadata", ObservedAt: time.Now().UTC().Format(time.RFC3339Nano), Queue: []reviews.PullInput{pull}})
	want := reviews.PullDisplayMetadata{
		Diff:     &reviews.PullDiff{Files: 2147483647, Additions: 2147483647, Deletions: 2147483647},
		Branches: &reviews.PullBranches{HeadRepositoryID: 991, HeadRef: strings.Repeat("h", 218), DeliveryRef: strings.Repeat("d", 218)},
	}
	canonical, err := json.Marshal(want)
	if err != nil || len(canonical) <= 512 {
		t.Fatal("fixture must exceed the historical size cap", len(canonical), err)
	}
	pull.Diff, pull.Branches = want.Diff, want.Branches
	pull.CIState, pull.Mergeability = "", ""
	if err := f.store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
		pins, err := reviews.PinSourceMetadata(ctx, tx, f.project, []int64{pull.Number})
		if err != nil {
			return err
		}
		observed, err := reviews.PublishSourceMetadata(ctx, tx, core.Scope{ProjectID: f.project, PrincipalID: f.principal}, 991, pins, []reviews.PullInput{pull})
		if err == nil && observed.Revision != 2 {
			return fmt.Errorf("wide source observation revision %d, want 2", observed.Revision)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	var claims, claimSum int64
	if err := f.store.DB().QueryRow(`SELECT claims,sum_open_pull_numbers FROM review_topology_claims
 WHERE project_id=? AND kind='all_head' AND repository_id=? AND ref=? AND start_revision=2 AND end_revision IS NULL`,
		f.project, want.Branches.HeadRepositoryID, want.Branches.HeadRef).Scan(&claims, &claimSum); err != nil || claims != 1 || claimSum != pull.Number {
		t.Fatal("wide source observation did not publish its topology claim", claims, claimSum, err)
	}
	before := backupRows(t, f.store.DB())
	bundle := restoreBundle(t, f)
	archive := restoreTree(t, bundle.Path)
	if _, err := Inspect(t.Context(), bundle.Path); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(t.TempDir(), "wide-restored")
	if _, err := Restore(t.Context(), bundle.Path, dest); err != nil {
		t.Fatal(err)
	}
	db, err := openSnapshot(t.Context(), filepath.Join(dest, "firecontroller.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	after := backupRows(t, db)
	for _, table := range []string{"review_pull_versions", "review_pull_memberships", "review_snapshots", "review_current_pulls", "review_topology_claims"} {
		if after[table] != before[table] {
			t.Fatal("restore changed retained history", table)
		}
	}
	var raw string
	if err := db.QueryRow(`SELECT v.metadata_json FROM review_current_pulls c
 JOIN review_pull_memberships m USING(project_id,number,start_revision)
 JOIN review_pull_versions v USING(project_id,number,version_revision) WHERE c.project_id=? AND c.number=?`, f.project, pull.Number).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	got, err := reviews.ReadPullMetadata(raw, "open")
	if err != nil || raw != string(canonical) || !reflect.DeepEqual(got, want) {
		t.Fatal("restore changed wide metadata", got, err)
	}
	if !reflect.DeepEqual(archive, restoreTree(t, bundle.Path)) {
		t.Fatal("restore changed the signed source bundle")
	}
}

func TestReviewOperationalProofInventoryRoundTripAndRefusal(t *testing.T) {
	f := historyInventoryAPIFixture(t)
	ctx := t.Context()
	scope := core.Scope{ProjectID: f.project, PrincipalID: f.principal, WorkerID: f.worker}
	pull := reviews.PullInput{Number: 11, Title: "Operational proof fixture", State: "open", CIState: "unknown", Mergeability: "unknown"}
	run := reviews.RunInput{SourceRunID: "operational-proof-run", Channel: "cli", HeadSHA: strings.Repeat("a", 40), Reviewer: "Synthetic reviewer", Scope: "Retained comparison", Outcome: "completed", Attributable: true, Complete: true, StartedAt: "2026-01-01T00:00:00Z", FinishedAt: "2026-01-01T00:01:00Z", Found: 1,
		Findings: []reviews.Finding{{SourceFindingID: "operational-finding", Title: "Operational review", Severity: "low", Disposition: "unadjudicated"}}}
	attempt := reviews.Attempt{SourceAttemptID: "operational-proof-attempt", Channel: "cli", HeadSHA: run.HeadSHA, State: "completed", StartedAt: run.StartedAt, FinishedAt: run.FinishedAt, SourceRunID: run.SourceRunID}
	if err := f.store.BackgroundWrite(ctx, func(ctx context.Context, tx *sql.Tx) error {
		_, err := reviews.PublishNative(ctx, tx, scope, reviews.NativePublication{Pull: pull, Run: &run, Attempt: &attempt})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	var historicalRevision int64
	submittedProofs := []string{"null"}
	for i, note := range []string{"Documented operational resolution", "Updated verification of operational resolution"} {
		proof := reviews.OperationalProof{Note: note, Digest: fmt.Sprintf("%x", sha256.Sum256([]byte(note))), ActorID: f.principal, RecordedAt: "2026-01-01T00:03:00Z"}
		body, err := json.Marshal(proof)
		if err != nil {
			t.Fatal(err)
		}
		submittedProofs = append(submittedProofs, string(body))
		update := reviews.NativeFindingUpdate{SourceFindingID: "operational-finding", Disposition: "accepted", DecisionReason: "Operation verified", Actor: f.principal, DecidedAt: "2026-01-01T00:02:00Z",
			OperationalProof: &proof}
		if err := f.store.BackgroundWrite(ctx, func(ctx context.Context, tx *sql.Tx) error {
			receipt, changed, err := reviews.UpdateNativeAdjudication(ctx, tx, scope, reviews.NativeAdjudication{SourceRunID: run.SourceRunID, Finalized: true,
				FrozenCounts: &reviews.NativeCounts{Found: 1, Accepted: 1}, Findings: []reviews.NativeFindingUpdate{update}})
			if err == nil && !changed {
				t.Fatal("fixture did not retain a new proof version")
			}
			if i == 0 {
				historicalRevision = receipt.Revision
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("signed-roundtrip", func(t *testing.T) {
		const proofRows = `SELECT run_version_revision,operational_proof_json FROM review_finding_versions WHERE source_finding_id='operational-finding' ORDER BY run_version_revision`
		want := restoreRows(t, f.store.DB(), proofRows)
		if len(want) != len(submittedProofs) {
			t.Fatalf("retained proof versions = %d, want %d", len(want), len(submittedProofs))
		}
		for i, proof := range submittedProofs {
			if want[i][1] != proof {
				t.Fatalf("retained proof at version %v = %v, want %q", want[i][0], want[i][1], proof)
			}
		}
		if err := ValidateSource(ctx, f.dir); err != nil {
			t.Fatal("valid non-code source proof refused", err)
		}
		bundle := restoreBundle(t, f)
		if _, err := Inspect(ctx, bundle.Path); err != nil {
			t.Fatal("valid non-code proof refused", err)
		}
		destination := filepath.Join(t.TempDir(), "valid")
		if result, err := Restore(ctx, bundle.Path, destination); err != nil || result.State != "inactive" {
			t.Fatal(result, err)
		}
		sqlite, err := openSnapshot(ctx, filepath.Join(destination, "firecontroller.sqlite"))
		if err != nil {
			t.Fatal(err)
		}
		got := restoreRows(t, sqlite, proofRows)
		sqlite.Close()
		if !reflect.DeepEqual(got, want) {
			t.Fatal("restore failed to preserve native proof versions and canonical absence")
		}
	})
	const alterHistory = `UPDATE review_finding_versions SET operational_proof_json=? WHERE source_finding_id='operational-finding' AND run_version_revision=?`
	for _, bad := range []struct{ name, body string }{{"noncanonical absence", " null "}, {"wrong field type", `{"digest":false}`}} {
		t.Run(bad.name, func(t *testing.T) {
			candidate := restoreBundle(t, f)
			mutateBundleSQL(t, candidate.Path, alterHistory, bad.body, historicalRevision)
			immutable := restoreTree(t, candidate.Path)
			_, err := Inspect(ctx, candidate.Path)
			backupCode(t, err, "backup_invalid")
			refused := filepath.Join(t.TempDir(), "refused")
			_, err = Restore(ctx, candidate.Path, refused)
			backupCode(t, err, "backup_invalid")
			if _, err := os.Lstat(refused); !os.IsNotExist(err) {
				t.Fatal("refused restore created a destination", err)
			}
			if !reflect.DeepEqual(immutable, restoreTree(t, candidate.Path)) {
				t.Fatal("validation rewrote the bundle")
			}
		})
	}
	t.Run("invalid-source", func(t *testing.T) {
		if _, err := f.store.DB().Exec(alterHistory, `{"digest":false}`, historicalRevision); err != nil {
			t.Fatal(err)
		}
		backupCode(t, ValidateSource(ctx, f.dir), "backup_invalid")
		_, err := Create(ctx, f.store, f.dir, filepath.Join(t.TempDir(), "invalid-source"))
		backupCode(t, err, "backup_invalid")
	})
}

func TestReviewOperationalProofInventoryPreservesV12(t *testing.T) {
	f := historyInventoryRunOrderFixture(t)
	reconstructReviewVersionElevenForFixture(t, f.store)
	for _, statement := range []string{
		`ALTER TABLE review_pull_versions ADD COLUMN delivery_selected INTEGER NOT NULL DEFAULT 1 CHECK (delivery_selected IN (0,1))`,
		`DROP VIEW review_pulls`, reviews.HistoryReadViewSQLV12()["review_pulls"],
		`DROP VIEW review_runs`, reviews.HistoryReadViewSQLV12()["review_runs"],
		`UPDATE metadata SET value='12' WHERE key='schema:reviews'`,
	} {
		if _, err := f.store.DB().Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	ctx := t.Context()
	if err := ValidateSource(ctx, f.dir); err != nil {
		t.Fatal(err)
	}
	bundle := restoreBundle(t, f)
	if _, err := Inspect(ctx, bundle.Path); err != nil {
		t.Fatal(err)
	}
	destination := filepath.Join(t.TempDir(), "v12")
	if result, err := Restore(ctx, bundle.Path, destination); err != nil || result.State != "inactive" {
		t.Fatal(result, err)
	}
	db, err := openSnapshot(ctx, filepath.Join(destination, "firecontroller.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var version, columns int
	if err := db.QueryRow(`SELECT (SELECT value FROM metadata WHERE key='schema:reviews'), (SELECT count(*) FROM pragma_table_info('review_finding_versions') WHERE name='operational_proof_json')`).Scan(&version, &columns); err != nil || version != 12 || columns != 0 {
		t.Fatal("older schema was not preserved", version, columns, err)
	}
}

func TestHistoryInventoryRunOrderBasisSignedRoundTrip(t *testing.T) {
	f := historyInventoryAPIFixture(t)
	ctx := t.Context()
	path := "/api/v1/projects/" + f.project + "/reviews"
	head := strings.Repeat("a", 40)
	pull := reviews.PullInput{Number: 11, Title: "Ordering witness", State: "open", HeadSHA: head, BaseRef: "main", BaseSHA: strings.Repeat("b", 40), CIState: "success", Mergeability: "mergeable"}
	observe := func(rev int64, pull reviews.PullInput) map[string]any {
		return f.request(t, http.MethodPost, path+"/observations", reviews.ObservationRequest{ExpectedRevision: &rev, RepositoryID: 991, Source: "synthetic-delivery-source", ObservedAt: time.Now().UTC().Format(time.RFC3339Nano), Queue: []reviews.PullInput{pull}})
	}
	observe(0, pull)
	// Use the actual worker report owner API, not fabricated projection rows.
	f.request(t, http.MethodPost, path+"/subagent-reports", reviews.SubagentRecordRequest{PullNumber: 11, HeadSHA: head, Reviewer: "Independent reviewer", Scope: "Retained ordering basis", StartedAt: "2026-01-01T02:00:00Z", FinishedAt: "2026-01-01T02:01:00Z", Findings: []reviews.SubagentFindingInput{}})
	pull.Runs = []reviews.RunInput{{SourceRunID: "delivery-newest", Channel: "manual", HeadSHA: head, Reviewer: "Delivery", Scope: "H6 roundtrip", Outcome: "completed", Complete: true, Attributable: true, StartedAt: "2026-01-01T03:00:00Z", FinishedAt: "2026-01-01T03:01:00Z"}}
	observe(2, pull)
	before := backupRows(t, f.store.DB())
	var n int
	if err := f.store.DB().QueryRowContext(ctx, `SELECT count(*) FROM review_run_order_bases WHERE project_id=? AND pull_number=11`, f.project).Scan(&n); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	bundle := restoreBundle(t, f)
	if _, err := Inspect(ctx, bundle.Path); err != nil {
		t.Fatal(err)
	}
	destination := filepath.Join(t.TempDir(), "inactive")
	if _, err := Restore(ctx, bundle.Path, destination); err != nil {
		t.Fatal(err)
	}
	dst, err := openSnapshot(ctx, filepath.Join(destination, "firecontroller.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer dst.Close()
	if err := reviews.ValidateRunOrderBasis(ctx, dst); err != nil {
		t.Fatal(err)
	}
	if err := reviews.ValidateCurrentNonworkerFront(ctx, dst); err != nil {
		t.Fatal(err)
	}
	if err := dst.QueryRowContext(ctx, `SELECT count(*) FROM review_nonworker_run_front WHERE project_id=? AND pull_number=11`, f.project).Scan(&n); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	after := backupRows(t, dst)
	for _, table := range []string{"review_run_order_bases", "review_run_order_transitions", "review_worker_run_front", "review_worker_run_totals", "review_delivery_child_candidates", "review_run_memberships", "review_nonworker_front_pulls", "review_nonworker_run_front"} {
		if a, ok := after[table]; !ok || a != before[table] {
			t.Fatalf("restore changed %s", table)
		}
	}
}

func TestSignedQueueWindowCacheEpochRequiresExactTriggers(t *testing.T) {
	f := historyInventoryRunOrderFixture(t)
	ctx := t.Context()
	bundle := restoreBundle(t, f)
	if _, err := Inspect(ctx, bundle.Path); err != nil {
		t.Fatal(err)
	}
	if _, err := Restore(ctx, bundle.Path, filepath.Join(t.TempDir(), "window-epoch-restored")); err != nil {
		t.Fatal(err)
	}
	for _, invalid := range []string{
		`DROP TRIGGER review_pull_versions_window_update`,
		`INSERT INTO metadata(key,value) VALUES('review:queue_window_epoch','bad-generation')`,
	} {
		bundle := restoreBundle(t, f)
		mutateBundleSQL(t, bundle.Path, invalid)
		if _, err := Inspect(ctx, bundle.Path); err == nil {
			t.Fatalf("cache invalidation authority accepted %s", invalid)
		}
	}
}
