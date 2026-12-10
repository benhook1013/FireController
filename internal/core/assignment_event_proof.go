package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/benhook1013/FireController/internal/strictjson"
	sqlite3 "modernc.org/sqlite/lib"
)

const assignmentEventKinds = "'job.assigned','job.unassigned'"

type assignmentEventProofReader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func isAssignmentEvent(kind string) bool {
	return kind == "job.assigned" || kind == "job.unassigned"
}

// RetainedJobHistoryFixedBytes is the fixed part of the retained Jobs-state
// envelope; the authoritative project ID contributes a separate JSON allowance.
const RetainedJobHistoryFixedBytes = 1 << 20

var retainedJobHistoryFixedSQL = strconv.Itoa(RetainedJobHistoryFixedBytes)

func assignmentBoundaryReadError(err error, invalid error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	var coded interface{ Code() int }
	if errors.As(err, &coded) {
		switch coded.Code() & 0xff {
		case sqlite3.SQLITE_IOERR, sqlite3.SQLITE_BUSY, sqlite3.SQLITE_LOCKED,
			sqlite3.SQLITE_INTERRUPT, sqlite3.SQLITE_NOMEM, sqlite3.SQLITE_CANTOPEN, sqlite3.SQLITE_FULL:
			// An unfinished read is not proof of invalid data. Leave storage
			// normalization to the runtime or backup inventory read owner.
			return err
		}
	}
	return invalid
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
		return AssignmentEventBoundary{}, assignmentBoundaryReadError(err, NormalizeStorageError(err))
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
		return AssignmentEventBoundary{}, assignmentBoundaryReadError(err, assignmentEventUnavailable())
	}
	return out, nil
}

// PostCutover reports whether the event requires witnessed attribution.
func (b AssignmentEventBoundary) PostCutover(sequence int64) bool {
	return b.Installed && sequence > b.LegacyThrough
}

const assignmentEventIdentityColumns = `e.sequence,e.project_id,e.event_type,e.resource_id,e.revision,e.actor_id,`
const assignmentEventColumns = assignmentEventIdentityColumns + `e.payload_json,e.created_at`

func (b AssignmentEventBoundary) proofJoin() string {
	return ` LEFT JOIN job_assignment_provenance aw ON e.event_type IN (` + assignmentEventKinds + `)
 AND e.sequence>` + strconv.FormatInt(b.LegacyThrough, 10) + `
 AND aw.project_id=e.project_id AND aw.job_id=e.resource_id AND aw.revision=e.revision
 LEFT JOIN job_history ajc ON aw.project_id=ajc.project_id AND aw.job_id=ajc.job_id AND aw.revision=ajc.revision
 LEFT JOIN job_history ajp ON aw.project_id=ajp.project_id AND aw.job_id=ajp.job_id AND aw.revision-1=ajp.revision`
}

var assignmentProofColumns = `,aw.actor_principal_id,aw.actor_worker_id,aw.previous_worker_id,aw.next_worker_id,aw.sender_omitted,
 ajc.revision IS NOT NULL,ajc.actor_id,
 CASE WHEN typeof(ajc.state_json)='text' AND octet_length(ajc.state_json)<=` + retainedJobHistoryFixedSQL + `*octet_length('a')+6*octet_length(ajc.project_id) THEN ajc.state_json END,
 ajp.revision IS NOT NULL,
 CASE WHEN typeof(ajp.state_json)='text' AND octet_length(ajp.state_json)<=` + retainedJobHistoryFixedSQL + `*octet_length('a')+6*octet_length(ajp.project_id) THEN ajp.state_json END`

const assignmentProofRecipient = `CASE e.event_type WHEN 'job.assigned' THEN aw.next_worker_id
 WHEN 'job.unassigned' THEN aw.previous_worker_id END`

type assignmentProof struct {
	principal, worker, previous, next         sql.NullString
	senderOmitted                             sql.NullBool
	currentPresent, previousPresent           bool
	currentActor, currentState, previousState sql.NullString
}

func (p *assignmentProof) targets() []any {
	return []any{&p.principal, &p.worker, &p.previous, &p.next, &p.senderOmitted, &p.currentPresent, &p.currentActor, &p.currentState, &p.previousPresent, &p.previousState}
}

// ValidateAssignmentWorkerAttribution applies the retained local worker ID
// contract. Membership and attribution still require the admitted scope and
// its exact project-scoped witness. This is not a public locator grammar.
func ValidateAssignmentWorkerAttribution(id string) error {
	return validateWorkerPresenceIDs([]string{id}, 128, true)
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
	extra := len(state.String) - RetainedJobHistoryFixedBytes
	fits := extra <= 0 || (extra-1)/6 < len(e.ProjectID)
	if !state.Valid || !fits {
		return false
	}
	data := []byte(state.String)
	var fields map[string]json.RawMessage
	if strictjson.Validate(data) != nil || json.Unmarshal(data, &fields) != nil {
		return false
	}
	// History carries other job fields, but only these exact, canonical keys
	// form evidence. Struct field matching would fold key case.
	var project, job string
	var storedRevision int64
	var worker *string
	return json.Unmarshal(fields["project_id"], &project) == nil &&
		json.Unmarshal(fields["id"], &job) == nil &&
		json.Unmarshal(fields["revision"], &storedRevision) == nil &&
		json.Unmarshal(fields["worker_id"], &worker) == nil && worker != nil &&
		project == e.ProjectID && job == e.ResourceID && storedRevision == revision && *worker == owner
}

type assignmentDelivery struct {
	Recipient string `json:"recipient_worker_id"`
	Sender    string `json:"sender_worker_id,omitempty"`
}

// AssignmentNoticeSender returns the optional raw sender for the whole
// transition. A handoff never has one notice with a sender and one without.
func AssignmentNoticeSender(actor string, recipients ...string) string {
	if actor == "" {
		return ""
	}
	for _, recipient := range recipients {
		if recipient == "" || recipient == actor {
			continue
		}
		body, err := json.Marshal(assignmentDelivery{Recipient: recipient, Sender: actor})
		if err != nil || len(body) > MaxEventPayloadBytes {
			return ""
		}
	}
	return actor
}

func (p assignmentProof) project(e Event, raw string) (json.RawMessage, error) {
	if !p.principal.Valid || !validAssignmentIdentity(e.ActorID) || p.principal.String != e.ActorID ||
		e.Revision < 1 || (e.Revision == 1 && p.previous.Valid) || p.previous == p.next {
		return nil, assignmentEventUnavailable()
	}
	if p.worker.Valid && ValidateAssignmentWorkerAttribution(p.worker.String) != nil {
		return nil, assignmentEventUnavailable()
	}
	for _, subject := range []sql.NullString{p.previous, p.next} {
		// A retained owner is opaque, but its exact JSON still needs to fit
		// the assignment notice envelope without an optional sender.
		if subject.Valid {
			if subject.String == "" || len(subject.String) > MaxEventPayloadBytes || !utf8.ValidString(subject.String) {
				return nil, assignmentEventUnavailable()
			}
			payload, err := json.Marshal(assignmentDelivery{Recipient: subject.String})
			if err != nil || len(payload) > MaxEventPayloadBytes {
				return nil, assignmentEventUnavailable()
			}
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
	sender := AssignmentNoticeSender(p.worker.String, p.previous.String, p.next.String)
	if !p.senderOmitted.Valid || p.senderOmitted.Bool != (p.worker.Valid && sender == "") {
		return nil, assignmentEventUnavailable()
	}
	var retained struct {
		Recipient string          `json:"recipient_worker_id"`
		Sender    json.RawMessage `json:"sender_worker_id"`
	}
	if len(raw) > MaxEventPayloadBytes || strictjson.Decode([]byte(raw), &retained) != nil ||
		retained.Recipient != recipient.String || (retained.Sender != nil) != (sender != "") {
		return nil, assignmentEventUnavailable()
	}
	if sender != "" {
		var storedSender string
		if json.Unmarshal(retained.Sender, &storedSender) != nil || storedSender != sender {
			return nil, assignmentEventUnavailable()
		}
	}
	// A retained opaque identity remains authoritative in the witness and
	// raw audit event, but need not be a safe public sender locator.
	delivery := assignmentDelivery{Recipient: recipient.String}
	if validAssignmentIdentity(sender) {
		delivery.Sender = sender
	}
	return json.Marshal(delivery)
}

// ValidatePostCutoverAssignmentEvents checks the same projected witness and
// surviving history as replay, as well as notice completeness, on the
// caller's snapshot. Inventory owns the physical DDL checks.
func (b AssignmentEventBoundary) ValidatePostCutoverAssignmentEvents(ctx context.Context, q assignmentEventProofReader) error {
	if !b.Installed {
		return nil
	}
	// The seven-day replay floor does not physically prune event rows.
	// Start from the witness here so even a transfer with no surviving
	// notices is visible. Each non-acting owner needs exactly one notice.
	var incomplete bool
	if err := q.QueryRowContext(ctx, `WITH notices AS (
		SELECT project_id,resource_id,revision,
			sum(event_type='job.unassigned') AS unassigned,
			sum(event_type='job.assigned') AS assigned
		FROM events WHERE sequence>? AND event_type IN (`+assignmentEventKinds+`)
		GROUP BY project_id,resource_id,revision
	)
	SELECT EXISTS(
		SELECT 1 FROM job_assignment_provenance p
		LEFT JOIN notices n ON n.project_id=p.project_id AND n.resource_id=p.job_id AND n.revision=p.revision
		WHERE coalesce(n.unassigned,0)<>(p.previous_worker_id IS NOT NULL AND p.previous_worker_id IS NOT p.actor_worker_id)
		   OR coalesce(n.assigned,0)<>(p.next_worker_id IS NOT NULL AND p.next_worker_id IS NOT p.actor_worker_id)
	)`, b.LegacyThrough).Scan(&incomplete); err != nil {
		return err
	}
	if incomplete {
		return assignmentEventUnavailable()
	}

	// SQLite reports bytes in the database encoding. Allow two bytes per
	// ASCII character in UTF-16, then enforce the exact UTF-8 limit in project.
	rows, err := q.QueryContext(ctx, `SELECT `+assignmentEventIdentityColumns+
		`CASE WHEN typeof(e.payload_json)='text' AND octet_length(e.payload_json)<=?*octet_length('a') THEN e.payload_json END,e.created_at`+
		assignmentProofColumns+` FROM events e`+b.proofJoin()+
		` WHERE e.sequence>? AND e.event_type IN (`+assignmentEventKinds+`)`, MaxEventPayloadBytes, b.LegacyThrough)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var event Event
		var raw sql.NullString
		var proof assignmentProof
		if err := rows.Scan(append(assignmentEventTargets(&event, &raw), proof.targets()...)...); err != nil {
			return err
		}
		if !raw.Valid {
			return assignmentEventUnavailable()
		}
		if _, err := proof.project(event, raw.String); err != nil {
			return err
		}
	}
	return rows.Err()
}

func assignmentEventTargets(event *Event, payload any) []any {
	return []any{&event.Sequence, &event.ProjectID, &event.Type, &event.ResourceID, &event.Revision, &event.ActorID, payload, &event.CreatedAt}
}
