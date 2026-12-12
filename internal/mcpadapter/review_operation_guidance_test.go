package mcpadapter_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/FireController-FireDevOps/FireController/internal/cli"
	"github.com/FireController-FireDevOps/FireController/internal/client"
	"github.com/FireController-FireDevOps/FireController/internal/profile"
)

func TestReviewOperationStatusMCPWaitsForScheduledObservation(t *testing.T) {
	binding := localContext()
	id := "review_operation_" + strings.Repeat("a", 32)
	status := client.ReviewOperationStatus{ID: id, PullNumber: 2, Channel: "hosted", State: "uncertain", Stage: "uncertain", Reason: "hosted_observation_pending", AttemptID: "review_attempt_" + strings.Repeat("b", 32), Revision: 5, UpdatedAt: "2026-10-24T00:00:00Z", NextAction: "contact_controller_owner"}
	var requests atomic.Int64
	service := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v1/instance" {
			_ = json.NewEncoder(w).Encode(map[string]string{"instance_id": binding.InstanceID})
			return
		}
		if r.Method != "GET" || r.URL.Path != "/api/v1/projects/"+binding.ProjectID+"/reviews/operations/"+id+"/status" || r.Header.Get("Prefer") != "wait=0" || r.Header.Get("Idempotency-Key") != "" || r.Header.Get("X-FC-Worker") != binding.WorkerID {
			t.Error("SDK status guidance changed read semantics")
		}
		_ = json.NewEncoder(w).Encode(status)
	}))
	defer service.Close()
	binding.ServerURL = service.URL
	session := reviewControlsStdio(t, profiles(t, map[string]profile.Context{"chosen": binding}, credential(t)), "chosen")
	var got client.ReviewOperationStatus
	decodeResult(t, call(t, session, "review_operation_read", map[string]any{"operation_id": id}), &got)
	want := status
	want.NextAction = "wait_for_observation"
	if got != want || requests.Load() != 2 {
		t.Fatal("SDK scheduled observation escalated or original facts changed", got, requests.Load())
	}
}

func TestReviewOperationHeldGuidanceMCPCompactAndDiagnostics(t *testing.T) {
	for _, fixture := range []string{"parent_moved", "selected_parent_moved", "predecessor_parent_moved", "parent_unavailable", "hosted_allowance_cooldown", "target_changed", "queued_hosted_cooldown", "queued_hosted_cooldown_hint", "queued_hosted_cooldown_reservation"} {
		t.Run(fixture, func(t *testing.T) {
			reason := fixture
			if reason == "selected_parent_moved" {
				reason = "parent_moved"
			}
			binding := localContext()
			id := "review_operation_" + strings.Repeat("a", 32)
			status := client.ReviewOperationStatus{ID: id, PullNumber: 3300, Channel: "hosted", State: "held", Stage: "held", Reason: reason, AttemptID: "review_attempt_" + strings.Repeat("b", 32), Revision: 5, UpdatedAt: "2026-10-24T00:00:00Z", NextAction: "read_diagnostics"}
			full := client.ReviewOperation{ID: id, ProjectID: binding.ProjectID, ActorID: "principal_original", WorkerID: binding.WorkerID, ConfigurationRevision: 12, PolicyRevision: 2, CapabilityFingerprint: strings.Repeat("c", 64), PullNumber: 3300, Channel: "hosted", HeadSHA: strings.Repeat("d", 40), State: "held", Revision: 5, Reason: reason, AttemptID: status.AttemptID, CreatedAt: status.UpdatedAt, UpdatedAt: status.UpdatedAt}
			if fixture == "selected_parent_moved" {
				status.SourceRefusal = &client.ReviewSourceRefusal{PullNumber: status.PullNumber, ParentPullNumber: 3299, ObservedBaseSHA: strings.Repeat("e", 40), ExpectedParentSHA: strings.Repeat("f", 40)}
				full.SourceRefusal = status.SourceRefusal
			}
			if reason == "predecessor_parent_moved" {
				status.SourceRefusal = &client.ReviewSourceRefusal{PullNumber: 3298, ParentPullNumber: 3297, ObservedBaseSHA: strings.Repeat("e", 40), ExpectedParentSHA: strings.Repeat("f", 40)}
				full.SourceRefusal = status.SourceRefusal
			}
			if reason == "parent_unavailable" {
				status.SourceRefusal = &client.ReviewSourceRefusal{PullNumber: 3298, BaseRef: "codex/former-parent"}
				full.SourceRefusal = status.SourceRefusal
			}
			wantStatus := status
			if reason == "target_changed" {
				wantStatus.NextAction = "qualify_current_target"
			}
			if reason == "hosted_allowance_cooldown" {
				status.RetryNotBefore = "2026-10-24T00:10:00Z"
				wantStatus = status
				wantStatus.NextAction = "new_request_after_cooldown"
				full.Allowance = &client.ReviewAllowanceObservation{Kind: "hosted_cooldown", ObservedAt: status.UpdatedAt, RetryNotBefore: status.RetryNotBefore}
			}
			queuedCooldown := strings.HasPrefix(fixture, "queued_hosted_cooldown")
			if queuedCooldown {
				status.State, status.Stage, status.Reason, status.AttemptID, status.NextAction = "queued", "queued", "", "", "wait"
				status.Wait = &client.ReviewOperationWait{BaselineAttemptID: "review_attempt_" + strings.Repeat("b", 32), RetryNotBefore: "2026-10-24T00:10:00Z", Paused: false}
				full.State, full.Reason, full.AttemptID, full.Wait = "queued", "", "", status.Wait
				wantStatus = status
			}
			var compactReads, fullReads, unexpected atomic.Int64
			base := "/api/v1/projects/" + binding.ProjectID + "/reviews/operations/" + id
			service := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.URL.Path == "/api/v1/instance" && r.Method == "GET" {
					_ = json.NewEncoder(w).Encode(map[string]string{"instance_id": binding.InstanceID})
					return
				}
				if fixture == "queued_hosted_cooldown_hint" {
					w.Header().Set("X-FC-Review-Queued", "cooldown")
				}
				if fixture == "queued_hosted_cooldown_reservation" {
					w.Header().Set("X-FC-Review-Queued", "reservation_busy")
					w.Header().Set("X-FC-Review-Reservation", `{"kind":"same_project","operation_id":"review_operation_`+strings.Repeat("f", 32)+`","pull_number":3299,"channel":"hosted","state":"active"}`)
				}
				if r.Method != "GET" || r.Header.Get("Prefer") != "wait=0" || r.Header.Get("Idempotency-Key") != "" || r.Header.Get("X-FC-Worker") != binding.WorkerID || r.Header.Get("X-FC-Operation-Wait") != "7" {
					t.Error("SDK diagnostic changed the read or worker binding")
				}
				switch r.URL.Path {
				case base + "/status":
					if r.Header.Get("X-FC-Source-Refusal") != "v4" {
						t.Error("compact source refusal metadata was not requested with v4 negotiation")
					}
					compactReads.Add(1)
					fields := map[string]any{}
					data, _ := json.Marshal(status)
					_ = json.Unmarshal(data, &fields)
					fields["future_metadata"] = map[string]any{"private": "PRIVATE_IGNORED_METADATA"}
					_ = json.NewEncoder(w).Encode(fields)
				case base:
					if r.Header.Get("X-FC-Source-Refusal") != "v4" || r.Header.Get("X-FC-Operation-Evidence") != "true" {
						t.Error("full source refusal v4 metadata or original operation evidence was not requested")
					}
					fullReads.Add(1)
					_ = json.NewEncoder(w).Encode(full)
				default:
					unexpected.Add(1)
					w.WriteHeader(500)
				}
			}))
			defer service.Close()
			binding.ServerURL = service.URL
			profilePath := profiles(t, map[string]profile.Context{"chosen": binding}, credential(t))
			session := reviewControlsStdio(t, profilePath, "chosen")
			var compactOut client.ReviewOperationStatusOutput
			result := call(t, session, "review_operation_read", map[string]any{"operation_id": id})
			data, _ := json.Marshal(result)
			if strings.Contains(string(data), "PRIVATE_IGNORED_METADATA") {
				t.Fatal("unknown response metadata escaped MCP output")
			}
			decodeResult(t, result, &compactOut)
			if !reflect.DeepEqual(compactOut.ReviewOperationStatus, wantStatus) || compactOut.Diagnostic == nil {
				t.Fatal("compact MCP parent guidance missing or changed retained facts", compactOut)
			}
			var fullOut client.ReviewOperationOutput
			decodeResult(t, call(t, session, "review_operation_read", map[string]any{"operation_id": id, "diagnostics": true}), &fullOut)
			if !reflect.DeepEqual(fullOut.ReviewOperation, full) || !reflect.DeepEqual(fullOut.Diagnostic, compactOut.Diagnostic) {
				t.Fatal("full MCP parent guidance missing, changed retained facts or disagreed", fullOut)
			}
			if fixture == "queued_hosted_cooldown_reservation" {
				for _, hint := range []*client.ReviewOperationDiagnostic{compactOut.Diagnostic, fullOut.Diagnostic} {
					if !strings.Contains(hint.Explanation, "review_operation_"+strings.Repeat("f", 32)) || !strings.Contains(hint.Explanation, "PR #3299 (hosted, active)") || !strings.Contains(hint.NextAction, "Keep this original request queued") {
						t.Fatal("same-project reservation holder lost in actual SDK/CLI output", hint)
					}
				}
			}
			if fixture == "selected_parent_moved" {
				for _, hint := range []*client.ReviewOperationDiagnostic{compactOut.Diagnostic, fullOut.Diagnostic} {
					for _, fact := range []string{"selected PR #3300", "parent PR #3299", strings.Repeat("e", 40), strings.Repeat("f", 40), "not a current observation"} {
						if !strings.Contains(hint.Explanation, fact) {
							t.Fatal("selected parent diagnostic lost original comparison", fact, hint)
						}
					}
				}
			}
			if fixture == "parent_moved" {
				if compactOut.SourceRefusal != nil || fullOut.SourceRefusal != nil || !strings.Contains(compactOut.Diagnostic.Explanation, "does not identify the affected comparison") || strings.Contains(compactOut.Diagnostic.Explanation, "#3300") || strings.Contains(compactOut.Diagnostic.Explanation, "#3299") {
					t.Fatal("legacy nil metadata invented original comparison")
				}
			}
			wantReads := int64(1)
			if queuedCooldown {
				if compactOut.Wait == nil || !reflect.DeepEqual(compactOut.Wait, status.Wait) || !reflect.DeepEqual(fullOut.Wait, status.Wait) || compactOut.AttemptID != "" || fullOut.AttemptID != "" || compactOut.NextAction != "wait" {
					t.Fatal("queued cooldown lost original timer intent", compactOut, fullOut)
				}
				for _, hint := range []*client.ReviewOperationDiagnostic{compactOut.Diagnostic, fullOut.Diagnostic} {
					if strings.Contains(hint.NextAction, "fresh key") || strings.Contains(hint.Explanation, "held operation is terminal") {
						t.Fatal("queued timer was misreported as terminal hold", hint)
					}
					if fixture == "queued_hosted_cooldown" && (!strings.Contains(hint.Explanation, "automatically rechecks") || !strings.Contains(hint.NextAction, "Keep this request for automatic retry") || !strings.Contains(hint.NextAction, "timer is not transferred")) {
						t.Fatal("automatic same-operation retry missing", hint)
					}
					if fixture == "queued_hosted_cooldown_hint" && (!strings.Contains(hint.Explanation, "cooldown deadline is still in the future") || !strings.Contains(hint.NextAction, "Keep the original request")) {
						t.Fatal("current cooldown cause disagrees with retained timer", hint)
					}
				}
				for _, diagnostics := range []bool{false, true} {
					args := []string{"--profiles-file", profilePath, "--profile", "chosen", "reviews", "operation", id}
					if diagnostics {
						args = append(args, "--diagnostics")
					}
					var output, errors bytes.Buffer
					if code := cli.RunContext(t.Context(), args, nil, &output, &errors); code != cli.ExitSuccess || errors.Len() != 0 {
						t.Fatal("CLI queued timer read failed", code, errors.String())
					}
					if diagnostics {
						var got client.ReviewOperationOutput
						if json.Unmarshal(output.Bytes(), &got) != nil || !reflect.DeepEqual(got, fullOut) {
							t.Fatal("CLI/MCP full queued timer drift", output.String(), fullOut)
						}
					} else {
						var got client.ReviewOperationStatusOutput
						if json.Unmarshal(output.Bytes(), &got) != nil || !reflect.DeepEqual(got, compactOut) {
							t.Fatal("CLI/MCP compact queued timer drift", output.String(), compactOut)
						}
					}
				}
				wantReads = 2
			}
			if compactReads.Load() != wantReads || fullReads.Load() != wantReads || unexpected.Load() != 0 {
				t.Fatal("SDK diagnostic polled, mutated or contacted another endpoint")
			}
		})
	}
}
