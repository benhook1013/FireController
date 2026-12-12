package reviews

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/FireController-FireDevOps/FireController/internal/strictjson"
)

// PullDiff is one atomic observed diff size. A nil pointer means unknown.
type PullDiff struct {
	Files     int64 `json:"files"`
	Additions int64 `json:"additions"`
	Deletions int64 `json:"deletions"`
}

func (d *PullDiff) UnmarshalJSON(raw []byte) error {
	type wire PullDiff
	var fields map[string]json.RawMessage
	var value wire
	if json.Unmarshal(raw, &fields) != nil || len(fields) != 3 || fields["files"] == nil || fields["additions"] == nil || fields["deletions"] == nil {
		return errors.New("incomplete diff")
	}
	for _, name := range []string{"files", "additions", "deletions"} {
		if string(fields[name]) == "null" {
			return errors.New("null diff count")
		}
	}
	if err := strictjson.Decode(raw, &value); err != nil {
		return err
	}
	*d = PullDiff(value)
	return nil
}

// PullDisplayMetadata contains provider display facts, never review authority.
type PullBranches struct {
	HeadRepositoryID int64  `json:"head_repository_id"`
	HeadRef          string `json:"head_ref"`
	DeliveryRef      string `json:"delivery_ref"`
}

type PullDisplayMetadata struct {
	Diff             *PullDiff      `json:"diff,omitempty"`
	IsDraft          *bool          `json:"is_draft,omitempty"`
	MergedAt         string         `json:"merged_at,omitempty"`
	ClosedAt         string         `json:"closed_at,omitempty"`
	MergeStateStatus string         `json:"merge_state_status,omitempty"`
	AutoMerge        *PullAutoMerge `json:"auto_merge,omitempty"`
	Branches         *PullBranches  `json:"branches,omitempty"`
}

// PullAutoMerge is GitHub's pending auto-merge request on an open PR, as last
// observed by a provider status read. It is display-only, never merge authority.
type PullAutoMerge struct {
	Method    string `json:"method"`
	EnabledBy string `json:"enabled_by"`
	EnabledAt string `json:"enabled_at,omitempty"`
}

func (a *PullAutoMerge) valid(state string) bool {
	if a == nil {
		return true
	}
	if state != "open" || !oneOf(a.Method, "merge", "squash", "rebase") || !validText(a.EnabledBy, 64, true) {
		return false
	}
	if a.EnabledAt != "" {
		if _, err := time.Parse(time.RFC3339, a.EnabledAt); err != nil || len(a.EnabledAt) > 64 {
			return false
		}
	}
	return true
}

func (m PullDisplayMetadata) Validate(state string) error {
	if b := m.Branches; b != nil && (b.HeadRepositoryID < 1 || !validText(b.HeadRef, 255, true) || !validText(b.DeliveryRef, 255, true) || len(mustJSON(m)) > 512) {
		return validationError("Pull branch identities are invalid or exceed their retained size.")
	}
	if !oneOf(m.MergeStateStatus, "", "BEHIND", "BLOCKED", "CLEAN", "DIRTY", "DRAFT", "HAS_HOOKS", "UNKNOWN", "UNSTABLE") {
		return validationError("Merge state is unsupported.")
	}
	if !m.AutoMerge.valid(state) {
		return validationError("Auto-merge belongs only to an open pull request and needs a supported method and login.")
	}
	if m.Diff != nil {
		for _, n := range []int64{m.Diff.Files, m.Diff.Additions, m.Diff.Deletions} {
			if n < 0 || n > 2147483647 {
				return validationError("Diff counts must be nonnegative 32-bit integers.")
			}
		}
	}
	if m.MergedAt != "" {
		if state != "merged" {
			return validationError("merged_at belongs only to a merged pull request.")
		}
		if len(m.MergedAt) > 64 {
			return validationError("merged_at must be an RFC3339 instant.")
		}
		if _, err := time.Parse(time.RFC3339Nano, m.MergedAt); err != nil {
			return validationError("merged_at must be an RFC3339 instant.")
		}
	}
	if m.ClosedAt != "" {
		if state != "closed" {
			return validationError("closed_at belongs only to a pull request closed without merging.")
		}
		if len(m.ClosedAt) > 64 {
			return validationError("closed_at must be an RFC3339 instant.")
		}
		if _, err := time.Parse(time.RFC3339Nano, m.ClosedAt); err != nil {
			return validationError("closed_at must be an RFC3339 instant.")
		}
	}
	return nil
}

// FinishedAt is when a merged or closed PR left the active queue, if known.
func (m PullDisplayMetadata) FinishedAt() string {
	if m.MergedAt != "" {
		return m.MergedAt
	}
	return m.ClosedAt
}
func pullMetadata(p PullInput) PullDisplayMetadata {
	return PullDisplayMetadata{Diff: p.Diff, IsDraft: p.IsDraft, MergedAt: p.MergedAt, ClosedAt: p.ClosedAt, MergeStateStatus: p.MergeStateStatus, Branches: p.Branches}
}

// ReadPullMetadata rejects malformed, oversized or noncanonical retained metadata.
func ReadPullMetadata(raw, state string) (PullDisplayMetadata, error) {
	var m PullDisplayMetadata
	if len(raw) > 512 || strictjson.Decode([]byte(raw), &m) != nil || m.Validate(state) != nil || mustJSON(m) != raw {
		return m, historyInconsistent()
	}
	return m, nil
}
func inheritedPullMetadata(body []any, p PullInput) (string, error) {
	m := PullDisplayMetadata{}
	if len(body) > 12 && body[2] == p.HeadSHA {
		var err error
		raw, rawOK := body[12].(string)
		state, stateOK := body[1].(string)
		if !rawOK || !stateOK {
			return "", historyInconsistent()
		}
		m, err = ReadPullMetadata(raw, state)
		if err != nil {
			return "", err
		}
	}
	if p.Diff != nil {
		m.Diff = p.Diff
	}
	if len(body) < 5 || body[2] != p.HeadSHA || body[3] != p.BaseRef || body[4] != p.BaseSHA {
		m.MergeStateStatus = ""
	}
	if p.MergeStateStatus != "" && (p.MergeStateStatus != "UNKNOWN" || m.MergeStateStatus != "") {
		m.MergeStateStatus = p.MergeStateStatus
	}
	if p.autoMergeObserved {
		// REST reads carry no enabled time; keep the one an earlier GraphQL
		// read saw for the same request.
		if next := p.autoMerge; next != nil && next.EnabledAt == "" && m.AutoMerge != nil && m.AutoMerge.Method == next.Method && m.AutoMerge.EnabledBy == next.EnabledBy {
			kept := *next
			kept.EnabledAt = m.AutoMerge.EnabledAt
			m.AutoMerge = &kept
		} else {
			m.AutoMerge = next
		}
	}
	if p.State != "open" {
		m.AutoMerge = nil
	}
	if p.IsDraft != nil {
		m.IsDraft = p.IsDraft
	}
	if p.MergedAt != "" {
		m.MergedAt = p.MergedAt
	}
	if p.State != "merged" {
		m.MergedAt = ""
	}
	if p.ClosedAt != "" {
		m.ClosedAt = p.ClosedAt
	}
	if p.State != "closed" {
		m.ClosedAt = ""
	}
	if p.Branches != nil {
		m.Branches = p.Branches
	}
	if len(mustJSON(m)) > 512 {
		m.Branches = nil
	}
	if err := m.Validate(p.State); err != nil {
		return "", err
	}
	return mustJSON(m), nil
}

// ValidatePullMetadataHistory includes invisible historical versions, not just the current queue.
func ValidatePullMetadataHistory(ctx context.Context, q HistoryQuery) error {
	rows, err := q.QueryContext(ctx, `SELECT state,CASE WHEN length(CAST(metadata_json AS BLOB))<=512 THEN metadata_json ELSE NULL END FROM review_pull_versions`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var state, raw string
		if rows.Scan(&state, &raw) != nil {
			return historyInconsistent()
		}
		if _, err := ReadPullMetadata(raw, state); err != nil {
			return err
		}
	}
	return rows.Err()
}
