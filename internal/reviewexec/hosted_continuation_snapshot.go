package reviewexec

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"github.com/benhook1013/FireController/internal/core"
	"github.com/benhook1013/FireController/internal/strictjson"
	"time"
)

// Releases before December 2026 could qualify one fresh automatic child.
// No new receipts are minted; retained ones still run, or are invalidated,
// under these rules. Children never mint a new root.
const hostedContinuationDelay = 2 * time.Minute

type hostedContinuation struct {
	Root, Project, Operation, Capture, AnchorJSON, Due, Selection, Child string
	Revision, Scheduling, Configuration, Policy, Event                   int64
	Anchor                                                               Anchor
}

const continuationColumns = `root_attempt,project_id,root_operation,release_revision,capture_sha256,anchor_json,scheduling_revision,configuration_revision,policy_revision,accepted_sequence,not_before,coalesce(child_selection,''),coalesce(child_operation,'')`

func hostedContinuationSchema(ctx context.Context, s *core.Store) error {
	return s.EnsureSchema(ctx, "review_hosted_continuations", HostedContinuationSchemaStatements())
}

func HostedContinuationSchemaStatements() []string {
	return []string{`CREATE TABLE review_hosted_continuations(root_attempt TEXT PRIMARY KEY REFERENCES review_execution_attempts(id),project_id TEXT NOT NULL REFERENCES projects(id),root_operation TEXT NOT NULL UNIQUE REFERENCES review_operations(id),release_revision INTEGER NOT NULL CHECK(release_revision>2),capture_sha256 TEXT NOT NULL,anchor_json TEXT NOT NULL,scheduling_revision INTEGER NOT NULL CHECK(scheduling_revision>0),configuration_revision INTEGER NOT NULL CHECK(configuration_revision>0),policy_revision INTEGER NOT NULL CHECK(policy_revision>0),accepted_sequence INTEGER NOT NULL CHECK(accepted_sequence>0),not_before TEXT NOT NULL,child_selection TEXT UNIQUE REFERENCES review_selections(id),child_operation TEXT UNIQUE REFERENCES review_operations(id),CHECK(child_operation IS NULL OR child_selection IS NOT NULL))`}
}
func scanContinuation(row interface{ Scan(...any) error }) (*hostedContinuation, error) {
	c := new(hostedContinuation)
	var revision, scheduling, configuration, policy, event any
	err := row.Scan(&c.Root, &c.Project, &c.Operation, &revision, &c.Capture, &c.AnchorJSON, &scheduling, &configuration, &policy, &event, &c.Due, &c.Selection, &c.Child)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	// Preserve the SQLite storage type without converting malformed retained
	// numbers through Scan. Actual read errors still take the path above.
	for field, raw := range []struct {
		value *int64
		raw   any
	}{{&c.Revision, revision}, {&c.Scheduling, scheduling}, {&c.Configuration, configuration}, {&c.Policy, policy}, {&c.Event, event}} {
		n, ok := raw.raw.(int64)
		if !ok || n < 1 || field == 0 && n <= 2 {
			return nil, waitUnavailable()
		}
		*raw.value = n
	}
	if !hash.MatchString(c.Capture) || json.Unmarshal([]byte(c.AnchorJSON), &c.Anchor) != nil || !validEvidenceAnchor(c.Anchor) || encoded(c.Anchor) != c.AnchorJSON {
		return nil, waitUnavailable()
	}
	if _, ok := attemptRecordedTime(c.Due); !ok {
		return nil, waitUnavailable()
	}
	return c, nil
}
func continuationBasis(c *hostedContinuation) string {
	s := sha256.Sum256([]byte("hosted-continuation-v1:" + c.Root))
	return hex.EncodeToString(s[:])
}

// ValidateHostedContinuationsSnapshot validates provenance and links without
// requiring live authorization (revocation is a legitimate retained state).
func ValidateHostedContinuationsSnapshot(ctx context.Context, tx *sql.Tx) error {
	rows, err := tx.QueryContext(ctx, `SELECT `+continuationColumns+` FROM review_hosted_continuations`)
	if err != nil {
		return err
	}
	var all []*hostedContinuation
	for rows.Next() {
		c, err := scanContinuation(rows)
		if err != nil {
			rows.Close()
			return err
		}
		all = append(all, c)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for _, c := range all {
		a, err := readAttempt(ctx, tx, c.Project, c.Root)
		if err != nil {
			return err
		}
		o, err := readOperationBase(ctx, tx, c.Project, c.Operation)
		if err != nil {
			return err
		}
		if a.OperationID != o.ID || a.Anchor == nil || encoded(*a.Anchor) != c.AnchorJSON || o.Channel != "hosted" || a.Revision < c.Revision || o.ConfigurationRevision != c.Configuration || o.PolicyRevision != c.Policy {
			return waitUnavailable()
		}
		var capture string
		if err := tx.QueryRowContext(ctx, `SELECT capture_sha256 FROM review_hosted_observations WHERE attempt_id=? ORDER BY position DESC LIMIT 1`, c.Root).Scan(&capture); err != nil {
			return waitDependencyError(err)
		}
		if capture != c.Capture {
			return waitUnavailable()
		}
		if err := validateContinuationAudit(ctx, tx, c); err != nil {
			return err
		}
		var state, reason, external, releasedAt string
		var n int
		if err = tx.QueryRowContext(ctx, `SELECT state,reason,external_id,created_at FROM review_execution_transitions WHERE attempt_id=? AND revision=?`, c.Root, c.Revision).Scan(&state, &reason, &external, &releasedAt); err != nil {
			return waitDependencyError(err)
		}
		if state != "failed" || reason != HostedFinishedIncompleteReason || external != a.ExternalID {
			return waitUnavailable()
		}
		if err = validateHostedContinuationTrigger(ctx, tx, a, o, c.Revision, releasedAt); err != nil {
			var failure *core.Error
			if errors.As(err, &failure) && failure.Code == "review_settlement_unavailable" {
				return waitUnavailable()
			}
			return err
		}
		if err = tx.QueryRowContext(ctx, `SELECT count(*) FROM review_hosted_continuations WHERE child_operation=?`, c.Operation).Scan(&n); err != nil {
			return err
		}
		if n != 0 {
			return waitUnavailable()
		}
		if c.Selection != "" {
			r, err := readRun(ctx, tx, c.Project, c.Selection)
			if err != nil {
				return err
			}
			if r.Channel != "hosted" || r.ExpectedPullNumber != c.Anchor.PullNumber || r.ConfigurationRevision != c.Configuration || r.PolicyRevision != c.Policy || r.OperationID != c.Child {
				return waitUnavailable()
			}
			var basis string
			var scheduling int64
			if err = tx.QueryRowContext(ctx, `SELECT basis_sha256,scheduling_revision FROM review_automatic_selections WHERE project_id=? AND selection_id=?`, c.Project, c.Selection).Scan(&basis, &scheduling); err != nil {
				return err
			}
			if basis != continuationBasis(c) || scheduling < c.Scheduling {
				return waitUnavailable()
			}
			if scheduling > c.Scheduling {
				same, err := retainedHostedBasisContainsRelease(ctx, tx, c.Project, scheduling, c.Scheduling)
				if err != nil {
					return err
				}
				if !same {
					return waitUnavailable()
				}
			}
		} else if c.Child != "" {
			return waitUnavailable()
		}
		if c.Child != "" {
			child, err := readOperationBase(ctx, tx, c.Project, c.Child)
			if err != nil {
				return err
			}
			if child.Channel != "hosted" || child.PullNumber != c.Anchor.PullNumber || child.HeadSHA != c.Anchor.CandidateSHA {
				return waitUnavailable()
			}
		}
	}
	return nil
}

// Read the selected child's historical scheduling audit rather than comparing
// with current settings, which may legitimately have withdrawn Hosted since.
func retainedHostedBasisContainsRelease(ctx context.Context, tx *sql.Tx, project string, child, release int64) (bool, error) {
	rows, err := tx.QueryContext(ctx, `SELECT CASE WHEN typeof(payload_json)='text' AND length(CAST(payload_json AS BLOB))<=4096 THEN payload_json END
		FROM events WHERE project_id=? AND event_type='review.scheduling_updated' AND resource_id=? AND revision=? LIMIT 2`, project, project, child)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	var count int
	var continuous bool
	for rows.Next() {
		count++
		var payload sql.NullString
		if err := rows.Scan(&payload); err != nil {
			return false, err
		}
		var event struct {
			Hosted      *bool  `json:"automatic_hosted"`
			CLI         *bool  `json:"automatic_cli"`
			HostedBasis *int64 `json:"hosted_basis_revision"`
			CLIBasis    *int64 `json:"cli_basis_revision"`
		}
		if payload.Valid && strictjson.Decode([]byte(payload.String), &event) == nil && event.Hosted != nil && *event.Hosted &&
			event.HostedBasis != nil && event.CLIBasis != nil && *event.HostedBasis > 0 && *event.HostedBasis <= release && *event.CLIBasis > 0 && *event.CLIBasis <= child {
			continuous = true
		}
	}
	return count == 1 && continuous, rows.Err()
}

func validateContinuationAudit(ctx context.Context, q EvidenceQuery, c *hostedContinuation) error {
	var body string
	var n int
	if err := q.QueryRowContext(ctx, `SELECT count(*),coalesce(max(payload_json),'') FROM events WHERE project_id=? AND resource_id=? AND revision=? AND event_type='review.hosted_continuation_qualified'`, c.Project, c.Root, c.Revision).Scan(&n, &body); err != nil {
		return err
	}
	if n != 1 || body != encoded(continuationProvenance(c)) {
		return waitUnavailable()
	}

	if err := q.QueryRowContext(ctx, `SELECT count(*),coalesce(max(payload_json),'') FROM events WHERE project_id=? AND resource_id=? AND revision=? AND event_type='review.hosted_incomplete_released'`, c.Project, c.Root, c.Revision).Scan(&n, &body); err != nil {
		return err
	}
	var release struct {
		OperationID string `json:"operation_id"`
		CaptureSHA  string `json:"capture_sha256"`
		ReleasedAt  string `json:"released_at"`
	}
	if n != 1 || json.Unmarshal([]byte(body), &release) != nil || release.OperationID != c.Operation || release.CaptureSHA != c.Capture {
		return waitUnavailable()
	}
	released, valid := attemptRecordedTime(release.ReleasedAt)
	if !valid || released.Add(hostedContinuationDelay).Format(time.RFC3339Nano) != c.Due {
		return waitUnavailable()
	}
	if err := q.QueryRowContext(ctx, `SELECT count(*) FROM events WHERE project_id=? AND sequence=? AND resource_id=? AND event_type='review.requested'`, c.Project, c.Event, c.Operation).Scan(&n); err != nil {
		return err
	}
	if n != 1 {
		return waitUnavailable()
	}
	return nil
}

func continuationProvenance(c *hostedContinuation) any {
	anchor := sha256.Sum256([]byte(c.AnchorJSON))
	return struct {
		Operation     string `json:"operation_id"`
		Capture       string `json:"capture_sha256"`
		Anchor        string `json:"anchor_sha256"`
		Scheduling    int64  `json:"scheduling_revision"`
		Configuration int64  `json:"configuration_revision"`
		Policy        int64  `json:"policy_revision"`
		Event         int64  `json:"accepted_sequence"`
		Due           string `json:"not_before"`
	}{c.Operation, c.Capture, hex.EncodeToString(anchor[:]), c.Scheduling, c.Configuration, c.Policy, c.Event, c.Due}
}
func continuationForSelection(ctx context.Context, q EvidenceQuery, project, selection string) (*hostedContinuation, error) {
	return scanContinuation(q.QueryRowContext(ctx, `SELECT `+continuationColumns+` FROM review_hosted_continuations WHERE project_id=? AND child_selection=?`, project, selection))
}
