package retention

import (
	"context"
	"database/sql"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/benhook1013/FireController/internal/core"
	"github.com/benhook1013/FireController/internal/jobs"
	"github.com/benhook1013/FireController/internal/reviews"
)

func TestRetentionPreservesExactMutationReceipt(t *testing.T) {
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "data")
	store, err := core.Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	token, err := os.ReadFile(filepath.Join(dir, "bootstrap-admin.token"))
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequestWithContext(ctx, "POST", "/receipt-probe", nil)
	request.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
	request.Header.Set("X-FC-Instance", store.InstanceID())
	scope, err := store.AdminScope(request)
	if err != nil {
		t.Fatal(err)
	}
	m := core.Mutation{Operation: "retention.probe", Target: "resource", Key: "unchanged-key"}
	calls := 0
	apply := func(context.Context, *sql.Tx) (any, error) {
		calls++
		return map[string]int{"call": calls}, nil
	}
	if _, err := store.Mutate(ctx, scope, m, apply); err != nil {
		t.Fatal(err)
	}
	if replay, err := store.Mutate(ctx, scope, m, apply); err != nil || string(replay) != `{"call":1}` || calls != 1 {
		t.Fatalf("retained exact replay applied twice: calls=%d response=%s err=%v", calls, replay, err)
	}
	if err = reviews.EnsureSchema(ctx, store); err != nil {
		t.Fatal(err)
	}
	if err = jobs.EnsureSchema(ctx, store); err != nil {
		t.Fatal(err)
	}
	if err = store.EnsureIncrementalVacuum(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err = store.DB().ExecContext(ctx, `CREATE TABLE review_selection_decision_history(sequence INTEGER PRIMARY KEY,last_seen_at TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	lease := filepath.Join(retentionLeaseTestDir(t), "phase.lock")
	if err = os.WriteFile(lease, nil, 0600); err != nil {
		t.Fatal(err)
	}
	cfg := Config{Interval: DefaultInterval, ReviewHistory: DefaultHistory, JobHistory: DefaultHistory, Diagnostics: DefaultDiagnostics, PhaseLease: lease}
	if report, skip, err := RunPass(ctx, store, cfg, time.Now().Add(2*DefaultHistory)); err != nil || skip || report.Deleted["receipts"] != 0 {
		t.Fatalf("retention did not preserve receipts: report=%+v skip=%v err=%v", report, skip, err)
	}
	if replay, err := store.Mutate(ctx, scope, m, apply); err != nil || string(replay) != `{"call":1}` || calls != 1 {
		t.Fatalf("old exact replay lost original result: calls=%d response=%s err=%v", calls, replay, err)
	}
}
