package reviewexec

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestCLIAccountPoolUsesIndependentAllowanceAndKeepsOneOperation(t *testing.T) {
	f := roundFixture(t)
	roundGrant(t, f, 2, "cli", 0, 2, 8, "cli-pool-rounds")
	legacyHosted := f.enqueue(t, attemptProject, "cli-pool-hosted", "hosted", 2, 1)

	capabilities := slices.Clone(attemptCapabilities)
	primary, alternate := capabilities[0].Account, capabilities[1].Account
	capabilities[0].CLIAccounts = []CLIAccount{{Account: primary, Fingerprint: strings.Repeat("a", 64)}, {Account: alternate, Fingerprint: strings.Repeat("f", 64)}}
	now := time.Now().UTC()
	var err error
	f.e, err = New(f.store, capabilities, WithExecutionClock(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	capability := f.e.capabilities[capabilities[0].ID]
	if a := f.start(t, attemptProject, legacyHosted); a.Account != primary {
		t.Fatal("adding a CLI login changed the existing Hosted binding", a.Account)
	}
	queued := f.enqueue(t, attemptProject, "cli-pool", "cli", 2, 1)
	if op := cliWaitRead(t, f, queued.ID); !capability.usesCLIPool(op.Channel, op.CapabilityFingerprint) {
		t.Fatal("CLI request did not retain its pool binding")
	}

	driver := &cliPoolTestDriver{engine: f.e, exhaust: true}
	drivers := map[string]Driver{capability.ID: driver}
	run := func() {
		t.Helper()
		if err := f.e.processNext(t.Context(), drivers); err != nil {
			t.Fatal(err)
		}
	}
	run()
	first := cliWaitRead(t, f, queued.ID)
	firstDue := cliWaitDue(t, first)
	scope := f.scope(t, attemptProject, f.writer, false)
	view, err := f.e.ReadOperation(t.Context(), scope, queued.ID)
	if err != nil || view.Wait != nil {
		t.Fatal("a free alternate account must not display a project quota wait", view.Wait, err)
	}
	run()
	second := cliWaitRead(t, f, queued.ID)
	secondDue := cliWaitDue(t, second)
	if !slices.Equal(driver.prepared, []string{primary, alternate}) || len(driver.dispatched) != 0 ||
		second.Wait.BaselineAttemptID != first.Wait.BaselineAttemptID || !secondDue.After(firstDue) {
		t.Fatal("did not preserve two separate zero-allowance observations on the original request", driver.prepared, driver.dispatched)
	}
	view, err = f.e.ReadOperation(t.Context(), scope, queued.ID)
	if err != nil || view.Wait == nil || !mustWaitTime(view.Wait.RetryNotBefore).Equal(firstDue) || view.Wait.CLIAllowance != nil {
		t.Fatal("operation should show the earliest account recheck without a single-account quota estimate", view.Wait, err)
	}
	run()
	if len(driver.prepared) != 2 {
		t.Fatal("probed an account during its retained quota wait", driver.prepared)
	}
	assertCLIWaitSnapshot(t, f)
	assertCLIWaitNoCredit(t, f)

	// Restart while both are cooling. Only the account whose own timer has
	// elapsed can start, even though the later attempt's timer is still live.
	f.e, err = New(f.store, capabilities, WithExecutionClock(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	driver.engine, driver.exhaust = f.e, false
	now = firstDue.Add(time.Millisecond)
	run()
	if !slices.Equal(driver.prepared, []string{primary, alternate, primary}) || !slices.Equal(driver.dispatched, []string{primary}) {
		t.Fatal("did not dispatch exactly once on the account with verified allowance", driver.prepared, driver.dispatched)
	}
	if op := cliWaitRead(t, f, queued.ID); op.State != "completed" || op.AttemptID == first.Wait.BaselineAttemptID {
		t.Fatal("original operation did not complete with its new attempt", op.ID, op.State)
	}
	assertCLIWaitSnapshot(t, f)
}

type cliPoolTestDriver struct {
	engine               *Engine
	exhaust              bool
	exhaustAccount       string
	prepared, dispatched []string
}

func (d *cliPoolTestDriver) Prepare(ctx context.Context, operation Operation, _ Configuration, attempt Attempt) (Preparation, error) {
	d.prepared = append(d.prepared, attempt.Account)
	in := CLIAllowanceObservation{Anchor: attemptAnchor(operation.ProjectID, operation.PullNumber), ObservedAt: stamp(), Limit: 2, Remaining: 1, RollingWindowMS: 3600000, ChangedFiles: 2}
	if d.exhaust || attempt.Account == d.exhaustAccount {
		in.Remaining = 0
		if err := d.engine.RecordCLIExhaustion(ctx, operation.ProjectID, attempt.ID, attempt.Revision, in); err != nil {
			return Preparation{}, err
		}
		return Preparation{}, sourceHold("allowance_exhausted")
	}
	return Preparation{Anchor: in.Anchor}, d.engine.RecordCLIAllowance(ctx, operation.ProjectID, attempt.ID, attempt.Revision, in)
}

func (d *cliPoolTestDriver) Dispatch(ctx context.Context, _ Operation, attempt Attempt, _ func(context.Context, string) error) (Result, error) {
	if err := d.engine.VerifyAction(ctx, attempt.ProjectID, attempt.ID, attempt.Revision); err != nil {
		return Result{}, err
	}
	d.dispatched = append(d.dispatched, attempt.Account)
	return Result{State: "completed", Reason: "adapter_result"}, nil
}

func TestCLIAccountPoolDispatchesAlternateBeforePrimaryCooldownExpires(t *testing.T) {
	f := roundFixture(t)
	roundGrant(t, f, 2, "cli", 0, 2, 8, "cli-alternate-rounds")
	legacy := f.enqueue(t, attemptProject, "legacy-cli", "cli", 4, 1)

	capabilities := slices.Clone(attemptCapabilities)
	primary, alternate := capabilities[0].Account, capabilities[1].Account
	capabilities[0].CLIAccounts = []CLIAccount{{Account: primary, Fingerprint: strings.Repeat("a", 64)}, {Account: alternate, Fingerprint: strings.Repeat("f", 64)}}
	var err error
	f.e, err = New(f.store, capabilities)
	if err != nil {
		t.Fatal(err)
	}
	queued := f.enqueue(t, attemptProject, "cli-alternate", "cli", 2, 1)
	driver := &cliPoolTestDriver{engine: f.e, exhaustAccount: primary}
	drivers := map[string]Driver{capabilities[0].ID: driver}
	for range 2 {
		if err := f.e.processNext(t.Context(), drivers); err != nil {
			t.Fatal(err)
		}
	}
	if !slices.Equal(driver.dispatched, []string{alternate}) || cliWaitRead(t, f, queued.ID).State != "completed" {
		t.Fatal("alternate login could not pass the final dispatch guard", driver.prepared, driver.dispatched)
	}
	if a, err := f.e.StartAttempt(t.Context(), attemptProject, legacy.ID); err != nil || a.ID != "" {
		t.Fatal("previously queued CLI work silently inherited the new account", a, err)
	}
}

func TestCLIAccountPoolDoesNotDispatchUnlistedLegacyAccount(t *testing.T) {
	f := roundFixture(t)
	legacy := f.enqueue(t, attemptProject, "unlisted-cli", "cli", 4, 1)

	capabilities := slices.Clone(attemptCapabilities)
	alternate := capabilities[1].Account
	capabilities[0].CLIAccounts = []CLIAccount{{Account: alternate, Fingerprint: strings.Repeat("f", 64)}}
	var err error
	f.e, err = New(f.store, capabilities)
	if err != nil {
		t.Fatal(err)
	}
	if attempt, err := f.e.StartAttempt(t.Context(), attemptProject, legacy.ID); err != nil || attempt.ID != "" {
		t.Fatal("a login outside the list received a new attempt", attempt, err)
	}
	if op := cliWaitRead(t, f, legacy.ID); op.State != "held" || op.Reason != "capability_changed" {
		t.Fatal("removed binding did not receive a capability hold", op.State, op.Reason)
	}

	queued := f.enqueue(t, attemptProject, "listed-cli", "cli", 2, 1)
	if attempt := f.start(t, attemptProject, queued); attempt.Account != alternate {
		t.Fatal("did not select the listed account", attempt.Account)
	}
}

func TestPublicCLIAccountDispatchIsScopedToExactRepository(t *testing.T) {
	for _, tc := range []struct {
		publicID int64
		dispatch bool
	}{{801, true}, {802, false}} {
		f := roundFixture(t)
		roundGrant(t, f, 2, "cli", 0, 2, 8, "cli-public-rounds")
		caps := slices.Clone(attemptCapabilities)
		primary, alternate := caps[0].Account, caps[1].Account
		caps[0].CLIAccounts = []CLIAccount{
			{Account: primary, Fingerprint: strings.Repeat("a", 64)},
			{Account: alternate, Fingerprint: strings.Repeat("f", 64), PublicRepositoryID: tc.publicID},
		}
		var err error
		f.e, err = New(f.store, caps)
		if err != nil {
			t.Fatal(err)
		}
		queued := f.enqueue(t, attemptProject, "public-cli", "cli", 2, 1)
		driver := &cliPoolTestDriver{engine: f.e, exhaustAccount: primary}
		drivers := map[string]Driver{caps[0].ID: driver}
		for range 2 {
			if err := f.e.processNext(t.Context(), drivers); err != nil {
				t.Fatal(err)
			}
		}
		if tc.dispatch {
			if !slices.Equal(driver.dispatched, []string{alternate}) {
				t.Fatal("public scoped alternate did not dispatch", driver.prepared)
			}
		} else if len(driver.dispatched) != 0 || !slices.Equal(driver.prepared, []string{primary}) ||
			cliWaitRead(t, f, queued.ID).State != "queued" {
			t.Fatal("a different repository tried the public scoped login", driver.prepared, driver.dispatched)
		}
	}
}

func TestPublicCLIAccountChangesKeepQueuedPoolWork(t *testing.T) {
	f := roundFixture(t)
	roundGrant(t, f, 2, "cli", 0, 2, 8, "cli-public-added-rounds")
	caps := slices.Clone(attemptCapabilities)
	primary, alternate := caps[0].Account, caps[1].Account
	caps[0].CLIAccounts = []CLIAccount{
		{Account: primary, Fingerprint: strings.Repeat("a", 64)},
		{Account: alternate, Fingerprint: strings.Repeat("f", 64), PublicRepositoryID: 801},
	}
	var err error
	f.e, err = New(f.store, caps)
	if err != nil {
		t.Fatal(err)
	}
	queued := f.enqueue(t, attemptProject, "public-cli-added", "cli", 2, 1)

	// The operator appends another public-only login and restarts.
	added := slices.Clone(caps)
	added[0].CLIAccounts = append(slices.Clone(caps[0].CLIAccounts), CLIAccount{Account: "third-login", Fingerprint: strings.Repeat("c", 64), PublicRepositoryID: 801})
	f.e, err = New(f.store, added)
	if err != nil {
		t.Fatal(err)
	}
	capability := f.e.capabilities[added[0].ID]
	legacy := cliPoolBinding(capability.Fingerprint, capability.CLIAccounts)
	if !capability.usesCLIPool("cli", legacy) || !capability.matchesOperation("cli", legacy) {
		t.Fatal("work bound to the earlier all-login pool binding no longer matches")
	}
	driver := &cliPoolTestDriver{engine: f.e}
	if err := f.e.processNext(t.Context(), map[string]Driver{added[0].ID: driver}); err != nil {
		t.Fatal(err)
	}
	if op := cliWaitRead(t, f, queued.ID); op.Reason == "capability_changed" || !slices.Equal(driver.dispatched, []string{primary}) {
		t.Fatal("adding a public-only login held queued pool work", op.State, op.Reason, driver.dispatched)
	}

	// An unrestricted login still changes the binding, as documented.
	changed := slices.Clone(caps)
	changed[0].CLIAccounts = append(slices.Clone(caps[0].CLIAccounts), CLIAccount{Account: "team-login", Fingerprint: strings.Repeat("d", 64)})
	e, err := New(f.store, changed)
	if err != nil {
		t.Fatal(err)
	}
	if e.capabilities[changed[0].ID].cliPoolFingerprint == capability.cliPoolFingerprint {
		t.Fatal("an unrestricted login must remain part of the pool binding")
	}
}
