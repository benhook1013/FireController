package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"
)

func TestLiveProjectReplayVisibleStateOnly(t *testing.T) {
	s, scope, _ := streamFixture(t)
	// Keep this explicit wire contract independent of the replay query: an
	// arbitrary journal event must never become a private browser notification.
	kinds := []string{
		"coordination.imported",
		"project.presentation_changed", "map.entry_created", "map.entry_updated",
		"job.workstream_changed", "job.created", "job.updated", "job.checkpointed", "job.update_appended", "job.checklist_replaced", "job.summary_replaced",
		"workers.created", "workers.renamed", "workers.retired", "worker.pause_changed", "worker.primary_job_changed", "note.created", "note.updated",
		"reviews.adoption_obligations_imported", "reviews.adoption_obligation_resolved", "reviews.adoption_obligation_retargeted",
		"review.observed", "reviews.configured", "reviews.policy_configured", "reviews.rounds_configured", "review.requested", "review.operation_updated", "review.activity_observed", "review.scheduling_updated", "review.pull_scheduling_updated", "review.queue_priority_changed",
		"review.evidence.adjudicated", "review.evidence.finalized", "review.evidence.fix_recorded", "review.evidence.routed",
		"review.route.routed", "review.route.superseded", "review.route.adjudicated", "review.route.fix_recorded",
	}
	for i, kind := range kinds {
		id := fmt.Sprintf("visible-%d", i)
		_, err := s.Mutate(t.Context(), scope, Mutation{Operation: "test.project", Target: id, Key: id, Request: kind}, func(ctx context.Context, tx *sql.Tx) (any, error) {
			return map[string]string{"id": id}, AppendEvent(ctx, tx, scope, kind, id, int64(i+2), map[string]string{"private": "must not escape"})
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	// All of these are real journal namespaces but none invalidates a current
	// browser view. A future same-prefix event is not implicitly opted in.
	for i, kind := range []string{
		"message.sent", "message.seen", "message.acknowledged", "credentials.revoked",
		"review.captured", "review.capture_observed",
		"review.source_refresh_requested", "review.source_refresh_updated", "reviews.checkpoint_publication",
		"review.cli_preflight", "review.hosted_preflight", "review.hosted_query_started", "review.hosted_query_posted", "review.hosted_settled",
		"job.future", "review.evidence.future", "review.route.future",
	} {
		commitProjectEvent(t, s, scope, kind, fmt.Sprintf("excluded-%d", i))
	}
	if _, err := s.DB().Exec(`INSERT INTO projects VALUES('foreign','Foreign',2,'synthetic/foreign'); INSERT INTO workers VALUES('foreign','worker','Worker'); INSERT INTO grants(credential_id,project_id,can_read,can_write) VALUES('credential','foreign',1,1)`); err != nil {
		t.Fatal(err)
	}
	foreign := scope
	foreign.ProjectID = "foreign"
	commitProjectEvent(t, s, foreign, "job.updated", "foreign-private")
	var got []string
	var after int64
	for {
		page, err := s.readProjectEvents(context.Background(), scope, after, 7)
		if err != nil {
			t.Fatal(err)
		}
		if len(page.Items) > 7 {
			t.Fatalf("unbounded page: %d", len(page.Items))
		}
		for _, item := range page.Items {
			id := fmt.Sprintf("visible-%d", len(got))
			revision := int64(len(got) + 2)
			if item.ResourceID != id || item.Revision != revision {
				t.Fatalf("wrong replay identity for %s: got %s revision %d, want %s revision %d", item.EventType, item.ResourceID, item.Revision, id, revision)
			}
			var committedSequence int64
			if err := s.DB().QueryRowContext(t.Context(), `SELECT sequence FROM events
				WHERE project_id=? AND event_type=? AND resource_id=? AND revision=?`,
				scope.ProjectID, item.EventType, id, revision).Scan(&committedSequence); err != nil {
				t.Fatal(err)
			}
			itemPosition, err := s.ProjectEventPosition(scope, item.EventCursor)
			if err != nil || itemPosition != committedSequence {
				t.Fatalf("item %s cursor = %d, want committed sequence %d: %v", id, itemPosition, committedSequence, err)
			}
			got = append(got, item.EventType)
			body, err := json.Marshal(item)
			if err != nil {
				t.Fatal(err)
			}
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(body, &fields); err != nil {
				t.Fatal(err)
			}
			if len(fields) != 4 || fields["event_type"] == nil || fields["resource_id"] == nil || fields["revision"] == nil || fields["event_cursor"] == nil {
				t.Fatalf("event exposed more than compact invalidation envelope: %s", body)
			}
		}
		position, err := s.eventPosition(scope, projectFeed, page.EventCursor)
		if err != nil || position <= after {
			t.Fatalf("cursor did not advance: %d -> %d: %v", after, position, err)
		}
		after = position
		if page.HasMore && (len(page.Items) != 7 || page.EventCursor != page.Items[len(page.Items)-1].EventCursor) {
			t.Fatal("continuation did not stop at the last delivered item")
		}
		if !page.HasMore {
			if page.EventCursor != projectCursor(t, s, scope) {
				t.Fatal("filtered tail did not advance to scoped snapshot")
			}
			break
		}
	}
	if !reflect.DeepEqual(got, kinds) {
		t.Fatalf("visible replay changed or private event escaped:\ngot %v\nwant %v", got, kinds)
	}
}

func TestLiveProjectHintsUseSameScopedAllowlist(t *testing.T) {
	s, scope, _ := streamFixture(t)
	project, releaseProject, err := s.addEventWaiter(scope, messageTopic{project: scope.ProjectID, feed: projectFeed})
	if err != nil {
		t.Fatal(err)
	}
	defer releaseProject()
	foreign, releaseForeign, err := s.addEventWaiter(scope, messageTopic{project: "foreign", feed: projectFeed})
	if err != nil {
		t.Fatal(err)
	}
	defer releaseForeign()
	message, releaseMessage, err := s.addMessageWaiter(scope)
	if err != nil {
		t.Fatal(err)
	}
	defer releaseMessage()
	for i, kind := range projectEventTypes {
		commitProjectEvent(t, s, scope, kind, fmt.Sprintf("hint-%d", i))
		if len(project.ready) != 1 || len(foreign.ready) != 0 || len(message.ready) != 0 {
			t.Fatalf("wrong notification namespace for %s", kind)
		}
		<-project.ready
	}
	commitProjectEvent(t, s, scope, "review.source_refresh_updated", "no-visible-change")
	if len(project.ready) != 0 || len(foreign.ready) != 0 || len(message.ready) != 0 {
		t.Fatal("internal provider state woke browser or messages")
	}
}

func TestLiveProjectSummaryReplacementWakesCaughtUpStream(t *testing.T) {
	s, scope, _ := streamFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	cursor := projectCursor(t, s, scope)
	initial, err := s.ProjectEventPosition(scope, cursor)
	if err != nil {
		t.Fatal(err)
	}
	var resumed int64
	done := errors.New("summary delivered")
	calls := 0
	err = s.StreamProjectEvents(ctx, scope, cursor, 10, func(page ProjectEventPage) error {
		calls++
		if calls == 1 {
			if len(page.Items) != 0 || page.EventCursor != cursor {
				t.Fatalf("initial page is not caught up: %+v", page)
			}
			// The stream subscribes before sending this readiness page. Commit
			// only the exact kind emitted by the summary writer; no heartbeat
			// or unrelated write may be needed to deliver it.
			commitProjectEvent(t, s, scope, "job.summary_replaced", "changed-job")
			return nil
		}
		if len(page.Items) != 1 || page.Items[0].EventType != "job.summary_replaced" || page.Items[0].ResourceID != "changed-job" {
			t.Fatalf("wrong committed summary event: %+v", page)
		}
		position, err := s.ProjectEventPosition(scope, page.EventCursor)
		if err != nil || position <= initial {
			t.Fatalf("page cursor did not advance the project feed: before=%d after=%d err=%v", initial, position, err)
		}
		resumed = position
		itemPosition, err := s.ProjectEventPosition(scope, page.Items[0].EventCursor)
		if err != nil || itemPosition != resumed {
			t.Fatalf("item cursor does not name the last delivered summary: item=%d page=%d err=%v", itemPosition, resumed, err)
		}
		return done
	}, func() error { t.Error("unexpected heartbeat"); return nil })
	if !errors.Is(err, done) || calls != 2 {
		t.Fatalf("summary replacement did not wake caught-up stream: calls=%d err=%v", calls, err)
	}
	resume, err := s.readProjectEvents(t.Context(), scope, resumed, 10)
	if err != nil || len(resume.Items) != 0 || resume.HasMore {
		t.Fatalf("project-feed resume repeated the committed summary: page=%+v err=%v", resume, err)
	}
}
