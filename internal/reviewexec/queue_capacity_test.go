package reviewexec

import (
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/FireController-FireDevOps/FireController/internal/githubhook"
	"github.com/FireController-FireDevOps/FireController/internal/reviews"
)

func TestQueueCapacityPreservesMergedHistoryAndQueuedPrefix(t *testing.T) {
	f := queueEnrollmentFixture(t)
	queue := make([]int64, 100)
	for i := range queue {
		queue[i] = int64(i + 1)
	}
	configureQueue(t, f, 0, queue...)
	queued := f.enqueue(t, attemptProject, "capacity-existing", "hosted", 2, 1)
	// The old compactor skipped reclamation while any selection was queued.
	if _, err := f.store.DB().Exec(`INSERT INTO workers(project_id,id,name) VALUES(?,'selection-worker','Selector')`, attemptProject); err != nil {
		t.Fatal(err)
	}
	selection, _ := selectionEnqueue(t, f, "capacity-pending-selection", "cli", nil)
	p := projectionPull(1)
	p.State = "merged"
	q := projectionPull(3)
	q.State = "merged"
	for _, pull := range []reviews.PullInput{p, q} {
		key := "capacity-merge-" + strconv.FormatInt(pull.Number, 10)
		rev := configuredQueue(t, f).Revision
		reply := f.request("POST", "/api/v1/projects/"+attemptProject+"/reviews/queue/edits", f.admin, key, encoded(reviews.QueueEditRequest{ExpectedRevision: &rev, RepositoryID: 801, Source: "fixture", Retired: []reviews.RetiredPull{}, Queue: []reviews.QueuePullInput{{Number: pull.Number, Title: pull.Title, State: pull.State, HeadSHA: pull.HeadSHA, BaseSHA: pull.BaseSHA, BaseRef: pull.BaseRef, CIState: pull.CIState, Mergeability: pull.Mergeability}}}))
		if reply.Code != http.StatusCreated {
			t.Fatal(reply.Code, reply.Body.String())
		}
	}
	got := queueChangeHTTP(t, f, f.writer, "capacity-add", "add", QueueChange{ExpectedConfigurationRevision: 1, PullNumber: 101})
	if got.Revision != 2 {
		t.Fatal(got)
	}
	got = queueChangeHTTP(t, f, f.writer, "capacity-add-next", "add", QueueChange{ExpectedConfigurationRevision: 2, PullNumber: 102})
	if got.Revision != 3 {
		t.Fatal(got)
	}
	c, err := f.e.ReadExecutionConfiguration(t.Context(), f.scope(t, attemptProject, f.writer, false))
	if err != nil || len(c.Queue) != 102 || !slices.Equal(c.Queue[:100], queue) || !slices.Equal(c.Queue[100:], []int64{101, 102}) {
		t.Fatal(c.Queue, err)
	}
	first := configuredQueue(t, f)
	if !first.HasMore || first.Cursor == "" || first.Items[0].State != "merged" || first.Items[2].State != "merged" {
		t.Fatal("expected both merges and a continuation")
	}
	var tail reviews.QueueResponse
	projectionRead(t, f, "/queue?limit=100&cursor="+url.QueryEscape(first.Cursor), &tail)
	if !slices.Equal(queueNumbers(tail), []int64{101, 102}) || tail.HasMore || tail.SnapshotID != first.SnapshotID {
		t.Fatal("new enrollments were not visible in the pinned second page", tail)
	}
	options, err := lifecycleOptions(nil)
	if err != nil {
		t.Fatal(err)
	}
	s := newLifecycleSchedule(options)
	attachLifecycleHints(t, f, s)
	for _, number := range c.Queue {
		s.due[lifecycleKey{attemptProject, number}] = lifecycleDue{next: options.Now().Add(time.Hour)}
	}
	hintLifecycle(t, f, githubhook.Hint{RepositoryID: 801, PullNumbers: []int64{102}, Metadata: true})
	target, err := f.e.claimLifecycle(t.Context(), s.readers, s)
	if err != nil || target == nil || target.number != 102 || target.hintGeneration != 1 {
		t.Fatal("enrolled tail was skipped by webhook or observer", target, err)
	}
	if attemptCount(t, f.store, `SELECT count(*) FROM review_current_pulls WHERE number=3`) != 1 || attemptCount(t, f.store, `SELECT count(*) FROM review_current_retired WHERE number=3`) != 0 {
		t.Fatal("merged history was discarded")
	}
	o := bindingOperation(t, f, f.scope(t, attemptProject, f.writer, false), queued.ID)
	if o.State != "queued" || o.ConfigurationRevision != 1 {
		t.Fatal(o)
	}
	if run := selectionRead(t, f, selection.ID); run.State != "queued" || run.ConfigurationRevision != 1 {
		t.Fatal("enrollment changed an existing selection's revision or state", run)
	}
	tx, err := f.store.DB().BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	current, revision, err := readConfiguration(t.Context(), tx, attemptProject)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := compatibleQueuedConfiguration(t.Context(), tx, o, current, revision); err != nil || !ok {
		t.Fatal(ok, err)
	}
}

func TestExecutionQueueReadsLargeSavedOrderAcrossConfigurationRevisions(t *testing.T) {
	f := newAttemptFixture(t)
	queue := make([]int64, 3100)
	for i := range queue {
		queue[i] = 2100000000 + int64(i)
	}
	initial := enrollmentConfiguration(0, queue, []string{"hosted"})
	source := encoded(initial)
	if len(source) < 32768 {
		t.Fatal("fixture must cross the old size guards", len(source))
	}
	seedLegacyExecutionConfiguration(t, f, attemptProject, "long-config", initial)
	target := queue[len(queue)-1]
	request := f.enqueue(t, attemptProject, "long-config-review", "hosted", target, 1)
	got := queueChangeHTTP(t, f, f.writer, "large-queue-append", "add", QueueChange{ExpectedConfigurationRevision: 1, PullNumber: target + 1})
	if got.Revision != 2 {
		t.Fatal(got)
	}
	scope := f.scope(t, attemptProject, f.writer, false)
	current, err := f.e.ReadExecutionConfiguration(t.Context(), scope)
	if err != nil || current.Revision != 2 || !slices.Equal(current.Queue, append(slices.Clone(queue), target+1)) {
		t.Fatal("saved queue order unavailable after a narrow edit", err)
	}
	op := bindingOperation(t, f, scope, request.ID)
	tx, err := f.store.DB().BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	c, err := readLifecycleConfiguration(t.Context(), tx, attemptProject)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := compatibleQueuedConfiguration(t.Context(), tx, op, c, current.Revision); err != nil || !ok {
		t.Fatal("appending did not preserve the large predecessor prefix", ok, err)
	}
}
