package historycollect

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/FireController-FireDevOps/FireController/internal/core"
	"github.com/FireController-FireDevOps/FireController/internal/reviewprovider"
)

// The provider hook controls actual worker boundaries without sleeping through
// provider work or replacing the real SQLite claim/commit path.
type collectionWorkerProvider struct {
	*stepProvider
	reviewsPage func(context.Context, int64, int64, int64) (reviewprovider.Page[reviewprovider.HostedReview], error)
}

func (p *collectionWorkerProvider) ReviewsPageByRepositoryID(ctx context.Context, id, n, page int64) (reviewprovider.Page[reviewprovider.HostedReview], error) {
	if p.reviewsPage != nil {
		return p.reviewsPage(ctx, id, n, page)
	}
	return p.stepProvider.ReviewsPageByRepositoryID(ctx, id, n, page)
}

func observeCollectionWrite(t *testing.T, e *Engine, phase string) <-chan struct{} {
	t.Helper()
	observed := make(chan struct{}, 1)
	e.onWriteContention = func(current string) {
		if current == phase {
			select {
			case observed <- struct{}{}:
			default:
			}
		}
	}
	return observed
}

func collectionWorkerSetup(t *testing.T, selection Selection) (*collectionStoreFixture, *Engine, core.Scope, Receipt) {
	t.Helper()
	f := newCollectionStoreFixture(t)
	project, worker := f.project(t, "selected/repository")
	scope := f.scope(t, project, worker, f.admin)
	e, err := New(f.store, f.provider, strings.Repeat("a", 64))
	if err != nil {
		t.Fatal(err)
	}
	body, err := e.Enqueue(t.Context(), scope, "worker-collection", selection)
	if err != nil {
		t.Fatal(err)
	}
	var receipt Receipt
	if json.Unmarshal(body, &receipt) != nil {
		t.Fatal("invalid receipt")
	}
	return f, e, scope, receipt
}
func collectionAdvance(t *testing.T, e *Engine) {
	t.Helper()
	worked, err := e.advance(t.Context())
	if err != nil || !worked {
		t.Fatalf("advance worked=%t: %v", worked, err)
	}
}
func collectionWorkerRead(t *testing.T, e *Engine, scope core.Scope, id string) Operation {
	t.Helper()
	o, err := e.Read(t.Context(), scope, id)
	if err != nil {
		t.Fatal(err)
	}
	return o
}
func collectionDrain(t *testing.T, e *Engine, scope core.Scope, id string) Operation {
	t.Helper()
	for range 20 {
		o := collectionWorkerRead(t, e, scope, id)
		if o.State != "queued" {
			return o
		}
		collectionAdvance(t, e)
	}
	t.Fatal("worker did not reach bounded terminal state")
	return Operation{}
}
func collectionPageBodies(t *testing.T, s *core.Store, id string) []string {
	t.Helper()
	rows, err := s.DB().Query(`SELECT body_json FROM history_collection_pages WHERE collection_id=? ORDER BY sequence`, id)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var body string
		if err := rows.Scan(&body); err != nil {
			t.Fatal(err)
		}
		out = append(out, body)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}
func collectionCounts(t *testing.T, s *core.Store, id string) (pages, seen, events int) {
	t.Helper()
	for _, v := range []struct {
		query string
		dest  *int
	}{{`SELECT count(*) FROM history_collection_pages WHERE collection_id=?`, &pages}, {`SELECT count(*) FROM history_collection_seen WHERE collection_id=?`, &seen}, {`SELECT count(*) FROM events WHERE resource_id=?`, &events}} {
		if err := s.DB().QueryRow(v.query, id).Scan(v.dest); err != nil {
			t.Fatal(err)
		}
	}
	return
}
func collectionEventRevision(t *testing.T, s *core.Store, id string, revision int64) bool {
	t.Helper()
	var exists bool
	if err := s.DB().QueryRow(`SELECT EXISTS(SELECT 1 FROM events WHERE resource_id=? AND event_type='history.collection_changed' AND revision=?)`, id, revision).Scan(&exists); err != nil {
		t.Fatal(err)
	}
	return exists
}
func collectionJoin(t *testing.T, done <-chan error) {
	t.Helper()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("owned worker did not join")
	}
}

func TestCollectionWorkerCommitsSelectedClosedMergedPages(t *testing.T) {
	f, e, scope, r := collectionWorkerSetup(t, Selection{[]int64{47, 12}})
	var captured []Capture
	for range 11 {
		old := collectionWorkerRead(t, e, scope, r.ID)
		priorCalls := len(f.provider.calls)
		collectionAdvance(t, e)
		current := collectionWorkerRead(t, e, scope, r.ID)
		if current.PageCount != old.PageCount+1 || len(f.provider.calls) != priorCalls+2 {
			t.Fatal("one advance did not commit exactly one resource page")
		}
		bodies := collectionPageBodies(t, f.store, r.ID)
		var c Capture
		if json.Unmarshal([]byte(bodies[len(bodies)-1]), &c) != nil || c.Resource != old.Position.Resource || c.Page != old.Position.Page || c.PullNumber != old.Selection.PullNumbers[old.Position.PullIndex] {
			t.Fatal("durable checkpoint lost exact source selection")
		}
		captured = append(captured, c)
	}
	o := collectionWorkerRead(t, e, scope, r.ID)
	pages, seen, events := collectionCounts(t, f.store, r.ID)
	if o.State != "completed" || pages != 11 || o.PageCount != 11 || o.RecordCount != 12 || seen != 12 || events != 23 {
		t.Fatalf("terminal facts: %+v pages=%d seen=%d events=%d", o, pages, seen, events)
	}
	for _, c := range captured {
		if c.Resource == "pull" {
			var pull reviewprovider.Pull
			if json.Unmarshal(c.Facts, &pull) != nil || pull.State != "closed" || pull.Merged != (pull.Number == 47) {
				t.Fatal("closed/merged history was filtered")
			}
		}
	}
	before := collectionPageBodies(t, f.store, r.ID)
	worked, err := e.advance(t.Context())
	if worked || err != nil || !reflect.DeepEqual(before, collectionPageBodies(t, f.store, r.ID)) || len(f.provider.calls) != 22 {
		t.Fatal("terminal work was retried")
	}
}

func TestCollectionWorkerProviderWaitLeavesCoordinationWriterFree(t *testing.T) {
	f, e, scope, r := collectionWorkerSetup(t, Selection{[]int64{47}})
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	releaseGate := func() { once.Do(func() { close(release) }) }
	f.provider.after = func(c stepCall) error {
		if c.resource == "pull" {
			close(entered)
			<-release
		}
		return nil
	}
	done := make(chan error, 1)
	go func() { defer close(done); _, err := e.advance(t.Context()); done <- err }()
	defer func() { releaseGate(); collectionJoin(t, done) }()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("provider did not start")
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	_, err := f.store.Mutate(ctx, scope, core.Mutation{Operation: "worker-proof", Target: scope.WorkerID, Key: "coordination-while-provider", Request: struct{}{}}, func(ctx context.Context, tx *sql.Tx) (any, error) {
		_, err := tx.ExecContext(ctx, `UPDATE workers SET name='Available during provider read' WHERE project_id=? AND id=?`, scope.ProjectID, scope.WorkerID)
		return struct {
			Saved bool `json:"saved"`
		}{true}, err
	})
	releaseGate()
	collectionJoin(t, done)
	if err != nil {
		t.Fatalf("provider held coordination writer: %v", err)
	}
	o := collectionWorkerRead(t, e, scope, r.ID)
	if o.PageCount != 1 {
		t.Fatal("provider response did not commit")
	}
}

func TestCollectionWorkerCaptureCheckpointSeenAndEventRollbackTogether(t *testing.T) {
	f, e, scope, r := collectionWorkerSetup(t, Selection{[]int64{47}})
	// Claim's revision-two event is allowed. Reject only the capture transition,
	// after body, seen IDs and checkpoint writes have executed in the same Tx.
	if _, err := f.store.DB().Exec(`CREATE TRIGGER collection_worker_fault BEFORE INSERT ON events WHEN NEW.resource_id='` + r.ID + `' AND NEW.revision=3 BEGIN SELECT RAISE(ABORT,'controlled capture event failure'); END`); err != nil {
		t.Fatal(err)
	}
	worked, err := e.advance(t.Context())
	if !worked || err == nil {
		t.Fatal("injected commit failure was ignored")
	}
	o := collectionWorkerRead(t, e, scope, r.ID)
	pages, seen, events := collectionCounts(t, f.store, r.ID)
	if o.State != "running" || o.Revision != 2 || o.Position != Start() || o.PageCount != 0 || o.RecordCount != 0 || pages != 0 || seen != 0 || events != 2 || len(f.provider.calls) != 2 {
		t.Fatalf("partial capture survived rollback: %+v %d/%d/%d", o, pages, seen, events)
	}
}

func TestCollectionWorkerDuplicateAcrossPagesPausesAndResumeRestartsResource(t *testing.T) {
	f, e, scope, r := collectionWorkerSetup(t, Selection{[]int64{47}})
	p := &collectionWorkerProvider{stepProvider: f.provider}
	p.reviewsPage = func(ctx context.Context, id, n, page int64) (reviewprovider.Page[reviewprovider.HostedReview], error) {
		err := p.called(stepCall{resource: "reviews", id: id, number: n, page: page})
		next := int64(0)
		if page == 1 {
			next = 2
		}
		return reviewprovider.Page[reviewprovider.HostedReview]{Items: p.reviews, NextPage: next}, err
	}
	e.provider = p
	collectionAdvance(t, e)
	collectionAdvance(t, e)
	preserved := collectionPageBodies(t, f.store, r.ID)
	collectionAdvance(t, e)
	paused := collectionWorkerRead(t, e, scope, r.ID)
	if paused.State != "paused" || paused.Reason != "source_changed" || paused.Position.Page != 2 || paused.PageCount != 2 || !reflect.DeepEqual(preserved, collectionPageBodies(t, f.store, r.ID)) {
		t.Fatalf("duplicate page changed retained progress: %+v", paused)
	}
	calls := len(p.calls)
	worked, err := e.advance(t.Context())
	if worked || err != nil || len(p.calls) != calls {
		t.Fatal("paused duplicate was retried automatically")
	}
	oldPass := paused.PassNumber
	if _, err := e.Change(t.Context(), scope, r.ID, "resume-shifted", "resume", paused.Revision); err != nil {
		t.Fatal(err)
	}
	resumed := collectionWorkerRead(t, e, scope, r.ID)
	if resumed.Position != (Position{0, "reviews", 1}) || resumed.PassNumber != oldPass+1 {
		t.Fatal("resume reused unstable old page")
	}
	shifted := p.reviews[0]
	shifted.ID = 901
	shifted.Body = "shifted source on explicit new pass"
	p.reviewsPage = func(ctx context.Context, id, n, page int64) (reviewprovider.Page[reviewprovider.HostedReview], error) {
		return reviewprovider.Page[reviewprovider.HostedReview]{Items: []reviewprovider.HostedReview{shifted}}, p.called(stepCall{resource: "reviews", id: id, number: n, page: page})
	}
	collectionAdvance(t, e)
	after := collectionPageBodies(t, f.store, r.ID)
	if len(after) != len(preserved)+1 || !reflect.DeepEqual(after[:len(preserved)], preserved) || !strings.Contains(after[len(after)-1], "shifted source") {
		t.Fatal("resume replaced original captures")
	}
	if o := collectionDrain(t, e, scope, r.ID); o.State != "completed" {
		t.Fatal("explicit resumed pass did not complete", o)
	}
}

func TestCollectionWorkerProviderFailurePausesWithoutRetry(t *testing.T) {
	for _, kind := range []string{"rate", "unavailable", "invalid"} {
		t.Run(kind, func(t *testing.T) {
			f, e, scope, r := collectionWorkerSetup(t, Selection{[]int64{47}})
			collectionAdvance(t, e)
			original := collectionPageBodies(t, f.store, r.ID)
			code, want, status := "provider_unavailable", "source_unavailable", 503
			if kind == "rate" {
				code, want, status = "provider_rate_limited", "rate_limited", 429
			}
			if kind == "invalid" {
				code, want, status = "provider_invalid_response", "source_invalid", 502
			}
			f.provider.after = func(c stepCall) error {
				if c.resource == "reviews" {
					return &reviewprovider.Error{Code: code, Status: status, RetryAfterSeconds: 12, Message: "controlled provider failure"}
				}
				return nil
			}
			collectionAdvance(t, e)
			o := collectionWorkerRead(t, e, scope, r.ID)
			if o.State != "paused" || o.Reason != want || o.PageCount != 1 || !reflect.DeepEqual(original, collectionPageBodies(t, f.store, r.ID)) {
				t.Fatalf("provider failure advanced: %+v", o)
			}
			calls := len(f.provider.calls)
			for range 2 {
				worked, err := e.advance(t.Context())
				if worked || err != nil {
					t.Fatal("paused operation remained scheduled")
				}
			}
			if len(f.provider.calls) != calls {
				t.Fatal("provider failure retried")
			}
		})
	}
}

func TestCollectionWorkerCancellationDiscardsUncommittedResponse(t *testing.T) {
	for _, kind := range []string{"parent-context", "explicit-action"} {
		t.Run(kind, func(t *testing.T) {
			f, e, scope, r := collectionWorkerSetup(t, Selection{[]int64{47}})
			collectionAdvance(t, e)
			original := collectionPageBodies(t, f.store, r.ID)
			entered, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			releaseGate := func() { once.Do(func() { close(release) }) }
			f.provider.after = func(c stepCall) error {
				if c.resource == "reviews" {
					close(entered)
					<-release
				}
				return nil
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			go func() { defer close(done); _, err := e.advance(ctx); done <- err }()
			defer func() { releaseGate(); collectionJoin(t, done) }()
			select {
			case <-entered:
			case <-time.After(time.Second):
				t.Fatal("provider did not block")
			}
			if kind == "parent-context" {
				cancel()
			} else {
				o := collectionWorkerRead(t, e, scope, r.ID)
				if _, err := e.Change(t.Context(), scope, r.ID, "cancel-inflight", "cancel", o.Revision); err != nil {
					t.Fatal(err)
				}
			}
			releaseGate()
			collectionJoin(t, done)
			o := collectionWorkerRead(t, e, scope, r.ID)
			want := "running"
			if kind == "explicit-action" {
				want = "canceled"
			}
			if o.State != want || o.PageCount != 1 || o.Position != (Position{0, "reviews", 1}) || !reflect.DeepEqual(original, collectionPageBodies(t, f.store, r.ID)) {
				t.Fatal("cancel acknowledged or retained response", o)
			}
		})
	}
}

func TestCollectionWorkerBindingRecheckedBeforeReadAndCommit(t *testing.T) {
	for _, boundary := range []string{"before-read", "before-commit"} {
		for _, kind := range []string{"revoked", "write-removed", "worker-retired", "fingerprint", "repository"} {
			t.Run(boundary+"/"+kind, func(t *testing.T) {
				f := newCollectionStoreFixture(t)
				p, w := f.project(t, "owner/one")
				token, grant := collectionGrant(t, f, p, w, `["read","write"]`)
				scope := f.scope(t, p, w, token)
				e := f.engine(t)
				r := f.enqueue(t, scope, "collection-binding", Selection{[]int64{47}})
				mutate := func() {
					t.Helper()
					var err error
					switch kind {
					case "revoked":
						_, err = f.store.DB().Exec(`UPDATE credentials SET revoked=1 WHERE principal_id=?`, scope.PrincipalID)
					case "write-removed":
						_, err = f.store.DB().Exec(`UPDATE grants SET can_write=0 WHERE credential_id=? AND project_id=?`, grant, p)
					case "worker-retired":
						_, err = f.store.DB().Exec(`INSERT INTO worker_retirements(project_id,worker_id,retired_at,actor_id) VALUES(?,?,?,?)`, p, w, stamp(), scope.PrincipalID)
					case "repository":
						_, err = f.store.DB().Exec(`UPDATE projects SET github_repository_id=124 WHERE id=?`, scope.ProjectID)
					case "fingerprint":
						e.fingerprint = strings.Repeat("b", 64)
					}
					if err != nil {
						t.Fatal(err)
					}
				}
				if boundary == "before-read" {
					mutate()
				} else {
					f.provider.after = func(c stepCall) error {
						if c.resource == "pull" {
							mutate()
						}
						return nil
					}
				}
				collectionAdvance(t, e)
				var state, reason string
				var count int
				if err := f.store.DB().QueryRow(`SELECT state,reason,page_count FROM history_collections WHERE id=?`, r.ID).Scan(&state, &reason, &count); err != nil {
					t.Fatal(err)
				}
				expected := "configuration_changed"
				if kind == "revoked" || kind == "write-removed" || kind == "worker-retired" {
					expected = "authorization_changed"
				}
				pages, seen, _ := collectionCounts(t, f.store, r.ID)
				if state != "paused" || reason != expected || count != 0 || pages != 0 || seen != 0 {
					t.Fatalf("changed binding retained provider result: %s/%s pages=%d", state, reason, pages)
				}
				calls := 0
				if boundary == "before-commit" {
					calls = 2
				}
				if len(f.provider.calls) != calls {
					t.Fatal("binding refusal performed unexpected provider work")
				}
			})
		}
	}
}

func TestCollectionWorkerRunCancelJoinRestartNewPass(t *testing.T) {
	f, e, scope, r := collectionWorkerSetup(t, Selection{[]int64{47}})
	collectionAdvance(t, e)
	collectionAdvance(t, e)
	before := collectionWorkerRead(t, e, scope, r.ID)
	original := collectionPageBodies(t, f.store, r.ID)
	if before.Position != (Position{0, "reviews", 2}) {
		t.Fatal("fixture lacks unfinished resource")
	}
	entered := make(chan struct{})
	p := &collectionWorkerProvider{stepProvider: f.provider}
	p.reviewsPage = func(ctx context.Context, id, n, page int64) (reviewprovider.Page[reviewprovider.HostedReview], error) {
		if err := p.called(stepCall{resource: "reviews", id: id, number: n, page: page}); err != nil {
			return reviewprovider.Page[reviewprovider.HostedReview]{}, err
		}
		close(entered)
		<-ctx.Done()
		return reviewprovider.Page[reviewprovider.HostedReview]{}, ctx.Err()
	}
	e.provider = p
	ctx, cancel := context.WithCancel(t.Context())
	done, err := e.Run(ctx)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-entered:
	case <-time.After(time.Second):
		cancel()
		t.Fatal("worker did not claim unfinished page")
	}
	cancel()
	collectionJoin(t, done)
	interrupted := collectionWorkerRead(t, e, scope, r.ID)
	if interrupted.State != "running" || interrupted.Position.Page != 1 || interrupted.PassNumber != before.PassNumber+1 || interrupted.PageCount != 2 || !reflect.DeepEqual(original, collectionPageBodies(t, f.store, r.ID)) {
		t.Fatal("canceled run retained response", interrupted)
	}
	restarted, err := New(f.store, f.provider, strings.Repeat("a", 64))
	if err != nil {
		t.Fatal(err)
	}
	ctx2, cancel2 := context.WithCancel(t.Context())
	defer cancel2()
	done2, err := restarted.Run(ctx2)
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.After(2 * time.Second)
	for {
		o := collectionWorkerRead(t, restarted, scope, r.ID)
		if o.State == "completed" {
			if o.PassNumber <= interrupted.PassNumber || o.PageCount <= 2 {
				t.Fatal("restart did not start new pass")
			}
			break
		}
		select {
		case <-deadline:
			cancel2()
			collectionJoin(t, done2)
			t.Fatal("restart did not complete")
		case <-time.After(time.Millisecond):
		}
	}
	cancel2()
	collectionJoin(t, done2)
	after := collectionPageBodies(t, f.store, r.ID)
	if !reflect.DeepEqual(after[:len(original)], original) {
		t.Fatal("restart rewrote earlier committed pages")
	}
	var c Capture
	if json.Unmarshal([]byte(after[2]), &c) != nil || c.Resource != "reviews" || c.Page != 1 {
		t.Fatal("restart reused old provider offset")
	}
}

func TestCollectionWorkerWriterContentionRetainsCapturedPageWithoutRefetch(t *testing.T) {
	f, e, scope, r := collectionWorkerSetup(t, Selection{[]int64{47}})
	// A separate SQLite writer acquires the actual WAL write lock only after
	// the worker has claimed its page and entered provider work.
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	releaseGate := func() { once.Do(func() { close(release) }) }
	f.provider.after = func(c stepCall) error {
		if c.resource == "pull" {
			close(entered)
			<-release
		}
		return nil
	}
	retry := observeCollectionWrite(t, e, "commit")
	done := make(chan error, 1)
	go func() { defer close(done); _, err := e.advance(t.Context()); done <- err }()
	defer func() { releaseGate(); collectionJoin(t, done) }()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("provider did not start")
	}
	lock, err := f.store.DB().BeginTx(t.Context(), nil)
	if err != nil {
		releaseGate()
		t.Fatal(err)
	}
	defer lock.Rollback()
	if _, err = lock.Exec(`UPDATE workers SET name=name WHERE project_id=? AND id=?`, scope.ProjectID, scope.WorkerID); err != nil {
		lock.Rollback()
		releaseGate()
		t.Fatal(err)
	}
	releaseGate()
	// The independent lock is real, not a mocked overload. The response must
	// stay in memory until the bounded local retry can acquire the writer.
	select {
	case err := <-done:
		lock.Rollback()
		t.Fatalf("worker abandoned captured response under writer contention: %v", err)
	case <-retry:
	case <-time.After(3 * time.Second):
		t.Fatal("worker did not attempt a contended commit")
	}
	if err := lock.Rollback(); err != nil {
		t.Fatal(err)
	}
	collectionJoin(t, done)
	o := collectionWorkerRead(t, e, scope, r.ID)
	if o.PageCount != 1 || len(f.provider.calls) != 2 {
		t.Fatal("local contention repeated provider acquisition", o, len(f.provider.calls))
	}
	pages, seen, events := collectionCounts(t, f.store, r.ID)
	if pages != 1 || seen != 1 || events != 3 {
		t.Fatalf("contended page partially/duplicately committed: %d/%d/%d", pages, seen, events)
	}
}

func TestCollectionWorkerRunRetriesTransientClaimContention(t *testing.T) {
	f, e, scope, r := collectionWorkerSetup(t, Selection{[]int64{47}})
	completed := collectionDrain(t, e, scope, r.ID)
	if completed.State != "completed" {
		t.Fatal("fixture did not complete its initial pass")
	}
	firstPassCalls := len(f.provider.calls)
	retry := observeCollectionWrite(t, e, "claim")

	ctx, cancel := context.WithCancel(t.Context())
	done, err := e.Run(ctx)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	defer func() {
		cancel()
		collectionJoin(t, done)
	}()

	// Requeue the retained operation in a real SQLite transaction while holding
	// the writer lock. The worker is already running and idle; signal it before
	// commit so its claim sees actual SQLITE_BUSY rather than an injected error.
	var lock *sql.Tx
	lockDeadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(lockDeadline) {
		lock, err = f.store.DB().BeginTx(ctx, nil)
		if err == nil {
			var result sql.Result
			result, err = lock.ExecContext(ctx, `UPDATE history_collections SET state='queued',revision=revision+1,reason='',position_json='{"pull_index":0,"resource":"pull","page":1}',pass_number=pass_number+1,updated_at=? WHERE project_id=? AND id=? AND state='completed' AND revision=?`, stamp(), scope.ProjectID, r.ID, completed.Revision)
			if err == nil {
				if changed, rowsErr := result.RowsAffected(); rowsErr != nil || changed != 1 {
					_ = lock.Rollback()
					t.Fatalf("fixture requeue changed %d rows: %v", changed, rowsErr)
				}
				break
			}
			_ = lock.Rollback()
			lock = nil
		}
		var coded interface{ Code() int }
		if !errors.As(err, &coded) || coded.Code()&255 != 5 && coded.Code()&255 != 6 {
			t.Fatalf("could not acquire a real SQLite writer lock for claim proof: %v", err)
		}
		time.Sleep(5 * time.Millisecond)
	}
	if lock == nil {
		t.Fatal("could not acquire a real SQLite writer lock for claim proof")
	}
	defer lock.Rollback()
	if err := core.AppendEvent(ctx, lock, scope, "history.collection_changed", r.ID, completed.Revision+1, struct{}{}); err != nil {
		t.Fatal(err)
	}
	e.signal()
	select {
	case workerErr := <-done:
		t.Fatalf("worker exited on transient claim contention: %v", workerErr)
	case <-retry:
	case <-time.After(3 * time.Second):
		t.Fatal("worker did not attempt a contended claim")
	}
	if err := lock.Commit(); err != nil {
		t.Fatal(err)
	}

	deadline := time.After(3 * time.Second)
	for {
		current := collectionWorkerRead(t, e, scope, r.ID)
		if current.State == "completed" && current.PageCount == completed.PageCount*2 {
			break
		}
		select {
		case <-deadline:
			t.Fatalf("worker did not retry the contended claim: %+v", current)
		case <-time.After(time.Millisecond):
		}
	}
	current := collectionWorkerRead(t, e, scope, r.ID)
	if current.PageCount != completed.PageCount*2 || current.PassNumber <= completed.PassNumber {
		t.Fatalf("retried pass did not preserve and extend captured pages: %+v", current)
	}
	cancel()
	collectionJoin(t, done)
	if len(f.provider.calls) != firstPassCalls*2 {
		t.Fatalf("retried claim changed provider-call count: first=%d total=%d", firstPassCalls, len(f.provider.calls))
	}
}

func TestCollectionWorkerRunRetainsCapturedPageBeyondCommitRetryWindow(t *testing.T) {
	synctest.Test(t, testCollectionWorkerRunRetainsCapturedPageBeyondCommitRetryWindow)
}

func testCollectionWorkerRunRetainsCapturedPageBeyondCommitRetryWindow(t *testing.T) {
	f, e, scope, r := collectionWorkerSetup(t, Selection{[]int64{47}})
	firstProviderEntered, releaseFirstProvider := make(chan struct{}), make(chan struct{})
	nextProviderEntered, releaseNextProvider := make(chan struct{}), make(chan struct{})
	var firstEnteredOnce, firstReleaseOnce, nextEnteredOnce, nextReleaseOnce sync.Once
	releaseProviders := func() {
		firstReleaseOnce.Do(func() { close(releaseFirstProvider) })
		nextReleaseOnce.Do(func() { close(releaseNextProvider) })
	}
	f.provider.after = func(call stepCall) error {
		switch call.resource {
		case "pull":
			firstEnteredOnce.Do(func() { close(firstProviderEntered) })
			<-releaseFirstProvider
		case "reviews":
			nextEnteredOnce.Do(func() { close(nextProviderEntered) })
			<-releaseNextProvider
		}
		return nil
	}
	commitRetry := observeCollectionWrite(t, e, "commit")
	ctx, cancel := context.WithCancel(t.Context())
	done, err := e.Run(ctx)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	defer func() {
		cancel()
		releaseProviders()
		collectionJoin(t, done)
	}()
	select {
	case <-firstProviderEntered:
	case <-time.After(time.Second):
		t.Fatal("worker did not enter its first provider read")
	}

	// Hold a genuine SQLite writer lock only after the provider has produced its
	// response. Its page must remain in memory while each bounded SQL attempt
	// contends, even past the former 15-second overall retry deadline.
	lock, err := f.store.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Rollback()
	if _, err := lock.ExecContext(ctx, `UPDATE workers SET name=name WHERE project_id=? AND id=?`, scope.ProjectID, scope.WorkerID); err != nil {
		_ = lock.Rollback()
		t.Fatal(err)
	}
	firstReleaseOnce.Do(func() { close(releaseFirstProvider) })
	select {
	case <-commitRetry:
	case <-time.After(3 * time.Second):
		t.Fatal("first page did not attempt a contended commit")
	}
	started := time.Now()
	hold := time.NewTimer(15500 * time.Millisecond)
	defer hold.Stop()
	var lastRetry time.Time
holdWriter:
	for {
		select {
		case <-commitRetry:
			lastRetry = time.Now()
		case workerErr := <-done:
			t.Fatalf("worker abandoned a captured page during prolonged writer contention: %v", workerErr)
		case <-hold.C:
			break holdWriter
		}
	}
	if !lastRetry.After(started.Add(15 * time.Second)) {
		t.Fatal("no contended commit after the former 15-second retry deadline")
	}
	if err := lock.Rollback(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-nextProviderEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("worker did not commit the retained response and advance")
	}
	current := collectionWorkerRead(t, e, scope, r.ID)
	if current.PageCount != 1 || current.State != "running" {
		t.Fatalf("captured page was not durably committed before the next read: %+v", current)
	}
	capturedPages := collectionPageBodies(t, f.store, r.ID)
	if len(capturedPages) != 1 {
		t.Fatalf("expected one persisted capture before the next read, got %d", len(capturedPages))
	}
	pullCalls := 0
	for _, call := range f.provider.calls {
		if call.resource == "pull" {
			pullCalls++
		}
	}
	if pullCalls != 1 {
		t.Fatalf("writer contention refetched the captured pull page: %d provider calls", pullCalls)
	}
	shutdownLock, err := f.store.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer shutdownLock.Rollback()
	if _, err := shutdownLock.ExecContext(ctx, `UPDATE workers SET name=name WHERE project_id=? AND id=?`, scope.ProjectID, scope.WorkerID); err != nil {
		t.Fatal(err)
	}
	// Drain refused first-page attempts now that the second provider step is
	// gated. A new signal must come from its own contended commit.
drain:
	for {
		select {
		case <-commitRetry:
		default:
			break drain
		}
	}
	nextReleaseOnce.Do(func() { close(releaseNextProvider) })
	select {
	case <-commitRetry:
	case <-time.After(3 * time.Second):
		t.Fatal("second page did not attempt a contended commit")
	}
	cancel()
	releaseProviders()
	select {
	case workerErr := <-done:
		if workerErr != nil {
			t.Fatalf("worker shutdown returned a retryable commit error: %v", workerErr)
		}
	case <-time.After(time.Second):
		t.Fatal("worker did not stop promptly when shutdown canceled the contended commit")
	}
	_ = shutdownLock.Rollback() // Canceling ctx may already have rolled it back.
	collectionJoin(t, done)
	current = collectionWorkerRead(t, e, scope, r.ID)
	if current.PageCount != 1 || current.State != "running" {
		t.Fatalf("shutdown changed or lost the committed page: %+v", current)
	}
	if pages := collectionPageBodies(t, f.store, r.ID); !reflect.DeepEqual(capturedPages, pages) {
		t.Fatal("shutdown changed the persisted capture")
	}
}

func TestCollectionWorkerQueuedContinuationRestartStartsNewPass(t *testing.T) {
	f, e, scope, r := collectionWorkerSetup(t, Selection{[]int64{47}})
	collectionAdvance(t, e)
	collectionAdvance(t, e)
	before := collectionWorkerRead(t, e, scope, r.ID)
	preserved := collectionPageBodies(t, f.store, r.ID)
	if before.State != "queued" || before.Position != (Position{0, "reviews", 2}) || before.PageCount != 2 {
		t.Fatal("fixture did not stop after committed page one")
	}
	// Nothing is in flight: this is a process boundary after capture commit but
	// before the next claim, unlike the existing running-page cancellation test.
	restarted, err := New(f.store, f.provider, strings.Repeat("a", 64))
	if err != nil {
		t.Fatal(err)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	releaseGate := func() { once.Do(func() { close(release) }) }
	var first stepCall
	f.provider.after = func(call stepCall) error {
		if call.resource == "reviews" && first.resource == "" {
			first = call
			close(entered)
			<-release
		}
		return nil
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done, err := restarted.Run(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { cancel(); releaseGate(); collectionJoin(t, done) }()
	select {
	case <-entered:
	case <-time.After(time.Second):
		cancel()
		t.Fatal("restarted provider did not enter")
	}
	current := collectionWorkerRead(t, restarted, scope, r.ID)
	if first.page != 1 || current.Position != (Position{0, "reviews", 1}) || current.PassNumber != before.PassNumber+1 || current.Revision <= before.Revision || current.PageCount != before.PageCount {
		releaseGate()
		cancel()
		collectionJoin(t, done)
		t.Fatal("queued provider continuation was reused after restart")
	}
	if !collectionEventRevision(t, f.store, r.ID, before.Revision+1) {
		releaseGate()
		cancel()
		collectionJoin(t, done)
		t.Fatal("restart recovery changed the operation without a matching durable event")
	}
	releaseGate()
	deadline := time.After(2 * time.Second)
	for {
		o := collectionWorkerRead(t, restarted, scope, r.ID)
		if o.State == "completed" {
			break
		}
		select {
		case <-deadline:
			cancel()
			collectionJoin(t, done)
			t.Fatal("restarted queued collection did not finish")
		case <-time.After(time.Millisecond):
		}
	}
	cancel()
	collectionJoin(t, done)
	after := collectionPageBodies(t, f.store, r.ID)
	if len(after) <= len(preserved) || !reflect.DeepEqual(after[:len(preserved)], preserved) {
		t.Fatal("queued restart changed committed capture bytes")
	}
	var firstNew Capture
	if json.Unmarshal([]byte(after[len(preserved)]), &firstNew) != nil || firstNew.Resource != "reviews" || firstNew.Page != 1 {
		t.Fatal("retained restarted capture is not page one")
	}
	tx, err := f.store.DB().BeginTx(t.Context(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := ValidateSnapshot(t.Context(), tx); err != nil {
		t.Fatal("genuine queued restart did not conserve a valid retained snapshot", err)
	}
}

func TestCollectionWorkerRecoveryEventFailureRollsBackAndRetries(t *testing.T) {
	f, e, scope, r := collectionWorkerSetup(t, Selection{[]int64{47}})
	collectionAdvance(t, e)
	collectionAdvance(t, e)
	before := collectionWorkerRead(t, e, scope, r.ID)
	if before.State != "queued" || before.Position.Page != 2 {
		t.Fatal("fixture did not create a queued continuation")
	}
	rowsBefore := collectionStoreRows(t, f)
	callsBefore := len(f.provider.calls)
	trigger := `CREATE TRIGGER collection_recovery_event_fault BEFORE INSERT ON events WHEN NEW.resource_id='` + r.ID + `' AND NEW.event_type='history.collection_changed' AND NEW.revision=` + fmt.Sprint(before.Revision+1) + ` BEGIN SELECT RAISE(ABORT,'controlled recovery event failure'); END`
	if _, err := f.store.DB().Exec(trigger); err != nil {
		t.Fatal(err)
	}
	restarted, err := New(f.store, f.provider, strings.Repeat("a", 64))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done, err := restarted.Run(ctx)
	if err == nil || done != nil {
		if done != nil {
			cancel()
			collectionJoin(t, done)
		}
		t.Fatal("startup did not fail atomically when recovery event insertion failed")
	}
	if collectionStoreRows(t, f) != rowsBefore || len(f.provider.calls) != callsBefore {
		t.Fatal("failed recovery changed collection, captures, receipts/events or invoked provider work")
	}
	if _, err := f.store.DB().Exec(`DROP TRIGGER collection_recovery_event_fault`); err != nil {
		t.Fatal(err)
	}

	entered, release := make(chan struct{}), make(chan struct{})
	f.provider.after = func(call stepCall) error {
		if call.resource == "reviews" {
			close(entered)
			<-release
		}
		return nil
	}
	retryCtx, retryCancel := context.WithCancel(t.Context())
	done, err = restarted.Run(retryCtx)
	if err != nil {
		retryCancel()
		t.Fatal(err)
	}
	var releaseOnce sync.Once
	releaseProvider := func() { releaseOnce.Do(func() { close(release) }) }
	defer func() {
		retryCancel()
		releaseProvider()
		collectionJoin(t, done)
	}()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("worker did not retry recovery after the event fault was removed")
	}
	if !collectionEventRevision(t, f.store, r.ID, before.Revision+1) {
		t.Fatal("successful recovery retry omitted its durable event")
	}
}

func TestCollectionWorkerPageOneStartupHasOnlyClaimEvent(t *testing.T) {
	f, e, scope, r := collectionWorkerSetup(t, Selection{[]int64{47}})
	entered, release := make(chan struct{}), make(chan struct{})
	f.provider.after = func(call stepCall) error {
		if call.resource == "pull" {
			close(entered)
			<-release
		}
		return nil
	}
	ctx, cancel := context.WithCancel(t.Context())
	done, err := e.Run(ctx)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	var releaseOnce sync.Once
	releaseProvider := func() { releaseOnce.Do(func() { close(release) }) }
	defer func() {
		cancel()
		releaseProvider()
		collectionJoin(t, done)
	}()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("page-one work did not start")
	}
	current := collectionWorkerRead(t, e, scope, r.ID)
	if current.State != "running" || current.Revision != 2 || current.Position != Start() || current.PageCount != 0 || !collectionEventRevision(t, f.store, r.ID, 2) {
		t.Fatal("ordinary queued page-one startup invented or omitted a transition")
	}
	var events int
	if err := f.store.DB().QueryRow(`SELECT count(*) FROM events WHERE resource_id=?`, r.ID).Scan(&events); err != nil {
		t.Fatal(err)
	}
	if events != 2 {
		t.Fatal("ordinary page-one startup emitted an extra recovery event")
	}
}

func TestCollectionSnapshotChecksContinuationIdentity(t *testing.T) {
	for _, kind := range []string{"resource-transition", "reader-mismatch", "capture-storage-type"} {
		t.Run(kind, func(t *testing.T) {
			f, e, scope, receipt := collectionWorkerSetup(t, Selection{[]int64{47}})
			collectionAdvance(t, e)
			if kind == "reader-mismatch" {
				collectionAdvance(t, e)
			}
			check := func() error {
				tx, err := f.store.DB().BeginTx(t.Context(), &sql.TxOptions{ReadOnly: true})
				if err != nil {
					t.Fatal(err)
				}
				defer tx.Rollback()
				return ValidateSnapshot(t.Context(), tx)
			}
			if err := check(); err != nil {
				t.Fatal("original checkpoint should validate", err)
			}
			if kind == "capture-storage-type" {
				var page string
				err := f.store.DB().QueryRow(`SELECT id FROM history_collection_pages WHERE collection_id=?`, receipt.ID).Scan(&page)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := e.Capture(t.Context(), scope, receipt.ID, page); err != nil {
					t.Fatal(err)
				}
				if _, err := f.store.DB().Exec(`UPDATE history_collection_pages SET body_json=CAST(body_json AS BLOB) WHERE id=?`, page); err != nil {
					t.Fatal(err)
				}
				if _, err := e.Capture(t.Context(), scope, receipt.ID, page); err == nil {
					t.Fatal("capture read admitted malformed stored type")
				}
			} else if kind == "resource-transition" {
				if _, err := f.store.DB().Exec(`UPDATE history_collections SET pass_number=1 WHERE id=?`, receipt.ID); err != nil {
					t.Fatal(err)
				}
			} else {
				if _, err := f.store.DB().Exec(`UPDATE history_collections SET reader_fingerprint=? WHERE id=?`, strings.Repeat("b", 64), receipt.ID); err != nil {
					t.Fatal(err)
				}
			}
			var failure *core.Error
			if err := check(); !errors.As(err, &failure) || failure.Code != "storage_unavailable" {
				t.Fatalf("malformed retained continuation or capture was accepted: %v", err)
			}
		})
	}
}

func TestCollectionWorkerClaimsChronologicalMixedTimestampQueue(t *testing.T) {
	f, e, scope, older := collectionWorkerSetup(t, Selection{[]int64{47}})
	newer := f.enqueue(t, scope, "newer-queue-record", Selection{[]int64{47}})
	for id, value := range map[string]string{older.ID: "2026-12-03T00:00:00.1Z", newer.ID: "2026-12-03T00:00:00.100000001Z"} {
		if _, err := f.store.DB().Exec(`UPDATE history_collections SET updated_at=? WHERE id=?`, value, id); err != nil {
			t.Fatal(err)
		}
	}
	collectionAdvance(t, e)
	if current := collectionWorkerRead(t, e, scope, older.ID); current.PageCount != 1 {
		t.Fatalf("older retained timestamp did not win: %+v", current)
	}
	if current := collectionWorkerRead(t, e, scope, newer.ID); current.PageCount != 0 {
		t.Fatalf("newer retained timestamp was processed first: %+v", current)
	}
}

func TestCollectionWorkerRetriesTransientStartupRecovery(t *testing.T) {
	f, e, scope, first := collectionWorkerSetup(t, Selection{[]int64{47}})
	collectionAdvance(t, e)
	collectionAdvance(t, e)
	previous := collectionWorkerRead(t, e, scope, first.ID)
	if previous.Position != (Position{0, "reviews", 2}) {
		t.Fatal("fixture did not reach a retained continuation", previous)
	}
	lock, err := f.store.DB().BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Rollback()
	if _, err := lock.Exec(`UPDATE workers SET name=name WHERE project_id=? AND id=?`, scope.ProjectID, scope.WorkerID); err != nil {
		t.Fatal(err)
	}
	observed := observeCollectionWrite(t, e, "startup")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	type started struct {
		done <-chan error
		err  error
	}
	result := make(chan started, 1)
	go func() { done, err := e.Run(ctx); result <- started{done, err} }()
	select {
	case early := <-result:
		if early.done != nil {
			cancel()
			collectionJoin(t, early.done)
		}
		t.Fatalf("startup did not retry the contended recovery: %v", early.err)
	case <-observed:
	case <-time.After(3 * time.Second):
		t.Fatal("startup recovery did not reach the held writer")
	}
	if err := lock.Rollback(); err != nil {
		t.Fatal(err)
	}
	select {
	case started := <-result:
		if started.err != nil {
			t.Fatal(started.err)
		}
		defer func() { cancel(); collectionJoin(t, started.done) }()
	case <-time.After(3 * time.Second):
		t.Fatal("startup recovery did not resume")
	}
	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	for {
		current := collectionWorkerRead(t, e, scope, first.ID)
		if current.State == "completed" && current.PassNumber > previous.PassNumber {
			return
		}
		select {
		case <-timer.C:
			t.Fatalf("recovered work did not finish: %+v", current)
		case <-time.After(time.Millisecond):
		}
	}
}
