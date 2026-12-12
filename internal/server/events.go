package server

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/FireController-FireDevOps/FireController/internal/core"
)

func (a *api) messageEvents(w http.ResponseWriter, r *http.Request) {
	w.Header().Add("Vary", core.InboxOriginHeader)
	r = r.WithContext(core.WithControllerInbox(r.Context(), core.RequestsControllerInbox(r)))
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	r = r.WithContext(ctx)
	scope, err := a.store.Scope(r, "read")
	if err != nil {
		core.WriteError(w, err)
		return
	}
	invalid := core.Fail("validation_failed", "Use cursor, limit, optional wait_ms 0-4000, include_assignments true|false and include_ready true|false once each for the selected worker's feed.", 400)
	if len(r.URL.RawQuery) > 16<<10 {
		core.WriteError(w, invalid)
		return
	}
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		core.WriteError(w, invalid)
		return
	}
	for name, values := range query {
		if len(values) != 1 || (name != "cursor" && name != "limit" && name != "wait_ms" && name != "include_assignments" && name != "include_ready") {
			core.WriteError(w, invalid)
			return
		}
	}
	includeAssignments, includeReady, err := assignmentSelection(query)
	if err != nil {
		core.WriteError(w, err)
		return
	}
	limit, err := core.PageLimit(r)
	if err != nil {
		core.WriteError(w, err)
		return
	}
	wait := 0
	if values, present := query["wait_ms"]; present {
		wait, err = strconv.Atoi(values[0])
		if err != nil || wait < 0 || wait > 4000 {
			core.WriteError(w, invalid)
			return
		}
	}
	page, err := a.store.MessageEvents(ctx, scope, query.Get("cursor"), limit, time.Duration(wait)*time.Millisecond, includeAssignments, includeReady)
	complete(w, page, err)
}

// assignmentSelection reads include_assignments and include_ready. Ready-job
// events (job.ready) are a subset of assignment attention, so include_ready=true
// requires include_assignments=true.
func assignmentSelection(query url.Values) (assignments, ready bool, err error) {
	flag := func(name string) (bool, error) {
		values, present := query[name]
		if !present {
			return false, nil
		}
		if len(values) != 1 || values[0] != "true" && values[0] != "false" {
			return false, core.Fail("validation_failed", "Use "+name+"=true or false once.", 400)
		}
		return values[0] == "true", nil
	}
	if assignments, err = flag("include_assignments"); err != nil {
		return false, false, err
	}
	if ready, err = flag("include_ready"); err != nil {
		return false, false, err
	}
	if ready && !assignments {
		return false, false, core.Fail("validation_failed", "include_ready=true needs include_assignments=true.", 400)
	}
	return assignments, ready, nil
}
