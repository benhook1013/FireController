package reviewexec

import (
	"context"
	"database/sql"
	"net/http"
	"time"

	"github.com/FireController-FireDevOps/FireController/internal/core"
)

// incomingRoutesHeader opts a wait response into open incoming-route counts.
// Strict older clients never send it, so their response shapes stay unchanged.
const incomingRoutesHeader = "X-FC-Incoming-Routes"

func incomingRoutesRequested(r *http.Request) bool {
	return len(r.Header.Values(incomingRoutesHeader)) == 1 && r.Header.Get(incomingRoutesHeader) == "1"
}

// readIncomingRouteAttention reports open incoming routes (undecided, or
// accepted without fix proof) for each PR that has any. It runs after the wait
// itself has finished, under its own short deadline, and is best effort: a
// failed or invalidated read leaves the PR out rather than failing the wait.
func (e *Engine) readIncomingRouteAttention(ctx context.Context, scope core.Scope, numbers []int64) map[int64]int64 {
	if len(numbers) == 0 || len(numbers) > 100 {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	var counts map[int64]*int64
	if e.store.Read(ctx, scope, func(ctx context.Context, tx *sql.Tx) error {
		var err error
		counts, err = readIncomingRouteProgress(ctx, tx, scope.ProjectID, numbers)
		return err
	}) != nil {
		return nil
	}
	out := map[int64]int64{}
	for number, count := range counts {
		if count != nil && *count > 0 {
			out[number] = *count
		}
	}
	return out
}
