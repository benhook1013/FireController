package reviews

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/benhook1013/FireController/internal/core"
	"github.com/benhook1013/FireController/internal/publicsite"
)

func previewTransfer(store *core.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		scope, err := store.AdminScope(r)
		if err != nil {
			core.WriteError(w, err)
			return
		}
		if _, err = core.QueryKeys(r, "validation_failed"); err != nil {
			core.WriteError(w, err)
			return
		}
		var req TransferRequest
		if err = core.ReadJSON(w, r, &req); err != nil {
			core.WriteError(w, err)
			return
		}
		body, err := normalizeTransfer(&req)
		if err != nil {
			core.WriteError(w, err)
			return
		}
		var response TransferPreview
		err = store.ReadForWrite(r.Context(), scope, func(ctx context.Context, tx *sql.Tx) error {
			if _, err := admitTransfer(ctx, tx, scope.ProjectID, req); err != nil {
				return err
			}
			var err error
			response, err = transferPreview(store.InstanceID(), scope, req, body)
			return err
		})
		if err != nil {
			core.WriteError(w, err)
			return
		}
		core.WriteJSON(w, http.StatusOK, response)
	}
}

func applyTransfer(store *core.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		scope, err := store.AdminScope(r)
		if err != nil {
			core.WriteError(w, err)
			return
		}
		if _, err = core.QueryKeys(r, "validation_failed"); err != nil {
			core.WriteError(w, err)
			return
		}
		var req TransferApplyRequest
		if err = core.ReadJSON(w, r, &req); err != nil {
			core.WriteError(w, err)
			return
		}
		if len(req.PreviewSHA256) != 64 || strings.Trim(req.PreviewSHA256, "0123456789abcdef") != "" {
			core.WriteError(w, validationError("preview_sha256 must be 64 lowercase hexadecimal characters."))
			return
		}
		body, err := normalizeTransfer(&req.Batch)
		if err != nil {
			core.WriteError(w, err)
			return
		}
		preview, err := transferPreview(store.InstanceID(), scope, req.Batch, body)
		if err != nil {
			core.WriteError(w, err)
			return
		}
		if preview.PreviewSHA256 != req.PreviewSHA256 {
			core.WriteError(w, core.Fail("import_preview_mismatch", "The batch or destination differs from the preview; preview the selected batch again.", http.StatusConflict))
			return
		}
		key, err := core.IdempotencyKey(r, "validation_failed")
		if err != nil {
			core.WriteError(w, err)
			return
		}
		result, err := store.Mutate(r.Context(), scope, core.Mutation{Operation: "reviews.transfer", Target: "workspace", Key: key, Request: req.Batch}, func(ctx context.Context, tx *sql.Tx) (any, error) {
			plan, err := admitTransfer(ctx, tx, scope.ProjectID, req.Batch)
			if err != nil {
				return nil, err
			}
			return publishTransfer(ctx, tx, scope, req.Batch, body, plan)
		})
		if err != nil {
			core.WriteError(w, err)
			return
		}
		core.WriteJSON(w, http.StatusCreated, json.RawMessage(result))
	}
}

func publishTransfer(ctx context.Context, tx *sql.Tx, scope core.Scope, req TransferRequest, body []byte, plan transferPlan) (Receipt, error) {
	return publishTransferSnapshot(ctx, tx, scope, req, body, plan, true)
}

// Subagent reports reuse this writer without acquiring historical import provenance.
func publishTransferSnapshot(ctx context.Context, tx *sql.Tx, scope core.Scope, req TransferRequest, body []byte, plan transferPlan, importedHistory bool) (Receipt, error) {
	next := plan.revision + 1
	id := core.NewID("review_snapshot")
	recorded := time.Now().UTC().Format(time.RFC3339Nano)
	observed := plan.observed
	if observed == "" {
		observed = recorded
	}
	digest := sha256.Sum256(body)
	if _, err := tx.ExecContext(ctx, `INSERT INTO review_snapshots(project_id,snapshot_id,revision,repository_id,source,observed_at,recorded_at,payload_sha256) VALUES(?,?,?,?,?,?,?,?)`, scope.ProjectID, id, next, req.RepositoryID, req.Publisher, observed, recorded, hex.EncodeToString(digest[:])); err != nil {
		return Receipt{}, err
	}
	write := newHistorySnapshotWrite(scope.ProjectID, next)
	reads := newHistoryReads(tx)
	defer reads.close()
	write.reads = reads

	var totals map[int64]summaryTotals
	var initial map[int64]initialTransferSummary
	if plan.revision == 0 {
		// Prove that this is an installation, not a replacement, on the same
		// writer transaction. Any retained history or current reference takes the normal
		// checked path. A new installation has nothing to replace, delete or subtract.
		var hasHistory bool
		err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM review_current_pulls WHERE project_id=?1)
            OR EXISTS(SELECT 1 FROM review_current_runs WHERE project_id=?1)
            OR EXISTS(SELECT 1 FROM review_current_attempts WHERE project_id=?1)
            OR EXISTS(SELECT 1 FROM review_current_totals WHERE project_id=?1)
            OR EXISTS(SELECT 1 FROM review_pull_versions WHERE project_id=?1)
            OR EXISTS(SELECT 1 FROM review_pull_memberships WHERE project_id=?1)
            OR EXISTS(SELECT 1 FROM review_run_versions WHERE project_id=?1)
            OR EXISTS(SELECT 1 FROM review_run_memberships WHERE project_id=?1)
            OR EXISTS(SELECT 1 FROM review_attempt_versions WHERE project_id=?1)
            OR EXISTS(SELECT 1 FROM review_attempt_memberships WHERE project_id=?1)`, scope.ProjectID).Scan(&hasHistory)
		if err != nil {
			return Receipt{}, err
		}
		if !hasHistory {
			write.pristineTransfer = true
			initial, totals, err = initialTransferSummaries(scope.ProjectID, req)
			if err != nil {
				return Receipt{}, err
			}
		}
	}
	for _, group := range req.Groups {
		if group.Source == externalHostedSource {
			continue // Already proved exact by admission; observer retains sole write authority.
		}
		for _, pull := range group.Pulls {
			selected := plan.pulls[pull.Number]
			for _, run := range pull.Runs {
				position := selected.runs[runOpaqueID(scope.ProjectID, group.Source, run.SourceRunID)]
				if !importedHistory && group.Source == subagentSource && selected.body[13] == int64(1) {
					var err error
					position, err = orderLiveSubagentRun(ctx, write, tx, pull.Number, run, position)
					if err != nil {
						return Receipt{}, err
					}
				}
				if err := write.run(ctx, tx, group.Source, pull.Number, position, run); err != nil {
					return Receipt{}, err
				}
			}
			for _, attempt := range pull.Attempts {
				if err := write.attempt(ctx, tx, group.Source, pull.Number, selected.attempts[transferKey{group.Source, attempt.SourceAttemptID}], attempt); err != nil {
					return Receipt{}, err
				}
			}
		}
	}
	if totals == nil {
		var err error
		totals, err = write.prepareCurrentTotals(ctx, tx)
		if err != nil {
			return Receipt{}, err
		}
	}
	if initial != nil {
		for _, number := range plan.order {
			selected, summary := plan.pulls[number], initial[number]
			total := totals[number]
			selected.body[8], selected.body[9] = total.runs, total.attempts
			selected.body[10], selected.body[11] = mustJSON(summary.recent), mustJSON(latestAttempts(summary.attempts))
			if err := write.pull(ctx, tx, number, selected.position, selected.body); err != nil {
				return Receipt{}, err
			}
		}
	} else {
		// Transfer admission forbids owner changes or removals. Only this PR's
		// selected records can affect its compact winners; unrelated staged IDs
		// need not become hundreds of exclusion predicates in every channel query.
		scoped := make(map[int64]map[string]historyCurrentChange, len(plan.order))
		for key, change := range write.pending {
			if change.values == nil || len(change.values) < 2 {
				return Receipt{}, historyInconsistent()
			}
			number, ok := change.values[1].(int64)
			if !ok {
				return Receipt{}, historyInconsistent()
			}
			if scoped[number] == nil {
				scoped[number] = map[string]historyCurrentChange{}
			}
			scoped[number][key] = change
		}
		for _, number := range plan.order {
			selected := plan.pulls[number]
			total, ok := totals[number]
			if !ok {
				var err error
				total, err = readSummaryTotals(ctx, write.historyRead(tx), scope.ProjectID, number)
				if err != nil {
					return Receipt{}, err
				}
				totals[number] = total
			}
			local := *write
			local.pending = scoped[number]
			if local.pending == nil {
				local.pending = map[string]historyCurrentChange{}
			}
			if err := rebuildCurrentSummary(ctx, tx, &local, id, number, selected.position, selected.body, total, !importedHistory); err != nil {
				return Receipt{}, err
			}
			for key, change := range local.pending {
				if change.spec.current == historyPullRecord.current {
					write.pending[key] = change
				}
			}
		}
	}
	// Every run and attempt was staged before deriving these exact totals.
	// Rebuilding pull summaries adds no record deltas, so installation can reuse
	// this same-transaction plan without reading all changed records again.
	write.replacementTotals = totals
	if err := write.applyCurrent(ctx, tx, id, plan.revision); err != nil {
		return Receipt{}, err
	}
	if err := core.AppendEvent(ctx, tx, scope, "review.observed", id, next, map[string]any{"snapshot_id": id, "source": req.Publisher, "imported_history": importedHistory, "coverage": "partial"}); err != nil {
		return Receipt{}, err
	}
	if err := publicsite.Refresh(ctx, tx, scope.ProjectID, PublicSiteReviewFacts); err != nil {
		return Receipt{}, err
	}
	return Receipt{ID: id, Revision: next, Outcome: "transferred"}, nil
}

type initialTransferSummary struct {
	recent   []RunSummary
	attempts []Attempt
}

// In an empty installation the admitted request owns every current row. The
// normal summary reducers supply the same order and totals without querying
// immutable versions we have just written under the same transaction.
func initialTransferSummaries(project string, req TransferRequest) (map[int64]initialTransferSummary, map[int64]summaryTotals, error) {
	summaries := map[int64]initialTransferSummary{}
	totals := map[int64]summaryTotals{}
	for _, group := range req.Groups {
		for _, pull := range group.Pulls {
			summary := summaries[pull.Number]
			if summary.recent == nil {
				summary.recent = []RunSummary{}
			}
			total := totals[pull.Number]
			total.attempts += int64(len(pull.Attempts))
			summary.attempts = append(summary.attempts, pull.Attempts...)
			for _, run := range pull.Runs {
				total.runs++
				if !run.Complete {
					total.incomplete++
				}
				if run.Outcome == "completed" {
					if err := total.channels.add(run.Channel, 1); err != nil {
						return nil, nil, err
					}
				}
				summary.recent = append([]RunSummary{summarizeRun(project, group.Source, pull.Number, run)}, summary.recent...)
				if len(summary.recent) > 3 {
					summary.recent = summary.recent[:3]
				}
			}
			if !validSummaryTotals(total) {
				return nil, nil, historyInconsistent()
			}
			summaries[pull.Number], totals[pull.Number] = summary, total
		}
	}
	return summaries, totals, nil
}
