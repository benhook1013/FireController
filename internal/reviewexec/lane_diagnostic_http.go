package reviewexec

import (
	"net/http"

	"github.com/FireController-FireDevOps/FireController/internal/core"
)

func (e *Engine) readLaneDiagnosticHTTP(w http.ResponseWriter, r *http.Request) {
	scope, err := e.store.Scope(r, "read")
	if err != nil {
		core.WriteError(w, err)
		return
	}
	query, err := core.QueryKeys(r, "validation_failed", "include_selection")
	if err != nil {
		core.WriteError(w, err)
		return
	}
	if query.Has("include_selection") && query.Get("include_selection") != "true" {
		core.WriteError(w, core.Fail("validation_failed", "Use include_selection=true to add automatic selection state.", http.StatusBadRequest))
		return
	}
	read := e.ReadLaneDiagnostic
	if query.Get("include_selection") == "true" {
		read = e.ReadLaneDiagnosticSelection
	}
	out, err := read(r.Context(), scope, r.PathValue("channel"))
	if err != nil {
		core.WriteError(w, err)
		return
	}
	core.WriteJSON(w, http.StatusOK, out)
}
