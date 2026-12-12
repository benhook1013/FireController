package reviews

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"sort"
	"time"

	"github.com/FireController-FireDevOps/FireController/internal/core"
	"github.com/FireController-FireDevOps/FireController/internal/publicsite"
	"github.com/FireController-FireDevOps/FireController/internal/strictjson"
)

// QueueEditRequest changes only selected queue metadata, visibility and order. It is
// not a provider observation and cannot publish runs or attempts.
type QueueEditRequest struct {
	ExpectedRevision *int64           `json:"expected_revision"`
	RepositoryID     int64            `json:"repository_id"`
	Source           string           `json:"source"`
	Queue            []QueuePullInput `json:"queue"`
	Retired          []RetiredPull    `json:"retired"`
	Order            []int64          `json:"order,omitempty"`
}

type QueuePullInput struct {
	Diff         *PullDiff `json:"diff,omitempty"`
	IsDraft      *bool     `json:"is_draft,omitempty"`
	MergedAt     string    `json:"merged_at,omitempty"`
	Number       int64     `json:"number"`
	Title        string    `json:"title"`
	State        string    `json:"state"`
	HeadSHA      string    `json:"head_sha"`
	BaseRef      string    `json:"base_ref"`
	BaseSHA      string    `json:"base_sha"`
	CIState      string    `json:"ci_state"`
	Mergeability string    `json:"mergeability"`
}

func readQueueEditJSON(w http.ResponseWriter, r *http.Request, dst *QueueEditRequest) error {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxObservationBytes))
	if err != nil || strictjson.Decode(raw, dst) != nil {
		return validationError("Use one strict JSON object with declared fields, unique keys and valid Unicode.")
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return validationError("Use one strict JSON object with declared fields, unique keys and valid Unicode.")
	}
	for _, field := range []string{"expected_revision", "repository_id", "source"} {
		if _, ok := fields[field]; !ok || string(fields[field]) == "null" {
			return validationError("Required queue edit fields must be present and non-null.")
		}
	}
	for _, field := range []string{"queue", "retired", "order"} {
		value, ok := fields[field]
		if !ok {
			continue
		}
		if string(value) == "null" {
			return validationError("Queue, retirement and order arrays may be omitted or arrays, but not null.")
		}
		if field != "queue" {
			continue
		}
		var entries []map[string]json.RawMessage
		if err := json.Unmarshal(value, &entries); err != nil {
			return validationError("Queue and retirement arrays may be omitted or arrays, but not null.")
		}
		for _, entry := range entries {
			for _, required := range []string{"number", "title", "state", "ci_state", "mergeability"} {
				value, ok := entry[required]
				if !ok || string(value) == "null" {
					return validationError("Required queue metadata must be present and non-null.")
				}
			}
			for _, optional := range []string{"head_sha", "base_ref", "base_sha", "diff", "is_draft", "merged_at"} {
				if value, ok := entry[optional]; ok && string(value) == "null" {
					return validationError("Optional queue metadata must be omitted or non-null.")
				}
			}
		}
	}
	return nil
}

func validateQueueEdit(req *QueueEditRequest) error {
	return validateQueueEditSelection(req, true)
}

const maxQueueEditBatch = 100

// The public patch route caps each batch. The execution publisher already
// owns the validated configuration and can project a larger saved order.
func validateQueueEditSelection(req *QueueEditRequest, bounded bool) error {
	if req.ExpectedRevision == nil || *req.ExpectedRevision < 0 || req.RepositoryID <= 0 || !validText(req.Source, 128, true) {
		return validationError("Provide an expected revision, repository identity and bounded source label.")
	}
	if req.Queue == nil {
		req.Queue = []QueuePullInput{}
	}
	if req.Retired == nil {
		req.Retired = []RetiredPull{}
	}
	if (len(req.Queue)+len(req.Retired) < 1 && req.Order == nil) || bounded && len(req.Queue)+len(req.Retired) > maxQueueEditBatch {
		return validationError("Select between one and 100 queue entries and retirements.")
	}
	seen := make(map[int64]struct{}, len(req.Queue)+len(req.Retired))
	for _, pull := range req.Queue {
		if pull.Number < 1 || pull.Number > 2147483647 || !validText(pull.Title, 500, true) ||
			!oneOf(pull.State, "open", "merged", "closed", "unknown") || !validSHA(pull.HeadSHA) ||
			!validText(pull.BaseRef, 256, false) || !validSHA(pull.BaseSHA) ||
			!oneOf(pull.CIState, "unknown", "pending", "success", "failure", "not_required") ||
			!oneOf(pull.Mergeability, "unknown", "mergeable", "conflicting") {
			return validationError("A pull request contains invalid identity or summary fields.")
		}
		if err := (PullDisplayMetadata{Diff: pull.Diff, IsDraft: pull.IsDraft, MergedAt: pull.MergedAt}).Validate(pull.State); err != nil {
			return err
		}
		if _, exists := seen[pull.Number]; exists {
			return validationError("Queue entries and retirements must be unique and disjoint.")
		}
		seen[pull.Number] = struct{}{}
	}
	for _, retired := range req.Retired {
		if retired.Number < 1 || retired.Number > 2147483647 || !oneOf(retired.Reason, "superseded", "defunct") {
			return validationError("Retired pull requests require a valid number and reason.")
		}
		if _, exists := seen[retired.Number]; exists {
			return validationError("Queue entries and retirements must be unique and disjoint.")
		}
		seen[retired.Number] = struct{}{}
	}
	if req.Order != nil {
		if len(req.Order) < 1 || bounded && len(req.Order) > maxQueueEditBatch {
			return validationError("Order must select between one and 100 visible pull requests.")
		}
		ordered := make(map[int64]bool, len(req.Order))
		for _, number := range req.Order {
			if number < 1 || number > 2147483647 || ordered[number] {
				return validationError("Order must contain unique positive 32-bit pull request numbers.")
			}
			ordered[number] = true
		}
		for _, retired := range req.Retired {
			if ordered[retired.Number] {
				return validationError("Order cannot select a retired pull request.")
			}
		}
	}
	return nil
}

func editQueue(store *core.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		scope, err := store.Scope(r, "write")
		if err != nil {
			core.WriteError(w, err)
			return
		}
		if _, err = core.QueryKeys(r, "validation_failed"); err != nil {
			core.WriteError(w, err)
			return
		}
		var req QueueEditRequest
		if err = readQueueEditJSON(w, r, &req); err != nil {
			core.WriteError(w, err)
			return
		}
		if err = validateQueueEdit(&req); err != nil {
			core.WriteError(w, err)
			return
		}
		body, err := json.Marshal(req)
		if err != nil || len(body) > maxObservationBytes {
			core.WriteError(w, validationError("The normalized queue edit exceeds 256 KiB."))
			return
		}
		key, err := core.IdempotencyKey(r, "validation_failed")
		if err != nil {
			core.WriteError(w, err)
			return
		}
		result, err := store.Mutate(r.Context(), scope, core.Mutation{Operation: "reviews.queue.edit", Target: "workspace", Key: key, Request: req}, func(ctx context.Context, tx *sql.Tx) (any, error) {
			return publishQueueEdit(ctx, tx, scope, req, body)
		})
		if err != nil {
			core.WriteError(w, err)
			return
		}
		core.WriteJSON(w, http.StatusCreated, result)
	}
}

func publishQueueEdit(ctx context.Context, tx *sql.Tx, scope core.Scope, req QueueEditRequest, body []byte) (Receipt, error) {
	return publishQueueEditMode(ctx, tx, scope, req, body, false, 0)
}

func publishQueueEditMode(ctx context.Context, tx *sql.Tx, scope core.Scope, req QueueEditRequest, body []byte, execution bool, restore int64) (Receipt, error) {
	var repository int64
	if err := tx.QueryRowContext(ctx, `SELECT github_repository_id FROM projects WHERE id=?`, scope.ProjectID).Scan(&repository); err != nil {
		return Receipt{}, err
	}
	if repository != req.RepositoryID {
		return Receipt{}, validationError("repository_id does not match the configured project repository.")
	}
	var revision int64
	var previousID, observed string
	err := tx.QueryRowContext(ctx, `SELECT w.revision,w.snapshot_id,s.observed_at FROM review_workspace w JOIN review_snapshots s ON s.project_id=w.project_id AND s.snapshot_id=w.snapshot_id WHERE w.project_id=?`, scope.ProjectID).Scan(&revision, &previousID, &observed)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return Receipt{}, err
	}
	if errors.Is(err, sql.ErrNoRows) {
		revision, previousID, observed = 0, "", ""
	}
	if revision != *req.ExpectedRevision {
		return Receipt{}, &core.Error{Code: "revision_conflict", Message: "The review observation revision changed.", Status: http.StatusConflict, Details: map[string]int64{"current_revision": revision}}
	}
	if revision == math.MaxInt64 {
		return Receipt{}, core.Fail("revision_exhausted", "The review workspace revision cannot advance further.", http.StatusConflict)
	}
	write := newHistorySnapshotWrite(scope.ProjectID, revision+1)
	canonical, err := write.useCanonicalQueue(ctx, tx)
	if err != nil {
		return Receipt{}, err
	}
	if canonical && !execution {
		version, err := currentExecutionQueueVersion(ctx, tx, scope.ProjectID)
		if err != nil {
			return Receipt{}, err
		}
		queue, err := snapshotQueue(ctx, tx, scope.ProjectID, previousID)
		if err != nil {
			return Receipt{}, err
		}
		if previousID != "" && queue == nil {
			return Receipt{}, historyInconsistent()
		}
		if version != "" {
			if len(req.Order)+len(req.Retired) > 0 {
				return Receipt{}, executionOwnsQueue()
			}
			members := make(map[int64]bool, len(queue))
			for _, number := range queue {
				members[number] = true
			}
			for _, pull := range req.Queue {
				if !members[pull.Number] {
					return Receipt{}, executionOwnsQueue()
				}
			}
		} else if write.queueOverride, err = editStandaloneQueue(queue, req); err != nil {
			return Receipt{}, err
		}
	}
	next := revision + 1
	id := core.NewID("review_snapshot")
	recorded := time.Now().UTC().Format(time.RFC3339Nano)
	if observed == "" {
		observed = recorded
	}
	digest := sha256.Sum256(body)
	if _, err := tx.ExecContext(ctx, `INSERT INTO review_snapshots(project_id,snapshot_id,revision,repository_id,source,observed_at,recorded_at,payload_sha256) VALUES(?,?,?,?,?,?,?,?)`, scope.ProjectID, id, next, req.RepositoryID, req.Source, observed, recorded, hex.EncodeToString(digest[:])); err != nil {
		return Receipt{}, err
	}
	type selectedPull struct {
		body     []any
		position int
	}
	pulls := make(map[int64]selectedPull, len(req.Queue)+len(req.Order))
	var pullNumbers []int64
	var nextPosition int
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(position),-1)+1 FROM review_current_pulls WHERE project_id=?`, scope.ProjectID).Scan(&nextPosition); err != nil {
		return Receipt{}, err
	}
	for _, selected := range req.Queue {
		old, position, err := retainedTransferPullBody(ctx, tx, scope.ProjectID, selected.Number)
		if errors.Is(err, sql.ErrNoRows) {
			old = []any{selected.Title, selected.State, selected.HeadSHA, selected.BaseRef, selected.BaseSHA, selected.CIState, selected.Mergeability, int64(0), int64(0), int64(0), "[]", "[]", "{}", int64(1)}
			position = nextPosition
			nextPosition++
		} else if err != nil {
			return Receipt{}, err
		} else {
			// Metadata-only edits preserve the compact completeness bit unless the
			// head changes; changed heads cannot inherit full-coverage status.
			if old[2] != selected.HeadSHA {
				old[7] = int64(0)
			}
		}
		metadataJSON, metadataErr := inheritedPullMetadata(old, PullInput{HeadSHA: selected.HeadSHA, BaseSHA: selected.BaseSHA, BaseRef: selected.BaseRef, State: selected.State, Diff: selected.Diff, IsDraft: selected.IsDraft, MergedAt: selected.MergedAt})
		if metadataErr != nil {
			return Receipt{}, metadataErr
		}
		old[12] = metadataJSON
		old[13] = int64(1) // Explicit queue enrollment selects a retained review-only PR.
		metadata := []any{selected.Title, selected.State, selected.HeadSHA, selected.BaseRef, selected.BaseSHA, selected.CIState, selected.Mergeability}
		copy(old[:7], metadata)
		pulls[selected.Number] = selectedPull{old, position}
		pullNumbers = append(pullNumbers, selected.Number)
		if err := write.remove(ctx, tx, historyRetiredRecord, []any{selected.Number}); err != nil {
			return Receipt{}, err
		}
	}
	order := req.Order
	if canonical {
		order = nil
	}
	positions := make([]int, 0, len(order))
	// Resolve only the bounded selection after metadata upserts. Publish each
	// pull once so its new body and position share one historical membership.
	for _, number := range order {
		pull, upserted := pulls[number]
		if !upserted {
			var retired bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM review_current_retired WHERE project_id=? AND number=?)`, scope.ProjectID, number).Scan(&retired); err != nil {
				return Receipt{}, err
			}
			if retired {
				return Receipt{}, validationError("Order must select currently visible pull requests.")
			}
			var err error
			pull.body, pull.position, err = retainedTransferPullBody(ctx, tx, scope.ProjectID, number)
			if errors.Is(err, sql.ErrNoRows) {
				return Receipt{}, validationError("Order must select currently visible pull requests.")
			}
			if err != nil {
				return Receipt{}, err
			}
			if pull.body[13] != int64(1) { // A retained report-only pull is not enrolled.
				return Receipt{}, validationError("Order must select currently visible pull requests.")
			}
			pulls[number] = pull
			pullNumbers = append(pullNumbers, number)
		}
		positions = append(positions, pull.position)
	}
	sort.Ints(positions)
	for i, number := range order {
		pull := pulls[number]
		pull.position = positions[i]
		pulls[number] = pull
	}
	for _, number := range pullNumbers {
		pull := pulls[number]
		if err := write.pull(ctx, tx, number, pull.position, pull.body); err != nil {
			return Receipt{}, err
		}
	}
	var nextRetired int
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(position),-1)+1 FROM review_current_retired WHERE project_id=?`, scope.ProjectID).Scan(&nextRetired); err != nil {
		return Receipt{}, err
	}
	for _, selected := range req.Retired {
		var exists, alreadyRetired bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM review_current_pulls WHERE project_id=? AND number=?)`, scope.ProjectID, selected.Number).Scan(&exists); err != nil {
			return Receipt{}, err
		}
		if !exists {
			return Receipt{}, validationError("A retirement must target a currently visible pull request.")
		}
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM review_current_retired WHERE project_id=? AND number=?)`, scope.ProjectID, selected.Number).Scan(&alreadyRetired); err != nil {
			return Receipt{}, err
		}
		if alreadyRetired {
			return Receipt{}, validationError("A retirement must target a currently visible pull request.")
		}
		if err := write.retired(ctx, tx, selected.Number, nextRetired, selected.Reason); err != nil {
			return Receipt{}, err
		}
		nextRetired++
	}
	if restore != 0 {
		if err := write.remove(ctx, tx, historyRetiredRecord, []any{restore}); err != nil {
			return Receipt{}, err
		}
	}
	if err := write.applyCurrent(ctx, tx, id, revision); err != nil {
		return Receipt{}, err
	}
	if err := core.AppendEvent(ctx, tx, scope, "review.observed", id, next, map[string]any{"snapshot_id": id, "source": req.Source, "queue_edited": true}); err != nil {
		return Receipt{}, err
	}
	if err := publicsite.Refresh(ctx, tx, scope.ProjectID, PublicSiteReviewFacts); err != nil {
		return Receipt{}, err
	}
	return Receipt{ID: id, Revision: next, Outcome: "queue_edited"}, nil
}

func editStandaloneQueue(queue []int64, req QueueEditRequest) ([]int64, error) {
	members := make(map[int64]bool, len(queue)+len(req.Queue))
	for _, number := range queue {
		members[number] = true
	}
	for _, item := range req.Retired {
		if !members[item.Number] {
			return nil, validationError("A retirement must target a currently visible pull request.")
		}
		delete(members, item.Number)
	}
	ordered := make([]int64, 0, len(members)+len(req.Queue))
	for _, number := range queue {
		if members[number] {
			ordered = append(ordered, number)
		}
	}
	for _, pull := range req.Queue {
		if !members[pull.Number] {
			ordered = append(ordered, pull.Number)
			members[pull.Number] = true
		}
	}
	for _, number := range req.Order {
		if !members[number] {
			return nil, validationError("Order must select currently visible pull requests.")
		}
	}
	if len(req.Order) != 0 {
		selected := make(map[int64]bool, len(req.Order))
		for _, number := range req.Order {
			selected[number] = true
		}
		next := 0
		for i, number := range ordered {
			if selected[number] {
				ordered[i] = req.Order[next]
				next++
			}
		}
	}
	return ordered, nil
}
