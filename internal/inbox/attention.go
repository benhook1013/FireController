package inbox

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/FireController-FireDevOps/FireController/internal/core"
)

const (
	AttentionTerminal      = "pull_terminal"
	AttentionAutomaticStop = "automatic_stop"
	AttentionStop          = "stop"
	AttentionCapture       = "capture"
	AttentionEvidence      = "evidence"
	AttentionHealth        = "health"
	// AttentionRounds tells a PR lane's review worker that a person changed
	// its review rounds; the newest one per lane supersedes older ones.
	AttentionRounds = "rounds"
)

// Attention describes trusted notice metadata. It does not change a worker's
// receipt, the message body, or the retained sent event.
type Attention struct {
	PullNumber  int64
	Lane        string
	Kind        string
	OperationID string
	EvidenceID  string
	Inactive    bool
	// CaptureDuplicate applies only to a generic notice for a released
	// Hosted review whose exact capture still represents the same action.
	CaptureDuplicate bool
}

// AttentionObservationIndexSQL bounds the lookup of a retained native source
// observation by its snapshot identity, independent of unrelated event history.
const AttentionObservationIndexSQL = `CREATE INDEX inbox_attention_observed_snapshot ON events(project_id,resource_id,revision) WHERE event_type='review.observed'`

// attentionV1TableSQL is the original review-only projection; migrations
// replay it before the version three rebuild.
const attentionV1TableSQL = `CREATE TABLE inbox_attention (
 project_id TEXT NOT NULL,
 message_id TEXT NOT NULL,
 pull_number INTEGER NOT NULL CHECK(pull_number BETWEEN 1 AND 2147483647),
 lane TEXT NOT NULL CHECK(lane IN ('','cli','hosted')),
 kind TEXT NOT NULL CHECK(kind IN ('pull_terminal','automatic_stop','stop','capture','evidence')),
 operation_id TEXT NOT NULL,
 evidence_id TEXT NOT NULL,
 inactive INTEGER NOT NULL CHECK(inactive IN (0,1)),
 PRIMARY KEY(project_id,message_id),
 FOREIGN KEY(project_id,message_id) REFERENCES inbox_messages(project_id,id),
 CHECK((kind='pull_terminal' AND lane='' AND operation_id='' AND evidence_id='') OR
   (kind<>'pull_terminal' AND lane<>'' AND operation_id<>'' AND ((kind='evidence')=(evidence_id<>''))))
);`

// attentionV3TableSQL adds instance health notices: no pull or lane, and the
// health issue identity in operation_id so a resolve can supersede them.
const attentionV3TableSQL = `CREATE TABLE inbox_attention (
 project_id TEXT NOT NULL,
 message_id TEXT NOT NULL,
 pull_number INTEGER NOT NULL CHECK(pull_number BETWEEN 0 AND 2147483647),
 lane TEXT NOT NULL CHECK(lane IN ('','cli','hosted')),
 kind TEXT NOT NULL CHECK(kind IN ('pull_terminal','automatic_stop','stop','capture','evidence','health')),
 operation_id TEXT NOT NULL,
 evidence_id TEXT NOT NULL,
 inactive INTEGER NOT NULL CHECK(inactive IN (0,1)),
 PRIMARY KEY(project_id,message_id),
 FOREIGN KEY(project_id,message_id) REFERENCES inbox_messages(project_id,id),
 CHECK((kind='health' AND pull_number=0 AND lane='' AND operation_id<>'' AND evidence_id='') OR
   (kind='pull_terminal' AND pull_number>0 AND lane='' AND operation_id='' AND evidence_id='') OR
   (kind NOT IN ('pull_terminal','health') AND pull_number>0 AND lane<>'' AND operation_id<>'' AND ((kind='evidence')=(evidence_id<>''))))
);`

// attentionTableSQL adds review-rounds notices: one PR lane, no operation or
// evidence, ranked so only the newest stays pending.
const attentionTableSQL = `CREATE TABLE inbox_attention (
 project_id TEXT NOT NULL,
 message_id TEXT NOT NULL,
 pull_number INTEGER NOT NULL CHECK(pull_number BETWEEN 0 AND 2147483647),
 lane TEXT NOT NULL CHECK(lane IN ('','cli','hosted')),
 kind TEXT NOT NULL CHECK(kind IN ('pull_terminal','automatic_stop','stop','capture','evidence','health','rounds')),
 operation_id TEXT NOT NULL,
 evidence_id TEXT NOT NULL,
 inactive INTEGER NOT NULL CHECK(inactive IN (0,1)),
 PRIMARY KEY(project_id,message_id),
 FOREIGN KEY(project_id,message_id) REFERENCES inbox_messages(project_id,id),
 CHECK((kind='health' AND pull_number=0 AND lane='' AND operation_id<>'' AND evidence_id='') OR
   (kind='pull_terminal' AND pull_number>0 AND lane='' AND operation_id='' AND evidence_id='') OR
   (kind='rounds' AND pull_number>0 AND lane<>'' AND operation_id='' AND evidence_id='') OR
   (kind NOT IN ('pull_terminal','health','rounds') AND pull_number>0 AND lane<>'' AND operation_id<>'' AND ((kind='evidence')=(evidence_id<>''))))
);`

var attentionIndexSQL = []string{
	`CREATE INDEX inbox_attention_subject ON inbox_attention(project_id,pull_number,kind,lane) WHERE inactive=0`,
	`CREATE INDEX inbox_attention_pull_evidence ON inbox_attention(project_id,pull_number,evidence_id) WHERE kind='evidence'`,
	`CREATE INDEX inbox_attention_operation ON inbox_attention(project_id,operation_id) WHERE operation_id<>''`,
	`CREATE INDEX inbox_attention_evidence ON inbox_attention(project_id,evidence_id) WHERE kind='evidence'`,
}

// AttentionSchemaSQL returns the canonical physical schema for a version.
func AttentionSchemaSQL(version int) []string {
	table := attentionTableSQL
	if version < 3 {
		table = attentionV1TableSQL
	} else if version == 3 {
		table = attentionV3TableSQL
	}
	return append([]string{table}, attentionIndexSQL...)
}

// attentionRebuildSQL copies rows through a scratch table so the rebuilt table
// keeps its canonical definition text rather than a renamed one.
func attentionRebuildSQL(table string) []string {
	return append([]string{
		`CREATE TEMP TABLE inbox_attention_previous AS SELECT project_id,message_id,pull_number,lane,kind,operation_id,evidence_id,inactive FROM inbox_attention`,
		`DROP TABLE inbox_attention`,
		table,
		`INSERT INTO inbox_attention(project_id,message_id,pull_number,lane,kind,operation_id,evidence_id,inactive) SELECT project_id,message_id,pull_number,lane,kind,operation_id,evidence_id,inactive FROM inbox_attention_previous`,
		`DROP TABLE inbox_attention_previous`,
	}, attentionIndexSQL...)
}

// PublishControllerAttention publishes the same durable notice and updates the
// pending projection in its producer's transaction.
// A generic Hosted stop whose recipient already got the capture notice for the
// same operation is not sent: one event, one notice.
func PublishControllerAttention(ctx context.Context, tx *sql.Tx, scope core.Scope, key, recipient, body string, a Attention) (string, error) {
	if a.CaptureDuplicate {
		told, err := captureNoticeSent(ctx, tx, scope.ProjectID, recipient, a.OperationID)
		if err != nil || told {
			return "", err
		}
	}
	id, err := PublishControllerMessage(ctx, tx, scope, key, recipient, body)
	if err != nil || id == "" {
		return id, err
	}
	return id, registerAttention(ctx, tx, scope.ProjectID, id, recipient, a, true)
}

// PublishHealthNotice publishes an instance health notice to one operator in
// the producer's transaction. A pending notice supersedes the recipient's
// earlier notices for the same issue, so only the newest stays pending.
func PublishHealthNotice(ctx context.Context, tx *sql.Tx, scope core.Scope, key, recipient, body, issue string, pending bool) (string, error) {
	if !cleanID(issue) {
		return "", core.Fail("validation_failed", "Controller attention subject is invalid.", 400)
	}
	id, err := PublishControllerMessage(ctx, tx, scope, key, recipient, body)
	if err != nil || id == "" {
		return id, err
	}
	if pending {
		if _, err = tx.ExecContext(ctx, `UPDATE inbox_attention SET inactive=1 WHERE project_id=? AND operation_id=? AND kind='health' AND inactive=0 AND message_id<>?
 AND message_id IN (SELECT id FROM inbox_messages WHERE project_id=? AND recipient_worker_id=?)`, scope.ProjectID, issue, id, scope.ProjectID, recipient); err != nil {
			return "", err
		}
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO inbox_attention
 (project_id,message_id,pull_number,lane,kind,operation_id,evidence_id,inactive)
 SELECT project_id,id,0,'','health',?,'',? FROM inbox_messages
 WHERE project_id=? AND id=? AND recipient_worker_id=? AND origin_kind='controller'
 ON CONFLICT(project_id,message_id) DO NOTHING`, issue, !pending, scope.ProjectID, id, recipient)
	return id, err
}

// SupersedeHealthAttention takes every pending notice for one health issue
// out of its recipients' pending inboxes.
func SupersedeHealthAttention(ctx context.Context, tx *sql.Tx, project, issue string) error {
	_, err := tx.ExecContext(ctx, `UPDATE inbox_attention SET inactive=1 WHERE project_id=? AND operation_id=? AND kind='health' AND inactive=0`, project, issue)
	return err
}

// RegisterLegacyControllerAttention accepts only an exact deterministic key
// match for the original message, with its original project and recipient.
func RegisterLegacyControllerAttention(ctx context.Context, tx *sql.Tx, project, id, recipient, key string, a Attention) error {
	if !MatchesLegacyControllerMessage(project, id, recipient, key) {
		return nil
	}
	return registerAttention(ctx, tx, project, id, recipient, a, false)
}

// MatchesLegacyControllerMessage proves a candidate producer key without
// depending on the human-facing explanation in the original notice.
func MatchesLegacyControllerMessage(project, id, recipient, key string) bool {
	expected, _ := controllerMessageIdentifiers(project, recipient, key)
	return id == expected
}

func registerAttention(ctx context.Context, tx *sql.Tx, project, id, recipient string, a Attention, rank bool) error {
	terminal := a.Kind == AttentionTerminal && a.Lane == "" && a.OperationID == "" && a.EvidenceID == ""
	review := (a.Lane == "cli" || a.Lane == "hosted") && cleanID(a.OperationID) && strings.HasPrefix(a.OperationID, "review_operation_")
	evidence := a.Kind == AttentionEvidence && cleanID(a.EvidenceID) && strings.HasPrefix(a.EvidenceID, "review_evidence_")
	status := (a.Kind == AttentionAutomaticStop || a.Kind == AttentionStop || a.Kind == AttentionCapture) && a.EvidenceID == ""
	rounds := a.Kind == AttentionRounds && (a.Lane == "cli" || a.Lane == "hosted") && a.OperationID == "" && a.EvidenceID == ""
	if a.PullNumber < 1 || a.PullNumber > 2147483647 || !terminal && !rounds && !(review && (status || evidence)) ||
		a.CaptureDuplicate && (a.Kind != AttentionStop || a.Lane != "hosted") {
		return core.Fail("validation_failed", "Controller attention subject is invalid.", 400)
	}
	result, err := tx.ExecContext(ctx, `INSERT INTO inbox_attention
 (project_id,message_id,pull_number,lane,kind,operation_id,evidence_id,inactive)
 SELECT project_id,id,?,?,?,?,?,? FROM inbox_messages
 WHERE project_id=? AND id=? AND recipient_worker_id=? AND origin_kind='controller'
 ON CONFLICT(project_id,message_id) DO NOTHING`,
		a.PullNumber, a.Lane, a.Kind, a.OperationID, a.EvidenceID, a.Inactive, project, id, recipient)
	if err == nil && a.CaptureDuplicate {
		return SupersedeDuplicateCaptureStop(ctx, tx, project, id, recipient, a.OperationID)
	}
	if err != nil || !rank || a.Inactive || !terminal && !rounds && a.Kind != AttentionAutomaticStop {
		return err
	}
	inserted, err := result.RowsAffected()
	if err != nil || inserted == 0 {
		return err
	}
	return rankAttentionSubject(ctx, tx, project, recipient, a.PullNumber, a.Kind, a.Lane)
}

func rankAttentionSubject(ctx context.Context, tx *sql.Tx, project, recipient string, pull int64, kind, lane string) error {
	_, err := tx.ExecContext(ctx, `WITH ranked AS MATERIALIZED (
 SELECT a.message_id,row_number() OVER (ORDER BY m.sequence DESC) AS position
 FROM inbox_attention a JOIN inbox_messages m ON m.project_id=a.project_id AND m.id=a.message_id
 WHERE a.project_id=? AND a.pull_number=? AND a.kind=? AND a.lane=? AND a.inactive=0 AND m.recipient_worker_id=?
 )
 UPDATE inbox_attention SET inactive=1 WHERE project_id=? AND message_id IN (SELECT message_id FROM ranked WHERE position>1)`,
		project, pull, kind, lane, recipient, project)
	return err
}

// RankLegacyAttention folds historical status notices in one indexable pass.
// The retained send sequence decides which status wins, including a status the
// recipient already handled. Acknowledgment cannot resurrect an older notice.
func RankLegacyAttention(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, `WITH ranked AS MATERIALIZED (
 SELECT a.project_id,a.message_id,row_number() OVER (
 PARTITION BY a.project_id,m.recipient_worker_id,a.pull_number,a.kind,a.lane ORDER BY m.sequence DESC) AS position
 FROM inbox_attention a JOIN inbox_messages m ON m.project_id=a.project_id AND m.id=a.message_id
 WHERE a.kind IN ('pull_terminal','automatic_stop') AND a.inactive=0
 )
 UPDATE inbox_attention AS a SET inactive=1 WHERE EXISTS (
 SELECT 1 FROM ranked r WHERE r.project_id=a.project_id AND r.message_id=a.message_id AND r.position>1)`)
	return err
}

// ResolveOperationAttention closes only the notices that refer to the exact
// operation whose recovery or external stop the caller has established.
func ResolveOperationAttention(ctx context.Context, tx *sql.Tx, project, operation string) error {
	_, err := tx.ExecContext(ctx, `UPDATE inbox_attention SET inactive=1
 WHERE project_id=? AND operation_id=? AND operation_id<>'' AND kind IN ('automatic_stop','stop','capture') AND inactive=0`, project, operation)
	return attentionWriteError(ctx, tx, err)
}

// closedPullKinds are notice kinds that only describe review work on an open
// PR (automatic and explicit stops, Hosted captures); they retire when the PR
// merges or closes. Evidence notices keep their own rule (active until their
// findings are handled, or the PR closes unmerged) and the terminal notice
// itself stays.
const closedPullKinds = `('automatic_stop','stop','capture')`

// ClosePullAttention retires the open-PR review notices of a PR that merged
// or closed. Evidence notices are refreshed separately: unhandled findings
// stay pending on a merged PR and retire on one closed unmerged.
func ClosePullAttention(ctx context.Context, tx *sql.Tx, project string, pull int64) error {
	_, err := tx.ExecContext(ctx, `UPDATE inbox_attention SET inactive=1
 WHERE project_id=? AND pull_number=? AND kind IN `+closedPullKinds+` AND inactive=0`, project, pull)
	return attentionWriteError(ctx, tx, err)
}

// RetireTerminalPullNotices applies ClosePullAttention and the evidence
// refresh to every PR already verified merged or closed, so notices from
// before these rules clear once.
// It is idempotent and runs with the startup schema steps.
func RetireTerminalPullNotices(ctx context.Context, store *core.Store) error {
	return store.BackgroundWrite(ctx, func(ctx context.Context, tx *sql.Tx) error {
		var reviews int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type='table' AND name IN ('review_current_pulls','inbox_attention')`).Scan(&reviews); err != nil || reviews != 2 {
			return err
		}
		rows, err := tx.QueryContext(ctx, `SELECT DISTINCT project_id,pull_number FROM inbox_attention WHERE (kind IN `+closedPullKinds+` OR kind='evidence') AND inactive=0`)
		if err != nil {
			return err
		}
		type pull struct {
			project string
			number  int64
		}
		var pulls []pull
		for rows.Next() {
			var p pull
			if err := rows.Scan(&p.project, &p.number); err != nil {
				rows.Close()
				return err
			}
			pulls = append(pulls, p)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		for _, p := range pulls {
			terminal, err := VerifiedPullState(ctx, tx, p.project, p.number, "terminal")
			if err != nil {
				return err
			}
			if terminal {
				if err := ClosePullAttention(ctx, tx, p.project, p.number); err != nil {
					return err
				}
				// Findings notices on PRs closed unmerged retire too.
				if err := RefreshPullEvidenceAttention(ctx, tx, p.project, p.number); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

func ReopenPullAttention(ctx context.Context, tx *sql.Tx, project string, pull int64) error {
	_, err := tx.ExecContext(ctx, `UPDATE inbox_attention SET inactive=1
 WHERE project_id=? AND pull_number=? AND kind='pull_terminal' AND inactive=0`, project, pull)
	return attentionWriteError(ctx, tx, err)
}

// ValidateAttentionSnapshot ensures the projection only refers to Controller
// inbox roots. A projection row cannot take a worker message out of pending.
func ValidateAttentionSnapshot(ctx context.Context, q queryer) error {
	var bad bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS(
 SELECT 1 FROM inbox_attention a LEFT JOIN inbox_messages m ON m.project_id=a.project_id AND m.id=a.message_id
 WHERE m.origin_kind IS NOT 'controller' OR m.sender_worker_id IS NOT NULL OR m.reply_to_message_id IS NOT NULL)`).Scan(&bad)
	if err != nil {
		return err
	}
	if bad {
		return core.Fail("storage_unavailable", "Stored inbox attention is unavailable.", 500)
	}
	return nil
}

func attentionWriteError(ctx context.Context, tx *sql.Tx, err error) error {
	if err == nil {
		return nil
	}
	var version string
	declared := tx.QueryRowContext(ctx, `SELECT value FROM metadata WHERE key='schema:inbox_attention'`).Scan(&version)
	if errors.Is(declared, sql.ErrNoRows) {
		return nil
	}
	return err
}

// ItemAttention is the listed form of a Controller notice's attention row.
type ItemAttention struct {
	Kind        string `json:"kind"`
	PullNumber  int64  `json:"pull_number,omitempty"`
	Lane        string `json:"lane,omitempty"`
	OperationID string `json:"operation_id,omitempty"`
	EvidenceID  string `json:"evidence_id,omitempty"`
	Inactive    bool   `json:"inactive,omitempty"`
}

// attachAttention adds each Controller notice's attention subject to a listed page.
// Rounds notices carry a newer attention kind; strict older clients reject
// unknown kinds, so they get those notices as plain Controller messages
// unless the request opts in.
func attachAttention(ctx context.Context, db queryer, project string, items []inboxItem, rounds bool) error {
	ids := make([]any, 0, len(items)+1)
	ids = append(ids, project)
	for _, item := range items {
		if item.OriginKind == "controller" {
			ids = append(ids, item.ID)
		}
	}
	if len(ids) == 1 {
		return nil
	}
	rows, err := db.QueryContext(ctx, `SELECT message_id,pull_number,lane,kind,operation_id,evidence_id,inactive FROM inbox_attention WHERE project_id=? AND message_id IN (?`+strings.Repeat(",?", len(ids)-2)+`)`, ids...)
	if err != nil {
		return err
	}
	defer rows.Close()
	found := make(map[string]*ItemAttention, len(ids)-1)
	for rows.Next() {
		var id string
		var a ItemAttention
		if err := rows.Scan(&id, &a.PullNumber, &a.Lane, &a.Kind, &a.OperationID, &a.EvidenceID, &a.Inactive); err != nil {
			return err
		}
		if a.Kind == AttentionRounds && !rounds {
			continue
		}
		found[id] = &a
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for i := range items {
		items[i].Attention = found[items[i].ID]
	}
	return nil
}
