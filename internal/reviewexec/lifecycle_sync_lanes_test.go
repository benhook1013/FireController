package reviewexec

import (
	"context"
	"database/sql"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/benhook1013/FireController/internal/core"
	"github.com/benhook1013/FireController/internal/reviewprovider"
	"github.com/benhook1013/FireController/internal/reviews"
)

type lifecycleLaneReader struct {
	mu        sync.Mutex
	pulls     map[int64]reviewprovider.Pull
	entered   chan reviewprovider.CITarget
	old, next chan struct{}
	ciActive  int
}

func (r *lifecycleLaneReader) Repository(context.Context, int64) (reviewprovider.Repository, error) {
	return reviewprovider.Repository{ID: 801, FullName: "owner/repo", DefaultBranch: "main"}, nil
}
func (r *lifecycleLaneReader) Pull(_ context.Context, _ string, n int64) (reviewprovider.Pull, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.pulls[n], nil
}
func (r *lifecycleLaneReader) ObserveRequiredCI(ctx context.Context, target reviewprovider.CITarget) (reviewprovider.CIObservation, error) {
	r.mu.Lock()
	r.ciActive++
	r.mu.Unlock()
	defer func() { r.mu.Lock(); r.ciActive--; r.mu.Unlock() }()
	select {
	case r.entered <- target:
	case <-ctx.Done():
		return reviewprovider.CIObservation{}, ctx.Err()
	}
	gate := r.old
	if target.HeadSHA != strings.Repeat("a", 40) {
		gate = r.next
	}
	select {
	case <-gate:
		return sourceCITestObservation(target, "satisfied"), nil
	case <-ctx.Done():
		return reviewprovider.CIObservation{}, ctx.Err()
	}
}

func TestLifecycleMetadataProgressesWhileEnrichmentBlocksAndRejectsMovedHead(t *testing.T) {
	f, _, clock := lifecycleFixture(t)
	previous := int64(2)
	if _, err := f.e.Configure(t.Context(), f.scope(t, attemptProject, f.admin, true), "two-lane-targets", Configuration{ExpectedRevision: &previous, CapabilityID: "test-capability", Mode: "independent", Queue: []int64{2, 4}, Channels: []string{"cli", "hosted"}, Paused: true}); err != nil {
		t.Fatal(err)
	}
	r := &lifecycleLaneReader{pulls: map[int64]reviewprovider.Pull{2: lifecyclePull(2), 4: lifecyclePull(4)}, entered: make(chan reviewprovider.CITarget, 8), old: make(chan struct{}), next: make(chan struct{})}
	ctx, cancel := context.WithCancel(t.Context())
	done, err := f.e.StartLifecycleSync(ctx, map[string]TargetReader{"test-capability": r}, LifecycleSyncOptions{Now: clock.Now, ScanInterval: 5 * time.Millisecond})
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	var joined sync.Once
	stop := func() { joined.Do(func() { refreshStop(t, cancel, done) }) }
	t.Cleanup(stop)
	select {
	case target := <-r.entered:
		if target.PullNumber != 2 || target.HeadSHA != strings.Repeat("a", 40) {
			t.Fatal("unexpected initial enrichment", target)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("enrichment did not start")
	}
	// Complete the first metadata sweep before moving the fake clock. Otherwise
	// an initial in-flight success can schedule its next check after the advance.
	initialDeadline := time.After(2 * time.Second)
	for {
		_, health, err := f.e.ObservationHealth(t.Context(), attemptProject, []reviews.PullSummary{{Number: 2}, {Number: 4}})
		if err != nil {
			t.Fatal(err)
		}
		if health[2].LastSuccessAt != "" && health[4].LastSuccessAt != "" {
			break
		}
		select {
		case <-initialDeadline:
			t.Fatal("initial metadata sweep did not finish")
		case <-time.After(5 * time.Millisecond):
		}
	}
	r.mu.Lock()
	p := r.pulls[2]
	p.HeadSHA, p.Title = strings.Repeat("c", 40), "Moved during blocked enrichment"
	r.pulls[2] = p
	p = r.pulls[4]
	p.HeadSHA, p.State, p.Merged, p.MergedAt = strings.Repeat("d", 40), "closed", true, "2026-10-21T00:00:00Z"
	r.pulls[4] = p
	r.mu.Unlock()
	clock.Add(time.Minute)
	deadline := time.After(2 * time.Second)
	for {
		var fourth reviews.PullResponse
		projectionRead(t, f, "/pulls/4", &fourth)
		if lifecycleRead(t, f).HeadSHA == strings.Repeat("c", 40) && fourth.Pull.State == "merged" {
			break
		}
		select {
		case <-deadline:
			t.Fatal("blocked enrichment prevented head/merge observations")
		case <-time.After(5 * time.Millisecond):
		}
	}
	_, health, err := f.e.ObservationHealth(t.Context(), attemptProject, []reviews.PullSummary{lifecycleRead(t, f)})
	if err != nil || health[2].LastSuccessAt != observationTime(clock.Now()) || health[2].CICheckedAt != "" {
		t.Fatal("metadata health depended on unfinished enrichment", health, err)
	}
	close(r.old)
	select {
	case target := <-r.entered:
		if target.PullNumber != 2 || target.HeadSHA != strings.Repeat("c", 40) {
			t.Fatal("changed comparison did not receive independent CI collection", target)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("cheap head marker suppressed fresh CI collection")
	}
	got := lifecycleRead(t, f)
	_, health, err = f.e.ObservationHealth(t.Context(), attemptProject, []reviews.PullSummary{got})
	if got.HeadSHA != strings.Repeat("c", 40) || got.CIState != "unknown" || health[2].CICheckedAt != "" || health[2].LastSuccessAt != observationTime(clock.Now()) || err != nil {
		t.Fatal("stale enrichment replaced current head/CI or lost metadata health", got, health, err)
	}
	stop()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.ciActive != 0 {
		t.Fatal("cancellation failed to join blocked enrichment", r.ciActive)
	}
}

func TestLifecycleLanesShareCooldownAndMergeHealthFields(t *testing.T) {
	f, s, clock := lifecycleFixture(t)
	r := &sourceCITestReader{refreshTestReader: refreshTestReader{pull: func(context.Context, string, int64) (reviewprovider.Pull, error) { return lifecyclePull(2), nil }}}
	readers := map[string]TargetReader{"test-capability": r}
	metadata, err := f.e.claimLifecycleLane(t.Context(), readers, s, lifecycleMetadata)
	if err != nil || metadata == nil {
		t.Fatal(metadata, err)
	}
	enrichment, err := f.e.claimLifecycleLane(t.Context(), readers, s, lifecycleEnrichment)
	if err != nil || enrichment == nil {
		t.Fatal(enrichment, err)
	}
	for _, lane := range []lifecycleLane{lifecycleMetadata, lifecycleEnrichment} {
		if another, err := f.e.claimLifecycleLane(t.Context(), readers, s, lane); err != nil || another != nil {
			t.Fatal("same account/project lane admitted duplicate", lane, another, err)
		}
	}
	enrichment.due.ciCheckedAt, enrichment.due.ciError = clock.Now(), "ci_unproven"
	enrichment.due.hostedCheckedAt = clock.Now()
	s.finish(*enrichment, "open", strings.Repeat("a", 40), true, true, nil)
	metadata.due.successAt = clock.Now()
	metadata.due.baseSHA, metadata.due.baseRef = strings.Repeat("b", 40), "main"
	s.finish(*metadata, "open", strings.Repeat("a", 40), false, true, nil)
	d := s.due[lifecycleKey{attemptProject, 2}]
	if d.ciCheckedAt != clock.Now() || d.hostedCheckedAt != clock.Now() || d.successAt != clock.Now() || d.ciError != "ci_unproven" {
		t.Fatal("stale lane due snapshot lost another lane's health", d)
	}
	clock.Add(time.Minute)
	metadata, err = f.e.claimLifecycleLane(t.Context(), readers, s, lifecycleMetadata)
	if err != nil || metadata == nil {
		t.Fatal(metadata, err)
	}
	enrichment, err = f.e.claimLifecycleLane(t.Context(), readers, s, lifecycleEnrichment)
	if err != nil || enrichment == nil {
		t.Fatal(enrichment, err)
	}
	s.finish(*metadata, "open", "", false, false, &reviewprovider.Error{Code: "provider_rate_limited", RetryAfterSeconds: 120})
	s.finish(*enrichment, "open", strings.Repeat("a", 40), false, true, nil)
	for _, account := range s.accounts {
		if account.until != clock.Now().Add(2*time.Minute) || account.lastErrorCode != "provider_rate_limited" {
			t.Fatal("successful other lane cleared a live shared cooldown", account)
		}
	}
	for _, lane := range []lifecycleLane{lifecycleMetadata, lifecycleEnrichment} {
		if target, err := f.e.claimLifecycleLane(t.Context(), readers, s, lane); err != nil || target != nil {
			t.Fatal("shared cooldown did not hold both lanes", lane, target, err)
		}
	}
}

func TestLifecycleMetadataRejectsBlockedTerminalReadAfterCloseAndReopen(t *testing.T) {
	f, s, clock := lifecycleFixture(t)
	entered, release := make(chan struct{}), make(chan struct{})
	terminal := lifecyclePull(2)
	terminal.State = "closed"
	blocked := &sourceCITestReader{refreshTestReader: refreshTestReader{pull: func(ctx context.Context, _ string, _ int64) (reviewprovider.Pull, error) {
		close(entered)
		select {
		case <-release:
			return terminal, nil
		case <-ctx.Done():
			return reviewprovider.Pull{}, ctx.Err()
		}
	}}}
	target, err := f.e.claimLifecycleLane(t.Context(), map[string]TargetReader{"test-capability": blocked}, s, lifecycleMetadata)
	if err != nil || target == nil {
		t.Fatal("claim failed", target, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	finished := make(chan error, 1)
	go func() { finished <- f.e.observeLifecycle(ctx, *target, s) }()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("provider read did not start")
	}
	observe := func(rev int64, state string) {
		t.Helper()
		p := projectionPull(2)
		p.State = state
		merged := projectionPull(1)
		merged.State = "merged"
		merged.Attempts = []reviews.Attempt{{SourceAttemptID: "retained-imported-attempt", Channel: "cli", HeadSHA: merged.HeadSHA, State: "prepared"}}
		req := reviews.ObservationRequest{ExpectedRevision: &rev, RepositoryID: 801, Source: "imported-history", ObservedAt: "2026-01-01T00:00:00Z", Queue: []reviews.PullInput{merged, p, projectionPull(4)}}
		w := f.request("POST", "/api/v1/projects/"+attemptProject+"/reviews/observations", f.admin, "lifecycle-aba-"+state, encoded(req))
		if w.Code != 201 {
			t.Fatal(w.Code, w.Body.String())
		}
	}
	observe(1, "closed")
	observe(2, "open")
	close(release)
	select {
	case err := <-finished:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("stale read did not finish")
	}
	var revision int64
	if err := f.store.DB().QueryRow("SELECT revision FROM review_workspace WHERE project_id=?", attemptProject).Scan(&revision); err != nil || revision != 3 {
		t.Fatal("stale terminal result published a snapshot", revision, err)
	}
	got := lifecycleRead(t, f)
	d := s.due[lifecycleKey{attemptProject, 2}]
	if got.State != "open" || !d.successAt.IsZero() {
		t.Fatal("stale terminal result changed state or scheduler health", got, d)
	}

	clock.Add(time.Minute)
	fresh := &sourceCITestReader{refreshTestReader: refreshTestReader{pull: func(context.Context, string, int64) (reviewprovider.Pull, error) { return terminal, nil }}}
	target, err = f.e.claimLifecycleLane(t.Context(), map[string]TargetReader{"test-capability": fresh}, s, lifecycleMetadata)
	if err != nil || target == nil {
		t.Fatal("fresh lifecycle read did not claim", target, err)
	}
	if err := f.e.observeLifecycle(t.Context(), *target, s); err != nil {
		t.Fatal(err)
	}
	got = lifecycleRead(t, f)
	d = s.due[lifecycleKey{attemptProject, 2}]
	if got.State != "closed" || d.successAt != clock.Now() {
		t.Fatal("fresh terminal result did not publish", got, d)
	}
}

func TestLifecycleMetadataRefreshPreservesConcurrentCI(t *testing.T) {
	f, s, clock := lifecycleFixture(t)
	r := &sourceCITestReader{refreshTestReader: refreshTestReader{pull: func(ctx context.Context, _ string, _ int64) (reviewprovider.Pull, error) {
		observed := lifecyclePull(2)
		display := sourceDisplayPull(SourcePlan{Pull: observed})
		err := f.store.BackgroundWrite(ctx, func(ctx context.Context, tx *sql.Tx) error {
			pins, err := reviews.PinSourceMetadata(ctx, tx, attemptProject, []int64{2})
			if err != nil {
				return err
			}
			_, err = reviews.PublishSourceStatus(ctx, tx, core.Scope{ProjectID: attemptProject, PrincipalID: "service-lifecycle-sync"}, 801, pins, []reviews.SourceStatus{{Pull: display, CIState: "failure"}})
			return err
		})
		if err != nil {
			t.Fatal("concurrent CI update failed", err)
		}
		observed.Title = "Fresh provider title"
		return observed, nil
	}}}
	target, err := f.e.claimLifecycleLane(t.Context(), map[string]TargetReader{"test-capability": r}, s, lifecycleMetadata)
	if err != nil || target == nil {
		t.Fatal(target, err)
	}
	if err := f.e.observeLifecycle(t.Context(), *target, s); err != nil {
		t.Fatal(err)
	}
	d := s.due[lifecycleKey{attemptProject, 2}]
	got := lifecycleRead(t, f)
	if got.Title != "Fresh provider title" || got.CIState != "failure" || d.successAt != clock.Now() {
		t.Fatal("safe refresh lost CI, display update or scheduler health", got, d)
	}
}

func TestLifecycleEnrichmentPublishesAfterSiblingDisplayChange(t *testing.T) {
	f, s, _ := lifecycleFixture(t)
	pull := lifecyclePull(2)
	collections := 0
	r := &sourceCITestReader{
		refreshTestReader: refreshTestReader{pull: func(context.Context, string, int64) (reviewprovider.Pull, error) {
			return pull, nil
		}},
		ci: func(_ context.Context, target reviewprovider.CITarget) (reviewprovider.CIObservation, error) {
			collections++
			if target.PullNumber != pull.Number || target.HeadSHA != pull.HeadSHA || target.BaseSHA != pull.BaseSHA {
				t.Fatal("enrichment targeted a different comparison", target)
			}
			if err := f.store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
				pins, err := reviews.PinSourceMetadata(ctx, tx, attemptProject, []int64{4})
				if err != nil {
					return err
				}
				sibling := sourceDisplayPull(SourcePlan{Pull: lifecyclePull(4)})
				sibling.Title = "Sibling title updated during enrichment"
				_, err = reviews.PublishSourceMetadata(ctx, tx, f.scope(t, attemptProject, f.admin, true), 801, pins, []reviews.PullInput{sibling})
				return err
			}); err != nil {
				t.Fatal(err)
			}
			return sourceCITestObservation(target, "failed"), nil
		},
	}
	lifecycleTick(t, f, s, r)
	got := lifecycleRead(t, f)
	if collections != 1 || got.CIState != "failure" || got.HeadSHA != pull.HeadSHA || got.BaseSHA != pull.BaseSHA {
		t.Fatalf("sibling publication discarded the original enrichment: %d collections, %+v", collections, got)
	}
	var sibling reviews.PullResponse
	projectionRead(t, f, "/pulls/4", &sibling)
	if sibling.Pull.Title != "Sibling title updated during enrichment" {
		t.Fatal("enrichment discarded the sibling publication", sibling.Pull.Title)
	}
}

func TestLifecycleUsesRetainedReopenCadenceAfterConcurrentPublication(t *testing.T) {
	for _, tc := range []struct {
		name string
		lane lifecycleLane
	}{
		{"metadata", lifecycleMetadata},
		{"enrichment", lifecycleEnrichment},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testLifecycleRetainedReopenCadence(t, tc.lane)
		})
	}
}

func testLifecycleRetainedReopenCadence(t *testing.T, lane lifecycleLane) {
	f, s, clock := lifecycleFixture(t)
	pull := lifecyclePull(2)
	pull.State = "closed"
	r := &sourceCITestReader{refreshTestReader: refreshTestReader{pull: func(context.Context, string, int64) (reviewprovider.Pull, error) {
		return pull, nil
	}}}
	readers := map[string]TargetReader{"test-capability": r}
	claim := func(lane lifecycleLane) *lifecycleTarget {
		t.Helper()
		target, err := f.e.claimLifecycleLane(t.Context(), readers, s, lane)
		if err != nil {
			t.Fatal(err)
		}
		return target
	}
	observe := func(target *lifecycleTarget) {
		t.Helper()
		if target == nil {
			t.Fatal("expected a due lifecycle target")
		}
		if err := f.e.observeLifecycle(t.Context(), *target, s); err != nil {
			t.Fatal(err)
		}
	}
	observe(claim(lifecycleMetadata))
	if lane == lifecycleEnrichment {
		observe(claim(lane))
	}
	nextAt := func(due lifecycleDue) time.Time {
		if lane == lifecycleEnrichment {
			return due.enrichmentNext
		}
		return due.next
	}
	key := lifecycleKey{attemptProject, 2}
	closedDue := s.due[key]
	if got := lifecycleRead(t, f); got.State != "closed" || !nextAt(closedDue).Equal(clock.Now().Add(s.options.ClosedInterval)) {
		t.Fatal("ordinary close did not establish closed cadence", got, closedDue)
	}
	clock.Add(s.options.ClosedInterval)
	claimed := claim(lane)
	if claimed == nil || claimed.comparison.state != "closed" {
		t.Fatal("expected closed comparison before the provider read", claimed)
	}
	if state, err := f.e.lifecycleProviderRetryState(t.Context(), *claimed, "closed"); err != nil || state != "closed" {
		t.Fatalf("unchanged closed comparison lost its cadence: %q, %v", state, err)
	}
	r.pull = func(ctx context.Context, _ string, _ int64) (reviewprovider.Pull, error) {
		reopened := lifecyclePull(2)
		reopened.Title = "Reopened by another observer"
		if err := f.store.BackgroundWrite(ctx, func(ctx context.Context, tx *sql.Tx) error {
			pins, err := reviews.PinSourceMetadata(ctx, tx, attemptProject, []int64{2})
			if err != nil {
				return err
			}
			_, err = reviews.PublishSourceMetadata(ctx, tx, f.scope(t, attemptProject, f.admin, true), 801, pins, []reviews.PullInput{sourceDisplayPull(SourcePlan{Pull: reopened})})
			return err
		}); err != nil {
			t.Fatal(err)
		}
		observed := pull
		observed.Title = "Older provider read"
		return observed, nil
	}
	observe(claimed)
	due := s.due[key]
	if got := lifecycleRead(t, f); got.State != "open" || got.Title != "Reopened by another observer" || !due.successAt.Equal(closedDue.successAt) {
		t.Fatal("superseded publication overwrote the new row or marked itself successful", got, due)
	}
	if state, err := f.e.lifecycleProviderRetryState(t.Context(), *claimed, "closed"); err != nil || state != "open" {
		t.Fatalf("reopened comparison kept its prior cadence: %q, %v", state, err)
	}
	clock.Add(s.options.OpenInterval)
	if next := claim(lane); next == nil || next.comparison.state != "open" {
		t.Fatal("reopened comparison remained on closed cadence", due, next)
	}
}
