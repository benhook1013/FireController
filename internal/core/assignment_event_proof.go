package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/benhook1013/FireController/internal/strictjson"
)

const assignmentEventKinds = "'job.assigned','job.unassigned'"

type assignmentEventProofReader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func isAssignmentEvent(kind string) bool {
	return kind == "job.assigned" || kind == "job.unassigned"
}

func assignmentEventUnavailable() error {
	return Fail("storage_unavailable", "Stored job assignment attribution is unavailable.", 500)
}

// AssignmentEventBoundary identifies the legacy prefix inside the caller's
// authorized read transaction. LegacyThrough is "all legacy" when Installed
// is false; no sender worker is known for that prefix.
type AssignmentEventBoundary struct {
	Installed     bool
	LegacyThrough int64
}

// ReadAssignmentEventBoundary recognizes the Jobs-owned schema contract
// without importing Jobs back into Core. Jobs startup (and the backup
// inventory owner) must authenticate the physical installed definitions.
func ReadAssignmentEventBoundary(ctx context.Context, q assignmentEventProofReader) (AssignmentEventBoundary, error) {
	var stamp sql.NullString
	var objects int
	err := q.QueryRowContext(ctx, `SELECT
 (SELECT value FROM metadata WHERE key='schema:job_assignment_provenance'),
 (SELECT count(*) FROM sqlite_schema WHERE name IN (
 'job_assignment_cutover','job_assignment_provenance','job_assignment_cutover_insert',
 'job_assignment_cutover_update','job_assignment_cutover_delete',
 'job_assignment_provenance_update','job_assignment_provenance_event'))`).Scan(&stamp, &objects)
	if err != nil {
		return AssignmentEventBoundary{}, NormalizeStorageError(err)
	}
	if !stamp.Valid && objects == 0 {
		return AssignmentEventBoundary{}, nil
	}
	if stamp.String != "1" || objects != 7 {
		return AssignmentEventBoundary{}, assignmentEventUnavailable()
	}
	out := AssignmentEventBoundary{Installed: true}
	if err := q.QueryRowContext(ctx, `SELECT legacy_through_sequence FROM job_assignment_cutover
 WHERE singleton=1 AND typeof(legacy_through_sequence)='integer' AND legacy_through_sequence>=0
 AND legacy_through_sequence<=COALESCE((SELECT seq FROM sqlite_sequence WHERE name='events'
  AND typeof(seq)='integer' AND seq>=0),0)`).Scan(&out.LegacyThrough); err != nil {
		return AssignmentEventBoundary{}, assignmentEventUnavailable()
	}
	return out, nil
}

func (b AssignmentEventBoundary) postCutover(sequence int64) bool {
	return b.Installed && sequence > b.LegacyThrough
}

const assignmentEventColumns = `e.sequence,e.project_id,e.event_type,e.resource_id,e.revision,e.actor_id,e.payload_json,e.created_at`

func (b AssignmentEventBoundary) proofJoin() string {
	return ` LEFT JOIN job_assignment_provenance aw ON e.event_type IN (` + assignmentEventKinds + `)
 AND e.sequence>` + strconv.FormatInt(b.LegacyThrough, 10) + `
 AND aw.project_id=e.project_id AND aw.job_id=e.resource_id AND aw.revision=e.revision
 LEFT JOIN job_history ajc ON aw.project_id=ajc.project_id AND aw.job_id=ajc.job_id AND aw.revision=ajc.revision
 LEFT JOIN job_history ajp ON aw.project_id=ajp.project_id AND aw.job_id=ajp.job_id AND aw.revision-1=ajp.revision`
}

const assignmentProofColumns = `,aw.actor_principal_id,aw.actor_worker_id,aw.previous_worker_id,aw.next_worker_id,
 ajc.revision IS NOT NULL,ajc.actor_id,
 CASE WHEN typeof(ajc.state_json)='text' AND length(CAST(ajc.state_json AS BLOB))<=1048576 THEN ajc.state_json END,
 ajp.revision IS NOT NULL,
 CASE WHEN typeof(ajp.state_json)='text' AND length(CAST(ajp.state_json AS BLOB))<=1048576 THEN ajp.state_json END`

const assignmentProofRecipient = `CASE e.event_type WHEN 'job.assigned' THEN aw.next_worker_id
 WHEN 'job.unassigned' THEN aw.previous_worker_id END`

type assignmentProof struct {
	principal, worker, previous, next         sql.NullString
	currentPresent, previousPresent           bool
	currentActor, currentState, previousState sql.NullString
}

func (p *assignmentProof) targets() []any {
	return []any{&p.principal, &p.worker, &p.previous, &p.next, &p.currentPresent, &p.currentActor, &p.currentState, &p.previousPresent, &p.previousState}
}

func validAssignmentIdentity(s string) bool {
	if len(s) == 0 || len(s) > 128 || !utf8.ValidString(s) || s == "." || s == ".." || strings.ContainsAny(s, "/\\%?#") {
		return false
	}
	for _, c := range s {
		if unicode.IsSpace(c) || unicode.IsControl(c) {
			return false
		}
	}
	return true
}

// A surviving history row must agree with the independent witness. Missing
// adjacent rows cannot supply evidence, and are not used as a substitute for
// a missing witness. The validator for legacy snapshots still requires them.
func matchesAssignmentHistory(state sql.NullString, e Event, revision int64, owner string) bool {
	var old struct {
		Project  string  `json:"project_id"`
		Job      string  `json:"id"`
		Revision int64   `json:"revision"`
		Worker   *string `json:"worker_id"`
	}
	return state.Valid && strictjson.Validate([]byte(state.String)) == nil &&
		json.Unmarshal([]byte(state.String), &old) == nil && old.Worker != nil &&
		old.Project == e.ProjectID && old.Job == e.ResourceID && old.Revision == revision && *old.Worker == owner
}

type assignmentDelivery struct {
	Recipient string `json:"recipient_worker_id"`
	Sender    string `json:"sender_worker_id,omitempty"`
}

func (p assignmentProof) project(e Event, raw string) (json.RawMessage, error) {
	if !p.principal.Valid || !validAssignmentIdentity(e.ActorID) || p.principal.String != e.ActorID ||
		e.Revision < 1 || (e.Revision == 1 && p.previous.Valid) || p.previous == p.next {
		return nil, assignmentEventUnavailable()
	}
	if p.worker.Valid && !validAssignmentIdentity(p.worker.String) {
		return nil, assignmentEventUnavailable()
	}
	for _, subject := range []sql.NullString{p.previous, p.next} {
		// Match the established assignment-subject boundary. Opaque
		// retained ownership is not a sender or browser locator.
		if subject.Valid && (subject.String == "" || len(subject.String) > 256 ||
			!utf8.ValidString(subject.String) || subject.String != strings.TrimSpace(subject.String)) {
			return nil, assignmentEventUnavailable()
		}
	}
	recipient := p.next
	if e.Type == "job.unassigned" {
		recipient = p.previous
	}
	if !recipient.Valid || recipient == p.worker ||
		p.currentPresent && (!p.currentActor.Valid || p.currentActor.String != e.ActorID || !matchesAssignmentHistory(p.currentState, e, e.Revision, p.next.String)) ||
		p.previousPresent && !matchesAssignmentHistory(p.previousState, e, e.Revision-1, p.previous.String) {
		return nil, assignmentEventUnavailable()
	}
	var retained struct {
		Recipient string          `json:"recipient_worker_id"`
		Sender    json.RawMessage `json:"sender_worker_id"`
	}
	if len(raw) > 4096 || strictjson.Decode([]byte(raw), &retained) != nil ||
		retained.Recipient != recipient.String || (retained.Sender != nil) != p.worker.Valid {
		return nil, assignmentEventUnavailable()
	}
	if p.worker.Valid {
		var sender string
		if json.Unmarshal(retained.Sender, &sender) != nil || sender != p.worker.String {
			return nil, assignmentEventUnavailable()
		}
	}
	return json.Marshal(assignmentDelivery{Recipient: recipient.String, Sender: p.worker.String})
}

// ValidatePostCutoverAssignmentEvents checks the same projected witness and
// surviving history as replay, in one streaming query on the caller's
// snapshot. Retention and inventory own witness reachability and DDL checks.
func (b AssignmentEventBoundary) ValidatePostCutoverAssignmentEvents(ctx context.Context, q assignmentEventProofReader) error {
	if !b.Installed {
		return nil
	}
	rows, err := q.QueryContext(ctx, `SELECT `+assignmentEventColumns+assignmentProofColumns+
		` FROM events e`+b.proofJoin()+` WHERE e.sequence>? AND e.event_type IN (`+assignmentEventKinds+`)`, b.LegacyThrough)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var event Event
		var raw string
		var proof assignmentProof
		if err := rows.Scan(append(assignmentEventTargets(&event, &raw), proof.targets()...)...); err != nil {
			return err
		}
		if _, err := proof.project(event, raw); err != nil {
			return err
		}
	}
	return rows.Err()
}

func assignmentEventTargets(event *Event, payload *string) []any {
	return []any{&event.Sequence, &event.ProjectID, &event.Type, &event.ResourceID, &event.Revision, &event.ActorID, payload, &event.CreatedAt}
}
