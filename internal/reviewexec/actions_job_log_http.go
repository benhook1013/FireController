package reviewexec

import (
	"context"
	"net/http"
	"time"

	"github.com/benhook1013/FireController/internal/core"
)

func (e *Engine) actionsJobLogHTTP(w http.ResponseWriter, r *http.Request) {
	started := time.Now()
	if err := operationResponseDeadlineAt(w, started.Add(actionsDiagnosticBudget+5*time.Second)); err != nil {
		core.WriteError(w, err)
		return
	}
	lifetime, cleanup := e.resultWaitContext(r.Context())
	defer cleanup()
	ctx, cancel := context.WithDeadline(lifetime, started.Add(actionsDiagnosticBudget))
	defer cancel()
	r = r.WithContext(ctx)
	scope, err := e.store.Scope(r, "read")
	if err != nil {
		core.WriteError(w, err)
		return
	}
	if _, err = core.QueryKeys(r, "validation_failed"); err != nil {
		core.WriteError(w, err)
		return
	}
	var input struct {
		JobID  *int64 `json:"job_id"`
		Offset *int64 `json:"offset"`
	}
	finished := make(chan struct{})
	stop := context.AfterFunc(r.Context(), func() { defer close(finished); _ = http.NewResponseController(w).SetReadDeadline(time.Now()) })
	err = core.ReadJSONLimit(w, r, &input, 4096)
	if !stop() {
		<-finished
	}
	if err != nil {
		core.WriteError(w, err)
		return
	}
	offset := int64(-1)
	if input.Offset != nil {
		offset = *input.Offset
	}
	if input.JobID == nil || offset < -1 || input.Offset != nil && offset < 0 {
		core.WriteError(w, invalid())
		return
	}
	result, err := e.ObserveActionsJobLog(r.Context(), scope, *input.JobID, offset)
	if err != nil {
		core.WriteError(w, err)
		return
	}
	core.WriteJSON(w, http.StatusOK, result)
}
