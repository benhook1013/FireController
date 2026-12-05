package core

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

func presenceID(n int) string { return fmt.Sprintf("worker_%032x", n) }
func presenceRequest(ctx context.Context, worker, session string) *http.Request {
	r := httptest.NewRequest("GET", "http://synthetic/", nil).WithContext(ctx)
	r.SetPathValue("project_id", "project")
	r.Header.Set("Authorization", "Bearer synthetic-core-stream-token-1234567")
	if worker != "" {
		r.Header.Set("X-FC-Worker", worker)
	}
	if session != "" {
		r.Header.Set("X-FC-Session", session)
	}
	return r
}
func workerPresenceFixture(t *testing.T) (*Store, Scope) {
	t.Helper()
	s, _, _ := streamFixture(t)
	for _, statement := range []struct {
		query string
		args  []any
	}{
		{"UPDATE workers SET id=?", []any{presenceID(1)}},
		{"INSERT INTO workers VALUES('project',?,'second')", []any{presenceID(2)}},
		{"INSERT INTO projects VALUES('other','other',2,'synthetic/other'); INSERT INTO project_handles VALUES('other','other'),('project','project')", nil},
		{"INSERT INTO workers VALUES('other',?,'other')", []any{presenceID(1)}},
		{"INSERT INTO grants(credential_id,project_id,can_read,can_write) VALUES('credential','other',1,1)", nil},
	} {
		if _, err := s.DB().Exec(statement.query, statement.args...); err != nil {
			t.Fatal(err)
		}
	}
	scope, err := s.Scope(presenceRequest(context.Background(), "", ""), "read")
	if err != nil {
		t.Fatal(err)
	}
	return s, scope
}
func presenceRead(t *testing.T, s *Store, scope Scope, ids ...string) WorkerPresence {
	t.Helper()
	v, err := s.ReadWorkerPresence(context.Background(), scope, ids)
	if err != nil {
		t.Fatal(err)
	}
	return v
}
func presenceEventually(t *testing.T, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for !condition() {
		if time.Now().After(deadline) {
			t.Fatal("contact callback did not complete")
		}
		time.Sleep(time.Millisecond)
	}
}
func presenceAttached(s *Store) int {
	p := &s.workerContact
	p.mu.Lock()
	defer p.mu.Unlock()
	n := 0
	for _, e := range p.entries {
		n += e.attached
	}
	return n
}

// Entire durable fixture snapshot, not just counters: contact must not create
// receipts/events or alter identities, grants, messages or acknowledgments.
// Include sequence state so inserting and deleting an event cannot look inert.
func presenceDurableHash(t *testing.T, s *Store) [32]byte {
	t.Helper()
	rows, err := s.DB().Query("SELECT name,sql FROM sqlite_schema WHERE type='table' AND (name NOT LIKE 'sqlite_%' OR name='sqlite_sequence') ORDER BY name")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	var records []any
	for rows.Next() {
		var name, ddl string
		if err := rows.Scan(&name, &ddl); err != nil {
			t.Fatal(err)
		}
		names = append(names, name)
		records = append(records, []string{name, ddl})
	}
	if err = rows.Err(); err != nil {
		t.Fatal(err)
	}
	rows.Close()
	for _, name := range names {
		rows, err := s.DB().Query(`SELECT * FROM "` + name + `" ORDER BY rowid`)
		if err != nil {
			t.Fatal(err)
		}
		columns, err := rows.Columns()
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			values := make([]any, len(columns))
			args := make([]any, len(columns))
			for i := range values {
				args[i] = &values[i]
			}
			if err := rows.Scan(args...); err != nil {
				t.Fatal(err)
			}
			records = append(records, []any{name, values})
		}
		if err = rows.Err(); err != nil {
			t.Fatal(err)
		}
		rows.Close()
	}
	data, err := json.Marshal(records)
	if err != nil {
		t.Fatal(err)
	}
	return sha256.Sum256(data)
}

// Signal after the first lifetime check has captured its result so cancellation
// is deterministically between that check and mutex admission.
type contactAdmissionContext struct {
	context.Context
	firstCheck chan struct{}
	once       sync.Once
}

func (c *contactAdmissionContext) Err() error {
	err := c.Context.Err()
	c.once.Do(func() { close(c.firstCheck) })
	return err
}

func TestWorkerPresenceCancelledBeforeAdmissionDoesNotRecord(t *testing.T) {
	s, _ := workerPresenceFixture(t)
	scope, err := s.Scope(presenceRequest(context.Background(), presenceID(1), strings.Repeat("a", 32)), "read")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	probe := &contactAdmissionContext{Context: ctx, firstCheck: make(chan struct{})}
	returned := make(chan struct{})
	s.workerContact.mu.Lock()
	go func() {
		s.observeWorkerContact(probe, scope)
		close(returned)
	}()
	select {
	case <-probe.firstCheck:
		cancel()
		s.workerContact.mu.Unlock()
	case <-time.After(time.Second):
		s.workerContact.mu.Unlock()
		t.Fatal("contact never checked its lifetime")
	}
	select {
	case <-returned:
	case <-time.After(time.Second):
		t.Fatal("contact did not return")
	}
	if got := presenceRead(t, s, scope, scope.WorkerID).Items[0]; got.Attached || got.LastSeenAt != nil {
		t.Fatal("cancelled contact was recorded")
	}
}

func TestWorkerPresenceOverlappingLifetimesIsolationAndNoDurableWrites(t *testing.T) {
	s, reader := workerPresenceFixture(t)
	before := presenceDurableHash(t, s)
	initial := presenceRead(t, s, reader, presenceID(2), presenceID(1))
	if !initial.Complete || initial.ObservedSince.IsZero() || initial.EvaluatedAt.Before(initial.ObservedSince) || initial.Items[0].WorkerID != presenceID(2) || initial.Items[1].LastSeenAt != nil {
		t.Fatal("initial unknown/order/window")
	}
	c1, cancel1 := context.WithCancel(context.Background())
	defer cancel1()
	c2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	c3, cancel3 := context.WithCancel(context.Background())
	defer cancel3()
	for i, ctx := range []context.Context{c1, c2, c3} {
		session := strings.Repeat("a", 32)
		if i == 2 {
			session = strings.Repeat("b", 32)
		}
		if _, err := s.Scope(presenceRequest(ctx, presenceID(1), session), "read"); err != nil {
			t.Fatal(err)
		}
	}
	v := presenceRead(t, s, reader, presenceID(2), presenceID(1))
	if v.Items[0].Attached || v.Items[0].LastSeenAt != nil || !v.Items[1].Attached || v.Items[1].LastSeenAt == nil || presenceAttached(s) != 3 {
		t.Fatal("overlap/contact attribution")
	}
	other := reader
	other.ProjectID = "other"
	if presenceRead(t, s, other, presenceID(1)).Items[0].LastSeenAt != nil {
		t.Fatal("cross-project leak")
	}
	raw, _ := json.Marshal(v)
	for _, secret := range []string{"principal", strings.Repeat("a", 32), strings.Repeat("b", 32), reader.tokenHash} {
		if strings.Contains(string(raw), secret) {
			t.Fatal("private contact attribution leaked")
		}
	}
	cancel1()
	presenceEventually(t, func() bool { return presenceAttached(s) == 2 })
	if !presenceRead(t, s, reader, presenceID(1)).Items[0].Attached {
		t.Fatal("one cancel removed overlapping client")
	}
	cancel2()
	presenceEventually(t, func() bool { return presenceAttached(s) == 1 })
	cancel3()
	presenceEventually(t, func() bool { return presenceAttached(s) == 0 })
	last := presenceRead(t, s, reader, presenceID(1))
	if last.Items[0].Attached || !last.Items[0].LastSeenAt.Equal(*v.Items[1].LastSeenAt) {
		t.Fatal("cancellation fabricated contact or lost history")
	}
	if before != presenceDurableHash(t, s) {
		t.Fatal("contact/read changed durable state")
	}
}

func TestWorkerPresenceHeadersAuthorizationAndBrowserExclusion(t *testing.T) {
	s, reader := workerPresenceFixture(t)
	before := presenceDurableHash(t, s)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if _, err := s.Scope(presenceRequest(ctx, presenceID(1), ""), "read"); err != nil {
		t.Fatal(err)
	}
	for _, values := range [][]string{{""}, {"a"}, {strings.Repeat("A", 32)}, {strings.Repeat("g", 32)}, {strings.Repeat("a", 32) + "," + strings.Repeat("b", 32)}, {strings.Repeat("a", 32), strings.Repeat("a", 32)}} {
		r := presenceRequest(ctx, presenceID(1), "")
		r.Header["X-Fc-Session"] = values
		_, err := s.Scope(r, "read")
		browserCoreCode(t, err, "validation_failed")
	}
	invalid := presenceRequest(ctx, presenceID(1), strings.Repeat("a", 32))
	invalid.Header.Set("Authorization", "Bearer unknown")
	_, err := s.Scope(invalid, "read")
	browserCoreCode(t, err, "unauthorized")
	missing := presenceRequest(ctx, presenceID(3), strings.Repeat("a", 32))
	_, err = s.Scope(missing, "read")
	browserCoreCode(t, err, "not_found")
	if len(s.workerContact.entries) != 0 || presenceRead(t, s, reader, presenceID(1)).Items[0].LastSeenAt != nil {
		t.Fatal("old/invalid requests claimed coverage")
	}
	if before != presenceDurableHash(t, s) {
		t.Fatal("invalid requests changed durable state")
	}
	// Existing browser fixture chooses worker 'worker'; select our canonical worker.
	id, cookie := browserCoreSession(t, s)
	r := browserCoreRequest(s, id, cookie)
	r.Header.Set("X-FC-Worker", presenceID(1))
	browserScope, err := s.Scope(r, "read")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.ReadWorkerPresence(context.Background(), browserScope, []string{presenceID(1)}); err != nil {
		t.Fatal(err)
	}
	r.Header.Set("X-FC-Session", strings.Repeat("a", 32))
	_, err = s.Scope(r, "read")
	browserCoreCode(t, err, "validation_failed")
	if len(s.workerContact.entries) != 0 {
		t.Fatal("browser claimed contact")
	}
	// Current read authorization is rechecked, independent of cached Scope.
	if _, err = s.DB().Exec("UPDATE grants SET can_read=0 WHERE credential_id='credential'"); err != nil {
		t.Fatal(err)
	}
	_, err = s.ReadWorkerPresence(context.Background(), reader, []string{presenceID(1)})
	browserCoreCode(t, err, "forbidden")
	if _, err = s.DB().Exec("UPDATE credentials SET revoked=1 WHERE id='credential'"); err != nil {
		t.Fatal(err)
	}
	_, err = s.Scope(presenceRequest(ctx, presenceID(1), strings.Repeat("a", 32)), "read")
	browserCoreCode(t, err, "unauthorized")
	_, err = s.ReadWorkerPresence(context.Background(), reader, []string{presenceID(1)})
	browserCoreCode(t, err, "unauthorized")
}

func TestWorkerPresenceReadBoundsAndCurrentMembership(t *testing.T) {
	s, reader := workerPresenceFixture(t)
	for _, ids := range [][]string{nil, {}, {""}, {strings.Repeat("z", 129)}, {"bad\x00identity"}, {presenceID(1), presenceID(1)}} {
		_, err := s.ReadWorkerPresence(context.Background(), reader, ids)
		browserCoreCode(t, err, "validation_failed")
	}
	_, err := s.ReadWorkerPresence(context.Background(), reader, []string{presenceID(99)})
	browserCoreCode(t, err, "not_found")
	_, err = s.ReadWorkerPresence(t.Context(), reader, []string{"retained worker"})
	browserCoreCode(t, err, "not_found")
	if _, err = s.DB().Exec("INSERT INTO workers VALUES('project','retained worker','Retained worker')"); err != nil {
		t.Fatal(err)
	}
	if v := presenceRead(t, s, reader, "retained worker"); len(v.Items) != 1 || v.Items[0].WorkerID != "retained worker" {
		t.Fatalf("retained identity not returned: %+v", v)
	}
	ids := make([]string, 101)
	for i := range ids {
		ids[i] = presenceID(i + 100)
		if _, err = s.DB().Exec("INSERT INTO workers VALUES('project',?,?)", ids[i], fmt.Sprint(i)); err != nil {
			t.Fatal(err)
		}
	}
	before := presenceDurableHash(t, s)
	_, err = s.ReadWorkerPresence(t.Context(), reader, ids)
	browserCoreCode(t, err, "validation_failed")
	v := presenceRead(t, s, reader, ids[:100]...)
	if len(v.Items) != 100 || v.Items[99].WorkerID != ids[99] || before != presenceDurableHash(t, s) {
		t.Fatal("maximum bound/read-only order")
	}
}

func TestWorkerPresenceQuietStreamHeartbeatAndRevocation(t *testing.T) {
	s, reader := workerPresenceFixture(t)
	streamCtx, cancelStream := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelStream()
	authCtx, cancelAuth := context.WithCancel(streamCtx)
	scope, err := s.ScopeWithLifetime(presenceRequest(authCtx, presenceID(1), strings.Repeat("c", 32)), "read", streamCtx)
	if err != nil {
		t.Fatal(err)
	}
	cancelAuth()
	initial := presenceRead(t, s, reader, presenceID(1))
	if !initial.Items[0].Attached {
		t.Fatal("auth context cancellation ended stream lease")
	}
	before := presenceDurableHash(t, s)
	heartbeats := 0
	cursor := s.Cursor(scope, messageFeed+scope.WorkerID, "0")
	err = s.streamMessageEvents(streamCtx, scope, cursor, 1, func(EventPage) error { return nil }, func() error {
		heartbeats++
		if heartbeats == 2 {
			now := presenceRead(t, s, reader, presenceID(1))
			if !now.Items[0].Attached || !now.Items[0].LastSeenAt.After(*initial.Items[0].LastSeenAt) {
				t.Error("successful authorized heartbeat did not maintain contact")
			}
			if before != presenceDurableHash(t, s) {
				t.Error("quiet wait/heartbeat changed durable state")
			}
			_, err := s.DB().Exec("UPDATE grants SET can_read=0 WHERE credential_id='credential'")
			return err
		}
		return nil
	}, 5*time.Millisecond)
	browserCoreCode(t, err, "forbidden")
	if heartbeats != 2 {
		t.Fatal("revoked stream remained open")
	}
	if streamCtx.Err() != nil || presenceAttached(s) != 1 {
		t.Fatal("returning from the stream detached the caller's contact")
	}
	cancelStream()
	presenceEventually(t, func() bool { return presenceAttached(s) == 0 })
}

func TestWorkerPresenceStreamRecoversAfterCleanupPressure(t *testing.T) {
	s, reader := workerPresenceFixture(t)
	s.workerContact.cleanupSlots = make(chan struct{}, 1)
	occupiedCtx, free := context.WithCancel(t.Context())
	defer free()
	other := reader
	other.WorkerID, other.clientSession = presenceID(2), strings.Repeat("a", 32)
	if s.observeWorkerContact(occupiedCtx, other) == nil {
		t.Fatal("fixture did not occupy the only callback slot")
	}
	streamCtx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	scope, err := s.ScopeWithLifetime(presenceRequest(streamCtx, presenceID(1), strings.Repeat("b", 32)), "read", streamCtx)
	if err != nil || scope.workerContact != nil {
		t.Fatalf("stream authorization should succeed while tracking declines admission: %v", err)
	}
	initial := presenceRead(t, s, reader, presenceID(1))
	if initial.Complete || initial.Items[0].Attached {
		t.Fatal("tracking refusal was not visible")
	}
	stopStream := errors.New("stop observed stream")
	heartbeats := 0
	err = s.streamMessageEvents(streamCtx, scope, s.Cursor(scope, messageFeed+scope.WorkerID, "0"), 1, func(EventPage) error { return nil }, func() error {
		heartbeats++
		switch heartbeats {
		case 2:
			// Let the first successful heartbeat finish its retry while
			// the only cleanup slot is still occupied.
			blocked := presenceRead(t, s, reader, presenceID(1))
			if blocked.Complete || blocked.Items[0].Attached || len(s.workerContact.cleanupSlots) != 1 {
				t.Error("first heartbeat did not retain the tracking refusal")
			}
			free()
			presenceEventually(t, func() bool { return len(s.workerContact.cleanupSlots) == 0 })
		case 3:
			recovered := presenceRead(t, s, reader, presenceID(1))
			if recovered.Complete || !recovered.Items[0].Attached || recovered.Items[0].LastSeenAt == nil {
				t.Error("live stream did not recover on the same connection or erased history")
			}
			return stopStream
		}
		return nil
	}, 5*time.Millisecond)
	if !errors.Is(err, stopStream) || heartbeats != 3 {
		t.Fatalf("unexpected heartbeat outcome: %v, count=%d", err, heartbeats)
	}
	after := presenceRead(t, s, reader, presenceID(1))
	if streamCtx.Err() != nil || after.Complete || after.Items[0].Attached || after.Items[0].LastSeenAt == nil {
		t.Fatal("return did not detach the stream-owned contact while its caller was still live")
	}
	presenceEventually(t, func() bool { return len(s.workerContact.cleanupSlots) == 0 })
}

func completedPresenceContact(t *testing.T, s *Store, project, worker string, client int) (workerContactKey, time.Time) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req := presenceRequest(ctx, worker, fmt.Sprintf("%032x", client))
	req.SetPathValue("project_id", project)
	scope, err := s.Scope(req, "read")
	if err != nil {
		t.Fatal(err)
	}
	key, _ := contactKey(scope)
	p := &s.workerContact
	p.mu.Lock()
	entry := p.entries[key]
	if entry == nil {
		p.mu.Unlock()
		t.Fatal("completed request contact was not admitted")
	}
	at := entry.lastSeen
	p.mu.Unlock()
	cancel()
	presenceEventually(t, func() bool { return presenceAttached(s) == 0 })
	return key, at
}

func TestWorkerPresenceCompletedClientChurnPreservesLatestContact(t *testing.T) {
	s, reader := workerPresenceFixture(t)
	before := presenceDurableHash(t, s)
	var latest time.Time
	for i := 0; i < workerContactPrincipalLimit+32; i++ {
		_, latest = completedPresenceContact(t, s, "project", presenceID(1), i)
	}
	v := presenceRead(t, s, reader, presenceID(1))
	if !v.Complete || v.Items[0].Attached || v.Items[0].LastSeenAt == nil || !v.Items[0].LastSeenAt.Equal(latest) {
		t.Fatal("completed CLI key churn lost contact coverage or latest timestamp")
	}
	if len(s.workerContact.entries) != workerContactPrincipalLimit || len(s.workerContact.entriesByPrincipal[reader.PrincipalID]) != workerContactPrincipalLimit {
		t.Fatal("completed CLI key churn exceeded the principal budget")
	}
	subject := workerContactSubject{"project", presenceID(1)}
	if bucket := s.workerContact.entriesByWorker[subject]; len(bucket) != workerContactPrincipalLimit {
		t.Fatal("worker coverage index did not remove evicted keys")
	} else {
		for key := range bucket {
			if s.workerContact.entries[key] == nil || key.subject() != subject {
				t.Fatal("worker coverage index retained a stale or unrelated key")
			}
		}
	}
	if before != presenceDurableHash(t, s) {
		t.Fatal("completed CLI key churn changed durable state")
	}
}

func TestWorkerPresenceEvictionRequiresRetainedWorkerCoverage(t *testing.T) {
	for _, tc := range []struct {
		name, otherProject string
		retainedSameWorker bool
		equalTimestamp     bool
	}{
		{name: "newer retained observation", otherProject: "project", retainedSameWorker: true},
		{name: "equal retained observation", otherProject: "project", retainedSameWorker: true, equalTimestamp: true},
		{name: "newest contact for another worker is lost", otherProject: "project"},
		{name: "same worker ID in another project cannot cover", otherProject: "other"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, reader := workerPresenceFixture(t)
			before := presenceDurableHash(t, s)
			oldest, _ := completedPresenceContact(t, s, "project", presenceID(1), 0)
			incomingWorker := presenceID(2)
			if tc.otherProject == "other" {
				incomingWorker = presenceID(1)
			}
			var covering workerContactKey
			for i := 1; i < workerContactPrincipalLimit; i++ {
				worker := incomingWorker
				if tc.retainedSameWorker && i == 1 {
					worker = presenceID(1)
				}
				key, _ := completedPresenceContact(t, s, tc.otherProject, worker, i)
				if i == 1 {
					covering = key
				}
			}
			p := &s.workerContact
			p.mu.Lock()
			at := time.Now().UTC().Add(-30 * time.Minute)
			p.entries[oldest].lastSeen = at
			if tc.retainedSameWorker {
				p.entries[covering].lastSeen = at
				if !tc.equalTimestamp {
					p.entries[covering].lastSeen = at.Add(time.Minute)
				}
			}
			p.mu.Unlock()
			prior := presenceRead(t, s, reader, presenceID(1))
			completedPresenceContact(t, s, tc.otherProject, incomingWorker, workerContactPrincipalLimit)
			v := presenceRead(t, s, reader, presenceID(1))
			if v.Complete != tc.retainedSameWorker || v.Items[0].Attached {
				t.Fatal("eviction completeness did not match exact worker/project coverage")
			}
			if tc.retainedSameWorker {
				if v.Items[0].LastSeenAt == nil || !v.Items[0].LastSeenAt.Equal(*prior.Items[0].LastSeenAt) {
					t.Fatal("covered eviction changed the exported latest contact")
				}
			} else if v.Items[0].LastSeenAt != nil {
				t.Fatal("unrelated worker or project fabricated retained contact")
			}
			nextWorker := incomingWorker
			if tc.retainedSameWorker {
				nextWorker = presenceID(1)
			}
			completedPresenceContact(t, s, tc.otherProject, nextWorker, workerContactPrincipalLimit+1)
			if presenceRead(t, s, reader, presenceID(1)).Complete != tc.retainedSameWorker {
				t.Fatal("later covered admission forgot a genuine sticky gap")
			}
			if len(p.entries) != workerContactPrincipalLimit || len(p.entriesByPrincipal[reader.PrincipalID]) != workerContactPrincipalLimit || before != presenceDurableHash(t, s) {
				t.Fatal("eviction changed memory bounds or durable state")
			}
		})
	}
}

func TestWorkerPresencePrincipalCapacityEvictionExpiryAndGenerations(t *testing.T) {
	s, reader := workerPresenceFixture(t)
	p := &s.workerContact
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// In-memory admission unit exercises exact production bounds without SQL or
	// forged HTTP credentials: scope originates from the authorized fixture.
	scope := reader
	scope.WorkerID = presenceID(1)
	for i := 0; i < workerContactPrincipalLimit; i++ {
		scope.clientSession = fmt.Sprintf("%032x", i)
		s.observeWorkerContact(ctx, scope)
	}
	if len(p.entries) != 256 || len(p.entriesByPrincipal[reader.PrincipalID]) != 256 {
		t.Fatal("principal bound")
	}
	scope.clientSession = fmt.Sprintf("%032x", 256)
	s.observeWorkerContact(ctx, scope)
	if len(p.entries) != 256 || presenceRead(t, s, reader, presenceID(1)).Complete {
		t.Fatal("active eviction or false complete")
	}
	// Another principal with identical connection labels remains independent.
	scope.PrincipalID = "second-principal"
	s.observeWorkerContact(ctx, scope)
	if len(p.entries) != 257 || len(p.entriesByPrincipal[scope.PrincipalID]) != 1 {
		t.Fatal("principal isolation")
	}
	cancel()
	presenceEventually(t, func() bool { return presenceAttached(s) == 0 })
	p.mu.Lock()
	oldKey := workerContactKey{"project", presenceID(1), reader.PrincipalID, fmt.Sprintf("%032x", 0)}
	old := p.entries[oldKey]
	old.lastSeen = time.Now().Add(-30 * time.Minute)
	p.mu.Unlock()
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	scope.PrincipalID = reader.PrincipalID
	s.observeWorkerContact(ctx2, scope)
	p.mu.Lock()
	_, oldRemains := p.entries[oldKey]
	count := len(p.entries)
	p.mu.Unlock()
	if oldRemains || count != 257 {
		t.Fatal("oldest inactive reclamation or principal accounting")
	}
	p.mu.Lock()
	for _, entry := range p.entries {
		if entry.attached == 0 {
			entry.lastSeen = time.Now().Add(-2 * time.Hour)
		}
	}
	p.nextExpiry = time.Time{}
	p.mu.Unlock()
	expired := presenceRead(t, s, reader, presenceID(1))
	if !expired.Items[0].Attached || expired.Complete {
		t.Fatal("expiry evicted active or forgot sticky gap")
	}
	p.mu.Lock()
	count = len(p.entries)
	p.mu.Unlock()
	if count != 1 {
		t.Fatal("expired inactive keys retained")
	}
	// Stale cancellation callback cannot modify a replacement generation.
	key, _ := contactKey(scope)
	p.mu.Lock()
	oldGeneration := p.entries[key]
	p.entries[key] = &workerContactEntry{lastSeen: time.Now(), attached: 1}
	replacement := p.entries[key]
	p.mu.Unlock()
	cancel2()
	// Deterministically invoke the actual release path with the stale identity;
	// correctness does not depend on whether AfterFunc was scheduled first.
	p.release(key, oldGeneration)
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.entries[key] != replacement || replacement.attached != 1 {
		t.Fatal("old generation callback changed replacement")
	}
}

func TestWorkerPresenceGlobalCapacityAndShutdownRestart(t *testing.T) {
	s, reader := workerPresenceFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	scope := reader
	scope.WorkerID = presenceID(1)
	for i := 0; i < workerContactLimit; i++ {
		scope.PrincipalID = fmt.Sprintf("principal-%d", i/workerContactPrincipalLimit)
		scope.clientSession = fmt.Sprintf("%032x", i)
		s.observeWorkerContact(ctx, scope)
	}
	scope.PrincipalID = "overflow"
	scope.clientSession = strings.Repeat("f", 32)
	s.observeWorkerContact(ctx, scope)
	if len(s.workerContact.entries) != 8192 || presenceRead(t, s, reader, presenceID(1)).Complete {
		t.Fatal("global active bound/coverage")
	}
	since := s.workerContact.since
	s.closeWorkerContact()
	if len(s.workerContact.entries) != 0 || presenceAttached(s) != 0 {
		t.Fatal("shutdown retained leases")
	}
	s.observeWorkerContact(ctx, scope)
	if len(s.workerContact.entries) != 0 {
		t.Fatal("closed store accepts observation")
	}
	var path string
	if err := s.DB().QueryRow("SELECT file FROM pragma_database_list WHERE name='main'").Scan(&path); err != nil {
		t.Fatal(err)
	}
	instance := s.InstanceID()
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	fresh, err := Open(t.Context(), filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	defer fresh.Close()
	if fresh.InstanceID() != instance {
		t.Fatal("reopened a different database instance")
	}
	view := presenceRead(t, fresh, reader, presenceID(1))
	if !view.ObservedSince.After(since) || !view.Complete || view.Items[0].Attached || view.Items[0].LastSeenAt != nil {
		t.Fatalf("restart retained process-local presence: %+v", view)
	}
}

func TestWorkerPresenceFailedTransportDoesNotTouch(t *testing.T) {
	s, reader := workerPresenceFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	scope, err := s.Scope(presenceRequest(ctx, presenceID(1), strings.Repeat("d", 32)), "read")
	if err != nil {
		t.Fatal(err)
	}
	initial := presenceRead(t, s, reader, presenceID(1))
	failed := errors.New("synthetic transport failure")
	err = s.streamMessageEvents(ctx, scope, s.Cursor(scope, messageFeed+scope.WorkerID, "0"), 1, func(EventPage) error { return nil }, func() error { return failed }, time.Millisecond)
	if !errors.Is(err, failed) {
		t.Fatal("failed heartbeat ignored")
	}
	if !presenceRead(t, s, reader, presenceID(1)).Items[0].LastSeenAt.Equal(*initial.Items[0].LastSeenAt) {
		t.Fatal("failed transport fabricated contact")
	}
}

func TestWorkerPresenceAuthenticatedPrincipalAndProjectKeys(t *testing.T) {
	s, reader := workerPresenceFixture(t)
	secondToken := "synthetic-second-presence-credential"
	if _, err := s.DB().Exec("INSERT INTO credentials VALUES('credential2','principal2',?,0,0)", tokenHash(secondToken)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB().Exec("INSERT INTO grants(credential_id,project_id,can_read,can_write) VALUES('credential2','project',1,0)"); err != nil {
		t.Fatal(err)
	}
	before := presenceDurableHash(t, s)
	contexts := make([]context.Context, 3)
	cancels := make([]context.CancelFunc, 3)
	for i := range contexts {
		contexts[i], cancels[i] = context.WithCancel(context.Background())
		defer cancels[i]()
	}
	for i, ctx := range contexts {
		req := presenceRequest(ctx, presenceID(1), strings.Repeat("e", 32))
		if i == 1 {
			req.Header.Set("Authorization", "Bearer "+secondToken)
		}
		if i == 2 {
			req.SetPathValue("project_id", "other")
		}
		if _, err := s.Scope(req, "read"); err != nil {
			t.Fatal(err)
		}
	}
	if len(s.workerContact.entries) != 3 {
		t.Fatal("principal/project key collision")
	}
	for _, project := range []string{"project", "other"} {
		scope := reader
		scope.ProjectID = project
		if !presenceRead(t, s, scope, presenceID(1)).Items[0].Attached {
			t.Fatal("authorized project contact missing")
		}
	}
	cancels[0]()
	cancels[1]()
	presenceEventually(t, func() bool { return presenceAttached(s) == 1 })
	if presenceRead(t, s, reader, presenceID(1)).Items[0].Attached {
		t.Fatal("other project kept worker attached")
	}
	if before != presenceDurableHash(t, s) {
		t.Fatal("principal/project observation changed durable state")
	}
}

func TestWorkerPresenceBacklogDeliveryTouchesOnlyAfterSuccess(t *testing.T) {
	s, reader := workerPresenceFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	scope, err := s.Scope(presenceRequest(ctx, presenceID(1), strings.Repeat("d", 32)), "read")
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"first", "second"} {
		commitStreamEvent(t, s, scope, id)
	}
	before := presenceDurableHash(t, s)
	initial := *presenceRead(t, s, reader, presenceID(1)).Items[0].LastSeenAt
	rejected := errors.New("synthetic delivery failure")
	var afterSuccess time.Time
	count := 0
	cursor := s.Cursor(scope, messageFeed+scope.WorkerID, "0")
	err = s.streamMessageEvents(ctx, scope, cursor, 1, func(page EventPage) error {
		count++
		if len(page.Items) != 1 {
			t.Fatalf("unexpected backlog page: %+v", page)
		}
		now := *presenceRead(t, s, reader, presenceID(1)).Items[0].LastSeenAt
		if count == 1 {
			if !now.Equal(initial) {
				t.Fatal("first page counted before delivery")
			}
			return nil
		}
		afterSuccess = now
		return rejected
	}, func() error {
		t.Error("backlog should not need a heartbeat")
		return nil
	}, time.Minute)
	if !errors.Is(err, rejected) || count != 2 || !afterSuccess.After(initial) {
		t.Fatalf("backlog failed to record exactly one successful delivery: %v, pages=%d", err, count)
	}
	if got := presenceRead(t, s, reader, presenceID(1)).Items[0]; !got.Attached || !got.LastSeenAt.Equal(afterSuccess) {
		t.Fatal("failed delivery changed the latest contact")
	}
	if before != presenceDurableHash(t, s) {
		t.Fatal("delivery contact changed durable state")
	}
}

func TestWorkerPresenceSkipsUnboundedAttachment(t *testing.T) {
	s, reader := workerPresenceFixture(t)
	request := presenceRequest(t.Context(), presenceID(1), strings.Repeat("d", 32))
	if _, err := s.ScopeWithLifetime(request, "read", context.Background()); err != nil {
		t.Fatal("unbounded lifetime changed coordination authorization", err)
	}
	if got := presenceRead(t, s, reader, presenceID(1)).Items[0]; got.Attached || got.LastSeenAt != nil {
		t.Fatal("recorded an attachment with no end")
	}
}

func TestWorkerPresenceSameKeyRegistrationsAreBoundedAndStoppedOnClose(t *testing.T) {
	s, reader := workerPresenceFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	scope, err := s.Scope(presenceRequest(ctx, presenceID(1), strings.Repeat("a", 32)), "write")
	if err != nil {
		t.Fatal(err)
	}
	for range workerContactPrincipalRegistrationLimit + 25 {
		s.observeWorkerContact(ctx, scope)
	}
	observed := presenceRead(t, s, reader, presenceID(1))
	if observed.Complete || !observed.Items[0].Attached || presenceAttached(s) != workerContactPrincipalRegistrationLimit {
		t.Fatal("same-key contacts bypassed registration cap or complete projection", observed)
	}
	p := &s.workerContact
	p.mu.Lock()
	var stops []func() bool
	for reg := range p.registrations {
		stops = append(stops, reg.stop)
	}
	if len(stops) != workerContactPrincipalRegistrationLimit {
		t.Error("outstanding registration cap was not applied", len(stops))
	}
	p.mu.Unlock()
	other := scope
	other.PrincipalID += "-other"
	if s.observeWorkerContact(ctx, other) == nil {
		t.Fatal("one principal's limit blocked another principal")
	}
	s.closeWorkerContact()
	for _, stop := range stops {
		if stop() {
			t.Fatal("shutdown retained a callback on a live caller context")
		}
	}
	if len(p.registrations) != 0 || len(p.entries) != 0 || len(p.principalRegistrations) != 0 {
		t.Fatal("shutdown retained contact state")
	}
}

func TestWorkerPresenceEntryCapacityWithRegistrationRoom(t *testing.T) {
	s, reader := workerPresenceFixture(t)
	p := &s.workerContact
	at := time.Now().Add(-time.Minute)
	p.mu.Lock()
	for i := 0; i < workerContactLimit; i++ {
		key := workerContactKey{reader.ProjectID, presenceID(1), fmt.Sprintf("principal-%d", i/workerContactPrincipalLimit), fmt.Sprintf("%032x", i)}
		p.insert(key, &workerContactEntry{lastSeen: at.Add(time.Duration(i))})
	}
	p.mu.Unlock()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	scope := reader
	scope.WorkerID = presenceID(1)
	scope.PrincipalID = "new-contact"
	scope.clientSession = strings.Repeat("f", 32)
	s.observeWorkerContact(ctx, scope)
	p.mu.Lock()
	defer p.mu.Unlock()
	key, _ := contactKey(scope)
	if len(p.entries) != workerContactLimit || len(p.registrations) != 1 || p.entries[key] == nil || p.entries[key].attached != 1 {
		t.Fatalf("entry cap or reclamation failed with room for registration: %d entries, %d registrations", len(p.entries), len(p.registrations))
	}
}

func TestWorkerPresenceRefreshDiscardsSampleOnLifetimeEnd(t *testing.T) {
	s, reader := workerPresenceFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	scope, err := s.Scope(presenceRequest(ctx, presenceID(1), strings.Repeat("e", 32)), "read")
	if err != nil {
		t.Fatal(err)
	}
	next := time.Now().Add(time.Nanosecond)
	s.touchWorkerContactAt(scope, func() time.Time { return next })
	current := presenceRead(t, s, reader, presenceID(1)).Items[0]
	if !current.Attached || current.LastSeenAt == nil || !current.LastSeenAt.Equal(next) {
		t.Fatalf("valid refresh not visible: %+v", current)
	}
	s.touchWorkerContactAt(scope, func() time.Time {
		cancel()
		return next.Add(time.Second)
	})
	after := presenceRead(t, s, reader, presenceID(1)).Items[0]
	if after.Attached || after.LastSeenAt == nil || !after.LastSeenAt.Equal(next) {
		t.Fatalf("canceled refresh changed last valid contact: %+v", after)
	}
}

func TestWorkerPresenceRetainsElapsedClockAndProjectsUTC(t *testing.T) {
	s, reader := workerPresenceFixture(t)
	scope := reader
	scope.WorkerID = presenceID(1)
	scope.clientSession = strings.Repeat("b", 32)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	scope.workerContact = s.observeWorkerContact(ctx, scope)
	s.touchWorkerContact(scope)

	p := &s.workerContact
	key, _ := contactKey(scope)
	p.mu.Lock()
	entry := p.entries[key]
	lastSeen := entry.lastSeen
	since := p.since
	p.releaseLocked(key, entry)
	expiry := p.nextExpiry
	p.expire(lastSeen.Add(workerContactRetention - time.Nanosecond))
	alive := p.entries[key] != nil
	p.expire(lastSeen.Add(workerContactRetention))
	evicted := p.entries[key] == nil
	p.mu.Unlock()
	if lastSeen == lastSeen.Round(0) || since == since.Round(0) || expiry == expiry.Round(0) {
		t.Fatal("presence dropped the monotonic reading before comparison")
	}
	if !alive || !evicted {
		t.Fatal("inactive contact did not follow its elapsed retention boundary")
	}

	s.observeWorkerContact(ctx, scope)
	view := presenceRead(t, s, reader, presenceID(1))
	if at := view.Items[0].LastSeenAt; at == nil || at.Location() != time.UTC || view.EvaluatedAt.Location() != time.UTC || view.ObservedSince.Location() != time.UTC {
		t.Fatalf("presence timestamps were not projected in UTC: %+v", view)
	}
}

func TestWorkerPresenceSamplesAfterReaderAdmission(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, reader := workerPresenceFixture(t)
		live, cancel := context.WithCancel(t.Context())
		defer cancel()
		if _, err := s.Scope(presenceRequest(live, presenceID(1), strings.Repeat("a", 32)), "read"); err != nil {
			t.Fatal(err)
		}
		initial := presenceRead(t, s, reader, presenceID(1)).Items[0]
		if !initial.Attached || initial.LastSeenAt == nil {
			t.Fatalf("contact fixture not attached: %+v", initial)
		}
		s.db.SetMaxOpenConns(1)
		conn, err := s.db.Conn(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		waitCount := s.db.Stats().WaitCount
		type outcome struct {
			view WorkerPresence
			err  error
		}
		result := make(chan outcome, 1)
		go func() {
			view, err := s.ReadWorkerPresence(t.Context(), reader, []string{presenceID(1)})
			result <- outcome{view, err}
		}()
		synctest.Wait()
		if s.db.Stats().WaitCount <= waitCount {
			t.Fatal("presence read did not reach the held connection pool")
		}
		// Cancel a valid attachment while reader admission is still held.
		// The authorized sample must see it detached but retain its last contact.
		cancel()
		synctest.Wait()
		time.Sleep(time.Millisecond)
		beforeAdmission := time.Now()
		if err := conn.Close(); err != nil {
			t.Fatal(err)
		}
		got := <-result
		if got.err != nil || len(got.view.Items) != 1 || got.view.Items[0].WorkerID != presenceID(1) || got.view.EvaluatedAt.Before(beforeAdmission) {
			t.Fatalf("presence sample preceded authorized reader admission: %+v, %v", got.view, got.err)
		}
		item := got.view.Items[0]
		if item.Attached || item.LastSeenAt == nil || !item.LastSeenAt.Equal(*initial.LastSeenAt) {
			t.Fatalf("authorized sample did not see detached contact with retained timestamp: %+v", item)
		}
	})
}

func TestWorkerPresenceUnavailableAfterTrackerClose(t *testing.T) {
	s, reader := workerPresenceFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	if _, err := s.Scope(presenceRequest(ctx, presenceID(1), strings.Repeat("c", 32)), "read"); err != nil {
		t.Fatal(err)
	}
	if v := presenceRead(t, s, reader, presenceID(1)); !v.Complete || !v.Items[0].Attached {
		t.Fatalf("expected complete live presence before teardown: %+v", v)
	}

	// Isolate the shutdown boundary after clearing ephemeral state, while
	// durable membership remains readable.
	s.closeWorkerContact()
	v, err := s.ReadWorkerPresence(t.Context(), reader, []string{presenceID(1)})
	browserCoreCode(t, err, "overloaded")
	if v.Complete || len(v.Items) != 0 {
		t.Fatalf("shutdown projected cleared presence as valid: %+v", v)
	}
}

func TestWorkerPresenceDelayedDeliveryCannotTouchReplacement(t *testing.T) {
	s, reader := workerPresenceFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	const session = "cccccccccccccccccccccccccccccccc"
	scope, err := s.Scope(presenceRequest(ctx, presenceID(1), session), "read")
	if err != nil {
		t.Fatal(err)
	}
	commitStreamEvent(t, s, scope, "first")
	var replacementSeen time.Time
	laterCtx, cancelLater := context.WithCancel(t.Context())
	defer cancelLater()
	err = s.StreamMessageEvents(ctx, scope, s.Cursor(scope, messageFeed+scope.WorkerID, "0"), 1, func(page EventPage) error {
		if len(page.Items) != 1 {
			t.Fatalf("unexpected backlog: %+v", page)
		}
		cancel()
		presenceEventually(t, func() bool { return presenceAttached(s) == 0 })
		if _, e := s.Scope(presenceRequest(laterCtx, presenceID(1), session), "read"); e != nil {
			t.Fatal(e)
		}
		replacementSeen = *presenceRead(t, s, reader, presenceID(1)).Items[0].LastSeenAt
		return nil
	}, func() error { t.Fatal("unexpected heartbeat"); return nil })
	if !errors.Is(err, context.Canceled) || replacementSeen.IsZero() {
		t.Fatalf("first stream did not end after delayed delivery: %v", err)
	}
	v := presenceRead(t, s, reader, presenceID(1)).Items[0]
	if !v.Attached || !v.LastSeenAt.Equal(replacementSeen) {
		t.Fatalf("ended stream refreshed a different request: before=%v after=%+v", replacementSeen, v)
	}
}

func TestWorkerPresenceExcludesCanceledRegistrationBeforeCleanup(t *testing.T) {
	s, reader := workerPresenceFixture(t)
	const client = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	first, cancelFirst := context.WithCancel(t.Context())
	defer cancelFirst()
	second, cancelSecond := context.WithCancel(t.Context())
	defer cancelSecond()
	for _, ctx := range []context.Context{first, second} {
		scope, err := s.Scope(presenceRequest(ctx, presenceID(1), client), "read")
		if err != nil {
			t.Fatal(err)
		}
		// Keep admitted registrations in the tracker to model the interval
		// before asynchronous cancellation cleanup acquires the mutex.
		if reg := scope.workerContact; reg == nil || !reg.stop() {
			t.Fatal("failed to hold the pending cleanup")
		}
	}
	live := presenceRead(t, s, reader, presenceID(1)).Items[0]
	if !live.Attached || live.LastSeenAt == nil {
		t.Fatalf("expected an attachment and recent contact: %+v", live)
	}
	cancelSecond()
	if got := presenceRead(t, s, reader, presenceID(1)).Items[0]; !got.Attached {
		t.Fatal("the other request still makes this worker attached")
	}
	cancelFirst()
	got := presenceRead(t, s, reader, presenceID(1)).Items[0]
	if presenceAttached(s) != 2 || got.Attached || got.LastSeenAt == nil || !got.LastSeenAt.Equal(*live.LastSeenAt) {
		t.Fatalf("expected retained timestamp but no live attachment before cleanup: %+v", got)
	}
	// An expired timestamp remains meaningful while this exact contact still
	// has a live registration, but not in the cleanup gap after cancellation.
	third, cancelThird := context.WithCancel(t.Context())
	defer cancelThird()
	scope, err := s.Scope(presenceRequest(third, presenceID(1), client), "read")
	if err != nil {
		t.Fatal(err)
	}
	if reg := scope.workerContact; reg == nil || !reg.stop() {
		t.Fatal("failed to hold the pending cleanup")
	}
	key, _ := contactKey(scope)
	p := &s.workerContact
	p.mu.Lock()
	expired := time.Now().Add(-workerContactRetention - time.Minute)
	p.entries[key].lastSeen = expired
	p.mu.Unlock()
	if got := presenceRead(t, s, reader, presenceID(1)).Items[0]; !got.Attached || got.LastSeenAt == nil || !got.LastSeenAt.Equal(expired) {
		t.Fatalf("expected the old timestamp from the live contact: %+v", got)
	}
	cancelThird()
	if got := presenceRead(t, s, reader, presenceID(1)).Items[0]; got.Attached || got.LastSeenAt != nil {
		t.Fatalf("expired detached contact survived cancellation: %+v", got)
	}
}

func TestWorkerPresenceReclaimsCanceledRegistrationAtCapacity(t *testing.T) {
	s, reader := workerPresenceFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	scope, err := s.Scope(presenceRequest(ctx, presenceID(1), strings.Repeat("a", 32)), "write")
	if err != nil {
		t.Fatal(err)
	}
	stale := scope.workerContact
	if stale == nil || !stale.stop() {
		t.Fatal("failed to hold the pending cleanup")
	}
	lifetime, stop := context.WithCancel(t.Context())
	defer stop()
	for range workerContactPrincipalRegistrationLimit - 1 {
		if reg := s.observeWorkerContact(lifetime, scope); reg == nil {
			t.Fatal("failed to fill the live registration capacity")
		}
	}
	other := scope
	other.PrincipalID += "-independent"
	otherLife, cancelOther := context.WithCancel(t.Context())
	defer cancelOther()
	otherStale := s.observeWorkerContact(otherLife, other)
	if otherStale == nil || !otherStale.stop() {
		t.Fatal("failed to hold the unrelated pending cleanup")
	}
	cancelOther()
	cancel()

	replacement := s.observeWorkerContact(lifetime, scope)
	if replacement == nil {
		t.Fatal("canceled registration prevented a live replacement")
	}
	// An already queued callback may acquire the tracker lock after
	// reclamation. It must not release a second attachment for this key.
	p := &s.workerContact
	p.mu.Lock()
	_, stillTracked := p.registrations[stale]
	_, unrelatedTracked := p.registrations[otherStale]
	p.retireRegistrationLocked(stale)
	p.retireRegistrationLocked(otherStale)
	p.mu.Unlock()
	observed := presenceRead(t, s, reader, presenceID(1))
	if stillTracked || !unrelatedTracked || !observed.Complete || !observed.Items[0].Attached || presenceAttached(s) != workerContactPrincipalRegistrationLimit {
		t.Fatalf("reclaim changed live accounting or marked presence incomplete: %+v", observed)
	}
	if s.observeWorkerContact(lifetime, scope) != nil {
		t.Fatal("live registrations exceeded the capacity")
	}
}

func TestWorkerPresenceReclaimsCanceledKeyAtPrincipalCapacity(t *testing.T) {
	s, reader := workerPresenceFixture(t)
	scope := reader
	scope.WorkerID = presenceID(1)
	staleCtx, cancelStale := context.WithCancel(t.Context())
	defer cancelStale()
	scope.clientSession = fmt.Sprintf("%032x", 0)
	stale := s.observeWorkerContact(staleCtx, scope)
	if stale == nil || !stale.stop() {
		t.Fatal("failed to hold the pending cleanup")
	}
	liveCtx, cancelLive := context.WithCancel(t.Context())
	defer cancelLive()
	for i := 1; i < workerContactPrincipalLimit; i++ {
		scope.clientSession = fmt.Sprintf("%032x", i)
		if s.observeWorkerContact(liveCtx, scope) == nil {
			t.Fatal("failed to fill the principal's contact capacity")
		}
	}

	cancelStale()
	scope.clientSession = fmt.Sprintf("%032x", workerContactPrincipalLimit)
	if s.observeWorkerContact(liveCtx, scope) == nil {
		t.Fatal("an ended registration prevented a new contact key")
	}
	p := &s.workerContact
	p.mu.Lock()
	_, stillTracked := p.entries[stale.key]
	p.retireRegistrationLocked(stale)
	principalKeys := len(p.entriesByPrincipal[reader.PrincipalID])
	p.mu.Unlock()
	if v := presenceRead(t, s, reader, presenceID(1)); stillTracked || !v.Complete ||
		principalKeys != workerContactPrincipalLimit || presenceAttached(s) != workerContactPrincipalLimit {
		t.Fatalf("reclamation changed live accounting or lost worker presence: %+v", v)
	}

	scope.clientSession = fmt.Sprintf("%032x", workerContactPrincipalLimit+1)
	if s.observeWorkerContact(liveCtx, scope) != nil {
		t.Fatal("live contact keys exceeded the principal's limit")
	}
}

type cancelOnSecondPresenceObservation struct {
	context.Context
	cancel context.CancelFunc
	read   int
}

func (c *cancelOnSecondPresenceObservation) Err() error {
	c.read++
	if c.read == 2 {
		c.cancel()
	}
	return c.Context.Err()
}

func TestWorkerPresenceResamplesLifetimeThatEndsBetweenScans(t *testing.T) {
	s, _ := workerPresenceFixture(t)
	now := time.Now()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	lifetime := &cancelOnSecondPresenceObservation{Context: ctx, cancel: cancel}
	key := workerContactKey{project: "project", worker: presenceID(1), principal: "principal", client: "fixture"}
	entry := &workerContactEntry{lastSeen: now.Add(-workerContactRetention - time.Second), attached: 1}
	reg := &workerContactRegistration{key: key, entry: entry, lifetime: lifetime, stop: func() bool { return true }}
	s.workerContact.mu.Lock()
	s.workerContact.insert(key, entry)
	s.workerContact.trackRegistrationLocked(reg)
	s.workerContact.mu.Unlock()
	v, err := s.sampleWorkerPresence("project", []string{presenceID(1)})
	if err != nil || len(v.Items) != 1 || v.Items[0].Attached || v.Items[0].LastSeenAt != nil || lifetime.read < 3 {
		t.Fatalf("presence did not retry with one stable lifetime state: %+v err=%v reads=%d", v, err, lifetime.read)
	}
}

func TestWorkerPresenceSharesCoverageButNotProjectObservations(t *testing.T) {
	s, first := workerPresenceFixture(t)
	otherReq := presenceRequest(t.Context(), "", "")
	otherReq.SetPathValue("project_id", "other")
	other, err := s.Scope(otherReq, "read")
	if err != nil {
		t.Fatal(err)
	}
	key := first
	key.WorkerID, key.clientSession = presenceID(1), strings.Repeat("a", 32)
	lifetime, cancel := context.WithCancel(t.Context())
	defer cancel()
	for range workerContactPrincipalRegistrationLimit {
		if s.observeWorkerContact(lifetime, key) == nil {
			t.Fatal("fixture could not reach its registration budget")
		}
	}
	initialOther := presenceRead(t, s, other, presenceID(1))
	if !initialOther.Complete || initialOther.Items[0].Attached || initialOther.Items[0].LastSeenAt != nil {
		t.Fatal("same worker ID in another project observed private contact or an invented gap")
	}
	if s.observeWorkerContact(lifetime, key) != nil {
		t.Fatal("observation should be refused at capacity")
	}
	coveredFirst := presenceRead(t, s, first, presenceID(1))
	resultOther := presenceRead(t, s, other, presenceID(1))
	if coveredFirst.Complete || resultOther.Complete || coveredFirst.ObservedSince != resultOther.ObservedSince ||
		!coveredFirst.Items[0].Attached || resultOther.Items[0].Attached || resultOther.Items[0].LastSeenAt != nil {
		t.Fatal("process-wide coverage flag or project-local observations changed")
	}
}

func TestWorkerPresenceCleanupSlotStaysUntilCallbackCompletes(t *testing.T) {
	s, scope := workerPresenceFixture(t)
	p := &s.workerContact
	p.cleanupSlots = make(chan struct{}, 1)
	scope.WorkerID, scope.clientSession = presenceID(1), strings.Repeat("a", 32)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	reg := s.observeWorkerContact(ctx, scope)
	if reg == nil || len(p.cleanupSlots) != 1 {
		t.Fatal("admission did not reserve callback capacity")
	}
	p.mu.Lock()
	cancel()
	if reg.stop() {
		p.mu.Unlock()
		t.Fatal("a dispatched cancellation callback cannot be stopped")
	}
	p.retireRegistrationLocked(reg)
	retained := len(p.cleanupSlots)
	p.mu.Unlock()
	if retained != 1 {
		t.Fatal("sweeping the registration prematurely freed its callback capacity")
	}
	presenceEventually(t, func() bool { return len(p.cleanupSlots) == 0 })
	live, stop := context.WithCancel(t.Context())
	defer stop()
	if s.observeWorkerContact(live, scope) == nil {
		t.Fatal("completed callback did not free capacity")
	}
}

func TestWorkerPresencePrincipalRefusalDoesNotSweepGlobalRegistrations(t *testing.T) {
	s, scope := workerPresenceFixture(t)
	scope.WorkerID, scope.clientSession = presenceID(1), strings.Repeat("a", 32)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	for range workerContactPrincipalRegistrationLimit {
		if s.observeWorkerContact(ctx, scope) == nil {
			t.Fatal("failed to fill principal registration capacity")
		}
	}
	other := scope
	other.PrincipalID += "-other"
	otherCtx, cancelOther := context.WithCancel(t.Context())
	defer cancelOther()
	stale := s.observeWorkerContact(otherCtx, other)
	if stale == nil || !stale.stop() {
		t.Fatal("failed to hold unrelated canceled registration")
	}
	p := &s.workerContact
	p.mu.Lock()
	padding := make([]*workerContactRegistration, 0, workerContactRegistrationLimit-len(p.registrations))
	for i := len(p.registrations); i < workerContactRegistrationLimit; i++ {
		reg := &workerContactRegistration{key: stale.key, entry: stale.entry, lifetime: ctx}
		p.registrations[reg] = struct{}{}
		padding = append(padding, reg)
	}
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		for _, reg := range padding {
			delete(p.registrations, reg)
		}
		p.retireRegistrationLocked(stale)
	}()
	cancelOther()

	if s.observeWorkerContact(ctx, scope) != nil {
		t.Fatal("admitted over the principal limit")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, found := p.registrations[stale]; !found {
		t.Fatal("principal refusal swept unrelated global registrations")
	}
}

func TestWorkerPresenceLocalKeyEvictionDoesNotSweepGlobalRegistrations(t *testing.T) {
	s, scope := workerPresenceFixture(t)
	p := &s.workerContact
	live, cancel := context.WithCancel(t.Context())
	defer cancel()
	scope.WorkerID, scope.clientSession = presenceID(1), strings.Repeat("a", 32)
	other := scope
	other.PrincipalID += "-other"
	otherCtx, cancelOther := context.WithCancel(t.Context())
	defer cancelOther()
	stale := s.observeWorkerContact(otherCtx, other)
	if stale == nil || !stale.stop() {
		t.Fatal("failed to hold unrelated ended registration")
	}
	defer func() {
		p.mu.Lock()
		p.retireRegistrationLocked(stale)
		p.mu.Unlock()
	}()
	cancelOther()
	oldest := workerContactKey{scope.ProjectID, scope.WorkerID, scope.PrincipalID, fmt.Sprintf("%032x", 0)}
	p.mu.Lock()
	now := time.Now()
	for i := range workerContactLimit - 1 {
		key := oldest
		key.client = fmt.Sprintf("%032x", i)
		if i >= workerContactPrincipalLimit {
			key.principal = fmt.Sprintf("padding-principal-%d", i/workerContactPrincipalLimit)
		}
		p.insert(key, &workerContactEntry{lastSeen: now.Add(time.Duration(i-workerContactLimit) * time.Microsecond)})
	}
	p.mu.Unlock()
	if s.observeWorkerContact(live, scope) == nil {
		t.Fatal("incoming key did not reclaim an inactive local entry")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, swept := p.registrations[stale]; !swept || p.entries[oldest] != nil || len(p.entries) != workerContactLimit {
		t.Fatal("local reclaim scanned unrelated registrations or changed the key bound")
	}
}

func TestWorkerPresenceCanceledPrincipalRefusalDoesNotMarkIncomplete(t *testing.T) {
	s, scope := workerPresenceFixture(t)
	scope.WorkerID, scope.clientSession = presenceID(1), strings.Repeat("a", 32)
	live, stop := context.WithCancel(t.Context())
	defer stop()
	for range workerContactPrincipalRegistrationLimit {
		if s.observeWorkerContact(live, scope) == nil {
			t.Fatal("failed to fill principal registration capacity")
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	// Initial and locked admission samples see a live request. The sample
	// after sweeping the principal observes the cancellation.
	incoming := &cancelOnSecondPresenceObservation{Context: ctx, cancel: cancel, read: -1}
	if got := s.observeWorkerContact(incoming, scope); got != nil || ctx.Err() == nil {
		t.Fatal("the canceled request did not stop before refusal")
	}
	if !presenceRead(t, s, scope, presenceID(1)).Complete {
		t.Fatal("refused canceled request made presence incomplete")
	}
	if s.observeWorkerContact(live, scope) != nil || presenceRead(t, s, scope, presenceID(1)).Complete {
		t.Fatal("live capacity refusal did not mark the visibility gap")
	}
}
