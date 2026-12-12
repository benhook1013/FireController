package reviewexec

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/FireController-FireDevOps/FireController/internal/core"
	"github.com/FireController-FireDevOps/FireController/internal/reviewprovider"
)

func explicitOrderConfigure(t *testing.T, f *attemptFixture) {
	t.Helper()
	zero := int64(0)
	_, err := f.e.Configure(t.Context(), f.scope(t, attemptProject, f.admin, true), "explicit-stack", Configuration{ExpectedRevision: &zero, CapabilityID: "test-capability", Mode: "stacked", Queue: []int64{2, 4}, Channels: []string{"cli", "hosted"}})
	if err != nil {
		t.Fatal(err)
	}
}
func explicitOrderRequest(channel string, allow bool) Request {
	return Request{ExpectedConfigurationRevision: 1, PullNumber: 4, Channel: channel, HeadSHA: strings.Repeat("a", 40), AllowOutOfOrder: allow}
}
func explicitOrderEnqueue(t *testing.T, f *attemptFixture, key, channel string, allow bool, revision int64) Receipt {
	t.Helper()
	request := explicitOrderRequest(channel, allow)
	request.ExpectedConfigurationRevision = revision
	body, err := f.e.Enqueue(t.Context(), f.scope(t, attemptProject, f.writer, false), key, request)
	if err != nil {
		t.Fatal(err)
	}
	var receipt Receipt
	if json.Unmarshal(body, &receipt) != nil {
		t.Fatal("invalid receipt")
	}
	return receipt
}
func explicitOrderAnchor() Anchor {
	anchor := attemptAnchor(attemptProject, 4)
	anchor.ParentPullNumber = 2
	anchor.ParentSHA = anchor.BaseSHA
	anchor.BaseRef = "parent-branch"
	return anchor
}
func explicitOrderAdmit(t *testing.T, f *attemptFixture, a Attempt, channel string) Attempt {
	t.Helper()
	intent := ""
	if channel == "hosted" {
		var err error
		intent, err = reviewprovider.HostedTriggerBody(reviewprovider.HostedTriggerIntent{OperationID: a.OperationID, AttemptID: a.ID, HeadSHA: strings.Repeat("a", 40)})
		if err != nil {
			t.Fatal(err)
		}
	}
	admitted, err := f.e.Admit(t.Context(), attemptProject, a.ID, a.Revision, explicitOrderAnchor(), intent)
	if err != nil {
		t.Fatal(err)
	}
	return admitted
}
func explicitOrderReopen(t *testing.T, f *attemptFixture) {
	t.Helper()
	var n int
	var name, path string
	if err := f.store.DB().QueryRow(`PRAGMA database_list`).Scan(&n, &name, &path); err != nil {
		t.Fatal(err)
	}
	if err := f.store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err := core.Open(t.Context(), filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	f.store = store
	if err = EnsureSchema(t.Context(), store); err != nil {
		t.Fatal(err)
	}
	f.e, err = New(store, attemptCapabilities)
	if err != nil {
		t.Fatal(err)
	}
}

func TestExplicitOrderHTTPStrictBooleanAndRetainedChoice(t *testing.T) {
	testBypassHTTPStrictBooleanAndRetainedChoice(t, "allow_out_of_order")
}

// testBypassHTTPStrictBooleanAndRetainedChoice covers both request bypass
// flags (allow_out_of_order and override_file_limit), which share one wire shape.
func testBypassHTTPStrictBooleanAndRetainedChoice(t *testing.T, wire string) {
	field := `,"` + wire + `":`
	f := newAttemptFixture(t)
	explicitOrderConfigure(t, f)
	path := "/api/v1/projects/" + attemptProject + "/reviews/requests"
	base := `{"expected_configuration_revision":1,"pull_number":4,"channel":"cli","head_sha":"` + strings.Repeat("a", 40) + `"`
	for i, tail := range []string{field + `null}`, field + `"true"}`, field + `1}`, field + `0}`, field + `{}}`, field + `[]}`, field + `true` + field + `false}`, field + `true,"unknown":1}`} {
		before := policyState(t, f)
		response := f.request("POST", path, f.writer, fmt.Sprintf("invalid-order-%d", i), base+tail)
		if response.Code != 400 || before != policyState(t, f) {
			t.Fatal("malformed choice admitted or changed state", response.Code, response.Body.String())
		}
	}
	for i, tail := range []string{`}`, field + `false}`, field + `true}`} {
		response := f.request("POST", path, f.writer, fmt.Sprintf("valid-order-%d", i), base+tail)
		var receipt Receipt
		if response.Code != 202 || json.Unmarshal(response.Body.Bytes(), &receipt) != nil {
			t.Fatal(response.Code, response.Body.String())
		}
		detail := f.request("GET", "/api/v1/projects/"+attemptProject+"/reviews/operations/"+receipt.ID, f.reader, "", "")
		var operation Operation
		if detail.Code != 200 || json.Unmarshal(detail.Body.Bytes(), &operation) != nil || (map[bool]bool{true: operation.OverrideFileLimit, false: operation.AllowOutOfOrder}[wire == "override_file_limit"]) != (i == 2) || (i < 2 && strings.Contains(detail.Body.String(), wire)) {
			t.Fatal("choice not faithfully retained", detail.Code, detail.Body.String())
		}
		// These are independent flag cases, not concurrent requests for one PR.
		cancelled := f.request("POST", "/api/v1/projects/"+attemptProject+"/reviews/operations/"+receipt.ID+"/control", f.writer, fmt.Sprintf("cancel-%s-%d", wire, i), fmt.Sprintf(`{"expected_revision":%d,"action":"cancel"}`, operation.Revision))
		if cancelled.Code != 200 {
			t.Fatal("failed to retire previous undispatched flag case", cancelled.Code, cancelled.Body.String())
		}
	}
	for _, token := range []string{f.reader, f.other, ""} {
		before := policyState(t, f)
		response := f.request("POST", path, token, "unauthorized-explicit", base+field+`true}`)
		if response.Code == 202 || before != policyState(t, f) {
			t.Fatal("explicit choice changed authorization", response.Code)
		}
	}
}

func TestExplicitOrderFinalGuardBypassesOnlyProgressionBothChannels(t *testing.T) {
	for _, channel := range []string{"cli", "hosted"} {
		for _, allow := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/%t", channel, allow), func(t *testing.T) {
				hostedAdmissionNoHTTP(t)
				f := newAttemptFixture(t)
				explicitOrderConfigure(t, f)
				a := explicitOrderAdmit(t, f, f.start(t, attemptProject, explicitOrderEnqueue(t, f, "order-final", channel, allow, 1)), channel)
				predecessor := SourcePlan{Repository: reviewprovider.Repository{ID: 801, FullName: "owner/repo", DefaultBranch: "main"}, Pull: reviewprovider.Pull{RepositoryID: 801, Number: 2, State: "open", HeadSHA: strings.Repeat("b", 40), HeadRef: "parent-branch", BaseSHA: strings.Repeat("c", 40), BaseRef: "main", ChangedFiles: 1}, ParentSHA: strings.Repeat("c", 40), ObservedAt: stamp()}
				if allow {
					hostedAdmissionVerify(t, f, a, "", "")
					hostedAdmissionVerify(t, f, a, "validation_failed", "", predecessor)
				} else {
					hostedAdmissionVerify(t, f, a, "validation_failed", "")
					hostedAdmissionVerify(t, f, a, "", "", predecessor)
				}
				if attemptCount(t, f.store, `SELECT count(*) FROM review_execution_evidence`)+attemptCount(t, f.store, `SELECT count(*) FROM review_round_completions`) != 0 {
					t.Fatal("bypass manufactured credit")
				}
			})
		}
	}
}

func TestExplicitOrderFinalGuardRetainsTargetGuardsBothChannels(t *testing.T) {
	for _, channel := range []string{"cli", "hosted"} {
		for _, mode := range []string{"configuration", "policy", "actor", "source-hold", "pending-evidence", "round-closed", "reservation", "wrong-anchor"} {
			t.Run(channel+"/"+mode, func(t *testing.T) {
				hostedAdmissionNoHTTP(t)
				f := newAttemptFixture(t)
				explicitOrderConfigure(t, f)
				a := explicitOrderAdmit(t, f, f.start(t, attemptProject, explicitOrderEnqueue(t, f, "guarded-explicit", channel, true, 1)), channel)
				code := "review_conflict"
				reason := ""
				switch mode {
				case "configuration":
					f.configure(t, attemptProject, "test-capability", 1, true)
				case "policy":
					admissionPolicy(t, f, 1)
				case "actor":
					admissionSQL(t, f, `UPDATE credentials SET revoked=1 WHERE id='exec-writer-cred'`)
					code = "forbidden"
				case "source-hold":
					integrationImportHold(t, f, 4)
					code = "review_held"
					reason = "source_obligations_pending"
				case "pending-evidence":
					coverageSeedOperations(t, f, a, 1, "completed")
					code = "review_evidence_pending"
				case "round-closed":
					one := int64(1)
					_, err := f.e.ConfigureRoundControl(t.Context(), f.scope(t, attemptProject, f.admin, true), "late-close", 4, channel, RoundControlRequest{ExpectedRevision: &one, Action: "close"})
					if err != nil {
						t.Fatal(err)
					}
					code = "review_round_closed"
				case "reservation":
					admissionSQL(t, f, `DELETE FROM review_execution_reservations WHERE attempt_id=?`, a.ID)
				case "wrong-anchor":
					anchor := *a.Anchor
					anchor.CandidateSHA = strings.Repeat("9", 40)
					admissionSQL(t, f, `UPDATE review_execution_attempts SET anchor_json=? WHERE id=?`, encoded(anchor), a.ID)
				}
				hostedAdmissionVerify(t, f, a, code, reason)
			})
		}
	}
}

func TestExplicitOrderIncomingRoutesGuardEveryDirectBoundary(t *testing.T) {
	hostedAdmissionNoHTTP(t)
	seed, source, id := routeFixture(t, 1)
	copyFixture := attemptFixtureCopies(t, seed)
	for _, channel := range []string{"cli", "hosted"} {
		for _, allow := range []bool{false, true} {
			for _, blockIncoming := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/override=%t/block=%t", channel, allow, blockIncoming), func(t *testing.T) {
					// Each group creates its route at a different point in the
					// target's lifecycle. Preparation and dispatch checks are read-only,
					// so admission and corruption can follow on their respective fixtures.
					for _, phases := range [][]string{{"enqueue"}, {"prepare", "admit"}, {"dispatch", "dirty"}} {
						f := copyFixture(t)
						if blockIncoming {
							setIncomingRouteReviewHold(t, f, true)
						}
						adjudicationComplete(t, f, source)
						var a Attempt
						if phases[0] != "enqueue" {
							a = f.start(t, attemptProject, explicitOrderEnqueue(t, f, "route-target", channel, allow, 2))
							if phases[0] == "dispatch" {
								a = explicitOrderAdmit(t, f, a, channel)
							}
						}
						route := routeCreate(t, f, id, "late-target-route", routeRequest(0, 0, 4))
						for _, phase := range phases {
							if !t.Run(phase, func(t *testing.T) {
								if phase == "dirty" {
									admissionSQL(t, f, `UPDATE review_finding_route_revisions SET body_json='{}' WHERE route_id=? AND revision=1`, route.ID)
								}
								before := routeState(t, f, source)
								var err error
								switch phase {
								case "enqueue":
									request := explicitOrderRequest(channel, allow)
									request.ExpectedConfigurationRevision = 2
									_, err = f.e.Enqueue(t.Context(), f.scope(t, attemptProject, f.writer, false), "route-target", request)
								case "prepare":
									_, err = f.e.ExecutionContext(t.Context(), attemptProject, a.OperationID)
								case "admit":
									intent := ""
									if channel == "hosted" {
										intent, _ = reviewprovider.HostedTriggerBody(reviewprovider.HostedTriggerIntent{OperationID: a.OperationID, AttemptID: a.ID, HeadSHA: strings.Repeat("a", 40)})
									}
									_, err = f.e.Admit(t.Context(), attemptProject, a.ID, a.Revision, explicitOrderAnchor(), intent)
								default:
									err = f.e.VerifyAction(t.Context(), attemptProject, a.ID, a.Revision)
								}
								if phase == "dirty" {
									attemptCode(t, err, "storage_unavailable")
								} else if blockIncoming {
									attemptCode(t, err, "review_held")
									var failure *core.Error
									if !errors.As(err, &failure) || !reflect.DeepEqual(failure.Details, map[string]string{"reason": "routed_findings_pending"}) {
										t.Fatal("wrong route hold", err)
									}
									if phase == "prepare" && preparationReason(PreparationFailureAt("execution_context", err)) != "routed_findings_pending" {
										t.Fatal("preparation lost the incoming route refusal")
									}
								} else if err != nil {
									t.Fatal("default policy stopped a review with an incoming route", err)
								}
								if (blockIncoming || phase == "prepare" || phase == "dispatch" || phase == "dirty") && routeState(t, f, source) != before {
									t.Fatal("guard changed route, journal or evidence state")
								}
							}) {
								return
							}
						}
					}
				})
			}
		}
	}
}

func TestExplicitOrderRestoredProviderReleaseRetainsChoiceAndRefusesCorruptFlags(t *testing.T) {
	for _, mode := range []string{"valid", "nonboolean", "text", "blob"} {
		t.Run(mode, func(t *testing.T) {
			f := newAttemptFixture(t)
			explicitOrderConfigure(t, f)
			receipt := explicitOrderEnqueue(t, f, "restored-explicit", "cli", true, 1)
			restoredHeld(t, f)
			if mode != "valid" {
				value := map[string]string{"nonboolean": "2", "text": "'true'", "blob": "CAST('1' AS BLOB)"}[mode]
				admissionSQL(t, f, `PRAGMA ignore_check_constraints=ON`)
				admissionSQL(t, f, `UPDATE review_operations SET allow_out_of_order=`+value+` WHERE id=?`, receipt.ID)
				admissionSQL(t, f, `PRAGMA ignore_check_constraints=OFF`)
			}
			before := policyState(t, f)
			summary, err := restoredCall(t, f, time.Now())
			if mode == "valid" {
				if err != nil || summary.QueuedOperations != 1 || restoredSQL(t, f, `SELECT allow_out_of_order FROM review_operations WHERE id=?`, receipt.ID) != "1" {
					t.Fatal("reconciliation lost explicit provenance", summary, err)
				}
			} else {
				attemptCode(t, err, "restore_reconciliation_invalid")
				if before != policyState(t, f) || restoredSQL(t, f, `SELECT state FROM review_operations WHERE id=?`, receipt.ID) != "queued" {
					t.Fatal("corrupt flag refusal partially settled work")
				}
			}
		})
	}
}
