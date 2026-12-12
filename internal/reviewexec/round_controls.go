package reviewexec

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/FireController-FireDevOps/FireController/internal/core"
)

type RoundControlRequest struct {
	ExpectedRevision *int64 `json:"expected_revision"`
	Action           string `json:"action"`
	Minimum          *int64 `json:"minimum,omitempty"`
	Maximum          *int64 `json:"maximum,omitempty"`
	Taper            *int64 `json:"taper,omitempty"`
}

type RoundControl struct {
	InitialDry       int64  `json:"initial_dry,omitempty"`
	InitiallyTapered bool   `json:"initially_tapered,omitempty"`
	OriginSource     string `json:"origin_source,omitempty"`
	OriginKey        string `json:"origin_key,omitempty"`
	OriginSHA256     string `json:"origin_sha256,omitempty"`
	ProjectID        string `json:"project_id"`
	PullNumber       int64  `json:"pull_number"`
	Channel          string `json:"channel"`
	Configured       bool   `json:"configured"`
	Revision         int64  `json:"revision"`
	Epoch            int64  `json:"epoch"`
	Closed           bool   `json:"closed"`
	Minimum          int64  `json:"minimum"`
	Maximum          int64  `json:"maximum"`
	MaximumUnbounded bool   `json:"maximum_unbounded,omitempty"`
	Taper            int64  `json:"taper"`
	Used             int64  `json:"used"`
	Dry              int64  `json:"dry"`
	Tapered          bool   `json:"tapered"`
	ActorID          string `json:"actor_id"`
	CreatedAt        string `json:"created_at"`
	UpdatedAt        string `json:"updated_at"`
}

type RoundControlReceipt struct {
	PullNumber int64  `json:"pull_number"`
	Channel    string `json:"channel"`
	Revision   int64  `json:"revision"`
	Epoch      int64  `json:"epoch"`
	Outcome    string `json:"outcome"`
	// A grant echoes the lifetime limits it produced, because its minimum and
	// maximum are counted beyond the rounds already taken (completed plus in
	// flight), not from zero.
	Completed    int64  `json:"completed,omitempty"`
	Pending      int64  `json:"pending,omitempty"`
	MinimumTotal int64  `json:"minimum_total,omitempty"`
	MaximumTotal int64  `json:"maximum_total,omitempty"`
	Summary      string `json:"summary,omitempty"`
}

// grantedRoundReceipt spells out completed + pending + requested = lifetime limit.
func grantedRoundReceipt(c RoundControl, held, minimum, maximum int64) RoundControlReceipt {
	used, low, high := c.Used, c.Minimum, c.Maximum
	base := fmt.Sprintf("%d completed", used)
	if held > 0 {
		base += fmt.Sprintf(" + %d pending", held)
	}
	required := fmt.Sprintf("lifetime minimum %d = %s + %d more required", low, base, minimum)
	if minimum == 0 {
		required = fmt.Sprintf("lifetime minimum %d = %d completed, nothing more required", low, used)
	}
	return RoundControlReceipt{PullNumber: c.PullNumber, Channel: c.Channel, Revision: c.Revision, Epoch: c.Epoch, Outcome: "granted", Completed: used, Pending: held, MinimumTotal: low, MaximumTotal: high,
		Summary: fmt.Sprintf("Lifetime cap now %d = %s + %d more allowed; %s.", high, base, maximum, required)}
}

type roundRecord struct {
	RoundControl
	grantRevision int64
	cumulative    bool
	taperSet      bool
	external      bool
}

const roundColumnsV1 = `project_id,pull_number,channel,revision,epoch,grant_revision,closed,minimum,maximum,taper,used,dry,tapered,actor_id,created_at,updated_at`
const roundColumnsV2 = roundColumnsV1 + `,initial_dry,initially_tapered,origin_source,origin_key,origin_sha256`
const roundColumns = roundColumnsV2 + `,maximum_unbounded`
const roundSafeInteger int64 = 9007199254740991
const roundPendingStates = `('queued','preparing','posting','active','uncertain')`

const roundUnboundExecutionSQL = `SELECT EXISTS(SELECT 1 FROM review_operations o WHERE o.project_id=? AND o.pull_number=? AND o.channel=? AND o.state IN ` + roundPendingStates + ` AND NOT EXISTS(SELECT 1 FROM review_round_operation_bindings b WHERE b.operation_id=o.id))`
const roundUnboundCaptureSQL = `SELECT p.operation_id,p.state FROM review_comparison_proofs p
LEFT JOIN review_execution_evidence e ON e.id=p.evidence_id AND e.project_id=p.project_id AND e.operation_id=p.operation_id
LEFT JOIN review_adjudication_state s ON s.evidence_id=e.id AND s.project_id=e.project_id
WHERE p.project_id=? AND p.pull_number=? AND p.channel=? AND p.state IN ('dirty','pending')
AND NOT EXISTS(SELECT 1 FROM review_round_operation_bindings b WHERE b.operation_id=p.operation_id)
AND (p.state='dirty' OR (json_extract(e.body_json,'$.capture.review.Complete')=1 AND json_extract(e.body_json,'$.capture.review.Outcome')='completed' AND COALESCE(json_extract(s.body_json,'$.finalized'),0)=0)) LIMIT 1`

func roundUnavailable() error {
	return core.Fail("storage_unavailable", "Stored review round controls are unavailable.", 500)
}
func roundDenied(code, message string) error { return core.Fail(code, message, 409) }
func roundScope(project string, pull int64, channel string) bool {
	return identifier.MatchString(project) && pull >= 1 && pull <= 2147483647 && validChannel(channel)
}
func roundTaper(string) int64 { return 2 }
func roundDone(c RoundControl) bool {
	return c.Configured && (!c.MaximumUnbounded && c.Used >= c.Maximum || c.Tapered)
}
func roundTime(value string) bool {
	at, err := time.Parse(time.RFC3339Nano, value)
	return len(value) <= 64 && err == nil && !at.IsZero()
}
func validRoundOrigin(c RoundControl) bool {
	return validRoundSource(c.OriginSource) && validRoundSource(c.OriginKey) && len(c.OriginSHA256) == 64 && strings.Trim(c.OriginSHA256, "0123456789abcdef") == ""
}
func validRoundSource(s string) bool {
	return len(s) <= 200 && utf8.ValidString(s) && s != "" && s == strings.TrimSpace(s) && strings.IndexFunc(s, unicode.IsControl) < 0
}
func hasRoundOrigin(c RoundControl) bool {
	return c.OriginSource != "" || c.OriginKey != "" || c.OriginSHA256 != ""
}
func validRoundControl(c RoundControl) bool {
	origin := hasRoundOrigin(c)
	baseline := !c.MaximumUnbounded && c.Maximum >= 1 && c.Taper >= 1 && c.Taper <= 1000 && c.InitialDry == 0 && !c.InitiallyTapered
	if origin {
		baseline = validRoundOrigin(c) && c.Maximum >= 0 && c.Taper >= 1 && c.Taper <= 1000 && c.InitialDry >= 0 && c.InitialDry <= 1000
	}
	return baseline && roundScope(c.ProjectID, c.PullNumber, c.Channel) && c.Configured && c.Revision >= 1 && c.Epoch >= 1 && c.Epoch <= c.Revision && c.Minimum >= 0 && c.Used >= 0 && c.Used <= roundSafeInteger && c.Dry >= 0 && c.Dry <= roundSafeInteger && c.Dry <= c.Used+c.InitialDry && (c.MaximumUnbounded && c.Maximum == 0 && c.Minimum <= roundSafeInteger || !c.MaximumUnbounded && c.Minimum <= c.Maximum && c.Maximum <= roundSafeInteger && c.Used <= c.Maximum) && (!c.Tapered || c.Used >= c.Minimum && (c.InitiallyTapered || c.Dry >= c.Taper)) && identifier.MatchString(c.ActorID) && roundTime(c.CreatedAt) && roundTime(c.UpdatedAt)
}

func readRoundRecord(ctx context.Context, q EvidenceQuery, project string, pull int64, channel string) (roundRecord, error) {
	return readRoundRecordVersion(ctx, q, project, pull, channel, roundSchemaVersion)
}
func readRoundRecordVersion(ctx context.Context, q EvidenceQuery, project string, pull int64, channel string, version int) (roundRecord, error) {
	c := roundRecord{RoundControl: RoundControl{ProjectID: project, PullNumber: pull, Channel: channel}, external: version >= 6}
	if !roundScope(project, pull, channel) {
		return c, invalid()
	}
	columns := roundColumns
	if version == 1 {
		columns = roundColumnsV1 + `,0,0,'','','',0`
	} else if version == 2 {
		columns = roundColumnsV2 + `,0`
	}
	err := scanRoundValues(q.QueryRowContext(ctx, `SELECT `+columns+` FROM review_round_controls WHERE project_id=? AND pull_number=? AND channel=?`, project, pull, channel), &c.ProjectID, &c.PullNumber, &c.Channel, &c.Revision, &c.Epoch, &c.grantRevision, &c.Closed, &c.Minimum, &c.Maximum, &c.Taper, &c.Used, &c.Dry, &c.Tapered, &c.ActorID, &c.CreatedAt, &c.UpdatedAt, &c.InitialDry, &c.InitiallyTapered, &c.OriginSource, &c.OriginKey, &c.OriginSHA256, &c.MaximumUnbounded)
	if errors.Is(err, sql.ErrNoRows) {
		return c, nil
	}
	if err != nil {
		return c, err
	}
	c.Configured = true
	var grantBody, latestBody string
	if err := scanRoundValues(q.QueryRowContext(ctx, `SELECT g.body_json,l.body_json,EXISTS(SELECT 1 FROM review_round_changes t WHERE t.project_id=g.project_id AND t.pull_number=g.pull_number AND t.channel=g.channel AND t.epoch=g.epoch AND t.action='taper' AND t.revision<=?) FROM review_round_changes g JOIN review_round_changes l ON l.project_id=g.project_id AND l.pull_number=g.pull_number AND l.channel=g.channel AND l.revision=? AND l.epoch=g.epoch WHERE g.project_id=? AND g.pull_number=? AND g.channel=? AND g.revision=? AND g.epoch=?`, c.Revision, c.Revision, project, pull, channel, c.grantRevision, c.Epoch), &grantBody, &latestBody, &c.taperSet); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return roundRecord{}, &automaticProjectStateError{roundUnavailable()}
		}
		return roundRecord{}, err
	}
	var bound RoundControl
	bound, _, err = decodeRoundHistory(grantBody)
	if err != nil {
		return roundRecord{}, &automaticProjectStateError{err}
	}
	latest, cumulative, err := decodeRoundHistory(latestBody)
	if err != nil {
		return roundRecord{}, &automaticProjectStateError{err}
	}
	c.cumulative = cumulative
	if latest.ProjectID != project || latest.PullNumber != pull || latest.Channel != channel || latest.Revision != c.Revision || latest.Epoch != c.Epoch || latest.Taper != c.Taper || version < 5 && c.taperSet {
		return roundRecord{}, &automaticProjectStateError{roundUnavailable()}
	}
	if bound.ProjectID != project || bound.PullNumber != pull || bound.Channel != channel || bound.Revision != c.grantRevision || bound.Epoch != c.Epoch {
		return roundRecord{}, &automaticProjectStateError{roundUnavailable()}
	}
	if !validRoundControl(c.RoundControl) || c.grantRevision < 1 || c.grantRevision > c.Revision || version < 4 && (c.cumulative || c.Maximum > 1000) || c.Used < bound.Used || c.cumulative && c.Tapered != (effectiveRoundTapered(c) && roundTaperBoundary(bound, c.Used)) || !c.cumulative && !validLegacyRoundControl(c.RoundControl) {
		return roundRecord{}, &automaticProjectStateError{roundUnavailable()}
	}
	return c, nil
}

// readRoundControl is local transactional policy state, never capture coverage.
func readRoundControl(ctx context.Context, q EvidenceQuery, project string, pull int64, channel string) (RoundControl, error) {
	c, err := readRoundRecord(ctx, q, project, pull, channel)
	return c.RoundControl, err
}

func (e *Engine) ReadRoundControl(ctx context.Context, scope core.Scope, pull int64, channel string) (RoundControl, error) {
	if !roundScope(scope.ProjectID, pull, channel) {
		return RoundControl{}, invalid()
	}
	var out RoundControl
	err := e.store.Read(ctx, scope, func(ctx context.Context, tx *sql.Tx) error {
		var err error
		out, err = readRoundControl(ctx, tx, scope.ProjectID, pull, channel)
		return err
	})
	return out, err
}

// RoundControlView is the read shape: the stored control plus the rounds still
// pending (queued, running or awaiting adjudication), so readers can say how
// many more rounds are allowed beyond them.
type RoundControlView struct {
	RoundControl
	Pending int64 `json:"pending,omitempty"`
}

func (e *Engine) ReadRoundControlView(ctx context.Context, scope core.Scope, pull int64, channel string) (RoundControlView, error) {
	if !roundScope(scope.ProjectID, pull, channel) {
		return RoundControlView{}, invalid()
	}
	var out RoundControlView
	err := e.store.Read(ctx, scope, func(ctx context.Context, tx *sql.Tx) error {
		c, err := readRoundRecord(ctx, tx, scope.ProjectID, pull, channel)
		if err != nil || !c.Configured {
			out.RoundControl = c.RoundControl
			return err
		}
		out.RoundControl = c.RoundControl
		out.Pending, err = roundOccupied(ctx, tx, c, "")
		return err
	})
	return out, err
}

func (e *Engine) ConfigureRoundControl(ctx context.Context, scope core.Scope, key string, pull int64, channel string, input RoundControlRequest) (json.RawMessage, error) {
	// Store.Mutate rechecks current project write permission transactionally,
	// including exact-key receipt replay before the callback is considered.
	if !roundScope(scope.ProjectID, pull, channel) {
		return nil, invalid()
	}
	input, err := normalizeRoundControlRequest(input)
	if err != nil {
		return nil, err
	}
	target := fmt.Sprintf("%d/%s", pull, channel)
	var cancelled []string
	result, err := e.store.Mutate(ctx, scope, core.Mutation{Operation: "reviews.rounds.configure", Target: target, Key: key, Request: input}, func(ctx context.Context, tx *sql.Tx) (any, error) {
		before, err := readRoundRecord(ctx, tx, scope.ProjectID, pull, channel)
		if err != nil {
			return nil, err
		}
		receipt, withdrawn, err := e.applyRoundControl(ctx, tx, scope, pull, channel, input)
		cancelled = withdrawn
		if err != nil || receipt.Revision == before.Revision {
			return receipt, err
		}
		after, err := readRoundRecord(ctx, tx, scope.ProjectID, pull, channel)
		if err == nil {
			err = notifyRoundChange(ctx, tx, scope, pull, channel, before, after)
		}
		return receipt, err
	})
	if err == nil {
		e.notifyClosedRoundQueue(cancelled)
	}
	return result, err
}

func (e *Engine) notifyClosedRoundQueue(cancelled []string) {
	if len(cancelled) == 0 {
		return
	}
	for _, id := range cancelled {
		e.notifyOperation(id)
	}
	select {
	case e.wake <- struct{}{}:
	default:
	}
}

// normalizeRoundControlRequest copies and validates one grant, taper or close
// request before any transaction begins.
func normalizeRoundControlRequest(input RoundControlRequest) (RoundControlRequest, error) {
	if input.ExpectedRevision == nil || *input.ExpectedRevision < 0 || *input.ExpectedRevision == math.MaxInt64 {
		return input, invalid()
	}
	previous := *input.ExpectedRevision
	input.ExpectedRevision = &previous
	if input.Action == "grant" {
		if input.Minimum == nil || input.Maximum == nil || input.Taper != nil {
			return input, invalid()
		}
		minimum, maximum := *input.Minimum, *input.Maximum
		if minimum < 0 || maximum < 1 || maximum > 1000 || minimum > maximum {
			return input, invalid()
		}
		input.Minimum, input.Maximum = &minimum, &maximum
	} else if input.Action == "taper" {
		if input.Taper == nil || *input.Taper < 1 || *input.Taper > 1000 || input.Minimum != nil || input.Maximum != nil {
			return input, invalid()
		}
		taper := *input.Taper
		input.Taper = &taper
	} else if input.Action != "close" || input.Minimum != nil || input.Maximum != nil || input.Taper != nil {
		return input, invalid()
	}
	return input, nil
}

// applyRoundControl performs one normalized round-control change inside the
// caller's writer transaction. It returns queued operations withdrawn by a
// close so the caller can notify them after commit.
func (e *Engine) applyRoundControl(ctx context.Context, tx *sql.Tx, scope core.Scope, pull int64, channel string, input RoundControlRequest) (RoundControlReceipt, []string, error) {
	target := fmt.Sprintf("%d/%s", pull, channel)
	previous := *input.ExpectedRevision
	var cancelled []string
	var held int64
	receipt, err := func() (RoundControlReceipt, error) {
		c, err := readRoundRecord(ctx, tx, scope.ProjectID, pull, channel)
		if err != nil {
			return RoundControlReceipt{}, err
		}
		if c.Revision != previous {
			return RoundControlReceipt{}, &core.Error{Code: "review_round_revision_conflict", Message: "Reload the current review round control before changing it.", Status: 409, Details: map[string]int64{"current_revision": c.Revision}}
		}
		if c.Revision == math.MaxInt64 {
			return RoundControlReceipt{}, roundDenied("review_round_revision_exhausted", "The retained round control cannot advance.")
		}
		if input.Action == "taper" && !c.Configured {
			return RoundControlReceipt{}, roundDenied("review_round_unconfigured", "This PR review channel has no round control to update.")
		}
		if input.Action == "taper" && c.Taper == *input.Taper {
			return RoundControlReceipt{PullNumber: pull, Channel: channel, Revision: c.Revision, Epoch: c.Epoch, Outcome: "taper_updated"}, nil
		}
		at := stamp()
		if !c.Configured {
			c.Configured = true
			c.CreatedAt = at
			c.Taper = roundTaper(channel)
			c.Epoch = 1
		}
		c.Revision++
		c.ActorID = scope.PrincipalID
		c.UpdatedAt = at
		if input.Action == "grant" {
			// Closing an unconfigured pair can precede its first grant, so this
			// guard must not depend on Configured or the placeholder grant revision.
			unbound, err := roundUnboundOccupied(ctx, tx, c)
			if err != nil {
				return RoundControlReceipt{}, err
			}
			if unbound {
				return RoundControlReceipt{}, roundDenied("review_round_inflight", "Finish or settle review work accepted without a round grant before granting additional rounds.")
			}
			if !c.cumulative {
				c.Dry, err = cumulativeLegacyDry(ctx, tx, c)
				if err != nil {
					return RoundControlReceipt{}, err
				}
			}
			c.cumulative = true
			// "More" means beyond every round already taken: completed ones and
			// work still queued, running or awaiting adjudication. A round that
			// is decided and only awaiting fixes is already in Used.
			held, err = roundOccupied(ctx, tx, c, "")
			if err != nil {
				return RoundControlReceipt{}, err
			}
			if c.Used+held > roundSafeInteger-*input.Maximum {
				return RoundControlReceipt{}, roundDenied("review_round_capacity", "The cumulative review limit cannot advance safely.")
			}
			// A minimum of zero requires nothing more, so pending work that
			// later fails or is withdrawn never forces a replacement review.
			c.Minimum, c.Maximum = c.Used, c.Used+held+*input.Maximum
			if *input.Minimum > 0 {
				c.Minimum = c.Used + held + *input.Minimum
			}
			c.MaximumUnbounded = false
			c.Closed = false
			c.grantRevision = c.Revision
			c.cumulative = true
			// An explicit additional grant reopens discovery without erasing its
			// earned streak or raising the requested minimum. The immutable grant's
			// Used boundary distinguishes reopening from a newly earned completion.
			c.Tapered = false
		} else if input.Action == "taper" {
			if !c.cumulative {
				c.Dry, err = cumulativeLegacyDry(ctx, tx, c)
				if err != nil {
					return RoundControlReceipt{}, err
				}
			}
			var original string
			if err = tx.QueryRowContext(ctx, `SELECT body_json FROM review_round_changes WHERE project_id=? AND pull_number=? AND channel=? AND revision=? AND epoch=?`, c.ProjectID, c.PullNumber, c.Channel, c.grantRevision, c.Epoch).Scan(&original); err != nil {
				return RoundControlReceipt{}, err
			}
			bound, _, err := decodeRoundHistory(original)
			if err != nil {
				return RoundControlReceipt{}, err
			}
			c.Taper = *input.Taper
			c.cumulative, c.taperSet = true, true
			c.Tapered = effectiveRoundTapered(c) && roundTaperBoundary(bound, c.Used)
		} else {
			if c.grantRevision == 0 {
				c.grantRevision = c.Revision
				c.Minimum, c.Maximum = 0, 1
			}
			c.Closed = true
		}
		if !validRoundControl(c.RoundControl) {
			return RoundControlReceipt{}, roundUnavailable()
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO review_round_changes(project_id,pull_number,channel,revision,epoch,action,body_json,worker_id) VALUES(?,?,?,?,?,?,?,?)`, c.ProjectID, c.PullNumber, c.Channel, c.Revision, c.Epoch, input.Action, encodeRoundHistory(c.RoundControl, c.cumulative), scope.WorkerID); err != nil {
			return RoundControlReceipt{}, err
		}
		if err = storeRoundRecord(ctx, tx, c); err != nil {
			return RoundControlReceipt{}, err
		}

		if err = core.AppendEvent(ctx, tx, scope, "reviews.rounds_configured", target, c.Revision, map[string]any{"pull_number": pull, "channel": channel, "revision": c.Revision}); err != nil {
			return RoundControlReceipt{}, err
		}
		if input.Action == "grant" {
			return grantedRoundReceipt(c.RoundControl, held, *input.Minimum, *input.Maximum), nil
		}
		outcome := ""
		if input.Action == "close" {
			cancelled, err = e.cancelClosedRoundQueue(ctx, tx, scope, pull, channel)
			if err != nil {
				return RoundControlReceipt{}, err
			}
			outcome = "closed"
		} else {
			outcome = "taper_updated"
		}
		return RoundControlReceipt{PullNumber: pull, Channel: channel, Revision: c.Revision, Epoch: c.Epoch, Outcome: outcome}, nil
	}()
	return receipt, cancelled, err
}

// Closing a round and withdrawing its undispatched requests share one writer
// transaction. Requests with a current attempt retain their existing guards.
func (e *Engine) cancelClosedRoundQueue(ctx context.Context, tx *sql.Tx, scope core.Scope, pull int64, channel string) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id FROM review_operations
		WHERE project_id=? AND pull_number=? AND channel=? AND state='queued' AND attempt_id=''
		ORDER BY created_at,id`, scope.ProjectID, pull, channel)
	if err != nil {
		return nil, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	for _, id := range ids {
		o, err := readOperationBase(ctx, tx, scope.ProjectID, id)
		if err != nil {
			return nil, err
		}
		if _, err := e.applyQueuedOperationControl(ctx, tx, scope, o, "cancel", "review_round_closed"); err != nil {
			return nil, err
		}
	}
	return ids, nil
}

func checkRoundOpen(c RoundControl) error {
	if c.Closed {
		return roundDenied("review_round_closed", "This PR review channel is explicitly closed.")
	}
	if roundDone(c) {
		return roundDenied("review_round_complete", "This PR review channel has completed its additional rounds.")
	}
	if c.Used >= roundSafeInteger || c.Dry >= roundSafeInteger {
		return roundDenied("review_round_capacity", "The retained round counters cannot advance safely.")
	}
	return nil
}

// Subtraction keeps in-flight accounting within the interoperable integer bound.
func roundHasCapacity(c RoundControl, occupied int64) bool {
	return occupied >= 0 && c.Used >= 0 && c.Used < roundSafeInteger && occupied < roundSafeInteger-c.Used && (c.MaximumUnbounded || occupied < c.Maximum-c.Used)
}

// A new grant cannot retroactively authorize or credit unbound work. Use scoped
// indexes to find unfinished work, not a scan of finalized capture history.
func roundUnboundOccupied(ctx context.Context, tx *sql.Tx, c roundRecord) (bool, error) {
	var pending bool
	if err := tx.QueryRowContext(ctx, roundUnboundExecutionSQL, c.ProjectID, c.PullNumber, c.Channel).Scan(&pending); err != nil || pending {
		return pending, err
	}
	if c.Channel == "cli" {
		err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM review_operations o
JOIN review_execution_evidence e ON e.attempt_id=o.attempt_id AND e.operation_id=o.id AND e.project_id=o.project_id
LEFT JOIN review_adjudication_state s ON s.evidence_id=e.id AND s.project_id=e.project_id
WHERE o.project_id=? AND o.pull_number=? AND o.channel='cli' AND o.state='failed' AND o.reason=?
AND COALESCE(json_extract(s.body_json,'$.finalized'),0)=0
AND NOT EXISTS(SELECT 1 FROM review_round_operation_bindings b WHERE b.operation_id=o.id))`,
			c.ProjectID, c.PullNumber, CLIUsablePartialReason).Scan(&pending)
		if err != nil || pending {
			return pending, err
		}
	}
	var operation, state string
	err := tx.QueryRowContext(ctx, roundUnboundCaptureSQL, c.ProjectID, c.PullNumber, c.Channel).Scan(&operation, &state)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if state == "dirty" {
		return false, roundUnavailable()
	}
	// The derived ledger narrows the candidates; original authority still
	// validates the complete capture and its pending finalization.
	proof, err := deriveComparisonProof(ctx, tx, c.ProjectID, operation)
	if err != nil {
		return false, err
	}
	if proof.evidence == "" {
		return false, roundUnavailable()
	}
	evidence, adjudication, err := loadReviewAdjudication(ctx, tx, c.ProjectID, proof.evidence)
	if err != nil {
		return false, err
	}
	if adjudication.Finalized || !evidence.Capture.Review.Complete || evidence.Capture.Review.Outcome != "completed" {
		return false, roundUnavailable()
	}
	return true, nil
}

func roundOccupied(ctx context.Context, tx *sql.Tx, c roundRecord, excluding string) (int64, error) {
	execution, adjudication, err := roundOccupancyStages(ctx, tx, c, excluding)
	return execution + adjudication, err
}

func roundOccupancyStages(ctx context.Context, tx *sql.Tx, c roundRecord, excluding string) (execution, adjudication int64, err error) {
	return readRoundOccupancyStages(ctx, tx, c, excluding, false)
}

func readRoundOccupancyStages(ctx context.Context, tx *sql.Tx, c roundRecord, excluding string, excludeUndispatched bool) (execution, adjudication int64, err error) {
	err = tx.QueryRowContext(ctx, `SELECT count(*) FROM review_round_operation_bindings b JOIN review_operations o ON o.id=b.operation_id WHERE b.project_id=? AND b.pull_number=? AND b.channel=? AND b.epoch=? AND b.operation_id<>?
		AND (?=0 OR o.state<>'queued' OR o.attempt_id<>'') AND o.state IN `+roundPendingStates, c.ProjectID, c.PullNumber, c.Channel, c.Epoch, excluding, excludeUndispatched).Scan(&execution)
	if err != nil {
		return 0, 0, err
	}
	// Complete captures retain their slot until finalization for both legacy
	// and cumulative grants; this does not change historical completion credit.
	adjudication, err = roundUnfinalizedOccupancy(ctx, tx, c, excluding)
	if err != nil {
		return 0, 0, err
	}
	return execution, adjudication, nil
}

// bindRoundControl runs after inserting the new queued operation, inside its
// acceptance transaction. Unconfigured channels retain their existing policy.
func bindRoundControl(ctx context.Context, tx *sql.Tx, operation Operation) error {
	c, err := readRoundRecord(ctx, tx, operation.ProjectID, operation.PullNumber, operation.Channel)
	if err != nil {
		return err
	}
	if !c.Configured {
		return nil
	}
	if err = checkRoundOpen(c.RoundControl); err != nil {
		return err
	}
	actual, err := readOperation(ctx, tx, operation.ProjectID, operation.ID)
	if err != nil {
		return err
	}
	if actual.PullNumber != operation.PullNumber || actual.Channel != operation.Channel || actual.State != "queued" {
		return roundUnavailable()
	}
	var epoch, grant int64
	err = tx.QueryRowContext(ctx, `SELECT epoch,grant_revision FROM review_round_operation_bindings WHERE operation_id=?`, operation.ID).Scan(&epoch, &grant)
	if err == nil {
		if epoch != c.Epoch || !c.cumulative && grant != c.grantRevision {
			return roundDenied("review_round_changed", "The request belongs to a different round grant.")
		}
		if c.cumulative {
			if grant > c.grantRevision {
				return roundUnavailable()
			}
			if _, err := readRoundGrant(ctx, tx, c.ProjectID, c.PullNumber, c.Channel, grant, epoch); err != nil {
				return err
			}
		}
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	occupied, err := roundOccupied(ctx, tx, c, operation.ID)
	if err != nil {
		return err
	}
	if !roundHasCapacity(c.RoundControl, occupied) {
		return roundDenied("review_round_capacity", "Existing requests occupy the remaining round allowance.")
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO review_round_operation_bindings(operation_id,project_id,pull_number,channel,epoch,grant_revision) VALUES(?,?,?,?,?,?)`, operation.ID, operation.ProjectID, operation.PullNumber, operation.Channel, c.Epoch, c.grantRevision)
	return err
}

// admitRoundControl rechecks a bound request immediately before preparation or
// provider dispatch. true means explicit configured discovery is still needed.
func admitRoundControl(ctx context.Context, tx *sql.Tx, operation Operation) (bool, error) {
	c, err := readRoundRecord(ctx, tx, operation.ProjectID, operation.PullNumber, operation.Channel)
	if err != nil {
		return false, err
	}
	var project, channel string
	var pull, epoch, grant int64
	err = tx.QueryRowContext(ctx, `SELECT project_id,pull_number,channel,epoch,grant_revision FROM review_round_operation_bindings WHERE operation_id=?`, operation.ID).Scan(&project, &pull, &channel, &epoch, &grant)
	if errors.Is(err, sql.ErrNoRows) {
		if !c.Configured {
			return false, nil
		}
		return false, roundDenied("review_round_changed", "The request is not bound to the current round grant.")
	}
	if err != nil {
		return false, err
	}
	if !c.Configured || project != operation.ProjectID || pull != operation.PullNumber || channel != operation.Channel {
		return false, roundUnavailable()
	}
	if epoch != c.Epoch || !c.cumulative && grant != c.grantRevision {
		return false, roundDenied("review_round_changed", "The request belongs to a different round grant.")
	}
	if c.cumulative {
		if grant > c.grantRevision {
			return false, roundUnavailable()
		}
		if _, err := readRoundGrant(ctx, tx, c.ProjectID, c.PullNumber, c.Channel, grant, epoch); err != nil {
			return false, err
		}
	}
	if err = checkRoundOpen(c.RoundControl); err != nil {
		return false, err
	}
	occupied, err := roundOccupied(ctx, tx, c, operation.ID)
	if err != nil {
		return false, err
	}
	if !roundHasCapacity(c.RoundControl, occupied) {
		return false, roundDenied("review_round_capacity", "Existing requests occupy the remaining round allowance.")
	}
	return true, nil
}

func readRoundGrant(ctx context.Context, q EvidenceQuery, project string, pull int64, channel string, revision, epoch int64) (RoundControl, error) {
	var action, body string
	if err := q.QueryRowContext(ctx, `SELECT action,body_json FROM review_round_changes WHERE project_id=? AND pull_number=? AND channel=? AND revision=? AND epoch=?`, project, pull, channel, revision, epoch).Scan(&action, &body); err != nil {
		return RoundControl{}, err
	}
	c, cumulative, err := decodeRoundHistory(body)
	if err != nil || c.ProjectID != project || c.PullNumber != pull || c.Channel != channel || c.Revision != revision || c.Epoch != epoch || action != "grant" || c.Closed || cumulative && roundDone(c) || !cumulative && (hasRoundOrigin(c) && roundDone(c) || c.Used != 0 || c.Dry != c.InitialDry || c.Tapered != (c.InitiallyTapered && c.Minimum == 0)) {
		return RoundControl{}, roundUnavailable()
	}
	return c, nil
}

// completeRoundControl credits only a bound native completed capture with
// finalized frozen source counts. Pending accepted fixes do not erase a round.
// The caller already owns the evidence mutation; it must roll back on error.
func completeRoundControl(ctx context.Context, tx *sql.Tx, project, operationID string) error {
	var pull, epoch, grant int64
	var channel string
	err := tx.QueryRowContext(ctx, `SELECT pull_number,channel,epoch,grant_revision FROM review_round_operation_bindings WHERE operation_id=? AND project_id=?`, operationID, project).Scan(&pull, &channel, &epoch, &grant)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	operation, err := readOperation(ctx, tx, project, operationID)
	if err != nil {
		return err
	}
	if operation.PullNumber != pull || operation.Channel != channel {
		return roundUnavailable()
	}
	evidenceID, accepted, err := roundCompletionAuthority(ctx, tx, project, operationID, true)
	if err != nil || evidenceID == "" {
		return err
	}
	var oldEvidence string
	var oldEpoch, oldAccepted int64
	err = tx.QueryRowContext(ctx, `SELECT evidence_id,epoch,accepted FROM review_round_completions WHERE operation_id=?`, operationID).Scan(&oldEvidence, &oldEpoch, &oldAccepted)
	if err == nil {
		if oldEvidence != evidenceID || oldEpoch != epoch || oldAccepted != accepted {
			return roundUnavailable()
		}
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	original, err := readRoundGrant(ctx, tx, project, pull, channel, grant, epoch)
	if err != nil {
		return err
	}
	used, err := roundCompletionCount(ctx, tx, project, pull, channel, epoch)
	if err != nil {
		return err
	}
	c, err := readRoundRecord(ctx, tx, project, pull, channel)
	if err != nil {
		return err
	}
	if operation.Reason == hostedRecoveredReason && !roundCreditable(c, original, epoch, grant, used) {
		// A recovered Hosted review is read and adjudicated even when the
		// PR's rounds no longer have room for it; it earns no round credit.
		return nil
	}
	if !c.Configured || c.Epoch < epoch || c.Epoch == epoch && grant > c.grantRevision {
		return roundUnavailable()
	}
	if original.Used > used {
		return roundUnavailable()
	}
	if used >= roundSafeInteger || (!c.cumulative || c.Epoch > epoch) && !original.MaximumUnbounded && used >= original.Maximum {
		return roundUnavailable()
	}
	at := stamp()
	if _, err = tx.ExecContext(ctx, `INSERT INTO review_round_completions(operation_id,evidence_id,project_id,pull_number,channel,epoch,ordinal,accepted,completed_at) VALUES(?,?,?,?,?,?,?,?,?)`, operationID, evidenceID, project, pull, channel, epoch, used+1, accepted, at); err != nil {
		return err
	}

	if c.Epoch > epoch {
		return nil
	}
	if !c.cumulative && c.grantRevision != grant || c.Used != used || (!c.MaximumUnbounded && c.Used >= c.Maximum) || c.Used >= roundSafeInteger {
		return roundUnavailable()
	}
	return writeRoundCompletionProgress(ctx, tx, &c, accepted, at)
}

const hostedRecoveredReason = "hosted_retained_evidence_recovered"

// roundCreditable mirrors the credit checks below without failing.
func roundCreditable(c roundRecord, original RoundControl, epoch, grant, used int64) bool {
	if !c.Configured || c.Closed || c.Epoch < epoch || c.Epoch == epoch && grant > c.grantRevision || original.Used > used {
		return false
	}
	if used >= roundSafeInteger || (!c.cumulative || c.Epoch > epoch) && !original.MaximumUnbounded && used >= original.Maximum {
		return false
	}
	if c.Epoch > epoch {
		return true
	}
	return !(!c.cumulative && c.grantRevision != grant || c.Used != used || (!c.MaximumUnbounded && c.Used >= c.Maximum) || c.Used >= roundSafeInteger)
}

func advanceRoundCounters(c *roundRecord, accepted int64) error {
	done := roundDone(c.RoundControl)
	c.Used++
	if c.cumulative || !done {
		if accepted == 0 {
			if c.Dry >= roundSafeInteger {
				return roundUnavailable()
			}
			c.Dry++
		} else {
			c.Dry = 0
		}
		if c.cumulative {
			c.Tapered = effectiveRoundTapered(*c)
		} else if c.Used >= c.Minimum && (c.InitiallyTapered || c.Dry >= c.Taper) {
			c.Tapered = true
		}
	}
	return nil
}

func writeRoundCompletionProgress(ctx context.Context, tx *sql.Tx, c *roundRecord, accepted int64, at string) error {
	if err := advanceRoundCounters(c, accepted); err != nil {
		return err
	}
	c.UpdatedAt = at
	if !validRoundControl(c.RoundControl) {
		return roundUnavailable()
	}
	_, err := tx.ExecContext(ctx, `UPDATE review_round_controls SET used=?,dry=?,tapered=?,updated_at=? WHERE project_id=? AND pull_number=? AND channel=? AND epoch=?`, c.Used, c.Dry, c.Tapered, at, c.ProjectID, c.PullNumber, c.Channel, c.Epoch)
	return err
}

func storeRoundRecord(ctx context.Context, tx enrollmentExecer, c roundRecord) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO review_round_controls(`+roundColumns+`) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(project_id,pull_number,channel) DO UPDATE SET revision=excluded.revision,epoch=excluded.epoch,grant_revision=excluded.grant_revision,closed=excluded.closed,minimum=excluded.minimum,maximum=excluded.maximum,taper=excluded.taper,used=excluded.used,dry=excluded.dry,tapered=excluded.tapered,actor_id=excluded.actor_id,updated_at=excluded.updated_at,initial_dry=excluded.initial_dry,initially_tapered=excluded.initially_tapered,origin_source=excluded.origin_source,origin_key=excluded.origin_key,origin_sha256=excluded.origin_sha256,maximum_unbounded=excluded.maximum_unbounded`, c.ProjectID, c.PullNumber, c.Channel, c.Revision, c.Epoch, c.grantRevision, c.Closed, c.Minimum, c.Maximum, c.Taper, c.Used, c.Dry, c.Tapered, c.ActorID, c.CreatedAt, c.UpdatedAt, c.InitialDry, c.InitiallyTapered, c.OriginSource, c.OriginKey, c.OriginSHA256, c.MaximumUnbounded)
	return err
}

// Scan without database/sql conversions so malformed retained values can be
// distinguished from an actual query or transaction failure.
func scanRoundValues(row *sql.Row, destinations ...any) error {
	values := make([]any, len(destinations))
	pointers := make([]any, len(values))
	for i := range values {
		pointers[i] = &values[i]
	}
	if err := row.Scan(pointers...); err != nil {
		return err
	}
	for i, destination := range destinations {
		valid := false
		switch out := destination.(type) {
		case *string:
			*out, valid = values[i].(string)
		case *int64:
			*out, valid = values[i].(int64)
		case *bool:
			v, ok := values[i].(int64)
			valid = ok && (v == 0 || v == 1)
			*out = v == 1
		}
		if !valid {
			return &automaticProjectStateError{roundUnavailable()}
		}
	}
	return nil
}
