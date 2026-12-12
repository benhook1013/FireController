package backup

import (
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/FireController-FireDevOps/FireController/internal/core"
	"github.com/FireController-FireDevOps/FireController/internal/reviewexec"
	"github.com/FireController-FireDevOps/FireController/internal/reviewprocess"
	"github.com/FireController-FireDevOps/FireController/internal/reviewprovider"
	"github.com/FireController-FireDevOps/FireController/internal/reviewruntime"
)

func routePolicyInventoryScope(t *testing.T, f *restoreFixture) core.Scope {
	t.Helper()
	r := httptest.NewRequest("POST", "/", nil)
	r.SetPathValue("project_id", f.project)
	r.Header.Set("Authorization", "Bearer "+f.token)
	r.Header.Set("X-FC-Instance", f.store.InstanceID())
	r.Header.Set("X-FC-Worker", f.worker)
	scope, err := f.store.AdminScope(r)
	if err != nil {
		t.Fatal(err)
	}
	return scope
}

// Routes have native capture authority but need not wait for operation
// completion. This exercises receiving policy independently of comparison
// proofs and imported dashboard rows, using actual guarded route mutations.
func routePolicyInventoryFixture(t *testing.T, resolved bool, unassigned ...bool) (*restoreFixture, reviewexec.ReviewRoute) {
	t.Helper()
	f := newRestoreFixture(t)
	e, err := reviewexec.New(f.store, []reviewexec.Capability{{ID: "restore-cap", Provider: "coderabbit", Account: "fixture-account", Channels: []string{"hosted"}, Fingerprint: strings.Repeat("f", 64)}, {ID: "route-cli", Provider: "coderabbit", Account: "route-account", Channels: []string{"cli"}}}, reviewexec.WithNativeProjection())
	if err != nil {
		t.Fatal(err)
	}
	scope := routePolicyInventoryScope(t, f)
	one := int64(1)
	if _, err = e.Configure(t.Context(), scope, "route-inventory-config", reviewexec.Configuration{ExpectedRevision: &one, CapabilityID: "route-cli", Mode: "independent", Queue: []int64{2, 4, 8}, Channels: []string{"cli"}}); err != nil {
		t.Fatal(err)
	}
	raw, err := e.Enqueue(t.Context(), scope, "route-inventory-request", reviewexec.Request{ExpectedConfigurationRevision: 2, PullNumber: 4, Channel: "cli", HeadSHA: strings.Repeat("a", 40)})
	if err != nil {
		t.Fatal("route fixture enqueue", err)
	}
	var operation reviewexec.Receipt
	if err := json.Unmarshal(raw, &operation); err != nil {
		t.Fatal(err)
	}
	a, err := e.StartAttempt(t.Context(), f.project, operation.ID)
	if err != nil {
		t.Fatal("route fixture start", err)
	}
	at := time.Now().UTC()
	anchor := reviewexec.Anchor{RepositoryID: 991, Repository: "synthetic/restore", PullNumber: 4, BaseRef: "main", CandidateSHA: strings.Repeat("a", 40), BaseSHA: strings.Repeat("b", 40), ParentSHA: strings.Repeat("b", 40), MergeBaseSHA: strings.Repeat("b", 40), PatchSHA256: strings.Repeat("c", 64), ObservedAt: at.Format(time.RFC3339Nano)}
	a, err = e.Admit(t.Context(), f.project, a.ID, a.Revision, anchor, "")
	if err != nil {
		t.Fatal("route fixture admit", err)
	}
	captures, err := reviewruntime.NewCaptureStore(filepath.Join(f.dir, "review-captures"))
	if err != nil {
		t.Fatal(err)
	}
	ref, err := captures.Save(t.Context(), a.ID, reviewruntime.CaptureRecord{Capture: reviewprocess.Capture{Stdout: []byte("Synthetic retained route finding"), Started: true}, StartedAt: at, FinishedAt: at})
	if err != nil {
		t.Fatal(err)
	}
	evidence, err := e.RecordReviewEvidence(t.Context(), f.project, a.ID, reviewexec.ReviewEvidenceInput{CaptureID: ref.ID, CaptureSHA256: ref.SHA256, CaptureBytes: ref.Bytes, StartedAt: at.Format(time.RFC3339Nano), FinishedAt: at.Format(time.RFC3339Nano), ExpectedAnchor: anchor, Review: reviewprovider.ParsedReview{Outcome: "completed", Complete: true, ReportedFindings: 1, Findings: []reviewprovider.ParsedFinding{{Title: "Receiving policy finding", Detail: "Retained exact source", Severity: "low"}}, ReviewedFiles: []string{"example.go"}}})
	if err != nil {
		t.Fatal("route fixture evidence", err)
	}
	zero := int64(0)
	target := int64(8)
	backlog := len(unassigned) > 0 && unassigned[0]
	if backlog {
		target = 0
	}
	raw, err = e.CreateFindingRoute(t.Context(), scope, "route-inventory-create", evidence.ID, reviewexec.FindingRouteRequest{ExpectedRevision: &zero, Finding: 0, TargetPullNumber: target, Unassigned: backlog, Reason: "Owned receiving work"})
	if err != nil {
		t.Fatal("route fixture create", err)
	}
	var created struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(raw, &created); err != nil {
		t.Fatal(err)
	}
	if resolved {
		if _, err := e.DecideFindingRoute(t.Context(), scope, "route-inventory-resolve", created.ID, reviewexec.FindingRouteDecisionRequest{ExpectedRevision: &one, Disposition: "rejected", Reason: "Resolved at receiver"}); err != nil {
			t.Fatal(err)
		}
	}
	detail, err := e.ReadFindingRoute(t.Context(), scope, created.ID)
	if err != nil {
		t.Fatal("route fixture read", err)
	}
	var proofs int
	if err := f.store.DB().QueryRow(`SELECT count(*) FROM review_comparison_proofs`).Scan(&proofs); err != nil || proofs != 0 {
		t.Fatal("route fixture invented completed-operation comparison credit", proofs, err)
	}
	return f, detail.Route
}

func TestRoutePolicyInventoryRealRouteRoundTripIsReadOnly(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		resolved, unassigned bool
	}{{"pending", false, false}, {"resolved", true, false}, {"unassigned", false, true}} {
		t.Run(tc.name, func(t *testing.T) {
			resolved := tc.resolved
			f, route := routePolicyInventoryFixture(t, resolved, tc.unassigned)
			if err := reviewexec.ValidateRoutePolicyFacts(t.Context(), f.store.DB()); err != nil {
				t.Fatal("genuine route facts invalid", err)
			}
			before := backupRows(t, f.store.DB())
			bundle := restoreBundle(t, f)
			immutable := restoreTree(t, bundle.Path)
			if _, err := Inspect(t.Context(), bundle.Path); err != nil {
				t.Fatal(err)
			}
			destination := filepath.Join(t.TempDir(), "inactive-route-policy")
			if _, err := Restore(t.Context(), bundle.Path, destination); err != nil {
				t.Fatal(err)
			}
			db, err := openSnapshot(t.Context(), filepath.Join(destination, "firecontroller.sqlite"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if err := reviewexec.ValidateRoutePolicyFacts(t.Context(), db); err != nil {
				t.Fatal("inactive restore lost exact receiving policy", err)
			}
			var revision int64
			var active, pending bool
			if err := db.QueryRow(`SELECT revision,active,pending FROM review_route_policy_facts WHERE route_id=?`, route.ID).Scan(&revision, &active, &pending); err != nil || revision != route.Revision || !active || pending == resolved {
				t.Fatal("restore changed receiving classification", revision, active, pending, err)
			}
			retained := backupRows(t, db)
			for table, rows := range before {
				if table != "metadata" && table != "credentials" && retained[table] != rows {
					t.Fatalf("restore changed route authority / history / facts: %s", table)
				}
			}
			if !reflect.DeepEqual(before, backupRows(t, f.store.DB())) || !reflect.DeepEqual(immutable, restoreTree(t, bundle.Path)) {
				t.Fatal("backup operations mutated source or immutable bundle")
			}
		})
	}
}
