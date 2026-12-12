package backup

import (
	"encoding/json"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/FireController-FireDevOps/FireController/internal/reviewexec"
	"github.com/FireController-FireDevOps/FireController/internal/reviewprocess"
	"github.com/FireController-FireDevOps/FireController/internal/reviewprovider"
	"github.com/FireController-FireDevOps/FireController/internal/reviewruntime"
)

// Complete actual locally captured native work; imported dashboard records in
// the existing fixture cannot create an operation proof or supply its credit.
// The pending branch retains a genuine undecided finding because a complete
// zero-finding capture finalizes when its attempt settles.
func comparisonInventoryFixture(t *testing.T, ready bool) *restoreFixture {
	t.Helper()
	f := newRestoreFixture(t)
	bundleNativeReferences(t, f)
	e, err := reviewexec.New(f.store, []reviewexec.Capability{{ID: "restore-cap", Provider: "coderabbit", Account: "fixture-account", Channels: []string{"hosted"}, Fingerprint: strings.Repeat("f", 64)}, {ID: "bundle-cli", Provider: "coderabbit", Account: "cli-account", Channels: []string{"cli"}}}, reviewexec.WithNativeProjection())
	if err != nil {
		t.Fatal(err)
	}
	scope := routePolicyInventoryScope(t, f)
	var id, evidenceID string
	var revision int64
	if err := f.store.DB().QueryRow(`SELECT a.id,a.revision,e.id FROM review_execution_attempts a JOIN review_operations o ON o.id=a.operation_id JOIN review_execution_evidence e ON e.attempt_id=a.id WHERE o.channel='cli'`).Scan(&id, &revision, &evidenceID); err != nil {
		t.Fatal(err)
	}
	a, err := e.Advance(t.Context(), f.project, id, revision, "completed", "fixture-captured", "")
	if err != nil {
		t.Fatal(err)
	}
	state, err := e.ReadReviewAdjudication(t.Context(), scope, evidenceID)
	if err != nil || !state.Finalized || state.Revision != 1 || state.FrozenCounts == nil || *state.FrozenCounts != (reviewexec.FindingCounts{}) {
		t.Fatal("complete zero-finding capture did not finalize on settlement", state, err)
	}
	if !ready {
		raw, err := e.Enqueue(t.Context(), scope, "comparison-inventory-pending-review", reviewexec.Request{ExpectedConfigurationRevision: 2, PullNumber: 4, Channel: "cli", HeadSHA: strings.Repeat("d", 40)})
		if err != nil {
			t.Fatal(err)
		}
		var receipt reviewexec.Receipt
		if err := json.Unmarshal(raw, &receipt); err != nil {
			t.Fatal("invalid pending native operation receipt", err)
		}
		pendingAttempt, err := e.StartAttempt(t.Context(), f.project, receipt.ID)
		if err != nil {
			t.Fatal(err)
		}
		at := time.Now().UTC()
		pendingAnchor := *a.Anchor
		pendingAnchor.CandidateSHA = strings.Repeat("d", 40)
		pendingAnchor.PatchSHA256 = strings.Repeat("e", 64)
		pendingAnchor.ObservedAt = at.Format(time.RFC3339Nano)
		pendingAttempt, err = e.Admit(t.Context(), f.project, pendingAttempt.ID, pendingAttempt.Revision, pendingAnchor, "")
		if err != nil {
			t.Fatal(err)
		}
		captures, err := reviewruntime.NewCaptureStore(filepath.Join(f.dir, "review-captures"))
		if err != nil {
			t.Fatal(err)
		}
		ref, err := captures.Save(t.Context(), pendingAttempt.ID, reviewruntime.CaptureRecord{Capture: reviewprocess.Capture{Stdout: []byte("synthetic unresolved comparison finding"), Started: true}, StartedAt: at, FinishedAt: at})
		if err != nil {
			t.Fatal(err)
		}
		pendingEvidence, err := e.RecordReviewEvidence(t.Context(), f.project, pendingAttempt.ID, reviewexec.ReviewEvidenceInput{CaptureID: ref.ID, CaptureSHA256: ref.SHA256, CaptureBytes: ref.Bytes, StartedAt: at.Format(time.RFC3339Nano), FinishedAt: at.Format(time.RFC3339Nano), ExpectedAnchor: pendingAnchor, Review: reviewprovider.ParsedReview{Outcome: "completed", Complete: true, ReportedFindings: 1, Findings: []reviewprovider.ParsedFinding{{Title: "Synthetic unresolved comparison finding", Detail: "Retained undecided source evidence", Severity: "low"}}, ReviewedFiles: []string{"example.go"}}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err = e.Advance(t.Context(), f.project, pendingAttempt.ID, pendingAttempt.Revision, "completed", "fixture-pending-capture", ""); err != nil {
			t.Fatal(err)
		}
		pendingState, err := e.ReadReviewAdjudication(t.Context(), scope, pendingEvidence.ID)
		if err != nil || pendingState.Finalized || pendingState.Revision != 0 || pendingState.FrozenCounts != nil || len(pendingState.Findings) != 1 || pendingState.Findings[0].Disposition != "unadjudicated" {
			t.Fatal("genuine undecided finding did not remain pending after settlement", pendingState, err)
		}
	}
	anchor := a.Anchor
	plan := reviewexec.SourcePlan{Repository: reviewprovider.Repository{ID: anchor.RepositoryID, FullName: anchor.Repository, DefaultBranch: "main"}, Pull: reviewprovider.Pull{Number: anchor.PullNumber, RepositoryID: anchor.RepositoryID, State: "open", HeadSHA: anchor.CandidateSHA, BaseSHA: anchor.BaseSHA, BaseRef: anchor.BaseRef, ChangedFiles: 1}, ParentSHA: anchor.ParentSHA, ObservedAt: anchor.ObservedAt}
	got, err := e.Comparison(t.Context(), f.project, plan, "cli")
	if err != nil || got != (reviewexec.ComparisonState{Covered: true, Pending: !ready, RoundsConfigured: true}) {
		t.Fatal("genuine native comparison fixture", got, err)
	}
	if err := reviewexec.ValidateComparisonProofs(t.Context(), f.store.DB()); err != nil {
		t.Fatal("genuine completed proof failed validation", err)
	}
	return f
}

func TestComparisonInventoryCapturedReadyRoundTripIsReadOnly(t *testing.T) {
	f := comparisonInventoryFixture(t, true)
	before := backupRows(t, f.store.DB())
	bundle := restoreBundle(t, f)
	immutable := restoreTree(t, bundle.Path)
	if _, err := Inspect(t.Context(), bundle.Path); err != nil {
		t.Fatal(err)
	}
	destination := filepath.Join(t.TempDir(), "inactive-native-proof")
	if _, err := Restore(t.Context(), bundle.Path, destination); err != nil {
		t.Fatal(err)
	}
	db, err := openSnapshot(t.Context(), filepath.Join(destination, "firecontroller.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := reviewexec.ValidateComparisonProofs(t.Context(), db); err != nil {
		t.Fatal("restore invalidated historic native readiness", err)
	}
	retained := backupRows(t, db)
	for table, rows := range before {
		if table != "metadata" && table != "credentials" && retained[table] != rows {
			t.Fatalf("restore changed native proof authority or retained records: %s", table)
		}
	}
	if !reflect.DeepEqual(before, backupRows(t, f.store.DB())) || !reflect.DeepEqual(immutable, restoreTree(t, bundle.Path)) {
		t.Fatal("create / inspect / restore changed source or immutable bundle")
	}
}

func TestComparisonInventoryImportedHistoryCreatesNoNativeProof(t *testing.T) {
	f := newRestoreFixture(t)
	var proofs, imported int
	if err := f.store.DB().QueryRow(`SELECT count(*) FROM review_comparison_proofs`).Scan(&proofs); err != nil || proofs != 0 {
		t.Fatal("imported completed / finalized dashboard history created native proof", proofs, err)
	}
	if err := f.store.DB().QueryRow(`SELECT count(*) FROM review_run_versions WHERE finalized=1`).Scan(&imported); err != nil || imported == 0 {
		t.Fatal("fixture lacks retained imported finalized history", imported, err)
	}
	bundle := restoreBundle(t, f)
	if _, err := Inspect(t.Context(), bundle.Path); err != nil {
		t.Fatal("canonical imported history was incorrectly refused", err)
	}
}
