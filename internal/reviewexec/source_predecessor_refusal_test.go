package reviewexec

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/FireController-FireDevOps/FireController/internal/core"
	"github.com/FireController-FireDevOps/FireController/internal/reviewprovider"
)

func TestPredecessorRefusalRetainedAndNegotiatedAcrossResponses(t *testing.T) {
	f := supervisorFixture(t)
	for _, cause := range []string{"not_in_queue", "discovery_incomplete", "incoming_route_pending"} {
		key := "predecessor-" + cause
		receipt := f.enqueue(t, attemptProject, key, "cli", 2, 1)
		driver := &controlledDriver{prepare: func(context.Context, Operation, Configuration, Attempt) (Preparation, error) {
			return Preparation{}, predecessorUnfinishedHold(4, cause)
		}}
		if err := f.e.processNext(t.Context(), map[string]Driver{"test-capability": driver}); err != nil {
			t.Fatal(err)
		}
		want := &SourceRefusal{PullNumber: 4, Cause: cause}
		status, err := f.e.ReadOperationStatus(t.Context(), evidenceReadScope(t, f, attemptProject, f.reader), receipt.ID)
		if err != nil || status.State != "held" || status.Reason != "predecessor_unfinished" || !reflect.DeepEqual(status.SourceRefusal, want) || driver.calls.Load() != 0 || driver.prepares.Load() != 1 {
			t.Fatal("preparation hold attribution changed dispatch", status, err)
		}
		a := Attempt{ID: status.AttemptID, ProjectID: attemptProject, OperationID: receipt.ID}
		before := hostedObservationState(t, f, a)
		for _, view := range []string{"compact", "full", "collected"} {
			for _, header := range []string{"", "true", "v2", "v3"} {
				method, token := "GET", f.reader
				var body string
				if view == "collected" {
					method, token = "POST", f.writer
					body = encoded(Request{ExpectedConfigurationRevision: 1, PullNumber: 2, Channel: "cli", HeadSHA: strings.Repeat("a", 40)})
				}
				r := httptest.NewRequest(method, "/api/v1/projects/"+attemptProject+"/reviews/operations/"+receipt.ID, strings.NewReader(body))
				r.SetPathValue("project_id", attemptProject)
				r.SetPathValue("operation_id", receipt.ID)
				r.Header.Set("Authorization", "Bearer "+token)
				r.Header.Set("X-FC-Source-Refusal", header)
				w := httptest.NewRecorder()
				if view == "compact" {
					f.e.readOperationStatusHTTP(w, r)
				} else if view == "full" {
					f.e.readOperationHTTP(w, r)
				} else {
					r.Header.Set("Prefer", "wait=1")
					r.Header.Set("Idempotency-Key", key)
					f.e.enqueueHTTP(w, r)
				}
				var got struct {
					SourceRefusal *SourceRefusal `json:"source_refusal"`
				}
				if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &got) != nil {
					t.Fatal(view, header, w.Code, w.Body.String())
				}
				if header == "v3" && !reflect.DeepEqual(got.SourceRefusal, want) || header != "v3" && got.SourceRefusal != nil {
					t.Fatal("cause escaped its negotiated response", view, header, w.Body.String())
				}
			}
		}
		if hostedObservationState(t, f, a) != before || attemptCount(t, f.store, `SELECT count(*) FROM review_execution_reservations WHERE attempt_id=?`, a.ID) != 0 || attemptCount(t, f.store, `SELECT count(*) FROM review_execution_evidence`) != 0 {
			t.Fatal("diagnostics changed journal or review credit")
		}
	}
}

func TestPredecessorRefusalStrictShapeAndNoPrivateDetails(t *testing.T) {
	base := map[string]string{"reason": "predecessor_unfinished", "pull_number": "4", "cause": "discovery_incomplete", "private": "PRIVATE_NOT_RETAINED"}
	for _, cause := range []string{"not_in_queue", "discovery_incomplete", "incoming_route_pending"} {
		d := map[string]string{}
		for k, v := range base {
			d[k] = v
		}
		d["cause"] = cause
		got := sourceRefusalFromError(&core.Error{Code: "review_held", Details: d}, "held", "predecessor_unfinished", 2)
		if got == nil || got.PullNumber != 4 || got.Cause != cause || strings.Contains(sourceRefusalJSON(got), "PRIVATE") {
			t.Fatal(got)
		}
	}
	for _, mutation := range []map[string]string{{"cause": "private_or_unknown"}, {"cause": ""}, {"pull_number": "2"}, {"pull_number": "0"}, {"pull_number": "04"}, {"base_ref": "branch"}, {"parent_pull_number": "6"}, {"observed_base_sha": strings.Repeat("a", 40)}, {"expected_parent_sha": strings.Repeat("b", 40)}} {
		d := map[string]string{}
		for k, v := range base {
			d[k] = v
		}
		for k, v := range mutation {
			d[k] = v
		}
		if got := sourceRefusalFromError(&core.Error{Code: "review_held", Details: d}, "held", "predecessor_unfinished", 2); got != nil {
			t.Fatal("malformed known variant retained", got)
		}
	}
	for _, reason := range []string{"parent_unavailable", "predecessor_parent_moved"} {
		if validSourceRefusal(&SourceRefusal{PullNumber: 4, Cause: "discovery_incomplete"}, "held", reason, 2) {
			t.Fatal("cause accepted under another hold")
		}
	}
}

func TestPredecessorFinalGuardKeepsAncestorRoutesLocal(t *testing.T) {
	f, source, id := routeFixture(t, 1)
	// Target6 has predecessor4. Its unresolved route remains on4 while exact
	// child source verification proceeds without inventing route resolution.
	created := routeCreate(t, f, id, "route-to-predecessor", routeRequest(0, 0, 4))
	parent := SourcePlan{Repository: reviewprovider.Repository{ID: 801, FullName: "owner/repo", DefaultBranch: "main"}, Pull: reviewprovider.Pull{RepositoryID: 801, Number: 4, State: "open", HeadSHA: strings.Repeat("d", 40), BaseSHA: strings.Repeat("b", 40), BaseRef: "main", ChangedFiles: 1}, ParentSHA: strings.Repeat("b", 40), ObservedAt: stamp()}
	// Supply the retained operation attribution required by the final history guard.
	current := ExecutionContext{Operation: Operation{ProjectID: attemptProject, ConfigurationRevision: 2, PullNumber: 6, Channel: "cli"}, Configuration: Configuration{Mode: "stacked", Queue: []int64{2, 4, 6}}, RepositoryID: 801}
	target := Anchor{ParentPullNumber: 4, ParentSHA: parent.Pull.HeadSHA}
	before := routeState(t, f, source)
	check := func() error {
		return f.e.readAdmission(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
			return verifyPredecessors(ctx, tx, attemptProject, current, target, []SourcePlan{parent})
		})
	}
	if err := check(); err != nil || routeState(t, f, source) != before {
		t.Fatal("ancestor route blocked child or changed accounting", err)
	}
	// Resolution remains an explicit fixture action; child permission did not
	// resolve the ancestor's route or manufacture discovery credit.
	routeDecision(t, f, created.ID, "clear-predecessor-route", 1, "rejected")
	before = routeState(t, f, source)
	if err := check(); err != nil || routeState(t, f, source) != before {
		t.Fatal("ancestor discovery credit blocked child or changed state", err)
	}
}
