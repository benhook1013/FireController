package reviews

import (
	"encoding/json"
	"testing"
)

func TestRouteReceiverRequiresExplicitZero(t *testing.T) {
	for _, tc := range []struct {
		body string
		ok   bool
	}{
		{`{"target_pull_number":0}`, true},
		{`{"target_pull_number":4}`, true},
		{`{}`, false},
		{`{"target_pull_number":null}`, false},
		{`{"target_pull_number":0,"target_pull_number":4}`, false},
	} {
		var route FindingRoute
		err := json.Unmarshal([]byte(tc.body), &route)
		if (err == nil) != tc.ok {
			t.Fatalf("%s: %v", tc.body, err)
		}
	}
}

func TestFindingRouteZeroAndAbsentPersistAcrossObservationRead(t *testing.T) {
	f := newAPIFixture(t)
	pull := nativePull(1)
	run := nativeUndecidedRun("route-storage-roundtrip", 2)
	route := FindingRoute{ID: "review_route_00000000000000000000000000000001", TargetPullNumber: 0, Revision: 1, State: "active", Disposition: "unadjudicated"}
	run.Findings[0].Disposition, run.Findings[0].Route = "routed", &route
	run.Routed = 1
	pull.Runs = []RunInput{run}
	input := reviewRequest(0, []PullInput{pull})
	historyObservationPost(t, f, input, "route-storage-roundtrip")
	var detail RunDetailResponse
	nativeRead(t, f, "/runs/"+runOpaqueID(f.project, input.Source, run.SourceRunID), &detail)
	if len(detail.Findings) != 2 || detail.Findings[0].Route == nil || *detail.Findings[0].Route != route || detail.Findings[1].Route != nil {
		t.Fatal("non-pull and absent routes did not round-trip", detail.Findings)
	}
}
