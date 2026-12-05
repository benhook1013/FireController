package adoptionholds_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"runtime"
	"sort"
	"strings"
	"testing"
	"time"

	h "github.com/benhook1013/FireController/internal/adoptionholds"
	m "github.com/benhook1013/FireController/internal/adoptionholdsmodel"
	"github.com/benhook1013/FireController/internal/core"
)

type obligationQueryFailure struct {
	h.Query
	match   string
	err     error
	row     bool
	missing bool
}

func (q obligationQueryFailure) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	if strings.Contains(query, q.match) {
		return nil, q.err
	}
	return q.Query.QueryContext(ctx, query, args...)
}

func (q obligationQueryFailure) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	if q.row && strings.Contains(query, q.match) {
		if q.missing {
			return q.Query.QueryRowContext(ctx, query+" AND 0", args...)
		}
		return q.Query.QueryRowContext(ctx, `SELECT * FROM missing_query_failure_fixture`)
	}
	return q.Query.QueryRowContext(ctx, query, args...)
}

func TestReadFactsMissingRetainedRowsRemainProtective(t *testing.T) {
	f := fresh(t)
	f.apply(batch(), "missing-retained-rows")
	for _, stage := range []string{"SELECT id,project_id,namespace", "SELECT repository_id", "SELECT github_repository_id"} {
		q := obligationQueryFailure{Query: f.store.DB(), match: stage, row: true, missing: true}
		_, err := h.ReadFacts(t.Context(), q, "project_one", 3251)
		var failure *core.Error
		if !errors.As(err, &failure) || failure.Code != "storage_unavailable" || !h.IsProjectStateError(err) {
			t.Fatal("missing retained row escaped protection", stage, err)
		}
	}
}

type obligationStorageCode int

func (e obligationStorageCode) Error() string { return "private driver failure" }
func (e obligationStorageCode) Code() int     { return int(e) }

func TestReadFactsPreservesOperationalErrors(t *testing.T) {
	f := fresh(t)
	f.apply(batch(), "query-errors")
	for _, stage := range []string{"SELECT obligation_id", "SELECT project_id,pull_number"} {
		for _, failure := range []error{obligationStorageCode(5), obligationStorageCode(6), context.Canceled, context.DeadlineExceeded, core.Fail("overloaded", "Safe transient failure.", 503), errors.New("private unknown SQL failure")} {
			q := obligationQueryFailure{Query: f.store.DB(), match: stage, err: failure}
			if _, err := h.ReadFacts(t.Context(), q, "project_one", 3251); !errors.Is(err, failure) || h.IsProjectStateError(err) {
				t.Fatalf("%s erased %T: %v", stage, failure, err)
			}
		}
	}
	for _, stage := range []string{"schema:review_adoption_obligations", "SELECT id,project_id,namespace", "SELECT repository_id", "SELECT github_repository_id", "SELECT revision,reason"} {
		t.Run(stage, func(t *testing.T) {
			q := obligationQueryFailure{Query: f.store.DB(), match: stage, row: true}
			_, err := h.ReadFacts(t.Context(), q, "project_one", 3251)
			var code interface{ Code() int }
			if !errors.As(err, &code) || code.Code()&255 != 1 || h.IsProjectStateError(err) {
				t.Fatal("query failure became a retained-data hold", err)
			}
		})
	}
}

func TestReadFactsPreservesIterationFailure(t *testing.T) {
	f := fresh(t)
	f.apply(batch(), "iteration-error")
	// The first row is valid; the driver fails while advancing to the next row.
	// Remove the page suffix so the compound query orders/limits neither arm.
	q := obligationIterationFailure{Query: f.store.DB()}
	rows, err := q.QueryContext(t.Context(), `SELECT obligation_id FROM review_adoption_targets WHERE project_id=? AND pull_number=? AND obligation_id>? ORDER BY obligation_id LIMIT 64`, "project_one", 3251, "")
	if err != nil {
		t.Fatal(err)
	}
	if !rows.Next() {
		rows.Close()
		t.Fatal("fixture failed before its valid row", rows.Err())
	}
	var id string
	if err := rows.Scan(&id); err != nil {
		rows.Close()
		t.Fatal(err)
	}
	if rows.Next() || rows.Err() == nil {
		rows.Close()
		t.Fatal("fixture did not fail during iteration")
	}
	rows.Close()
	_, err = h.ReadFacts(t.Context(), q, "project_one", 3251)
	var code interface{ Code() int }
	if !errors.As(err, &code) || code.Code()&255 != 1 || h.IsProjectStateError(err) {
		t.Fatal("partial row list concealed iteration failure", err)
	}
}

type obligationIterationFailure struct{ h.Query }

func (q obligationIterationFailure) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	if strings.Contains(query, "SELECT obligation_id") {
		query = strings.TrimSuffix(query, " ORDER BY obligation_id LIMIT 64") + ` UNION ALL SELECT abs(-9223372036854775808)`
	}
	return q.Query.QueryContext(ctx, query, args...)
}

func TestReadFactsStoredValueCorruptionRemainsProtective(t *testing.T) {
	for _, tc := range []struct {
		name, statement string
		args            []any
	}{
		{"mismatched-source-key", `DROP TRIGGER review_adoption_originals_immutable; UPDATE review_adoption_obligations SET source_key=source_key||'wrong'`, nil},
		{"blob-source-key", `DROP TRIGGER review_adoption_originals_immutable; UPDATE review_adoption_obligations SET source_key=CAST(source_key AS BLOB)`, nil},
		{"oversized-original", `DROP TRIGGER review_adoption_originals_immutable; UPDATE review_adoption_obligations SET original_json=?`, []any{strings.Repeat("x", 65537)}},
		{"nonnumeric-source-epoch", `UPDATE review_adoption_sources SET revision='broken'`, nil},
		{"nonnumeric-domain-version", `UPDATE metadata SET value='broken' WHERE key='schema:review_adoption_obligations'`, nil},
		{"missing-domain-table", `ALTER TABLE review_adoption_retargets RENAME TO missing_adoption_retargets`, nil},
		{"noncanonical-domain-version", `UPDATE metadata SET value='01' WHERE key='schema:review_adoption_obligations'`, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := fresh(t)
			f.apply(batch(), "stored-corruption")
			f.exec(tc.statement, tc.args...)
			if tc.name == "oversized-original" {
				var body sql.NullString
				if err := f.store.DB().QueryRow(`SELECT CASE WHEN length(CAST(original_json AS BLOB))<=65536 THEN original_json END FROM review_adoption_obligations LIMIT 1`).Scan(&body); err != nil || body.Valid {
					t.Fatal("fixture did not exercise SQL NULL", body.Valid, err)
				}
			}
			_, err := h.ReadFacts(t.Context(), f.store.DB(), "project_one", 3251)
			var failure *core.Error
			if !errors.As(err, &failure) || failure.Code != "storage_unavailable" {
				t.Fatal("malformed stored value escaped protective classification", err)
			}
			wantLocal := !strings.Contains(tc.name, "domain")
			if h.IsProjectStateError(err) != wantLocal {
				t.Fatal("project corruption and shared schema failure were conflated", err)
			}
		})
	}
}

func TestVerifyRetainedSourceSeparatesQueryFailureAndOversizedBody(t *testing.T) {
	f := fresh(t)
	f.apply(batch(), "retained-source-boundary")
	state, err := h.ReadSource(t.Context(), f.store.DB(), "project_one", "sealed-source")
	if err != nil {
		t.Fatal(err)
	}
	q := obligationQueryFailure{Query: f.store.DB(), match: "CASE WHEN length(CAST(batch_json", row: true}
	err = h.VerifyRetainedSource(t.Context(), q, "project_one", state.Source, state.Revision)
	var code interface{ Code() int }
	if !errors.As(err, &code) || code.Code()&255 != 1 || h.IsProjectStateError(err) {
		t.Fatal("retained provenance query failure became corruption", err)
	}
	f.exec(`DROP TRIGGER review_adoption_imports_immutable; UPDATE review_adoption_imports SET batch_json=?`, strings.Repeat("x", 262145))
	err = h.VerifyRetainedSource(t.Context(), f.store.DB(), "project_one", state.Source, state.Revision)
	var failure *core.Error
	if !errors.As(err, &failure) || failure.Code != "storage_unavailable" || !h.IsProjectStateError(err) {
		t.Fatal("oversized retained provenance lost protective classification", err)
	}
}

func TestRetargetAggregateStoredTypesRemainProtective(t *testing.T) {
	for _, tc := range []struct {
		name, storedType string
		value            any
	}{
		{"text", "text", "broken"},
		{"blob", "blob", []byte("broken")},
		{"numeric-blob", "blob", []byte("2")},
		{"real", "real", 2.5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := fresh(t)
			id := retargetRoute(t, f, []int64{2898, 3105}, []string{"target-pr:3105"})
			decode[map[string]any](t, f.call("POST", base+"/"+id+"/retarget", f.token, "worker_one", "retarget-aggregate", retargetInput(1, 3341)), 200)
			f.exec(`DROP TRIGGER review_adoption_retargets_immutable`)
			f.exec(`UPDATE review_adoption_retargets SET revision=? WHERE obligation_id=?`, tc.value, id)
			var storedType string
			if err := f.store.DB().QueryRow(`SELECT typeof(revision) FROM review_adoption_retargets WHERE obligation_id=?`, id).Scan(&storedType); err != nil || storedType != tc.storedType {
				t.Fatal("fixture did not retain malformed revision type", storedType, err)
			}
			for _, read := range []struct {
				name string
				call func() error
			}{
				{"facts", func() error { _, err := h.ReadFacts(t.Context(), f.store.DB(), "project_one", 3341); return err }},
				{"admission", func() error { _, err := h.HasOpen(t.Context(), f.store.DB(), "project_one", 3341); return err }},
			} {
				t.Run(read.name, func(t *testing.T) {
					var failure *core.Error
					if err := read.call(); !errors.As(err, &failure) || failure.Code != "storage_unavailable" || !h.IsProjectStateError(err) {
						t.Fatal("corrupt aggregate escaped protective classification", err)
					}
				})
			}
		})
	}
}

func TestRetargetAggregatePreservesQueryFailure(t *testing.T) {
	f := fresh(t)
	id := retargetRoute(t, f, []int64{2898, 3105}, []string{"target-pr:3105"})
	decode[map[string]any](t, f.call("POST", base+"/"+id+"/retarget", f.token, "worker_one", "retarget-query-failure", retargetInput(1, 3341)), 200)
	q := obligationQueryFailure{Query: f.store.DB(), match: "SELECT count(*),COALESCE(min(revision)", row: true}
	for _, read := range []func() error{
		func() error { _, err := h.ReadFacts(t.Context(), q, "project_one", 3341); return err },
		func() error { _, err := h.HasOpen(t.Context(), q, "project_one", 3341); return err },
	} {
		var code interface{ Code() int }
		if err := read(); !errors.As(err, &code) || code.Code()&255 != 1 || h.IsProjectStateError(err) {
			t.Fatal("aggregate query failure became a retained-data hold", err)
		}
	}
}

func TestProjectStateMarkerPreservesContextAndTransactionFailures(t *testing.T) {
	f := fresh(t)
	f.apply(batch(), "project-marker-operational-errors")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := h.ReadFacts(ctx, f.store.DB(), "project_one", 3251); !errors.Is(err, context.Canceled) || h.IsProjectStateError(err) {
		t.Fatal("cancelled SQLite read became project corruption", err)
	}
	tx, err := f.store.DB().BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if _, err := h.ReadFacts(t.Context(), tx, "project_one", 3251); !errors.Is(err, sql.ErrTxDone) || h.IsProjectStateError(err) {
		t.Fatal("completed SQLite transaction became project corruption", err)
	}
	for _, err := range []error{nil, core.Fail("storage_unavailable", "Shared storage failure.", 500), core.Fail("not_found", "Unrelated missing resource.", 404), context.DeadlineExceeded, sql.ErrTxDone} {
		if h.IsProjectStateError(err) {
			t.Fatal("unvalidated failure received project classification", err)
		}
	}
}

// Opt-in synthetic measurement; no serving state or provider operations.
func TestSyntheticResolvedHistoryAdmissionCost(t *testing.T) {
	if os.Getenv("FC_ADOPTION_COST_BENCH") != "1" || testing.Short() {
		t.Skip("opt-in synthetic scaling measurement")
	}
	for _, scenario := range []struct{ n, depth int }{{0, 1}, {100, 1}, {1000, 1}, {5000, 1}, {1000, 5}, {1000, 20}} {
		t.Run(fmt.Sprintf("records%d-depth%d", scenario.n, scenario.depth), func(t *testing.T) {
			f := fresh(t)
			targets := make([]int64, scenario.depth)
			for i := range targets {
				targets[i] = 3251 + int64(i)
			}
			setup := time.Now()
			for offset := 0; offset < scenario.n; offset += 100 {
				b := batch()
				b.Source.Namespace = fmt.Sprintf("cost-source-%04d", offset/100)
				b.Obligations = nil
				for j := offset; j < offset+100 && j < scenario.n; j++ {
					b.Obligations = append(b.Obligations, m.Obligation{SourceKey: fmt.Sprintf("cost-%05d", j), Kind: "finding", AffectedPullNumbers: targets, Summary: "Synthetic retained history", Evidence: []string{}, OriginalStatus: "open"})
				}
				f.apply(b, fmt.Sprintf("cost-apply-%d", offset))
			}
			rows, err := f.store.DB().Query(`SELECT id FROM review_adoption_obligations ORDER BY id`)
			if err != nil {
				t.Fatal(err)
			}
			var ids []string
			for rows.Next() {
				var id string
				if err := rows.Scan(&id); err != nil {
					t.Fatal(err)
				}
				ids = append(ids, id)
			}
			if err := rows.Err(); err != nil {
				t.Fatal(err)
			}
			rows.Close()
			one := int64(1)
			for i, id := range ids {
				decode[map[string]any](t, f.call("POST", base+"/"+id+"/resolve", f.token, "worker_one", fmt.Sprintf("cost-resolve-%d", i), m.ResolveRequest{ExpectedRevision: &one, Reason: "Synthetic resolved fixture", Evidence: []string{"synthetic:proof"}}), 200)
			}
			setupMS := float64(time.Since(setup).Microseconds()) / 1000
			// Warm once, then independently revalidate each ancestor on each sample.
			for _, pull := range targets {
				if open, err := h.HasOpen(t.Context(), f.store.DB(), "project_one", pull); err != nil || open {
					t.Fatal(open, err)
				}
			}
			var durations []float64
			var allocated uint64
			var counted *obligationCountingQuery
			for sample := 0; sample < 5; sample++ {
				runtime.GC()
				var before, after runtime.MemStats
				runtime.ReadMemStats(&before)
				q := &obligationCountingQuery{DB: f.store.DB()}
				ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
				start := time.Now()
				for _, pull := range targets {
					if open, err := h.HasOpen(ctx, q, "project_one", pull); err != nil || open {
						cancel()
						t.Fatal(open, err)
					}
				}
				durations = append(durations, float64(time.Since(start).Microseconds())/1000)
				cancel()
				runtime.ReadMemStats(&after)
				allocated += after.TotalAlloc - before.TotalAlloc
				counted = q
			}
			sort.Float64s(durations)
			out := map[string]any{"records": scenario.n, "ancestors": scenario.depth, "samples": 5, "min_ms": durations[0], "median_ms": durations[2], "max_ms": durations[4], "mean_allocated_bytes": allocated / 5, "original_reads": counted.originals, "target_reads": counted.targets, "resolution_reads": counted.resolutions, "source_reads": counted.source, "setup_ms": setupMS, "go": runtime.Version(), "gomaxprocs": runtime.GOMAXPROCS(0), "num_cpu": runtime.NumCPU()}
			b, _ := json.Marshal(out)
			t.Log("ADMISSION_COST " + string(b))
		})
	}
}
