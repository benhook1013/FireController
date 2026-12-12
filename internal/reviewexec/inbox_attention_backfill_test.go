package reviewexec

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/FireController-FireDevOps/FireController/internal/core"
	"github.com/FireController-FireDevOps/FireController/internal/inbox"
	"github.com/FireController-FireDevOps/FireController/internal/reviews"
)

func TestBackfillInboxAttentionReconstructsExactRecoveredOperation(t *testing.T) {
	f, a, evidence := completionNoticeFixture(t, "hosted", true)
	blocked, err := f.e.Advance(t.Context(), a.ProjectID, a.ID, a.Revision, "uncertain", "hosted_finished_inventory_unproven", "")
	if err != nil {
		t.Fatal(err)
	}
	var captureID, captureBody string
	if err = f.store.DB().QueryRow(`SELECT id,body FROM inbox_messages`).Scan(&captureID, &captureBody); err != nil {
		t.Fatal(err)
	}
	if _, err = f.e.Advance(t.Context(), a.ProjectID, a.ID, blocked.Revision, "completed", "hosted_evidence_recovered", ""); err != nil {
		t.Fatal(err)
	}
	var readyID string
	if err = f.store.DB().QueryRow(`SELECT message_id FROM inbox_attention WHERE evidence_id=?`, evidence.ID).Scan(&readyID); err != nil {
		t.Fatal(err)
	}

	// Neither a worker quoting the notice nor a Controller-origin root with a
	// different immutable event key can be classified by the backfill.
	var unrelated string
	if err = f.store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
		var err error
		unrelated, err = inbox.PublishControllerMessage(ctx, tx, core.Scope{ProjectID: a.ProjectID, PrincipalID: "service"}, "other-controller-event", "requester", captureBody)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	admissionSQL(t, f, `INSERT INTO workers VALUES(?, 'handoff-sender', 'Handoff sender')`, a.ProjectID)
	mux := http.NewServeMux()
	inbox.Register(mux, f.store)
	request := httptest.NewRequest("POST", "/api/v1/projects/"+a.ProjectID+"/messages", strings.NewReader(encoded(map[string]string{"recipient_worker_id": "requester", "body": captureBody})))
	request.Header.Set("Authorization", "Bearer "+f.writer)
	request.Header.Set("X-FC-Worker", "handoff-sender")
	request.Header.Set("Idempotency-Key", "quote-capture")
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	mux.ServeHTTP(response, request)
	var sent struct{ ID string }
	if response.Code != http.StatusCreated || json.Unmarshal(response.Body.Bytes(), &sent) != nil || sent.ID == "" {
		t.Fatal(response.Code, response.Body.String())
	}

	resetLegacyInboxProjection(t, f)
	before := inboxBackfillHistory(t, f)
	for range 2 {
		if err := BackfillInboxAttention(t.Context(), f.store); err != nil {
			t.Fatal(err)
		}
	}
	if after := inboxBackfillHistory(t, f); after != before {
		t.Fatal("backfill changed the durable messages, events or receipts")
	}
	if attemptCount(t, f.store, `SELECT count(*) FROM inbox_attention WHERE message_id=? AND kind=? AND inactive=1`, captureID, inbox.AttentionCapture) != 1 ||
		attemptCount(t, f.store, `SELECT count(*) FROM inbox_attention WHERE message_id=? AND kind=? AND inactive=0`, readyID, inbox.AttentionEvidence) != 1 ||
		attemptCount(t, f.store, `SELECT count(*) FROM inbox_attention`) != 2 {
		t.Fatal("backfill did not resolve exactly the recovered operation")
	}
	for _, test := range []struct {
		filter      string
		hideCapture bool
	}{{"?unacknowledged=true", true}, {"", false}} {
		r := httptest.NewRequest("GET", "/api/v1/projects/"+a.ProjectID+"/inbox/requester"+test.filter, nil)
		r.Header.Set("Authorization", "Bearer "+f.writer)
		r.Header.Set("X-FC-Worker", "requester")
		r.Header.Set(core.InboxOriginHeader, "controller-v1")
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		var page struct{ Items []struct{ ID string } }
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &page) != nil {
			t.Fatal(w.Code, w.Body.String())
		}
		got := make(map[string]bool)
		for _, item := range page.Items {
			got[item.ID] = true
		}
		if got[captureID] == test.hideCapture || !got[readyID] || !got[unrelated] || !got[sent.ID] {
			t.Fatalf("view %q did not preserve all other notices: %v", test.filter, got)
		}
	}
}

func TestBackfillInboxAttentionRetiresFinalizedSourceWithVerifiedHandoff(t *testing.T) {
	f, a, evidence := completionNoticeFixture(t, "hosted", true)
	if _, err := f.e.Advance(t.Context(), a.ProjectID, a.ID, a.Revision, "completed", "capture_retained", ""); err != nil {
		t.Fatal(err)
	}
	route := routeCreate(t, f, evidence.ID, "unassigned-route-on-finalized-evidence", routeRequest(0, 0, 0))
	adjudicationDecide(t, f, evidence.ID, "dismiss-middle", 1, 1, "rejected")
	adjudicationDecide(t, f, evidence.ID, "dismiss-last", 2, 2, "rejected")
	if state := adjudicationRead(t, f, evidence.ID); !state.Finalized {
		t.Fatal("fixture lacks finalized evidence", state)
	}
	pull := projectionPull(2)
	pull.State, pull.MergedAt = "merged", stamp()
	pull.Complete, pull.CIState, pull.Mergeability = false, "", ""
	if err := f.store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
		pins, err := reviews.PinSourceMetadata(ctx, tx, a.ProjectID, []int64{pull.Number})
		if err != nil {
			return err
		}
		_, err = reviews.PublishSourceStatus(ctx, tx, core.Scope{ProjectID: a.ProjectID, PrincipalID: "service-lifecycle-sync"}, a.Anchor.RepositoryID, pins, []reviews.SourceStatus{{Pull: pull}})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	count := func(inactive int) int {
		t.Helper()
		return attemptCount(t, f.store, `SELECT count(*) FROM inbox_attention WHERE evidence_id=? AND inactive=?`, evidence.ID, inactive)
	}
	if count(1) != 1 {
		t.Fatal("verified merge did not retire the finalized source notice")
	}

	// Recreate a previously projected notice that stayed pending under the
	// old rule. Existing messages and recipient receipts must remain intact.
	admissionSQL(t, f, `UPDATE inbox_attention SET inactive=0 WHERE evidence_id=?`, evidence.ID)
	admissionSQL(t, f, `INSERT INTO metadata(key,value) VALUES(?,'done'),(?,'done'),(?,'done')`,
		inboxAttentionBackfillKey, captureAttentionBackfillKey, routineStopBackfillKey)
	before := inboxBackfillHistory(t, f)
	for range 2 {
		if err := BackfillInboxAttention(t.Context(), f.store); err != nil {
			t.Fatal(err)
		}
	}
	if count(1) != 1 || inboxBackfillHistory(t, f) != before {
		t.Fatal("startup did not retire just the obsolete source notice")
	}
	attention, err := f.e.ReadRoutedFindings(t.Context(), evidenceReadScope(t, f, a.ProjectID, f.reader), 0, 20, "")
	if err != nil || attention.Counts.Open != 1 || len(attention.Items) != 1 || attention.Items[0].ID != route.ID || attention.Items[0].TargetState != "unassigned" {
		t.Fatal("route was lost from the project attention list", attention, err)
	}

	refresh := func() {
		t.Helper()
		if err := f.store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
			return inbox.RefreshEvidenceAttention(ctx, tx, a.ProjectID, evidence.ID)
		}); err != nil {
			t.Fatal(err)
		}
	}
	admissionSQL(t, f, `INSERT INTO review_route_policy_invalidations(project_id,target_pull_number,route_id) VALUES(?,0,?)`, a.ProjectID, route.ID)
	refresh()
	if count(0) != 1 {
		t.Fatal("an unverified handoff hid the source notice")
	}
	admissionSQL(t, f, `DELETE FROM review_route_policy_invalidations WHERE project_id=? AND route_id=?`, a.ProjectID, route.ID)
	admissionSQL(t, f, `UPDATE events SET payload_json=json_set(json_remove(payload_json,'$.source_status_verified'),'$.queue_edited',json('true'))
 WHERE project_id=? AND event_type='review.observed' AND json_type(payload_json,'$.source_status_verified')='true'`, a.ProjectID)
	refresh()
	if count(0) != 1 {
		t.Fatal("unverified merge retired the source notice")
	}
}

func TestBackfillInboxAttentionSupersedesOnlyProvenPreDispatchStops(t *testing.T) {
	for _, tc := range []struct {
		name, lane, state, reason string
		spawned, routine          bool
	}{
		{"cli-before-spawn", "cli", "failed", "source_changed", false, true},
		{"cli-spawned", "cli", "failed", "source_changed", true, false},
		{"hosted-before-trigger", "hosted", "held", "standing_baseline_unproven", false, true},
		{"hosted-external-result", "hosted", "held", "external_hosted_pending", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := selectionHistoryFixture(t, []int64{2, 4}, 0)
			completionNoticeSchema(t, f)
			admissionSQL(t, f, `INSERT INTO workers VALUES(?, 'participant', 'Participant')`, attemptProject)
			if _, err := f.e.ConfigureFollowing(t.Context(), followingScope(t, f, "participant"), "follow-front", 2, followingInput(0, true)); err != nil {
				t.Fatal(err)
			}
			enable, generate := schedulingLaneHelpers(tc.lane)
			enable(t, f, 0, true)
			generate(t, f, true)
			selectionNext(t, f, &refreshTestReader{})
			a := f.start(t, attemptProject, Receipt{ID: schedulingLatest(t, f).OperationID})
			if tc.lane == "cli" {
				anchor := attemptAnchor(a.ProjectID, 2)
				var err error
				a, err = f.e.Admit(t.Context(), a.ProjectID, a.ID, a.Revision, anchor, "")
				if err != nil {
					t.Fatal(err)
				}
				if tc.spawned {
					now := stamp()
					if err = f.e.RecordActivityEvidence(t.Context(), a.ProjectID, a.ID, ActivityEvidence{
						AttemptID: a.ID, HeadSHA: anchor.CandidateSHA, Kind: "cli_process_spawned", ObservedAt: now, ProcessStartedAt: now,
					}); err != nil {
						t.Fatal(err)
					}
				}
			}
			if _, err := f.e.Advance(t.Context(), a.ProjectID, a.ID, a.Revision, tc.state, tc.reason, ""); err != nil {
				t.Fatal(err)
			}
			kind := inbox.AttentionStop
			if tc.routine {
				kind = inbox.AttentionAutomaticStop
			}
			if attemptCount(t, f.store, `SELECT count(*) FROM inbox_attention WHERE operation_id=? AND kind=? AND inactive=0`, a.OperationID, kind) != 1 {
				t.Fatal("live producer classified an open PR incorrectly")
			}
			pull := projectionPull(2)
			pull.State, pull.MergedAt = "merged", stamp()
			pull.Complete, pull.CIState, pull.Mergeability = false, "", ""
			if err := f.store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
				pins, err := reviews.PinSourceMetadata(ctx, tx, a.ProjectID, []int64{pull.Number})
				if err != nil {
					return err
				}
				_, err = reviews.PublishSourceStatus(ctx, tx, core.Scope{ProjectID: a.ProjectID, PrincipalID: "service-lifecycle-sync"}, 801, pins, []reviews.SourceStatus{{Pull: pull}})
				return err
			}); err != nil {
				t.Fatal(err)
			}
			// Reproduce an already-migrated v1 projection that missed the reason.
			admissionSQL(t, f, `UPDATE inbox_attention SET kind='stop',inactive=0 WHERE operation_id=?`, a.OperationID)
			admissionSQL(t, f, `INSERT INTO metadata(key,value) VALUES(?,'done')`, inboxAttentionBackfillKey)
			original := inboxBackfillHistory(t, f)
			for range 2 {
				if err := BackfillInboxAttention(t.Context(), f.store); err != nil {
					t.Fatal(err)
				}
			}
			if attemptCount(t, f.store, `SELECT count(*) FROM inbox_attention WHERE operation_id=? AND kind=? AND inactive=?`, a.OperationID, kind, tc.routine) != 1 ||
				inboxBackfillHistory(t, f) != original {
				t.Fatal("v2 changed history or retired an unproven action")
			}
		})
	}
}

func resetLegacyInboxProjection(t *testing.T, f *attemptFixture) {
	t.Helper()
	admissionSQL(t, f, `DELETE FROM inbox_attention`)
	admissionSQL(t, f, `DELETE FROM metadata WHERE key=?`, inboxAttentionBackfillKey)
}

func inboxBackfillHistory(t *testing.T, f *attemptFixture) string {
	t.Helper()
	var history strings.Builder
	for _, query := range []string{
		`SELECT json_group_array(row) FROM (SELECT json_array(sequence,project_id,id,conversation_id,sender_worker_id,recipient_worker_id,reply_to_message_id,body,created_at,origin_kind,outbox_state) AS row FROM inbox_messages ORDER BY sequence)`,
		`SELECT json_group_array(row) FROM (SELECT json_array(project_id,id,root_message_id) AS row FROM inbox_conversations ORDER BY project_id,id)`,
		`SELECT json_group_array(row) FROM (SELECT json_array(project_id,message_id,worker_id,seen,acknowledged,revision) AS row FROM inbox_recipient_state ORDER BY project_id,message_id)`,
		`SELECT json_group_array(row) FROM (SELECT json_array(sequence,project_id,event_type,resource_id,revision,actor_id,payload_json,created_at) AS row FROM events ORDER BY sequence)`,
	} {
		var part string
		if err := f.store.DB().QueryRow(query).Scan(&part); err != nil {
			t.Fatal(err)
		}
		history.WriteString(part)
	}
	return history.String()
}

// Closing a PR unmerged retires its findings notice while the findings stay
// undecided; reopening it brings the notice back.
func TestClosedPullRetiresUnhandledFindingsNotice(t *testing.T) {
	f, a, evidence := completionNoticeFixture(t, "hosted", true)
	if _, err := f.e.Advance(t.Context(), a.ProjectID, a.ID, a.Revision, "completed", "capture_retained", ""); err != nil {
		t.Fatal(err)
	}
	if state := adjudicationRead(t, f, evidence.ID); state.Finalized {
		t.Fatal("fixture has no undecided findings", state)
	}
	publish := func(state string) {
		t.Helper()
		pull := projectionPull(2)
		pull.State = state
		pull.Complete, pull.CIState, pull.Mergeability = false, "", ""
		if err := f.store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
			pins, err := reviews.PinSourceMetadata(ctx, tx, a.ProjectID, []int64{pull.Number})
			if err != nil {
				return err
			}
			_, err = reviews.PublishSourceStatus(ctx, tx, core.Scope{ProjectID: a.ProjectID, PrincipalID: "service-lifecycle-sync"}, a.Anchor.RepositoryID, pins, []reviews.SourceStatus{{Pull: pull}})
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	pending := func() int {
		t.Helper()
		return attemptCount(t, f.store, `SELECT count(*) FROM inbox_attention WHERE evidence_id=? AND inactive=0`, evidence.ID)
	}
	if pending() != 1 {
		t.Fatal("fixture lacks a pending findings notice")
	}
	publish("closed")
	if pending() != 0 {
		t.Fatal("closing the PR did not retire its findings notice")
	}
	if state := adjudicationRead(t, f, evidence.ID); state.Finalized {
		t.Fatal("closing the PR changed finding decisions", state)
	}
	publish("open")
	if pending() != 1 {
		t.Fatal("reopening the PR did not restore its findings notice")
	}
}
