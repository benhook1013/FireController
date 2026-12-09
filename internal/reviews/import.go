package reviews

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strings"

	"github.com/benhook1013/FireController/internal/core"
)

// ImportCounts describes retained history, not native review coverage.
type ImportCounts struct {
	Pulls       int64 `json:"pulls"`
	Runs        int64 `json:"runs"`
	Attempts    int64 `json:"attempts"`
	Findings    int64 `json:"findings"`
	Retirements int64 `json:"retirements"`
}

// ImportPreview is a compact, stateless content and destination binding.
// It grants neither authorization nor a reservation against later changes.
type ImportPreview struct {
	Version          int          `json:"version"`
	ProjectID        string       `json:"project_id"`
	RepositoryID     int64        `json:"repository_id"`
	Source           string       `json:"source"`
	ObservedAt       string       `json:"observed_at"`
	ExpectedRevision int64        `json:"expected_revision"`
	PayloadSHA256    string       `json:"payload_sha256"`
	PreviewSHA256    string       `json:"preview_sha256"`
	Counts           ImportCounts `json:"counts"`
	ImportedHistory  bool         `json:"imported_history"`
	NativeCoverage   bool         `json:"native_coverage"`
}

type ImportApplyRequest struct {
	PreviewSHA256 string             `json:"preview_sha256"`
	Observation   ObservationRequest `json:"observation"`
}

func previewImport(store *core.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		scope, err := store.AdminScope(r)
		if err != nil {
			core.WriteError(w, err)
			return
		}
		if _, err := core.QueryKeys(r, "validation_failed"); err != nil {
			core.WriteError(w, err)
			return
		}
		var req ObservationRequest
		if err := core.ReadJSON(w, r, &req); err != nil {
			core.WriteError(w, err)
			return
		}
		body, err := normalizeImport(&req)
		if err != nil {
			core.WriteError(w, err)
			return
		}
		var response ImportPreview
		err = store.ReadForWrite(r.Context(), scope, func(ctx context.Context, tx *sql.Tx) error {
			_, unchanged, stable, err := admitObservationWithRepeat(ctx, tx, scope.ProjectID, req)
			if err != nil {
				return err
			}
			if !unchanged {
				if err := guardImportOperationalProofOmission(ctx, tx, scope.ProjectID, req, stable); err != nil {
					return err
				}
			}
			response, err = importPreview(store.InstanceID(), scope, req, body)
			return err
		})
		if err != nil {
			core.WriteError(w, err)
			return
		}
		core.WriteJSON(w, http.StatusOK, response)
	}
}

// Match the writer's omitted-run ownership without staging any membership
// changes. Stable Delivery only closes children of its supplied pulls. For a
// full layout replacement, omitted report-only pulls keep all their children;
// omitted Delivery pulls do not keep native-executor children, even when a
// separately owned report causes the pull itself to be retained.
func guardImportOperationalProofOmission(ctx context.Context, tx *sql.Tx, project string, req ObservationRequest, stable bool) error {
	pulls, selected := []int64{}, []string{}
	for _, pull := range req.Queue {
		pulls = append(pulls, pull.Number)
		if req.Source == nativeSource {
			for _, run := range pull.Runs {
				selected = append(selected, runOpaqueID(project, req.Source, run.SourceRunID))
			}
		}
	}
	if stable && len(pulls) == 0 {
		return nil
	}
	basis, err := runOrderBasisInstalled(ctx, tx)
	if err != nil {
		return err
	}
	var omitted bool
	if basis {
		// Seek the transactional non-worker projection by each applicable pull.
		// Keep current membership and exact retained proof as the authority.
		err = tx.QueryRowContext(ctx, `WITH wanted(number) AS (
 SELECT value FROM json_each(?2)
 UNION SELECT c.number FROM review_current_pulls c
 JOIN review_pull_memberships pm ON (pm.project_id,pm.number,pm.start_revision)=(c.project_id,c.number,c.start_revision)
 JOIN review_pull_versions pv ON (pv.project_id,pv.number,pv.version_revision)=(pm.project_id,pm.number,pm.version_revision)
 WHERE ?3 AND c.project_id=?1 AND pv.delivery_selected=1
)
SELECT EXISTS(
 SELECT 1 FROM wanted w
 CROSS JOIN review_delivery_child_candidates d INDEXED BY review_delivery_child_candidates_pull
   ON d.project_id=?1 AND d.pull_number=w.number
 JOIN review_current_runs c ON (c.project_id,c.id)=(d.project_id,d.id)
 JOIN review_run_memberships m ON (m.project_id,m.id,m.start_revision)=(c.project_id,c.id,c.start_revision)
 JOIN review_run_versions v ON (v.project_id,v.id,v.version_revision)=(m.project_id,m.id,m.version_revision)
 WHERE m.end_revision IS NULL AND v.source=?4
 AND NOT EXISTS (SELECT 1 FROM json_each(?5) r WHERE r.value=m.id)
 AND EXISTS (SELECT 1 FROM review_finding_versions f
  WHERE (f.project_id,f.run_id,f.run_version_revision)=(m.project_id,m.id,m.version_revision)
  AND f.operational_proof_json<>'null')
)`, project, mustJSON(pulls), !stable, nativeSource, mustJSON(selected)).Scan(&omitted)
	} else {
		scope := `m.pull_number IN (SELECT value FROM json_each(?))`
		if !stable {
			scope = "(" + scope + ` OR NOT EXISTS (
  SELECT 1 FROM review_current_pulls c
  JOIN review_pull_memberships pm ON (pm.project_id,pm.number,pm.start_revision)=(c.project_id,c.number,c.start_revision)
  JOIN review_pull_versions pv ON (pv.project_id,pv.number,pv.version_revision)=(pm.project_id,pm.number,pm.version_revision)
  WHERE (c.project_id,c.number)=(m.project_id,m.pull_number) AND pv.delivery_selected=0
 ))`
		}
		err = tx.QueryRowContext(ctx, `SELECT EXISTS(
 SELECT 1 FROM review_run_memberships m
 JOIN review_run_versions v ON (v.project_id,v.id,v.version_revision)=(m.project_id,m.id,m.version_revision)
 WHERE m.project_id=? AND m.end_revision IS NULL AND v.source=? AND `+scope+`
 AND NOT EXISTS (SELECT 1 FROM json_each(?) r WHERE r.value=m.id)
 AND EXISTS (SELECT 1 FROM review_finding_versions f
  WHERE (f.project_id,f.run_id,f.run_version_revision)=(m.project_id,m.id,m.version_revision) AND f.operational_proof_json<>'null')
)`, project, nativeSource, mustJSON(pulls), mustJSON(selected)).Scan(&omitted)
	}
	if err != nil {
		return err
	}
	if omitted {
		return core.Fail("observation_conflict", "An observation cannot omit a current native run with retained operational proof.", http.StatusConflict)
	}
	return nil
}

func applyImport(store *core.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		scope, err := store.AdminScope(r)
		if err != nil {
			core.WriteError(w, err)
			return
		}
		if _, err := core.QueryKeys(r, "validation_failed"); err != nil {
			core.WriteError(w, err)
			return
		}
		var req ImportApplyRequest
		if err := core.ReadJSON(w, r, &req); err != nil {
			core.WriteError(w, err)
			return
		}
		if len(req.PreviewSHA256) != 64 || strings.Trim(req.PreviewSHA256, "0123456789abcdef") != "" {
			core.WriteError(w, validationError("preview_sha256 must be 64 lowercase hexadecimal characters."))
			return
		}
		body, err := normalizeImport(&req.Observation)
		if err != nil {
			core.WriteError(w, err)
			return
		}
		preview, err := importPreview(store.InstanceID(), scope, req.Observation, body)
		if err != nil {
			core.WriteError(w, err)
			return
		}
		if req.PreviewSHA256 != preview.PreviewSHA256 {
			core.WriteError(w, core.Fail("import_preview_mismatch", "The observation or destination differs from the preview; preview the selected document again.", http.StatusConflict))
			return
		}
		key, err := core.IdempotencyKey(r, "validation_failed")
		if err != nil {
			core.WriteError(w, err)
			return
		}
		// Use the original observation request as the receipt identity. The
		// fingerprint is not a second mutation, and replay precedes admission.
		result, err := recordObservation(r.Context(), store, scope, key, req.Observation, body)
		if err != nil {
			core.WriteError(w, err)
			return
		}
		core.WriteJSON(w, http.StatusCreated, json.RawMessage(result))
	}
}

func normalizeImport(req *ObservationRequest) ([]byte, error) {
	body, err := normalizeObservation(req)
	if err != nil {
		return nil, err
	}
	// The ordinary observation limit also bounds the entire apply wrapper.
	// Check normalized encoding: legal source characters may expand in JSON.
	wrapped, err := json.Marshal(ImportApplyRequest{PreviewSHA256: strings.Repeat("0", 64), Observation: *req})
	if err != nil || len(wrapped) > maxObservationBytes {
		return nil, validationError("The normalized import apply request exceeds 256 KiB.")
	}
	return body, nil
}

func importPreview(instanceID string, scope core.Scope, req ObservationRequest, body []byte) (ImportPreview, error) {
	binding, err := json.Marshal(struct {
		Domain      string          `json:"domain"`
		Version     int             `json:"version"`
		InstanceID  string          `json:"instance_id"`
		ProjectID   string          `json:"project_id"`
		PrincipalID string          `json:"principal_id"`
		WorkerID    string          `json:"worker_id"`
		Observation json.RawMessage `json:"observation"`
	}{"firecontroller.review-import.preview", 1, instanceID, scope.ProjectID, scope.PrincipalID, scope.WorkerID, body})
	if err != nil {
		return ImportPreview{}, validationError("The import preview could not be encoded.")
	}
	payloadHash, previewHash := sha256.Sum256(body), sha256.Sum256(binding)
	response := ImportPreview{Version: 1, ProjectID: scope.ProjectID, RepositoryID: req.RepositoryID,
		Source: req.Source, ObservedAt: req.ObservedAt, ExpectedRevision: *req.ExpectedRevision,
		PayloadSHA256: hex.EncodeToString(payloadHash[:]), PreviewSHA256: hex.EncodeToString(previewHash[:]),
		Counts:          ImportCounts{Pulls: int64(len(req.Queue)), Retirements: int64(len(req.Retired))},
		ImportedHistory: true, NativeCoverage: false}
	for _, pull := range req.Queue {
		response.Counts.Runs += int64(len(pull.Runs))
		response.Counts.Attempts += int64(len(pull.Attempts))
		for _, run := range pull.Runs {
			response.Counts.Findings += int64(len(run.Findings))
		}
	}
	return response, nil
}
