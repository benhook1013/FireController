package backup

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/FireController-FireDevOps/FireController/internal/reviewexec"
	"github.com/FireController-FireDevOps/FireController/internal/reviewprovider"
)

func TestActivityEvidenceCurrentSchemaBackup(t *testing.T) {
	store, dir := historyInventoryFixture(t)
	if err := reviewexec.EnsureSchema(t.Context(), store); err != nil {
		t.Fatal(err)
	}
	bundle, err := Create(t.Context(), store, dir, filepath.Join(t.TempDir(), "bundles"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Inspect(t.Context(), bundle.Path); err != nil {
		t.Fatal(err)
	}
}

func TestHostedSubmissionEvidenceSchemaBackupRestore(t *testing.T) {
	f := newRestoreFixture(t)
	e, err := reviewexec.New(f.store, []reviewexec.Capability{{ID: "restore-cap", Provider: "coderabbit", Account: "fixture-account", Channels: []string{"hosted"}, Fingerprint: strings.Repeat("f", 64)}}, reviewexec.WithNativeProjection())
	if err != nil {
		t.Fatal(err)
	}
	var id string
	var revision int64
	if err := f.store.DB().QueryRow(`SELECT id,revision FROM review_execution_attempts WHERE state='preparing'`).Scan(&id, &revision); err != nil {
		t.Fatal(err)
	}
	query, err := e.ReadHostedAllowanceQuery(t.Context(), f.project, id)
	if err != nil {
		t.Fatal(err)
	}
	intent, err := reviewprovider.HostedTriggerBody(reviewprovider.HostedTriggerIntent{OperationID: query.OperationID, AttemptID: id, HeadSHA: query.Anchor.CandidateSHA})
	if err != nil {
		t.Fatal(err)
	}
	a, err := e.Admit(t.Context(), f.project, id, revision, query.Anchor, intent)
	if err != nil {
		t.Fatal(err)
	}
	a, err = e.Advance(t.Context(), f.project, id, a.Revision, "active", "trigger_recovered", "101")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	trigger := reviewprovider.HostedTriggerRecovery{State: "adopted", CommentID: 101, CreatedAt: now.Truncate(time.Second)}
	if err := e.RecordHostedSubmissionEvidence(t.Context(), f.project, id, query.Anchor, trigger, now); err != nil {
		t.Fatal(err)
	}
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
	var submitted string
	if err := db.QueryRow(`SELECT submitted_at FROM review_hosted_submission_evidence WHERE attempt_id=? AND trigger_id='101'`, id).Scan(&submitted); err != nil || submitted != trigger.CreatedAt.Format(time.RFC3339Nano) {
		t.Fatalf("restore lost request timestamp: %s %v", submitted, err)
	}
	bad := restoreBundle(t, f)
	mutateBundleSQL(t, bad.Path, `UPDATE review_hosted_submission_evidence SET trigger_id='102'`)
	if _, err := Inspect(t.Context(), bad.Path); err == nil {
		t.Fatal("accepted a receipt for a different trigger")
	}
}
