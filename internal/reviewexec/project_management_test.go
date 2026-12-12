package reviewexec

import "testing"

func TestProjectManagerConfiguresPolicyAndExecutionWithReplayReauthorization(t *testing.T) {
	f := newAttemptFixtureWithPolicy(t, false)
	if err := EnsurePolicySchema(t.Context(), f.store); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.DB().Exec(`UPDATE grants SET can_manage=1 WHERE credential_id='exec-writer-cred'`); err != nil {
		t.Fatal(err)
	}
	scope := f.scope(t, attemptProject, f.writer, false)
	revision := int64(0)
	initial := Configuration{ExpectedRevision: &revision, CapabilityID: "test-capability", Mode: "independent", Queue: []int64{2}, Channels: []string{"cli"}, QueueSortMode: "manual"}
	_, err := f.e.Configure(t.Context(), scope, "manager-cannot-bind", initial)
	attemptCode(t, err, "operator_capability_binding_required")
	if _, err := f.e.Configure(t.Context(), f.scope(t, attemptProject, f.admin, true), "operator-initial-binding", initial); err != nil {
		t.Fatal(err)
	}
	revision = 1
	config := Configuration{ExpectedRevision: &revision, CapabilityID: "test-capability", Mode: "independent", Queue: []int64{2}, Channels: []string{"cli"}}
	switched := config
	switched.CapabilityID = "other-account"
	_, err = f.e.Configure(t.Context(), scope, "manager-cannot-switch-account", switched)
	attemptCode(t, err, "operator_capability_binding_required")
	if _, err = f.e.Configure(t.Context(), scope, "owner-config", config); err != nil {
		t.Fatal("manager execution config refused", err)
	}
	stored, err := f.e.ReadExecutionConfiguration(t.Context(), scope)
	if err != nil || stored.QueueSortMode != "manual" {
		t.Fatalf("manager update lost stored sort mode: %+v %v", stored, err)
	}
	policy := policyInput(0)
	if _, err := f.e.ConfigurePolicy(t.Context(), scope, "owner-policy", policy); err != nil {
		t.Fatal("manager policy refused", err)
	}
	if _, err := f.store.DB().Exec(`UPDATE grants SET can_manage=0 WHERE credential_id='exec-writer-cred'`); err != nil {
		t.Fatal(err)
	}
	_, err = f.e.Configure(t.Context(), scope, "owner-config", config)
	attemptCode(t, err, "forbidden")
	_, err = f.e.ConfigurePolicy(t.Context(), scope, "owner-policy", policy)
	attemptCode(t, err, "forbidden")
}

func TestProjectManagerStaleCapabilityBindingReturnsRevisionConflict(t *testing.T) {
	f := newAttemptFixtureWithPolicy(t, false)
	if _, err := f.store.DB().Exec("UPDATE grants SET can_manage=1 WHERE credential_id='exec-writer-cred'"); err != nil {
		t.Fatal(err)
	}
	scope := f.scope(t, attemptProject, f.writer, false)
	admin := f.scope(t, attemptProject, f.admin, true)
	f.e.capabilities["other-account"] = Capability{ID: "other-account", Channels: []string{"cli"}}
	revision := int64(0)
	config := Configuration{ExpectedRevision: &revision, CapabilityID: "test-capability", Mode: "independent", Queue: []int64{2}, Channels: []string{"cli"}}
	if _, err := f.e.Configure(t.Context(), admin, "initial-bind", config); err != nil {
		t.Fatal(err)
	}
	revision = 1
	changed := config
	changed.CapabilityID = "other-account"
	if _, err := f.e.Configure(t.Context(), admin, "operator-rebind", changed); err != nil {
		t.Fatal(err)
	}
	_, err := f.e.Configure(t.Context(), scope, "stale-manager", config)
	attemptCode(t, err, "review_conflict")
	revision = 2
	_, err = f.e.Configure(t.Context(), scope, "current-manager-rebind", config)
	attemptCode(t, err, "operator_capability_binding_required")
}
