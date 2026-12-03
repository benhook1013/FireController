package reviewexec

import (
	"reflect"
	"testing"
)

func TestRoutePolicyRetainedV1AndExplicitUnassignedV2(t *testing.T) {
	f, _, evidence := routeFixture(t, 2)
	existing := routeCreate(t, f, evidence, "old-explicit-target", routeRequest(0, 0, 4))
	before := routeRead(t, f, existing.ID)
	routePolicyPreDomain(t, f)
	if err := f.store.EnsureSchemaWithBackfill(t.Context(), "review_route_policy", [][]string{RoutePolicyV1SchemaSQL()}, backfillRoutePolicyFacts); err != nil {
		t.Fatal(err)
	}
	if err := ensureRoutePolicySchema(t.Context(), f.store); err != nil {
		t.Fatal(err)
	}
	if after := routeRead(t, f, existing.ID); !reflect.DeepEqual(before, after) {
		t.Fatal("v2 migration changed source route")
	}
	request := routeRequest(1, 1, 0)
	scope := f.scope(t, attemptProject, f.writer, false)
	if _, err := f.e.CreateFindingRoute(t.Context(), scope, "implicit-zero", evidence, request); err == nil {
		t.Fatal("omitted typed target accepted")
	}
	request.Unassigned = true
	if _, err := f.e.CreateFindingRoute(t.Context(), scope, "explicit-zero", evidence, request); err != nil {
		t.Fatal(err)
	}
	if err := ValidateRoutePolicyFacts(t.Context(), f.store.DB()); err != nil {
		t.Fatal(err)
	}
	if got, err := routePending(t, f, 4); err != nil || got != 1 {
		t.Fatalf("assigned route count changed: %d, %v", got, err)
	}
}
