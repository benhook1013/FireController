package backup

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/FireController-FireDevOps/FireController/internal/core"
	"github.com/FireController-FireDevOps/FireController/internal/reviewexec"
	"github.com/FireController-FireDevOps/FireController/internal/reviewprocess"
	"github.com/FireController-FireDevOps/FireController/internal/reviewprovider"
	"github.com/FireController-FireDevOps/FireController/internal/reviewruntime"
)

func backupCode(t *testing.T, err error, code string) {
	t.Helper()
	var e *core.Error
	if !errors.As(err, &e) || e.Code != code {
		t.Fatalf("wanted safe %s, got %v", code, err)
	}
}
func backupRows(t *testing.T, db *sql.DB) map[string]string {
	t.Helper()
	rows, err := db.Query(`SELECT name FROM sqlite_schema WHERE type='table' AND name NOT LIKE 'sqlite_%' ORDER BY name`)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for rows.Next() {
		var name string
		if rows.Scan(&name) != nil {
			t.Fatal("table names unavailable")
		}
		names = append(names, name)
	}
	rows.Close()
	out := map[string]string{}
	for _, name := range names {
		items := restoreRows(t, db, `SELECT * FROM "`+name+`"`)
		var encoded []string
		for _, row := range items {
			b, err := json.Marshal(row)
			if err != nil {
				t.Fatal(err)
			}
			encoded = append(encoded, string(b))
		}
		sort.Strings(encoded)
		h := sha256.Sum256([]byte(strings.Join(encoded, "\n")))
		out[name] = hex.EncodeToString(h[:])
	}
	return out
}
func bundleNativeReferences(t *testing.T, f *restoreFixture) (string, string) {
	t.Helper()
	return bundleNativeReferencesWithCLIRecovery(t, f, 0)
}

func bundleNativeReferencesWithCLIRecovery(t *testing.T, f *restoreFixture, recoveryVersion int) (string, string) {
	t.Helper()
	ctx := t.Context()
	e, err := reviewexec.New(f.store, []reviewexec.Capability{{ID: "restore-cap", Provider: "coderabbit", Account: "fixture-account", Channels: []string{"hosted"}, Fingerprint: strings.Repeat("f", 64)}, {ID: "bundle-cli", Provider: "coderabbit", Account: "cli-account", Channels: []string{"cli"}}}, reviewexec.WithNativeProjection())
	if err != nil {
		t.Fatal(err)
	}
	var queryAttempt string
	if err = f.store.DB().QueryRow(`SELECT attempt_id FROM review_hosted_allowance_queries LIMIT 1`).Scan(&queryAttempt); err != nil {
		t.Fatal(err)
	}
	query, err := e.ReadHostedAllowanceQuery(ctx, f.project, queryAttempt)
	if err != nil {
		t.Fatal(err)
	}
	hs, err := reviewruntime.NewHostedCaptureStore(filepath.Join(f.dir, "hosted-review-captures"))
	if err != nil {
		t.Fatal(err)
	}
	at := time.Now().UTC()
	intent := reviewprovider.HostedTriggerIntent{OperationID: query.OperationID, AttemptID: queryAttempt, HeadSHA: query.Anchor.CandidateSHA}
	ref, err := hs.Save(ctx, queryAttempt, reviewruntime.HostedCaptureRecord{RepositoryID: 991, Repository: "synthetic/restore", PullNumber: 2, Intent: intent, PostingActor: query.PostingActor, ProviderActor: query.ProviderActor, EarliestPosting: at, StartedAt: at, FinishedAt: at, Snapshot: reviewprovider.HostedPublicationSnapshot{IssueComments: []reviewprovider.IssueComment{}, Reviews: []reviewprovider.HostedReview{}, ReviewComments: []reviewprovider.ReviewComment{}, ObservedAt: at, Complete: true}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = e.RecordHostedObservation(ctx, f.project, queryAttempt, reviewexec.HostedObservationInput{Kind: "allowance_query", CaptureID: ref.ID, CaptureSHA256: ref.SHA256, CaptureBytes: ref.Bytes, StartedAt: at.Format(time.RFC3339Nano), FinishedAt: at.Format(time.RFC3339Nano), ObservedAt: at.Format(time.RFC3339Nano), ExpectedAnchor: query.Anchor, Intent: query.Intent})
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("POST", "/", nil)
	r.SetPathValue("project_id", f.project)
	r.Header.Set("Authorization", "Bearer "+f.token)
	r.Header.Set("X-FC-Instance", f.store.InstanceID())
	r.Header.Set("X-FC-Worker", f.worker)
	scope, err := f.store.AdminScope(r)
	if err != nil {
		t.Fatal(err)
	}
	previous := int64(1)
	if _, err := e.Configure(ctx, scope, "bundle-config", reviewexec.Configuration{ExpectedRevision: &previous, CapabilityID: "bundle-cli", Mode: "independent", Queue: []int64{2, 4}, Channels: []string{"cli"}}); err != nil {
		t.Fatal(err)
	}
	raw, err := e.Enqueue(ctx, scope, "bundle-cli-review", reviewexec.Request{ExpectedConfigurationRevision: 2, PullNumber: 4, Channel: "cli", HeadSHA: strings.Repeat("a", 40)})
	if err != nil {
		t.Fatal(err)
	}
	var receipt reviewexec.Receipt
	json.Unmarshal(raw, &receipt)
	attempt, err := e.StartAttempt(ctx, f.project, receipt.ID)
	if err != nil {
		t.Fatal(err)
	}
	anchor := query.Anchor
	anchor.PullNumber = 4
	attempt, err = e.Admit(ctx, f.project, attempt.ID, attempt.Revision, anchor, "")
	if err != nil {
		t.Fatal(err)
	}
	cli, err := reviewruntime.NewCaptureStore(filepath.Join(f.dir, "review-captures"))
	if err != nil {
		t.Fatal(err)
	}
	at = time.Now().UTC()
	capture := reviewprocess.Capture{Stdout: []byte("synthetic captured raw bytes"), Started: true}
	parsed := reviewprovider.ParsedReview{Outcome: "completed", Complete: true, Findings: []reviewprovider.ParsedFinding{}, ReviewedFiles: []string{"example.go"}}
	if recoveryVersion != 0 {
		comparison, workspace := "refs/firecontroller/review-base/"+attempt.ID, "/fixture/archive/worktree"
		var out strings.Builder
		wire := json.NewEncoder(&out)
		if err := wire.Encode(map[string]string{"type": "review_context", "reviewType": "committed", "currentBranch": "HEAD", "baseBranch": comparison, "workingDirectory": workspace}); err != nil {
			t.Fatal(err)
		}
		if err := wire.Encode(map[string]any{"type": "complete", "status": "review_completed", "outcome": "completed", "findings": 0, "reviewedFiles": []string{"example.go", "docs/guide.md"}}); err != nil {
			t.Fatal(err)
		}
		capture.Stdout = []byte(out.String())
		capture.Exited = recoveryVersion == 3
		parsed, err = reviewprovider.ParseCLIReview(capture.Stdout, capture.ExitCode, reviewprovider.CLIContext{BaseBranch: comparison, WorkingDirectory: workspace})
		if err != nil || !parsed.Complete {
			t.Fatal("genuine synthetic CLI transcript did not parse", err)
		}
	}
	captureRef, err := cli.Save(ctx, attempt.ID, reviewruntime.CaptureRecord{Capture: capture, StartedAt: at, FinishedAt: at})
	if err != nil {
		t.Fatal(err)
	}
	input := reviewexec.ReviewEvidenceInput{CaptureID: captureRef.ID, CaptureSHA256: captureRef.SHA256, CaptureBytes: captureRef.Bytes, StartedAt: at.Format(time.RFC3339Nano), FinishedAt: at.Format(time.RFC3339Nano), ExpectedAnchor: anchor, Review: parsed}
	if recoveryVersion != 0 {
		input.Review = reviewprovider.ParsedReview{Outcome: "uncertain", Findings: []reviewprovider.ParsedFinding{}, ReviewedFiles: []string{}}
	}
	if _, err = e.RecordReviewEvidence(ctx, f.project, attempt.ID, input); err != nil {
		t.Fatal(err)
	}
	if recoveryVersion != 0 {
		attempt, err = e.Advance(ctx, f.project, attempt.ID, attempt.Revision, "uncertain", "capture_invalid", "")
		if err != nil {
			t.Fatal(err)
		}
		input.Review = parsed
		if _, err = e.RecoverInvalidCLIProjection(ctx, f.project, attempt.ID, attempt.Revision, input); err != nil {
			t.Fatal(err)
		}
	}
	return "review-captures/" + attempt.ID + ".json", "hosted-review-captures/" + queryAttempt + "-hosted-" + ref.SHA256 + ".json"
}
func TestBundleCreateInspectFullStateReferencesAndForensicFiles(t *testing.T) {
	f := newRestoreFixture(t)
	cli, hosted := bundleNativeReferences(t, f)
	before := backupRows(t, f.store.DB())
	// Unrelated private files and caches must never leak into the bundle.
	if err := os.WriteFile(filepath.Join(f.dir, "review-captures", ".capture-pending"), []byte("partial"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.dir, "review-captures", "unrelated-secret"), []byte("excluded"), 0600); err != nil {
		t.Fatal(err)
	}
	created, err := Create(t.Context(), f.store, f.dir, filepath.Join(t.TempDir(), "bundles"))
	if err != nil {
		t.Fatal(err)
	}
	if created.State != "complete" || created.ArtifactCount != 4 || created.SourceInstanceID != f.store.InstanceID() {
		t.Fatal(created)
	}
	inspected, err := Inspect(t.Context(), created.Path)
	if err != nil || inspected.State != "verified" || inspected.DatabaseBytes != created.DatabaseBytes || inspected.ArtifactCount != 4 {
		t.Fatal(inspected, err)
	}
	m, err := inspectManifest(t.Context(), created.Path)
	if err != nil {
		t.Fatal(err)
	}
	paths := map[string]bool{}
	for _, a := range m.Artifacts {
		paths[a.Path] = true
	}
	if !paths[cli] || !paths[hosted] {
		t.Fatal("referenced source missing")
	}
	if _, err = os.Lstat(filepath.Join(created.Path, "bootstrap-admin.token")); !os.IsNotExist(err) {
		t.Fatal("credential copied")
	}
	snapshot, err := openSnapshot(t.Context(), filepath.Join(created.Path, "firecontroller.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	after := backupRows(t, snapshot)
	snapshot.Close()
	if !reflect.DeepEqual(before, after) || !reflect.DeepEqual(before, backupRows(t, f.store.DB())) {
		t.Fatal("backup changed or dropped canonical records")
	}
	tree := restoreTree(t, created.Path)
	for i := 0; i < 2; i++ {
		if _, err = Inspect(t.Context(), created.Path); err != nil {
			t.Fatal(err)
		}
	}
	if !reflect.DeepEqual(tree, restoreTree(t, created.Path)) {
		t.Fatal("inspection mutated bundle")
	}
	if b, _ := json.Marshal(inspected); len(b)+1 > 4096 || strings.Contains(string(b), "retained CLI forensic output") || strings.Contains(string(b), f.token) {
		t.Fatal("summary private or oversized")
	}
	// The snapshot and files are independent of every source-side directory.
	if err = f.store.Close(); err != nil {
		t.Fatal(err)
	}
	if err = os.RemoveAll(f.dir); err != nil {
		t.Fatal(err)
	}
	if _, err = Inspect(t.Context(), created.Path); err != nil {
		t.Fatal("bundle depends on source", err)
	}
}
func TestBundlePreservesJobsWithAnOpaqueStoredProjectID(t *testing.T) {
	f := newRestoreFixture(t)
	ctx := t.Context()
	project := "namespace:jobs-" + strings.Repeat("x", 115)
	if len(project) <= 128 {
		t.Fatal("fixture must exceed the browser project identity bound")
	}
	tx, err := f.store.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	const name = "Opaque Jobs project"
	if _, err = tx.ExecContext(ctx, `INSERT INTO projects(id,name,github_repository_id,repository) VALUES(?,?,?,?)`, project, name, 992, "synthetic/opaque-jobs"); err != nil {
		t.Fatal(err)
	}
	handle, err := core.AssignProjectHandle(ctx, tx, project, name, "")
	if err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	wide := *f
	wide.worker = ""
	base := "/api/v1/projects/" + handle + "/jobs"
	created := wide.request(t, "POST", base, map[string]any{"title": "Ordinary retained job"})
	job := base + "/" + created["id"].(string)
	wide.request(t, "PATCH", job, map[string]any{
		"expected_revision": 1, "progress": map[string]any{"summary": "Ordinary progress"},
	})
	wide.request(t, "PUT", job+"/summary", map[string]any{
		"expected_job_revision": 2, "expected_revision": 0, "title": "Ordinary summary", "body": "Retained body",
	})
	if got := wide.request(t, "GET", job, nil)["project_id"]; got != project {
		t.Fatalf("job lost opaque project identity: %v", got)
	}
	history := wide.request(t, "GET", job+"/progress/history", nil)["items"].([]any)
	if len(history) != 1 || history[0].(map[string]any)["project_id"] != project {
		t.Fatal("progress history lost opaque project identity")
	}
	bundle, err := Create(ctx, f.store, f.dir, filepath.Join(t.TempDir(), "opaque-bundles"))
	if err != nil {
		t.Fatal(err)
	}
	if inspected, err := Inspect(ctx, bundle.Path); err != nil || inspected.State != "verified" {
		t.Fatalf("valid opaque project backup not verified: %+v, %v", inspected, err)
	}
}

func TestBundlePreservesRecognizedMalformedForensicsWithoutCredit(t *testing.T) {
	f := newRestoreFixture(t)
	id := core.NewID("review_attempt")
	path := filepath.Join(f.dir, "review-captures", id+".json")
	raw := []byte("old or malformed raw diagnostic, not interpreted")
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	created, err := Create(t.Context(), f.store, f.dir, filepath.Join(t.TempDir(), "bundles"))
	if err != nil {
		t.Fatal(err)
	}
	copied, err := os.ReadFile(filepath.Join(created.Path, "review-captures", id+".json"))
	if err != nil || string(copied) != string(raw) {
		t.Fatal("forensic bytes discarded", err)
	}
	var n int
	if err = f.store.DB().QueryRow(`SELECT count(*) FROM review_execution_evidence`).Scan(&n); err != nil || n != 0 {
		t.Fatal("file gained credit", err)
	}
}
func TestBundleFailureCleansOwnReservationPreservesExistingAndSource(t *testing.T) {
	f := newRestoreFixture(t)
	cli, _ := bundleNativeReferences(t, f)
	root := filepath.Join(t.TempDir(), "bundles")
	created, err := Create(t.Context(), f.store, f.dir, root)
	if err != nil {
		t.Fatal(err)
	}
	existing := restoreTree(t, created.Path)
	before := backupRows(t, f.store.DB())
	if err = os.Remove(filepath.Join(f.dir, filepath.FromSlash(cli))); err != nil {
		t.Fatal(err)
	}
	_, err = Create(t.Context(), f.store, f.dir, root)
	backupCode(t, err, "backup_invalid")
	entries, err := os.ReadDir(root)
	if err != nil || len(entries) != 1 || entries[0].Name() != created.ID {
		t.Fatal("failed reservation remains", err)
	}
	if !reflect.DeepEqual(existing, restoreTree(t, created.Path)) || !reflect.DeepEqual(before, backupRows(t, f.store.DB())) {
		t.Fatal("failed backup rewrote previous bundle/source")
	}
}
func TestBundleRejectsUnsafeDestinationsMismatchedSourceAndCancellation(t *testing.T) {
	f := newRestoreFixture(t)
	for _, destination := range []string{f.dir, filepath.Join(f.dir, "nested"), filepath.Dir(f.dir)} {
		_, err := Create(t.Context(), f.store, f.dir, destination)
		backupCode(t, err, "backup_invalid")
	}
	sibling := newRestoreFixture(t)
	_, err := Create(t.Context(), f.store, sibling.dir, filepath.Join(t.TempDir(), "bundles"))
	backupCode(t, err, "backup_invalid")
	link := filepath.Join(t.TempDir(), "link")
	target := filepath.Join(t.TempDir(), "private")
	if os.Mkdir(target, 0700) != nil || os.Symlink(target, link) != nil {
		t.Fatal("link fixture")
	}
	_, err = Create(t.Context(), f.store, f.dir, link)
	backupCode(t, err, "backup_invalid")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	destination := filepath.Join(t.TempDir(), "never-created")
	_, err = Create(ctx, f.store, f.dir, destination)
	backupCode(t, err, "backup_unavailable")
	if _, err = os.Lstat(destination); !os.IsNotExist(err) {
		t.Fatal("canceled creation touched destination")
	}
}
func TestBundleReadOnlyPreflightNeverBootstrapsOrMigrates(t *testing.T) {
	for _, kind := range []string{"missing", "empty", "foreign"} {
		t.Run(kind, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "selected")
			if os.Mkdir(dir, 0700) != nil {
				t.Fatal("mkdir")
			}
			path := filepath.Join(dir, "firecontroller.sqlite")
			if kind == "empty" {
				if os.WriteFile(path, nil, 0600) != nil {
					t.Fatal("empty")
				}
			}
			if kind == "foreign" {
				if os.WriteFile(path, []byte("foreign bytes"), 0600) != nil {
					t.Fatal("foreign")
				}
			}
			before, _ := os.ReadFile(path)
			backupCode(t, ValidateSource(t.Context(), dir), "backup_invalid")
			after, _ := os.ReadFile(path)
			if string(before) != string(after) {
				t.Fatal("preflight changed bytes")
			}
			if _, err := os.Lstat(filepath.Join(dir, "bootstrap-admin.token")); !os.IsNotExist(err) {
				t.Fatal("preflight bootstrapped")
			}
		})
	}
	f := newRestoreFixture(t)
	before := backupRows(t, f.store.DB())
	if err := ValidateSource(t.Context(), f.dir); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before, backupRows(t, f.store.DB())) {
		t.Fatal("preflight mutated source")
	}
}

func TestCreateFromDirectoryDuringUncommittedWriter(t *testing.T) {
	f := newRestoreFixture(t)
	bundleNativeReferences(t, f)
	before := backupRows(t, f.store.DB())
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	writer, err := f.store.DB().Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	if _, err = writer.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = writer.ExecContext(context.Background(), `ROLLBACK`) }()
	if _, err = writer.ExecContext(ctx, `UPDATE jobs SET brief='Uncommitted writer change'`); err != nil {
		t.Fatal(err)
	}
	created, err := CreateFromDirectory(ctx, f.dir, filepath.Join(t.TempDir(), "bundles"))
	if err != nil {
		t.Fatalf("read-only backup contended with the held writer: %v", err)
	}
	if created.State != "complete" || created.SourceInstanceID != f.store.InstanceID() {
		t.Fatal("backup identity or state changed")
	}
	// The same transaction is still owned: backup must neither wait for its
	// commit nor roll it back, and cannot include its uncommitted records.
	var brief string
	if err = writer.QueryRowContext(ctx, `SELECT brief FROM jobs LIMIT 1`).Scan(&brief); err != nil || brief != "Uncommitted writer change" {
		t.Fatal("backup disturbed the writer transaction", err)
	}
	if !reflect.DeepEqual(before, backupRows(t, f.store.DB())) {
		t.Fatal("backup changed committed source history")
	}
	snapshot, err := openSnapshot(ctx, filepath.Join(created.Path, "firecontroller.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer snapshot.Close()
	if !reflect.DeepEqual(before, backupRows(t, snapshot)) {
		t.Fatal("snapshot did not preserve precisely the committed prefix")
	}
	verified, err := Inspect(ctx, created.Path)
	if err != nil || verified.State != "verified" || verified.ArtifactCount != created.ArtifactCount {
		t.Fatal("read-only snapshot is not a complete verified bundle", err)
	}
	if _, err = writer.ExecContext(ctx, `ROLLBACK`); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before, backupRows(t, f.store.DB())) {
		t.Fatal("source history changed after rollback")
	}
}

func TestCreateFromDirectoryInvalidSourceNeverBootstraps(t *testing.T) {
	for _, kind := range []string{"missing-directory", "missing-database", "empty", "foreign"} {
		t.Run(kind, func(t *testing.T) {
			selected := filepath.Join(t.TempDir(), "source")
			if kind != "missing-directory" {
				if err := os.Mkdir(selected, 0700); err != nil {
					t.Fatal(err)
				}
			}
			path := filepath.Join(selected, "firecontroller.sqlite")
			if kind == "empty" || kind == "foreign" {
				if err := os.WriteFile(path, nil, 0600); err != nil {
					t.Fatal(err)
				}
				if kind == "foreign" {
					db, err := sql.Open("sqlite", path)
					if err != nil {
						t.Fatal(err)
					}
					_, err = db.Exec(`CREATE TABLE foreign_data (value TEXT); INSERT INTO foreign_data VALUES ('preserved')`)
					db.Close()
					if err != nil {
						t.Fatal(err)
					}
				}
			}
			before, _ := os.ReadFile(path)
			destination := filepath.Join(t.TempDir(), "never-created")
			_, err := CreateFromDirectory(t.Context(), selected, destination)
			backupCode(t, err, "backup_invalid")
			after, _ := os.ReadFile(path)
			if !reflect.DeepEqual(before, after) {
				t.Fatal("invalid source bytes changed")
			}
			if _, err := os.Lstat(destination); !os.IsNotExist(err) {
				t.Fatal("invalid source created a backup destination")
			}
			if _, err := os.Lstat(filepath.Join(selected, "bootstrap-admin.token")); !os.IsNotExist(err) {
				t.Fatal("invalid source bootstrapped a credential")
			}
			if kind == "missing-directory" || kind == "missing-database" {
				if _, err := os.Lstat(path); !os.IsNotExist(err) {
					t.Fatal("missing source initialized a database")
				}
			}
		})
	}
}
