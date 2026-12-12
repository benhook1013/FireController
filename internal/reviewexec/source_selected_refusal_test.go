package reviewexec

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/FireController-FireDevOps/FireController/internal/reviewprovider"
)

type selectedMismatchReader struct{ calls int }

func (r *selectedMismatchReader) Repository(context.Context, int64) (reviewprovider.Repository, error) {
	r.calls++
	return reviewprovider.Repository{ID: 801, FullName: "owner/repo", DefaultBranch: "main"}, nil
}
func (r *selectedMismatchReader) Pull(context.Context, string, int64) (reviewprovider.Pull, error) {
	r.calls++
	return reviewprovider.Pull{RepositoryID: 801, Number: 2, State: "open", HeadSHA: strings.Repeat("a", 40), BaseSHA: strings.Repeat("b", 40), BaseRef: "parent-4", ChangedFiles: 1}, nil
}
func (r *selectedMismatchReader) ParentPull(context.Context, string, string) (reviewprovider.Pull, error) {
	r.calls++
	return reviewprovider.Pull{RepositoryID: 801, Number: 4, State: "open", HeadSHA: strings.Repeat("c", 40), BaseSHA: strings.Repeat("d", 40), BaseRef: "main", HeadRef: "parent-4", ChangedFiles: 1}, nil
}

func TestSelectedParentRefusalResolveSupervisorAndResponses(t *testing.T) {
	for _, channel := range []string{"cli", "hosted"} {
		t.Run(channel, func(t *testing.T) {
			f := supervisorFixture(t)
			previous := int64(1)
			if _, err := f.e.Configure(t.Context(), f.scope(t, attemptProject, f.admin, true), "selected-mismatch-config", Configuration{ExpectedRevision: &previous, CapabilityID: "test-capability", Mode: "stacked", Queue: []int64{4, 2}, Channels: []string{channel}}); err != nil {
				t.Fatal(err)
			}
			receipt := f.enqueue(t, attemptProject, "selected-parent-refusal", channel, 2, 2)
			reader := &selectedMismatchReader{}
			driver := &controlledDriver{prepare: func(ctx context.Context, o Operation, c Configuration, a Attempt) (Preparation, error) {
				_, err := ResolveSource(ctx, reader, 801, c, Request{ExpectedConfigurationRevision: o.ConfigurationRevision, PullNumber: o.PullNumber, Channel: o.Channel, HeadSHA: o.HeadSHA})
				return Preparation{}, err
			}}
			if err := f.e.processNext(t.Context(), map[string]Driver{"test-capability": driver}); err != nil {
				t.Fatal(err)
			}
			want := &SourceRefusal{PullNumber: 2, ParentPullNumber: 4, ObservedBaseSHA: strings.Repeat("b", 40), ExpectedParentSHA: strings.Repeat("c", 40)}
			scope := evidenceReadScope(t, f, attemptProject, f.reader)
			status, err := f.e.ReadOperationStatus(t.Context(), scope, receipt.ID)
			if err != nil || status.State != "held" || status.Reason != "parent_moved" || !reflect.DeepEqual(status.SourceRefusal, want) || reader.calls != 3 || driver.calls.Load() != 0 {
				t.Fatal("actual source mismatch not retained before dispatch", status, reader.calls, err)
			}
			a := Attempt{ID: status.AttemptID, ProjectID: attemptProject, OperationID: receipt.ID}
			before := hostedObservationState(t, f, a)
			for _, view := range []string{"compact", "full", "collected"} {
				for _, header := range []string{"", "true", "v2", "v3", "v4"} {
					method, token, body := "GET", f.reader, ""
					if view == "collected" {
						method, token, body = "POST", f.writer, encoded(Request{ExpectedConfigurationRevision: 2, PullNumber: 2, Channel: channel, HeadSHA: strings.Repeat("a", 40)})
					}
					r := httptest.NewRequest(method, "/", strings.NewReader(body))
					r.SetPathValue("project_id", attemptProject)
					r.SetPathValue("operation_id", receipt.ID)
					r.Header.Set("Authorization", "Bearer "+token)
					r.Header.Set("X-FC-Source-Refusal", header)
					w := httptest.NewRecorder()
					switch view {
					case "compact":
						f.e.readOperationStatusHTTP(w, r)
					case "full":
						f.e.readOperationHTTP(w, r)
					default:
						r.Header.Set("Prefer", "wait=1")
						r.Header.Set("Idempotency-Key", "selected-parent-refusal")
						f.e.enqueueHTTP(w, r)
					}
					var got struct {
						SourceRefusal *SourceRefusal `json:"source_refusal"`
					}
					if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &got) != nil {
						t.Fatal(view, header, w.Code, w.Body.String())
					}
					if header == "v4" && !reflect.DeepEqual(got.SourceRefusal, want) || header != "v4" && got.SourceRefusal != nil {
						t.Fatal("selected comparison escaped negotiated shape", view, header, w.Body.String())
					}
				}
			}
			if hostedObservationState(t, f, a) != before || reader.calls != 3 || attemptCount(t, f.store, `SELECT count(*) FROM review_execution_evidence`) != 0 || attemptCount(t, f.store, `SELECT count(*) FROM review_execution_reservations WHERE attempt_id=?`, a.ID) != 0 {
				t.Fatal("diagnostic read dispatched or changed native state")
			}
			admissionSQL(t, f, `UPDATE review_execution_transitions SET source_refusal_json='null' WHERE attempt_id=?`, a.ID)
			legacy, err := f.e.ReadOperationStatus(t.Context(), scope, receipt.ID)
			if err != nil || legacy.SourceRefusal != nil {
				t.Fatal("old unknown selected hold fabricated metadata", legacy, err)
			}
		})
	}
}

func TestRunSelectedParentRefusalHeaderAndOriginalChild(t *testing.T) {
	f := selectionFixture(t)
	receipt, _ := selectionEnqueue(t, f, "run-selected-mismatch", "cli", nil)
	reader := &refreshTestReader{repository: func(context.Context, int64) (reviewprovider.Repository, error) {
		return reviewprovider.Repository{ID: 801, FullName: "owner/repo", DefaultBranch: "main"}, nil
	}, pull: func(context.Context, string, int64) (reviewprovider.Pull, error) {
		p := lifecyclePull(2)
		p.ChangedFiles = 1
		return p, nil
	}}
	selectionNext(t, f, reader)
	run := selectionRead(t, f, receipt.ID)
	a := f.start(t, attemptProject, Receipt{ID: run.OperationID})
	want := &SourceRefusal{PullNumber: 2, ParentPullNumber: 4, ObservedBaseSHA: strings.Repeat("b", 40), ExpectedParentSHA: strings.Repeat("c", 40)}
	if _, err := f.e.advanceWithSourceRefusal(t.Context(), attemptProject, a.ID, a.Revision, "held", "parent_moved", "", want); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	f.e.Register(mux)
	before := selectionCounts(t, f)
	for _, method := range []string{"GET", "POST"} {
		for _, header := range []string{"", "true", "v2", "v3", "v4"} {
			path := "/api/v1/projects/" + attemptProject + "/reviews/selections/" + receipt.ID
			body := ""
			if method == "POST" {
				path = "/api/v1/projects/" + attemptProject + "/reviews/selections"
				body = `{"channel":"cli"}`
			}
			r := httptest.NewRequest(method, path, strings.NewReader(body))
			r.Header.Set("Authorization", "Bearer "+f.writer)
			r.Header.Set("X-FC-Worker", "selection-worker")
			r.Header.Set("X-FC-Source-Refusal", header)
			r.Header.Set("Prefer", "wait=1")
			r.Header.Set("Idempotency-Key", "run-selected-mismatch")
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, r)
			var state RunState
			if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &state) != nil || state.Operation == nil || state.Operation.ID != run.OperationID {
				t.Fatal(method, header, w.Code, w.Body.String())
			}
			if header == "v4" && !reflect.DeepEqual(state.Operation.SourceRefusal, want) || header != "v4" && state.Operation.SourceRefusal != nil {
				t.Fatal("run lost original selected refusal", method, header, state.Operation)
			}
		}
	}
	if selectionCounts(t, f) != before {
		t.Fatal("run diagnostics created or changed work")
	}
}
