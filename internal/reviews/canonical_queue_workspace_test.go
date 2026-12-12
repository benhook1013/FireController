package reviews

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/FireController-FireDevOps/FireController/internal/core"
)

func TestCanonicalQueueWorkspacePinsLegacyPlacementAndUsesOneCurrentOrder(t *testing.T) {
	f := newAPIFixture(t)
	base := importBase(f)
	if _, err := f.store.DB().Exec(`CREATE TABLE review_execution_config(project_id TEXT NOT NULL,
 revision INTEGER NOT NULL,body_json TEXT NOT NULL, PRIMARY KEY(project_id,revision))`); err != nil {
		t.Fatal(err)
	}
	pulls := []PullInput{samplePull(10, "Merged history"), samplePull(20, "Retired"), samplePull(30, "Open"), samplePull(40, "Open tail")}
	for i := 1; i < len(pulls); i++ {
		pulls[i].State = "open"
	}
	f.observe(t, reviewRequest(0, pulls), "canonical-legacy-seed")
	if got := queueEditHTTP(f, queueEditRequest(1, nil, []RetiredPull{{Number: 20, Reason: "defunct"}}), "canonical-gap"); got.Code != http.StatusCreated {
		t.Fatal(got.Code, got.Body.String())
	}
	read := func(path string) QueueResponse {
		t.Helper()
		var out QueueResponse
		response := f.call(http.MethodGet, base+path, f.readToken, "", nil)
		if err := json.Unmarshal(response.Body.Bytes(), &out); response.Code != http.StatusOK || err != nil {
			t.Fatal(response.Code, response.Body.String(), err)
		}
		return out
	}
	numbers := func(queue QueueResponse) []int64 {
		out := make([]int64, 0, len(queue.Items))
		for _, item := range queue.Items {
			out = append(out, item.Number)
		}
		return out
	}
	legacy := read("/queue?limit=2")
	if !slices.Equal(numbers(legacy), []int64{10, 30}) || legacy.Cursor == "" {
		t.Fatal(legacy)
	}
	if err := MigrateQueueMembership(t.Context(), f.store); err != nil {
		t.Fatal(err)
	}
	if err := EnsureSchema(t.Context(), f.store); err != nil {
		t.Fatal("restart rejected migrated workspace", err)
	}
	if got := read("/queue?cursor=" + url.QueryEscape(legacy.Cursor)); got.SnapshotID != legacy.SnapshotID || !slices.Equal(numbers(got), []int64{40}) {
		t.Fatal("legacy cursor lost its tail across a retired position", got)
	}
	var physicalFlag int
	if err := f.store.DB().QueryRow(`SELECT count(*) FROM pragma_table_info('review_pull_versions') WHERE name='delivery_selected'`).Scan(&physicalFlag); err != nil || physicalFlag != 0 {
		t.Fatal("selection flag remains physically stored", physicalFlag, err)
	}
	edit := queueEditRequest(2, nil, nil)
	edit.Order = []int64{40, 10}
	if got := queueEditHTTP(f, edit, "canonical-standalone-order"); got.Code != http.StatusCreated {
		t.Fatal(got.Code, got.Body.String())
	}
	if got := numbers(read("/queue")); !slices.Equal(got, []int64{40, 30, 10}) {
		t.Fatal("standalone workspace did not apply canonical order", got)
	}
	transferApplyFor(t, f, transferRequest(3, TransferGroup{Source: "canonical-import", Pulls: []PullInput{transferAdmissionPull(60)}}), "canonical-standalone-transfer")
	if got := numbers(read("/queue")); !slices.Equal(got, []int64{40, 30, 10, 60}) {
		t.Fatal("standalone transfer did not use the canonical queue", got)
	}

	// Configure and publish through the same transaction; later scheduling
	// replacements with unchanged catalog facts still publish a queue snapshot.
	scope := transferTestScope(t, f)
	configure := func(revision int64, previous, current []int64) {
		t.Helper()
		_, err := f.store.Mutate(t.Context(), scope, core.Mutation{Operation: "test.canonical.configure", Target: "workspace", Key: fmt.Sprintf("setup-%d", revision), Request: current}, func(ctx context.Context, tx *sql.Tx) (any, error) {
			body, err := StoredQueueConfiguration(ctx, tx, f.project, mustJSON(map[string]any{"queue": current}), current)
			if err != nil {
				return nil, err
			}
			if _, err := tx.ExecContext(ctx, "INSERT INTO review_execution_config VALUES(?,?,?)", f.project, revision, body); err != nil {
				return nil, err
			}
			return PublishExecutionQueue(ctx, tx, scope, previous, current, 0)
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	configure(1, nil, []int64{10, 30, 40, 50})
	configured := read("/queue")
	if !slices.Equal(numbers(configured), []int64{10, 30, 40, 50}) || configured.Items[0].State != "merged" || configured.Items[3].State != "unknown" {
		t.Fatal("enrollment did not retain history and project a new placeholder", configured)
	}
	deniedOrder := queueEditRequest(configured.Revision, nil, nil)
	deniedOrder.Order = []int64{40, 30}
	for i, req := range []QueueEditRequest{
		deniedOrder,
		queueEditRequest(configured.Revision, nil, []RetiredPull{{Number: 30, Reason: "defunct"}}),
	} {
		got := queueEditHTTP(f, req, fmt.Sprintf("canonical-deny-%d", i))
		if got.Code != http.StatusConflict || !strings.Contains(got.Body.String(), "execution_queue_membership_required") {
			t.Fatal("editorial route allowed a second membership authority", got.Code, got.Body.String())
		}
	}
	if got := f.call(http.MethodPost, base+"/observations", f.admin, "canonical-omission", reviewRequest(configured.Revision, []PullInput{pulls[0]})); got.Code != http.StatusConflict || !strings.Contains(got.Body.String(), "execution_queue_membership_required") {
		t.Fatal("full observation can hide scheduled PRs", got.Code, got.Body.String())
	}
	metadata := queueEditRequest(configured.Revision, []QueuePullInput{{Number: 40, Title: "Updated open tail", State: "open", CIState: "unknown", Mergeability: "unknown"}}, nil)
	if got := queueEditHTTP(f, metadata, "canonical-metadata"); got.Code != http.StatusCreated {
		t.Fatal(got.Code, got.Body.String())
	}
	if got := read("/queue"); !slices.Equal(numbers(got), numbers(configured)) || got.Items[2].Title != metadata.Queue[0].Title {
		t.Fatal("metadata update changed membership or lost facts", got)
	}
	transferApplyFor(t, f, transferRequest(configured.Revision+1, TransferGroup{Source: "canonical-import", Pulls: []PullInput{transferAdmissionPull(70)}}), "canonical-configured-transfer")
	if got := numbers(read("/queue")); !slices.Equal(got, numbers(configured)) {
		t.Fatal("history transfer changed configured membership", got)
	}
	if got := f.call(http.MethodGet, base+"/pulls/70", f.readToken, "", nil); got.Code != http.StatusOK {
		t.Fatal("transfer did not retain its review-only metadata", got.Code, got.Body.String())
	}
	var mismatched int
	if err := f.store.DB().QueryRow(`SELECT count(*) FROM review_workspace w JOIN review_queue_snapshots s ON s.project_id=w.project_id AND s.snapshot_id=w.snapshot_id
 JOIN review_execution_config c ON c.project_id=w.project_id AND c.revision=1 WHERE json_extract(c.body_json,'$.queue')<>s.queue_version`).Scan(&mismatched); err != nil || mismatched != 0 {
		t.Fatal("configuration and workspace have different canonical references", mismatched, err)
	}
	configure(2, []int64{10, 30, 40, 50}, []int64{})
	if got := read("/queue"); !got.Configured || len(got.Items) != 0 || got.Revision <= configured.Revision {
		t.Fatal("empty replacement did not advance the queue snapshot", got)
	}
	if got := f.call(http.MethodGet, base+"/pulls/10", f.readToken, "", nil); got.Code != http.StatusOK {
		t.Fatal("enrollment replacement erased direct retained history", got.Code, got.Body.String())
	}
}
