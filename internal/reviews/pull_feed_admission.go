package reviews

import (
	"net/http"

	"github.com/FireController-FireDevOps/FireController/internal/core"
)

// pullFeedSlots bounds concurrent per-PR run and attempt history reads. The
// review queue page draws one lane per queued PR and refreshes them together;
// unbounded, one open page took every SQLite reader and starved review
// preparation (held preparation_source_resolution_overloaded). Waiting here
// holds no reader. Three keeps lanes quick while leaving most of the pool to
// background work.
var pullFeedSlots = make(chan struct{}, 3)

func pullFeedAdmission(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		select {
		case pullFeedSlots <- struct{}{}:
		case <-r.Context().Done():
			core.WriteError(w, core.Fail("overloaded", "Review history reads are busy; retry shortly.", 503))
			return
		}
		defer func() { <-pullFeedSlots }()
		next(w, r)
	}
}
