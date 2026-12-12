package client_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/FireController-FireDevOps/FireController/internal/client"
)

func TestQueuedSchedulingHintIsCurrentPrivateBoundedMetadata(t *testing.T) {
	for _, mode := range []string{"compact", "full", "receipt", "selection"} {
		for _, cause := range []string{"automation_authorization_changed", "operation_paused", "project_paused", "cooldown", "hosted_prior_cooldown", "queue_order", "reservation_busy", "awaiting_scheduler", "PRIVATE_UNKNOWN", ""} {
			t.Run(mode+"_"+cause, func(t *testing.T) {
				full := sampleReviewOperation()
				full.State = "queued"
				full.Reason = ""
				full.AttemptID = ""
				full.Revision = 1
				full.WorkerID = "worker-one"
				state := selectionSample()
				state.Selection.ConfigurationRevision = full.ConfigurationRevision
				state.Operation = &full
				compact := client.ReviewOperationStatus{ID: full.ID, PullNumber: full.PullNumber, Channel: full.Channel, State: "queued", Stage: "queued", NextAction: "wait", Revision: 1, UpdatedAt: full.UpdatedAt}
				reads := 0
				service := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == "/api/v1/instance" {
						handshake(w)
						return
					}
					reads++
					if r.Header.Get("Authorization") != "Bearer "+testToken || r.Header.Get("X-FC-Worker") != "worker-one" {
						t.Error("diagnostic changed binding")
					}
					w.Header().Set("X-FC-Review-Queued", cause)
					switch mode {
					case "compact":
						write(w, 200, compact)
					case "full":
						write(w, 200, full)
					case "receipt":
						write(w, 202, client.ReviewRequestReceipt{ID: full.ID, State: "queued", Revision: 1})
					case "selection":
						write(w, 200, state)
					}
				}))
				defer service.Close()
				c := newClient(t, service)
				var out any
				var err error
				switch mode {
				case "compact":
					v, e := c.ReviewOperationStatus(t.Context(), full.ID)
					err = e
					out = client.AgentReviewOperationStatus(v)
					if v.NextAction != "wait" {
						t.Fatal("hint changed next action")
					}
				case "full":
					v, e := c.ReviewOperation(t.Context(), full.ID)
					err = e
					out = client.AgentReviewOperation(v)
				case "receipt":
					v, e := c.RequestReview(t.Context(), "same-queued-key", client.ReviewRequest{ExpectedConfigurationRevision: full.ConfigurationRevision, PullNumber: full.PullNumber, Channel: full.Channel, HeadSHA: full.HeadSHA}, 0)
					err = e
					out = client.AgentReviewRequestResult(v)
				case "selection":
					v, e := c.WaitReviewSelection(t.Context(), state.Selection.ID, 0)
					err = e
					out = client.AgentReviewSelection(v)
				}
				if err != nil {
					t.Fatal(err)
				}
				raw, _ := json.Marshal(out)
				if strings.Contains(string(raw), "queuedCause") || strings.Contains(string(raw), "PRIVATE_UNKNOWN") || strings.Contains(string(raw), "X-FC-Review-Queued") || reads != 1 {
					t.Fatal("raw/unbounded header escaped or caused more work")
				}
				hasDiagnostic := strings.Contains(string(raw), `"diagnostic"`)
				if hasDiagnostic != (cause != "" && cause != "PRIVATE_UNKNOWN") {
					t.Fatal("recognized/unknown scheduling cause changed")
				}
				if cause == "reservation_busy" && (!strings.Contains(string(raw), "reservation is occupied") || !strings.Contains(string(raw), "does not release")) {
					t.Fatal("past timer/capacity boundary unexplained")
				}
			})
		}
	}
}

func TestQueuedSchedulingHintPreservesPauseAndDrainPriority(t *testing.T) {
	for _, draining := range []bool{false, true} {
		t.Run(map[bool]string{false: "explicit_pause", true: "deployment_drain"}[draining], func(t *testing.T) {
			full := sampleReviewOperation()
			full.State = "queued"
			full.Reason = ""
			full.AttemptID = ""
			full.Revision = 1
			compact := client.ReviewOperationStatus{ID: full.ID, PullNumber: full.PullNumber, Channel: full.Channel, State: "queued", Stage: "queued", NextAction: "wait", Revision: 1, UpdatedAt: full.UpdatedAt, Wait: &client.ReviewOperationWait{Paused: true}}
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/v1/instance" {
					handshake(w)
					return
				}
				w.Header().Set("X-FC-Review-Queued", "reservation_busy")
				if draining {
					w.Header().Set("X-FC-Deployment-Draining", "true")
				}
				write(w, 200, compact)
			}))
			defer s.Close()
			got, err := newClient(t, s).ReviewOperationStatus(t.Context(), full.ID)
			if err != nil {
				t.Fatal(err)
			}
			out := client.AgentReviewOperationStatus(got)
			want := "paused before provider dispatch"
			wantAction := "wait"
			if draining {
				want = "draining new dispatch"
				wantAction = "wait_for_deployment"
			}
			if out.NextAction != wantAction || out.Diagnostic == nil || !strings.Contains(out.Diagnostic.Explanation, want) {
				t.Fatal("pause/drain priority changed", out)
			}
			// The selected-child envelope must retain the same drain precedence.
			state := selectionSample()
			full.ConfigurationRevision = state.Selection.ConfigurationRevision
			full.WorkerID = state.Selection.WorkerID
			full.Wait = compact.Wait
			state.Operation = &full
			selectedServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/v1/instance" {
					handshake(w)
					return
				}
				w.Header().Set("X-FC-Review-Queued", "reservation_busy")
				if draining {
					w.Header().Set("X-FC-Deployment-Draining", "true")
				}
				write(w, 200, state)
			}))
			defer selectedServer.Close()
			selected, err := newClient(t, selectedServer).WaitReviewSelection(t.Context(), state.Selection.ID, 0)
			if err != nil {
				t.Fatal(err)
			}
			selectedOut := client.AgentReviewSelection(selected)
			if selectedOut.Operation == nil || selectedOut.Operation.Diagnostic == nil || !strings.Contains(selectedOut.Operation.Diagnostic.Explanation, want) {
				t.Fatal("selected child lost pause/drain priority")
			}

		})
	}
}

func TestQueuedReservationHeaderDecoratesAllOriginalResultPaths(t *testing.T) {
	for _, mode := range []string{"compact", "full", "receipt", "selection"} {
		for _, kind := range []string{"same_project", "other_project", "reservation_unproven"} {
			t.Run(mode+"/"+kind, func(t *testing.T) {
				full := sampleReviewOperation()
				full.State, full.Reason, full.AttemptID, full.Revision, full.WorkerID = "queued", "", "", 1, "worker-one"
				holder := "review_operation_" + strings.Repeat("e", 32)
				header := `{"kind":"` + kind + `"}`
				if kind == "same_project" {
					header = `{"kind":"same_project","operation_id":"` + holder + `","pull_number":63,"channel":"` + full.Channel + `","state":"active"}`
				}
				selection := selectionSample()
				selection.Selection.ConfigurationRevision, selection.Operation = full.ConfigurationRevision, &full
				var original any = full
				switch mode {
				case "compact":
					original = client.ReviewOperationStatus{ID: full.ID, PullNumber: full.PullNumber, Channel: full.Channel, State: "queued", Stage: "queued", NextAction: "wait", Revision: 1, UpdatedAt: full.UpdatedAt}
				case "receipt":
					original = client.ReviewRequestReceipt{ID: full.ID, State: "queued", Revision: 1}
				case "selection":
					original = selection
				}
				reads := 0
				service := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == "/api/v1/instance" {
						handshake(w)
						return
					}
					reads++
					wantMethod := "GET"
					if mode == "receipt" {
						wantMethod = "POST"
						if r.Header.Get("Idempotency-Key") != "original-queued-key" {
							t.Error("original mutation key changed")
						}
					}
					if r.Method != wantMethod || r.Header.Get("X-FC-Worker") != "worker-one" || r.Header.Get("Authorization") != "Bearer "+testToken {
						t.Error("diagnostic changed original authority or action")
					}
					w.Header().Set("X-FC-Review-Queued", "reservation_busy")
					w.Header().Set("X-FC-Review-Reservation", header)
					status := 200
					if mode == "receipt" {
						status = 202
					}
					write(w, status, original)
				}))
				defer service.Close()
				c := newClient(t, service)
				var raw, out any
				var err error
				switch mode {
				case "compact":
					v, e := c.ReviewOperationStatus(t.Context(), full.ID)
					raw, out, err = v, client.AgentReviewOperationStatus(v), e
				case "full":
					v, e := c.ReviewOperation(t.Context(), full.ID)
					raw, out, err = v, client.AgentReviewOperation(v), e
				case "receipt":
					v, e := c.RequestReview(t.Context(), "original-queued-key", client.ReviewRequest{ExpectedConfigurationRevision: full.ConfigurationRevision, PullNumber: full.PullNumber, Channel: full.Channel, HeadSHA: full.HeadSHA}, 0)
					raw, out, err = v, client.AgentReviewRequestResult(v), e
				case "selection":
					v, e := c.WaitReviewSelection(t.Context(), selection.Selection.ID, 0)
					raw, out, err = v, client.AgentReviewSelection(v), e
				}
				before, _ := json.Marshal(original)
				after, _ := json.Marshal(raw)
				formatted, _ := json.Marshal(out)
				if err != nil || string(before) != string(after) || reads != 1 {
					t.Fatal("header changed original wire facts or repeated request", err, reads)
				}
				want := map[string]string{"same_project": holder, "other_project": "another project", "reservation_unproven": "binding could not be verified"}[kind]
				if !strings.Contains(string(formatted), want) || !strings.Contains(string(formatted), "Keep this original request queued") || strings.Contains(string(formatted), "queuedReservation") || strings.Contains(string(formatted), "X-FC-Review-Reservation") {
					t.Fatal("bounded useful queued diagnostic missing", string(formatted))
				}
			})
		}
	}
}

func TestQueuedReservationHeaderRejectsUntrustedDetails(t *testing.T) {
	id := "review_operation_" + strings.Repeat("a", 32)
	holder := "review_operation_" + strings.Repeat("e", 32)
	valid := `{"kind":"same_project","operation_id":"` + holder + `","pull_number":63,"channel":"hosted","state":"active"}`
	cases := map[string][]string{
		"too large":        {strings.Repeat("x", 513)},
		"multiple":         {valid, valid},
		"unknown":          {`{"kind":"PRIVATE"}`},
		"foreign identity": {`{"kind":"other_project","operation_id":"` + holder + `"}`},
		"foreign null":     {`{"kind":"other_project","state":null}`},
		"unknown field":    {strings.TrimSuffix(valid, "}") + `,"account":"PRIVATE"}`},
		"missing state":    {strings.ReplaceAll(valid, `,"state":"active"`, "")},
		"duplicate":        {strings.TrimSuffix(valid, "}") + `,"state":"active"}`},
		"invalid ID":       {strings.ReplaceAll(valid, holder, "PRIVATE")},
		"negative PR":      {strings.ReplaceAll(valid, ":63", ":-1")},
		"terminal holder":  {strings.ReplaceAll(valid, "active", "completed")},
		"self holder":      {strings.ReplaceAll(valid, holder, id)},
		"wrong channel":    {strings.ReplaceAll(valid, "hosted", "cli")},
	}
	for name, headers := range cases {
		t.Run(name, func(t *testing.T) {
			calls := 0
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/v1/instance" {
					handshake(w)
					return
				}
				calls++
				w.Header().Set("X-FC-Review-Queued", "reservation_busy")
				for _, h := range headers {
					w.Header().Add("X-FC-Review-Reservation", h)
				}
				write(w, 200, client.ReviewOperationStatus{ID: id, PullNumber: 2, Channel: "hosted", State: "queued", Stage: "queued", NextAction: "wait", Revision: 1, UpdatedAt: "2026-10-24T00:00:00Z"})
			}))
			defer s.Close()
			v, err := newClient(t, s).ReviewOperationStatus(t.Context(), id)
			out := client.AgentReviewOperationStatus(v)
			raw, _ := json.Marshal(out)
			if err != nil || calls != 1 || out.Diagnostic == nil || !strings.Contains(out.Diagnostic.Explanation, "reservation is occupied") || strings.Contains(string(raw), holder) || strings.Contains(string(raw), "PRIVATE") {
				t.Fatal("untrusted details escaped or broke original result", err, string(raw))
			}
		})
	}
}
