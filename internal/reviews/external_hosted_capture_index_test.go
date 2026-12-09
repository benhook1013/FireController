package reviews

import (
	"context"
	"database/sql"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/benhook1013/FireController/internal/core"
)

func TestExternalHostedCaptureProofSeeksExactSnapshotAndRevision(t *testing.T) {
	f := newAPIFixture(t)
	historyObservationPost(t, f, reviewRequest(0, []PullInput{nativePull(1)}), "indexed-observer-initial")
	externalInit(t, f)
	run := externalRun(1)
	capture := externalMustPublish(t, f, run)

	if err := f.store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
		scope := core.Scope{ProjectID: f.project, PrincipalID: "synthetic-observer"}
		for i := 0; i < 256; i++ {
			if err := core.AppendEvent(ctx, tx, scope, "job.updated", fmt.Sprintf("job-%d", i), 1, map[string]any{}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	pending, err := PendingExternalHosted(t.Context(), f.store.DB(), f.project, 701, 1, 1)
	if want := []string{ExternalHostedRunID(f.project, run.SourceRunID)}; err != nil || !reflect.DeepEqual(pending, want) {
		t.Fatalf("pending observer proof=%v, want %v, err=%v", pending, want, err)
	}
	rows, err := f.store.DB().QueryContext(t.Context(),
		`EXPLAIN QUERY PLAN SELECT `+externalHostedCaptureProof+`
		FROM (SELECT ? AS project_id, ? AS snapshot_id, ? AS revision) s
		CROSS JOIN (SELECT ? AS pull_number) v`, f.project, capture.ID, capture.Revision, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(plan, "\n"); !strings.Contains(got, "SEARCH e USING INDEX "+core.EventReviewObservedIndexName) ||
		!strings.Contains(got, "(project_id=? AND resource_id=? AND revision=?)") {
		t.Fatalf("observer proof did not seek all three indexed columns: %v", plan)
	}
}
