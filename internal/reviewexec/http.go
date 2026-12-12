package reviewexec

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"github.com/benhook1013/FireController/internal/adoptionholds"
	"net/http"
	"strconv"
	"time"

	"github.com/benhook1013/FireController/internal/apiroutes"
	"github.com/benhook1013/FireController/internal/core"
)

// Register exposes project-scoped execution controls and retained evidence.
// Provider work always runs outside these request handlers.
func (e *Engine) Register(mux apiroutes.Registrar) {
	apiroutes.Client(mux).HandleFunc("POST /api/v1/projects/{project_id}/reviews/external-hosted/{pull_number}/settlement", e.settleExternalHostedHTTP)
	e.registerCIWatchHTTP(mux)
	apiroutes.Client(mux).HandleFunc("GET /api/v1/projects/{project_id}/reviews/rounds/progress", e.readRoundProgressHTTP)
	apiroutes.Client(mux).HandleFunc("POST /api/v1/projects/{project_id}/reviews/operations/{operation_id}/control", e.controlOperationHTTP)
	apiroutes.Client(mux).HandleFunc("POST /api/v1/projects/{project_id}/reviews/selections", e.enqueueRunHTTP)
	apiroutes.Client(mux).HandleFunc("GET /api/v1/projects/{project_id}/reviews/selections/{selection_id}", e.readRunHTTP)
	adoptionholds.New(e.store).Register(mux)
	apiroutes.Client(mux).HandleFunc("POST /api/v1/projects/{project_id}/reviews/rounds/adoption/preview", e.previewRoundAdoptionHTTP)
	apiroutes.Client(mux).HandleFunc("POST /api/v1/projects/{project_id}/reviews/rounds/adoption/apply", e.applyRoundAdoptionHTTP)
	apiroutes.Client(mux).HandleFunc("GET /api/v1/projects/{project_id}/reviews/rounds/{pull_number}/{channel}", e.readRoundControlHTTP)
	apiroutes.Client(mux).HandleFunc("POST /api/v1/projects/{project_id}/reviews/rounds/{pull_number}/{channel}", e.configureRoundControlHTTP)
	apiroutes.Client(mux).HandleFunc("POST /api/v1/projects/{project_id}/reviews/publications", e.requestCheckpointPublicationHTTP)
	apiroutes.Client(mux).HandleFunc("GET /api/v1/projects/{project_id}/reviews/publications/{publication_id}", e.readCheckpointPublicationHTTP)
	apiroutes.Client(mux).HandleFunc("POST /api/v1/projects/{project_id}/reviews/publications/{publication_id}/recovery", e.recoverCheckpointPublicationHTTP)
	apiroutes.Client(mux).HandleFunc("GET /api/v1/projects/{project_id}/reviews/source/{pull_number}/readiness", e.readSourceReadinessHTTP)
	apiroutes.Client(mux).HandleFunc("POST /api/v1/projects/{project_id}/reviews/evidence/{evidence_id}/routes", e.createFindingRouteHTTP)
	apiroutes.Client(mux).HandleFunc("GET /api/v1/projects/{project_id}/reviews/routes", e.listFindingRoutesHTTP)
	apiroutes.Client(mux).HandleFunc("GET /api/v1/projects/{project_id}/reviews/routes/{route_id}", e.readFindingRouteHTTP)
	apiroutes.Client(mux).HandleFunc("POST /api/v1/projects/{project_id}/reviews/routes/{route_id}/decisions", e.decideFindingRouteHTTP)
	apiroutes.Client(mux).HandleFunc("POST /api/v1/projects/{project_id}/reviews/routes/{route_id}/fixes", e.fixFindingRouteHTTP)
	apiroutes.Client(mux).HandleFunc("POST /api/v1/projects/{project_id}/reviews/source-refreshes", e.enqueueSourceRefreshHTTP)
	apiroutes.Client(mux).HandleFunc("GET /api/v1/projects/{project_id}/reviews/source-refreshes/{refresh_id}", e.readSourceRefreshHTTP)
	apiroutes.Client(mux).HandleFunc("GET /api/v1/projects/{project_id}/reviews/source/{pull_number}/policy", e.readSourcePolicyAssessmentHTTP)
	apiroutes.Client(mux).HandleFunc("GET /api/v1/projects/{project_id}/reviews/source/{pull_number}/ci", e.readSourceCIAssessmentHTTP)
	apiroutes.Client(mux).HandleFunc("POST /api/v1/projects/{project_id}/reviews/attempts/{attempt_id}/settlement", e.settleHostedHTTP)
	apiroutes.Client(mux).HandleFunc("GET /api/v1/projects/{project_id}/reviews/policy", e.readPolicyHTTP)
	apiroutes.Client(mux).HandleFunc("POST /api/v1/projects/{project_id}/reviews/policy", e.configurePolicyHTTP)
	apiroutes.Client(mux).HandleFunc("GET /api/v1/projects/{project_id}/reviews/execution/configuration", e.readExecutionConfigurationHTTP)
	apiroutes.Client(mux).HandleFunc("POST /api/v1/projects/{project_id}/reviews/execution/configuration", e.configureHTTP)
	apiroutes.Client(mux).HandleFunc("POST /api/v1/projects/{project_id}/reviews/requests", e.enqueueHTTP)
	apiroutes.Client(mux).HandleFunc("GET /api/v1/projects/{project_id}/reviews/operations", e.readOperationsHTTP)
	apiroutes.Client(mux).HandleFunc("GET /api/v1/projects/{project_id}/reviews/operations/{operation_id}/status", e.readOperationStatusHTTP)
	apiroutes.Client(mux).HandleFunc("GET /api/v1/projects/{project_id}/reviews/operations/{operation_id}", e.readOperationHTTP)
	apiroutes.Client(mux).HandleFunc("GET /api/v1/projects/{project_id}/reviews/evidence/{evidence_id}", e.readEvidenceHTTP)
	apiroutes.Client(mux).HandleFunc("GET /api/v1/projects/{project_id}/reviews/evidence/{evidence_id}/adjudication", e.readAdjudicationHTTP)
	apiroutes.Client(mux).HandleFunc("GET /api/v1/projects/{project_id}/reviews/evidence/{evidence_id}/policy", e.readPolicyAssessmentHTTP)
	apiroutes.Client(mux).HandleFunc("POST /api/v1/projects/{project_id}/reviews/evidence/{evidence_id}/decisions", e.decideEvidenceHTTP)
	apiroutes.Client(mux).HandleFunc("POST /api/v1/projects/{project_id}/reviews/evidence/{evidence_id}/fixes", e.fixEvidenceHTTP)
	apiroutes.Client(mux).HandleFunc("POST /api/v1/projects/{project_id}/reviews/evidence/{evidence_id}/finalization", e.finalizeEvidenceHTTP)
}

func (e *Engine) configureHTTP(w http.ResponseWriter, r *http.Request) {
	scope, err := e.store.AdminScope(r)
	if err != nil {
		core.WriteError(w, err)
		return
	}
	if _, err := core.QueryKeys(r, "validation_failed"); err != nil {
		core.WriteError(w, err)
		return
	}
	var request Configuration
	if err := core.ReadJSON(w, r, &request); err != nil {
		core.WriteError(w, err)
		return
	}
	key, err := core.IdempotencyKey(r, "idempotency_key_required")
	if err != nil {
		core.WriteError(w, err)
		return
	}
	receipt, err := e.Configure(r.Context(), scope, key, request)
	if err != nil {
		core.WriteError(w, err)
		return
	}
	core.WriteJSON(w, http.StatusCreated, receipt)
}

// A review request can spend separate store budgets acquiring the writer
// and committing before the requested result wait starts. Preserve time for
// the final scoped read and response write; this does not extend those phases.
func reviewRequestResponseDeadline(now time.Time, waitSeconds int) time.Time {
	const (
		writerAdmission = 2 * time.Second
		writerWork      = 2 * time.Second
		finalRead       = 2 * time.Second
		responseWrite   = time.Second
	)
	return now.Add(writerAdmission + writerWork + time.Duration(waitSeconds)*time.Second + finalRead + responseWrite)
}

func (e *Engine) enqueueHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Add("Vary", operationWaitHeader)
	w.Header().Add("Vary", operationSourceRetryHeader)
	w.Header().Add("Vary", "Prefer")
	scope, err := e.store.Scope(r, "write")
	if err != nil {
		core.WriteError(w, err)
		return
	}
	if _, err := core.QueryKeys(r, "validation_failed"); err != nil {
		core.WriteError(w, err)
		return
	}
	wait, err := operationPreference(r, 2)
	if err != nil {
		core.WriteError(w, err)
		return
	}
	if wait > 0 {
		if err = e.store.Read(r.Context(), scope, func(context.Context, *sql.Tx) error { return nil }); err != nil {
			core.WriteError(w, err)
			return
		}
	}
	var request Request
	if err := core.ReadJSON(w, r, &request); err != nil {
		core.WriteError(w, err)
		return
	}
	key, err := core.IdempotencyKey(r, "idempotency_key_required")
	if err != nil {
		core.WriteError(w, err)
		return
	}
	if err = operationResponseDeadlineAt(w, reviewRequestResponseDeadline(time.Now(), wait)); err != nil {
		core.WriteError(w, err)
		return
	}
	w.Header().Set("Preference-Applied", "wait="+strconv.Itoa(wait))
	receipt, err := e.Enqueue(r.Context(), scope, key, request)
	if err != nil {
		core.WriteError(w, err)
		return
	}
	if wait > 0 {
		var queued Receipt
		if json.Unmarshal(receipt, &queued) != nil {
			writeOperationWaitError(w, core.Fail("storage_unavailable", "The retained review receipt is unavailable.", 500))
			return
		}
		operation, terminal, waitErr := e.WaitOperation(r.Context(), scope, queued.ID, wait)
		if waitErr != nil {
			if detached, detachErr := e.acceptedWaitDetached(r.Context(), scope, waitErr); detached {
				core.WriteJSON(w, http.StatusAccepted, receipt)
				return
			} else {
				waitErr = detachErr
			}
			var failure *core.Error
			if errors.As(waitErr, &failure) && failure.Code == "overloaded" {
				if details, ok := failure.Details.(map[string]string); ok && details["reason"] == "operation_wait_capacity" {
					operation, waitErr = e.ReadOperation(r.Context(), scope, queued.ID)
					terminal = waitErr == nil && !operationPending(operation.State)
				}
			}
			if waitErr != nil {
				writeOperationWaitError(w, waitErr)
				return
			}
		}
		if terminal {
			operation = operationForResponse(operation, r.Header.Get(operationWaitHeader), operationSourceRetryRequested(r))
			core.WriteJSON(w, http.StatusOK, operation)
			return
		}
	}
	core.WriteJSON(w, http.StatusAccepted, receipt)
}

func (e *Engine) readOperationHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Add("Vary", operationWaitHeader)
	w.Header().Add("Vary", operationSourceRetryHeader)
	w.Header().Add("Vary", "X-FC-Hosted-Observer")
	w.Header().Add("Vary", "Prefer")
	scope, err := e.store.Scope(r, "read")
	if err != nil {
		core.WriteError(w, err)
		return
	}
	if _, err := core.QueryKeys(r, "validation_failed"); err != nil {
		core.WriteError(w, err)
		return
	}
	operationID := r.PathValue("operation_id")
	if !identifier.MatchString(operationID) {
		core.WriteError(w, invalid())
		return
	}
	wait, err := operationPreference(r, 0)
	if err != nil {
		core.WriteError(w, err)
		return
	}
	if err = operationResponseDeadline(w, wait); err != nil {
		core.WriteError(w, err)
		return
	}
	w.Header().Set("Preference-Applied", "wait="+strconv.Itoa(wait))
	operation, _, err := e.WaitOperation(r.Context(), scope, operationID, wait)
	if err != nil {
		core.WriteError(w, err)
		return
	}
	if r.Header.Get("X-FC-Hosted-Observer") == "1" {
		operation.Observer = e.observerStatus(operation)
	}
	operation = operationForResponse(operation, r.Header.Get(operationWaitHeader), operationSourceRetryRequested(r))
	e.queuedResponseHeader(w, r, scope, operation.ID, operation.State, operation.Channel, operation.Revision)
	core.WriteJSON(w, http.StatusOK, operation)
}

func (e *Engine) readExecutionConfigurationHTTP(w http.ResponseWriter, r *http.Request) {
	scope, err := e.store.Scope(r, "read")
	if err != nil {
		core.WriteError(w, err)
		return
	}
	if _, err := core.QueryKeys(r, "validation_failed"); err != nil {
		core.WriteError(w, err)
		return
	}
	configuration, err := e.ReadExecutionConfiguration(r.Context(), scope)
	if err != nil {
		core.WriteError(w, err)
		return
	}
	core.WriteJSON(w, http.StatusOK, configuration)
}
