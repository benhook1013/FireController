package reviews

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

func setTopologyBranches(t *testing.T, f *apiFixture, branches map[int64]PullBranches) {
	t.Helper()
	for number, value := range branches {
		var state, raw string
		if err := f.store.DB().QueryRow(`SELECT state,metadata_json FROM review_pull_versions WHERE project_id=? AND number=?`, f.project, number).Scan(&state, &raw); err != nil {
			t.Fatal(err)
		}
		metadata, err := ReadPullMetadata(raw, state)
		if err != nil {
			t.Fatal(err)
		}
		metadata.Branches = &value
		body, err := json.Marshal(metadata)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = f.store.DB().Exec(`UPDATE review_pull_versions SET metadata_json=? WHERE project_id=? AND number=?`, string(body), f.project, number); err != nil {
			t.Fatal(err)
		}
	}
}

func publishTopologyFacts(t *testing.T, f *apiFixture, pulls ...PullInput) SourcePublication {
	t.Helper()
	numbers := make([]int64, 0, len(pulls))
	for i := range pulls {
		numbers = append(numbers, pulls[i].Number)
		pulls[i].Complete, pulls[i].CIState, pulls[i].Mergeability, pulls[i].MergeStateStatus = false, "", "", ""
	}
	receipt, err := sourcePublish(f, sourcePins(t, f, numbers...), pulls...)
	if err != nil || receipt.ID == "" || len(receipt.InvalidPulls) != 0 {
		t.Fatalf("publish branch facts: %+v, %v", receipt, err)
	}
	return receipt
}

func TestQueueTopologyBeforePaging(t *testing.T) {
	f := newAPIFixture(t)
	nodes := []struct {
		number     int64
		head, base string
		draft      bool
	}{
		{3427, "root", "develop", false}, {3408, "first", "root", false},
		{3424, "second", "root", false}, {3410, "receiving", "first", false},
		{3438, "donor", "unenrolled", true}, {3417, "standalone", "develop", false},
		{3435, "future", "first", true}, {3425, "second-child", "second", false},
	}
	pulls := []PullInput{}
	for _, n := range nodes {
		p := samplePull(n.number, n.head)
		p.State, p.BaseRef = "open", n.base
		pulls = append(pulls, p)
	}
	for i, n := range []int64{3433, 3430} {
		p := samplePull(n, "merged")
		p.MergedAt = time.Now().UTC().Add(-time.Duration(i) * time.Second).Format(time.RFC3339Nano)
		pulls = append(pulls, p)
	}
	f.observe(t, reviewRequest(0, pulls), "topology-fixture")
	facts := slices.Clone(pulls[:len(nodes)])
	for i, n := range nodes {
		facts[i].IsDraft = &n.draft
		facts[i].Branches = &PullBranches{HeadRepositoryID: 701, HeadRef: n.head, DeliveryRef: "develop"}
	}
	publishTopologyFacts(t, f, facts...)
	get := func(cursor string) QueueResponse {
		r := httptest.NewRequest(http.MethodGet, "/api/v1/projects/"+f.project+"/reviews/queue?view=recent&limit=3"+cursor, nil)
		r.Header.Set("Authorization", "Bearer "+f.readToken)
		r.Header.Set("X-FC-Queue-Topology", "v1")
		w := httptest.NewRecorder()
		f.mux.ServeHTTP(w, r)
		var page QueueResponse
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &page) != nil {
			t.Fatalf("queue: %d %s", w.Code, w.Body.String())
		}
		return page
	}
	var all []int64
	parents := map[int64]int64{}
	seen := map[string]bool{}
	for cursor, requests := "", 0; ; requests++ {
		if requests >= len(pulls) {
			t.Fatal("topology paging exceeded its fixture size")
		}
		page := get(cursor)
		if page.HeadPosition == nil || *page.HeadPosition != 2 {
			t.Fatal("wrong display head", page.HeadPosition)
		}
		for _, p := range page.Items {
			if p.QueuePosition == nil || *p.QueuePosition != len(all) {
				t.Fatal("wrong display position", p)
			}
			all = append(all, p.Number)
			if p.ParentPullNumber != 0 {
				parents[p.Number] = p.ParentPullNumber
			}
		}
		if !page.HasMore {
			break
		}
		if len(page.Items) == 0 {
			t.Fatal("topology returned an empty page without completing")
		}
		cursor = "&cursor=" + requireQueueContinuation(t, seen, page.Cursor)
	}
	if want := []int64{3433, 3430, 3417, 3427, 3408, 3410, 3438, 3435, 3424, 3425}; !slices.Equal(all, want) {
		t.Fatalf("ordered %v want %v", all, want)
	}
	r := httptest.NewRequest(http.MethodGet, "/api/v1/projects/"+f.project+"/reviews/pulls/3410", nil)
	r.Header.Set("Authorization", "Bearer "+f.readToken)
	w := httptest.NewRecorder()
	f.mux.ServeHTTP(w, r)
	var detail PullResponse
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &detail) != nil || detail.Pull.ParentPullNumber != 3408 {
		t.Fatalf("detail lost parent: %d %s", w.Code, w.Body.String())
	}
	if parents[3410] != 3408 || parents[3424] != 3427 || parents[3435] != 3408 || parents[3438] != 0 || parents[3417] != 0 {
		t.Fatal("invalid parent display", parents)
	}
}

func TestQueueTopologyKeepsUnknownAndForksConservative(t *testing.T) {
	ready := false
	node := func(n, repo int64, head, base string) queueNode {
		return queueNode{number: n, state: "open", base: base, metadata: PullDisplayMetadata{IsDraft: &ready, Branches: &PullBranches{HeadRepositoryID: repo, HeadRef: head, DeliveryRef: "develop"}}}
	}
	fork := node(3, 22, "same", "develop")
	root := node(1, 7, "same", "develop")
	child := node(2, 7, "child", "same")
	order, parents, ok := topologyOrders([]queueNode{root, child, fork}, 7)
	if !ok || parents[2] != 1 || order[0].number != 3 {
		t.Fatal(order, parents, ok)
	}
	if _, _, ok = topologyOrders([]queueNode{child, fork}, 7); ok {
		t.Fatal("fork branch treated as same-repository parent")
	}
	missing := root
	missing.metadata.Branches = nil
	if _, _, ok = topologyOrders([]queueNode{missing, child, fork}, 7); ok {
		t.Fatal("missing facts promoted a standalone")
	}
}

func TestParentDisplaySurvivesUnrelatedIncompleteTopology(t *testing.T) {
	draft := false
	nodes := []queueNode{
		{number: 3427, state: "open", base: "develop", metadata: PullDisplayMetadata{IsDraft: &draft, Branches: &PullBranches{HeadRepositoryID: 701, HeadRef: "codex/gameplay-region-owner-handoff-20261114", DeliveryRef: "develop"}}},
		{number: 3408, state: "open", base: "codex/gameplay-region-owner-handoff-20261114", metadata: PullDisplayMetadata{IsDraft: &draft}},
		{number: 9999, state: "unknown", base: "unknown"},
	}
	ordered, parents := orderedRecentNodes(nodes, 701, time.Now())
	if parents[3408] != 3427 {
		t.Fatalf("lost proven parent: %v", parents)
	}
	if ordered[0].number != 3427 || ordered[1].number != 3408 || ordered[2].number != 9999 {
		t.Fatal("changed fallback order", ordered)
	}
	nodes = append(nodes, queueNode{number: 123, state: "open", metadata: nodes[0].metadata})
	if p := displayParents(nodes, 701); p[3408] != 0 {
		t.Fatal("ambiguous parent", p)
	}
	if p := displayParents(nodes[:2], 702); p[3408] != 0 {
		t.Fatal("cross repository parent", p)
	}
}

func TestParentDisplayFallbackBoundaries(t *testing.T) {
	parent := queueNode{number: 1, state: "open", base: "develop", metadata: PullDisplayMetadata{Branches: &PullBranches{HeadRepositoryID: 7, HeadRef: "feature", DeliveryRef: "develop"}}}
	child := queueNode{number: 2, state: "open", base: "feature"}
	for _, state := range []string{"closed", "merged", "unknown"} {
		p := parent
		p.state = state
		if got := displayParents([]queueNode{p, child}, 7); got[2] != 0 {
			t.Fatal(state, got)
		}
	}
	self := parent
	self.base = "feature"
	if got := displayParents([]queueNode{self}, 7); got[1] != 0 {
		t.Fatal("self", got)
	}
	duplicate := parent
	duplicate.number = 3
	third := parent
	third.number = 4
	if got := displayParents([]queueNode{parent, duplicate, third, child}, 7); got[2] != 0 {
		t.Fatal("third duplicate", got)
	}
	parent.metadata.Branches.HeadRef = "develop"
	child.base = "develop"
	if got := displayParents([]queueNode{parent, child}, 7); got[2] != 0 {
		t.Fatal("delivery base with missing child identity", got)
	}
}

func TestParentBaseMovedProjectionUsesFullSnapshotAndPreservesOtherFacts(t *testing.T) {
	f := newAPIFixture(t)
	sha := func(c byte) string { return strings.Repeat(string(c), 40) }
	child := samplePull(2, "moved child")
	child.State, child.HeadSHA, child.BaseRef, child.BaseSHA, child.CIState = "open", sha('b'), "root", sha('c'), "failure"
	child.MergeStateStatus = "CLEAN"
	aligned := samplePull(3, "aligned child")
	aligned.State, aligned.HeadSHA, aligned.BaseRef, aligned.BaseSHA = "open", sha('e'), "root", sha('a')
	parent := samplePull(1, "parent outside first page")
	parent.State, parent.HeadSHA, parent.BaseRef, parent.BaseSHA = "open", sha('a'), "develop", sha('d')
	f.observe(t, reviewRequest(0, []PullInput{child, aligned, parent}), "parent-base-projection")
	child.Branches = &PullBranches{HeadRepositoryID: 701, HeadRef: "child", DeliveryRef: "develop"}
	aligned.Branches = &PullBranches{HeadRepositoryID: 701, HeadRef: "aligned", DeliveryRef: "develop"}
	parent.Branches = &PullBranches{HeadRepositoryID: 701, HeadRef: "root", DeliveryRef: "develop"}
	publishTopologyFacts(t, f, child, aligned, parent)

	path := "/api/v1/projects/" + f.project + "/reviews/queue?view=recent&limit=1&include_merge_status=true"
	w := f.call(http.MethodGet, path, f.readToken, "", nil)
	var page struct {
		Items []json.RawMessage `json:"items"`
	}
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &page) != nil || len(page.Items) != 1 {
		t.Fatalf("projected queue: %d %s", w.Code, w.Body.String())
	}
	var moved map[string]json.RawMessage
	if err := json.Unmarshal(page.Items[0], &moved); err != nil {
		t.Fatal(err)
	}
	var movedValue bool
	if err := json.Unmarshal(moved["parent_base_moved"], &movedValue); err != nil || !movedValue || string(moved["number"]) != "2" {
		t.Fatalf("parent outside the loaded page did not prove movement: %s", page.Items[0])
	}
	if string(moved["ci_state"]) != `"failure"` || !bytes.Contains(page.Items[0], []byte(`"merge_status":{"state":"ready"`)) {
		t.Fatalf("parent movement overwrote independent CI or GitHub facts: %s", page.Items[0])
	}
	full := f.call(http.MethodGet, "/api/v1/projects/"+f.project+"/reviews/queue?limit=1&include_merge_status=true", f.readToken, "", nil)
	var fullPage struct {
		Items []json.RawMessage `json:"items"`
	}
	if full.Code != http.StatusOK || json.Unmarshal(full.Body.Bytes(), &fullPage) != nil || len(fullPage.Items) != 1 || !bytes.Contains(fullPage.Items[0], []byte(`"parent_base_moved":true`)) {
		t.Fatalf("all-queue projection depended on its loaded page: %d %s", full.Code, full.Body.String())
	}

	all := f.call(http.MethodGet, "/api/v1/projects/"+f.project+"/reviews/queue?view=recent&limit=10&include_merge_status=true", f.readToken, "", nil)
	var allPage struct {
		Items []json.RawMessage `json:"items"`
	}
	if all.Code != http.StatusOK || json.Unmarshal(all.Body.Bytes(), &allPage) != nil {
		t.Fatalf("full projected queue: %d %s", all.Code, all.Body.String())
	}
	foundAligned := false
	for _, raw := range allPage.Items {
		var item map[string]json.RawMessage
		if err := json.Unmarshal(raw, &item); err != nil {
			t.Fatal(err)
		}
		if string(item["number"]) == "3" {
			foundAligned = true
			if len(item["parent_base_moved"]) != 0 {
				t.Fatalf("aligned base emitted a false hold: %s", raw)
			}
		}
	}
	if !foundAligned {
		t.Fatal("full response omitted the aligned child")
	}
	detail := f.call(http.MethodGet, "/api/v1/projects/"+f.project+"/reviews/pulls/2?include_merge_status=true", f.readToken, "", nil)
	var pull struct {
		Pull PullSummary `json:"pull"`
	}
	if detail.Code != http.StatusOK || json.Unmarshal(detail.Body.Bytes(), &pull) != nil || !pull.Pull.ParentBaseMoved {
		t.Fatalf("detail omitted same-snapshot movement: %d %s", detail.Code, detail.Body.String())
	}
	legacy := f.call(http.MethodGet, "/api/v1/projects/"+f.project+"/reviews/queue?view=recent&limit=1", f.readToken, "", nil)
	if legacy.Code != http.StatusOK || bytes.Contains(legacy.Body.Bytes(), []byte(`"parent_base_moved"`)) || bytes.Contains(legacy.Body.Bytes(), []byte(`"merge_status"`)) {
		t.Fatalf("unopted response changed its native field set: %d %s", legacy.Code, legacy.Body.String())
	}
}

func TestParentBaseMovedRejectsUnprovenRelationshipsAndIdentities(t *testing.T) {
	f := newAPIFixture(t)
	sha := func(c byte) string { return fmt.Sprintf("%040x", c) }
	type row struct {
		number            int64
		state, head, base string
		headSHA, baseSHA  string
		headRepositoryID  int64
	}
	rows := []row{
		{1, "open", "root", "develop", sha('a'), sha('d'), 701},
		{2, "open", "duplicate", "develop", sha('b'), sha('d'), 701},
		{3, "open", "duplicate", "develop", sha('c'), sha('d'), 701},
		{4, "open", "ambiguous-child", "duplicate", sha('e'), sha('f'), 701},
		{5, "open", "fork-parent", "develop", sha('g'), sha('d'), 702},
		{6, "open", "fork-child", "fork-parent", sha('h'), sha('i'), 701},
		{7, "open", "foreign-child", "root", sha('j'), sha('k'), 702},
		{8, "closed", "terminal-parent", "develop", sha('l'), sha('d'), 701},
		{9, "open", "terminal-child", "terminal-parent", sha('m'), sha('n'), 701},
		{10, "unknown", "unknown-child", "root", sha('o'), sha('p'), 701},
		{11, "open", "self", "self", sha('q'), sha('r'), 701},
		{12, "open", "empty-base-child", "root", sha('s'), "", 701},
		{13, "open", "empty-head-child", "root", "", sha('t'), 701},
		{14, "open", "missing-sha-parent", "develop", "", sha('d'), 701},
		{15, "open", "missing-sha-child", "missing-sha-parent", sha('u'), sha('v'), 701},
	}
	pulls := make([]PullInput, 0, len(rows))
	branches := make(map[int64]PullBranches, len(rows))
	for _, item := range rows {
		pull := samplePull(item.number, "conservative parent proof")
		pull.State, pull.HeadSHA, pull.BaseRef, pull.BaseSHA = item.state, item.headSHA, item.base, item.baseSHA
		pulls = append(pulls, pull)
		branches[item.number] = PullBranches{HeadRepositoryID: item.headRepositoryID, HeadRef: item.head, DeliveryRef: "develop"}
	}
	f.observe(t, reviewRequest(0, pulls), "parent-base-conservative")
	setTopologyBranches(t, f, branches)
	w := f.call(http.MethodGet, "/api/v1/projects/"+f.project+"/reviews/queue?include_merge_status=true&limit=100", f.readToken, "", nil)
	var page struct {
		Items []json.RawMessage `json:"items"`
	}
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &page) != nil {
		t.Fatalf("conservative queue: %d %s", w.Code, w.Body.String())
	}
	if len(page.Items) != len(rows) {
		t.Fatalf("fixture member count = %d, want %d", len(page.Items), len(rows))
	}
	seen := make(map[int64]bool, len(rows))
	for _, raw := range page.Items {
		var item map[string]json.RawMessage
		if err := json.Unmarshal(raw, &item); err != nil {
			t.Fatal(err)
		}
		var number int64
		if err := json.Unmarshal(item["number"], &number); err != nil || seen[number] {
			t.Fatalf("invalid or repeated fixture pull: %s", raw)
		}
		seen[number] = true
		if len(item["parent_base_moved"]) != 0 {
			t.Fatalf("unproven relationship or incomplete SHA asserted a hold: %s", raw)
		}
	}
	for _, fixture := range rows {
		if !seen[fixture.number] {
			t.Fatalf("response omitted fixture pull %d", fixture.number)
		}
	}
}

func TestParentDisplayPrefersKnownChildDeliveryRef(t *testing.T) {
	parent := componentNode(1, "root", "develop")
	child := componentNode(2, "child", "root")
	unrelated := componentNode(9, "unrelated", "root")
	unrelated.state = "unknown"
	unrelated.metadata.Branches.DeliveryRef = "root"
	for _, n := range []*queueNode{&parent, &child} {
		n.headSHA = strings.Repeat("a", 40)
		n.baseSHA = strings.Repeat("b", 40)
	}
	nodes := []queueNode{unrelated, child, parent}
	parents := displayParents(nodes, 701)
	if parents[2] != 1 || !parentBaseMovedFromParents(nodes, 701, parents)[2] {
		t.Fatalf("lost known child relationship and movement: %v", parents)
	}
	nodes[1].metadata.Branches = nil
	if parents := displayParents(nodes, 701); parents[2] != 0 {
		t.Fatalf("missing child delivery bypassed conservative fallback: %v", parents)
	}
}

func TestPullDetailLegacyDeliveryVetoUsesExactSourceSnapshot(t *testing.T) {
	f := newAPIFixture(t)
	parent, child, peer := nativePull(1), nativePull(2), nativePull(3)
	parent.State, child.State, peer.State = "open", "open", "unknown"
	parent.BaseRef, child.BaseRef, peer.BaseRef = "develop", "feature", "side"
	f.observe(t, reviewRequest(0, []PullInput{parent, child, peer}), "legacy-delivery-start")

	// The child retains no branch metadata. A peer from another repository
	// cannot claim its parent, but that peer's exact delivery ref can veto it.
	parent.Branches = &PullBranches{HeadRepositoryID: 701, HeadRef: "feature", DeliveryRef: "develop"}
	peer.Branches = &PullBranches{HeadRepositoryID: 702, HeadRef: "other", DeliveryRef: "side"}
	previous := publishTopologyFacts(t, f, parent, peer)
	if got := metadataRead(t, f, child.Number, previous.ID); got.Pull.ParentPullNumber != parent.Number {
		t.Fatalf("legacy child did not initially resolve its parent: %+v", got.Pull)
	}
	peer.Branches = &PullBranches{HeadRepositoryID: 702, HeadRef: "other", DeliveryRef: "feature"}
	overlap := publishTopologyFacts(t, f, peer)
	if overlap.ID == previous.ID || overlap.Revision != previous.Revision+1 {
		t.Fatalf("delivery ref changed without advancing the snapshot: previous=%+v overlap=%+v", previous, overlap)
	}

	for _, tc := range []struct {
		name, selector, snapshot string
		wantParent               int64
	}{
		{"current overlap", "", overlap.ID, 0},
		{"pinned overlap", overlap.ID, overlap.ID, 0},
		{"pinned previous", previous.ID, previous.ID, parent.Number},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := metadataRead(t, f, child.Number, tc.selector)
			if got.SnapshotID != tc.snapshot || got.Pull.Number != child.Number ||
				got.Pull.BaseRef != child.BaseRef || got.Pull.ParentPullNumber != tc.wantParent {
				t.Fatalf("legacy child detail: snapshot=%q pull=%+v; want snapshot=%q, parent=%d",
					got.SnapshotID, got.Pull, tc.snapshot, tc.wantParent)
			}
		})
	}

	// An explicitly observed unequal delivery branch takes precedence over
	// the all-repository legacy veto, while direct delivery has no parent.
	child.Branches = &PullBranches{HeadRepositoryID: 701, HeadRef: "child", DeliveryRef: "develop"}
	explicit := publishTopologyFacts(t, f, child)
	if got := metadataRead(t, f, child.Number, explicit.ID); got.Pull.ParentPullNumber != parent.Number {
		t.Fatalf("known child delivery lost exact parent: %+v", got.Pull)
	}
	child.Branches = &PullBranches{HeadRepositoryID: 701, HeadRef: "child", DeliveryRef: "feature"}
	direct := publishTopologyFacts(t, f, child)
	if got := metadataRead(t, f, child.Number, direct.ID); got.Pull.ParentPullNumber != 0 {
		t.Fatalf("direct delivery falsely resolved a parent: %+v", got.Pull)
	}
	if got := metadataRead(t, f, child.Number, overlap.ID); got.Pull.ParentPullNumber != 0 {
		t.Fatalf("known delivery rewrote the pinned legacy veto: %+v", got.Pull)
	}
}

func TestPullDetailIndexedTopologyPreservesPinnedEligibleParent(t *testing.T) {
	f := newAPIFixture(t)
	parent, child, peer := nativePull(1), nativePull(2), nativePull(3)
	parent.State, child.State, peer.State = "open", "open", "unknown"
	parent.BaseRef, child.BaseRef, peer.BaseRef = "develop", "feature", "develop"
	f.observe(t, reviewRequest(0, []PullInput{parent, child, peer}), "indexed-topology-initial")
	parent.Branches = &PullBranches{HeadRepositoryID: 701, HeadRef: "feature", DeliveryRef: "develop"}
	child.Branches = &PullBranches{HeadRepositoryID: 701, HeadRef: "child", DeliveryRef: "develop"}
	peer.Branches = &PullBranches{HeadRepositoryID: 702, HeadRef: "feature", DeliveryRef: "develop"}
	qualified := publishTopologyFacts(t, f, parent, child, peer)
	peer.Branches = &PullBranches{HeadRepositoryID: 701, HeadRef: "feature", DeliveryRef: "develop"}
	ambiguous := publishTopologyFacts(t, f, peer)
	peer.State = "closed"
	requalified := publishTopologyFacts(t, f, peer)
	edit := queueEditHTTP(f, queueEditRequest(requalified.Revision, nil, []RetiredPull{{Number: parent.Number, Reason: "defunct"}}), "indexed-topology-retirement")
	var retired Receipt
	if edit.Code != http.StatusCreated || json.Unmarshal(edit.Body.Bytes(), &retired) != nil || retired.ID == "" {
		t.Fatalf("retire the parent: %d %s", edit.Code, edit.Body.String())
	}
	for _, want := range []struct {
		name, snapshot string
		parent         int64
		moved          bool
	}{
		{"fork doesn't claim the parent", qualified.ID, parent.Number, true},
		{"same repo unknown claim is ambiguous", ambiguous.ID, 0, false},
		{"closing competitor restores parent", requalified.ID, parent.Number, true},
		{"retirement expires newest claim", retired.ID, 0, false},
		{"current agrees with pinned retirement", "", 0, false},
	} {
		t.Run(want.name, func(t *testing.T) {
			query := url.Values{"include_merge_status": {"true"}}
			if want.snapshot != "" {
				query.Set("snapshot", want.snapshot)
			}
			path := fmt.Sprintf("/api/v1/projects/%s/reviews/pulls/%d?%s", f.project, child.Number, query.Encode())
			w := f.call(http.MethodGet, path, f.readToken, "", nil)
			var got PullResponse
			if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &got) != nil || got.Pull.Number != child.Number ||
				got.Pull.ParentPullNumber != want.parent || got.Pull.ParentBaseMoved != want.moved {
				t.Fatalf("pinned detail: HTTP %d, %+v; want parent=%d moved=%v", w.Code, got.Pull, want.parent, want.moved)
			}
		})
	}
}

func TestPullDetailTopologySeekUsesOneKeyPredecessor(t *testing.T) {
	f := newAPIFixture(t)
	rows, err := f.store.DB().QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+detailTopologyClaimSQL, f.project, "head", 701, "feature", 1)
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
	if len(plan) != 1 || !strings.Contains(plan[0], "SEARCH review_topology_claims USING INDEX") ||
		!strings.Contains(plan[0], "project_id=? AND kind=? AND repository_id=? AND ref=? AND start_revision<?") {
		t.Fatalf("expected exactly one bounded indexed predecessor seek, got %v", plan)
	}
}

func componentNode(n int64, head, base string) queueNode {
	return queueNode{number: n, state: "open", base: base, metadata: PullDisplayMetadata{Branches: &PullBranches{HeadRepositoryID: 701, HeadRef: head, DeliveryRef: "develop"}}}
}
func componentNumbers(nodes []queueNode) []int64 {
	out := []int64{}
	for _, n := range nodes {
		out = append(out, n.number)
	}
	return out
}
func TestTopologyDraftOnlyBreaksPeerTies(t *testing.T) {
	nodes := []queueNode{componentNode(2, "child", "root"), componentNode(1, "root", "develop"), componentNode(3, "independent", "develop"), componentNode(4, "sibling", "root")}
	// Nil draft truth does not erase otherwise proven branch topology.
	for _, draft := range []*bool{nil, new(true), new(false)} {
		for i := range nodes {
			nodes[i].metadata.IsDraft = draft
		}
		got, parents, complete := topologyOrders(nodes, 701)
		if !complete || !slices.Equal(componentNumbers(got), []int64{3, 1, 2, 4}) || parents[2] != 1 || parents[4] != 1 {
			t.Fatal(got, parents, complete)
		}
	}
	nodes[1].metadata.IsDraft = new(true)
	nodes[0].metadata.IsDraft = new(false)
	got, _, _ := topologyOrders(nodes, 701)
	if !slices.Equal(componentNumbers(got), []int64{3, 1, 2, 4}) {
		t.Fatal("draft parent moved behind ready child", got)
	}
	// Among peers, a draft sorts below ready PRs: independent roots and siblings.
	nodes = append(nodes, componentNode(5, "ready", "develop"))
	nodes[2].metadata.IsDraft, nodes[4].metadata.IsDraft = new(true), new(false)
	nodes[0].metadata.IsDraft, nodes[3].metadata.IsDraft = new(true), new(false)
	got, _, _ = topologyOrders(nodes, 701)
	if !slices.Equal(componentNumbers(got), []int64{5, 3, 1, 4, 2}) {
		t.Fatal("draft did not sort below ready peers", componentNumbers(got))
	}
}
func TestTopologyUnresolvedComponentsKeepOnlyTheirSlots(t *testing.T) {
	for _, kind := range []string{"missing-parent", "missing-metadata", "cycle", "ambiguous", "self", "closed-parent", "fork-parent", "unknown", "conflicting-delivery"} {
		t.Run(kind, func(t *testing.T) {
			root := componentNode(1, "root", "develop")
			child := componentNode(2, "child", "root")
			independent := componentNode(3, "independent", "develop")
			unresolved := componentNode(9, "unresolved", "absent")
			nodes := []queueNode{child, unresolved, root, independent}
			switch kind {
			case "missing-metadata":
				nodes[1].metadata.Branches = nil
			case "cycle":
				nodes[1].base = "cycle"
				nodes = append(nodes, componentNode(10, "cycle", "unresolved"))
			case "ambiguous":
				nodes[1].base = "duplicate"
				nodes = append(nodes, componentNode(10, "duplicate", "develop"), componentNode(11, "duplicate", "develop"))
			case "self":
				nodes[1].base = "unresolved"
			case "closed-parent":
				nodes = append(nodes, componentNode(10, "absent", "develop"))
				nodes[4].state = "closed"
			case "fork-parent":
				nodes = append(nodes, componentNode(10, "absent", "unresolved"))
				nodes[4].metadata.Branches.HeadRepositoryID = 702
			case "unknown":
				nodes[1].state = "unknown"
			case "conflicting-delivery":
				nodes[1].base = "branch"
				nodes = append(nodes, componentNode(10, "branch", "develop"))
				nodes[1].metadata.Branches.DeliveryRef = "other"
			}
			before := slices.Clone(nodes)
			for i := range before {
				if b := before[i].metadata.Branches; b != nil {
					copy := *b
					before[i].metadata.Branches = &copy
				}
			}
			got, _, complete := topologyOrders(nodes, 701)
			want := []int64{3, 9, 1, 2}
			if kind == "conflicting-delivery" {
				want = componentNumbers(before[:4])
			}
			if complete || !slices.Equal(componentNumbers(got[:4]), want) {
				t.Fatal(got, complete)
			}
			for i := 4; i < len(nodes); i++ {
				if got[i].number != nodes[i].number {
					t.Fatal("unresolved slot moved", got)
				}
			}
			if !reflect.DeepEqual(nodes, before) {
				t.Fatal("input mutated")
			}
			again, _, _ := topologyOrders(got, 701)
			if !reflect.DeepEqual(got, again) {
				t.Fatal("unstable repeat", got, again)
			}
		})
	}
}
func TestTopologyIncompleteChildDoesNotInventIndependentParent(t *testing.T) {
	root := componentNode(1, "root", "develop")
	child := componentNode(2, "child", "root")
	child.metadata.Branches = nil
	nodes := []queueNode{root, child, componentNode(4, "stack-child", "stack"), componentNode(5, "stack", "develop"), componentNode(6, "standalone", "develop")}
	got, parents, complete := topologyOrders(nodes, 701)
	if complete || !slices.Equal(componentNumbers(got), []int64{1, 2, 6, 5, 4}) || parents[2] != 1 {
		t.Fatal(got, parents, complete)
	}
}
func TestRecentTopologyUnknownDoesNotFreezeIndependentComponents(t *testing.T) {
	nodes := []queueNode{componentNode(2, "child", "root"), {number: 9, state: "unknown"}, componentNode(1, "root", "develop"), componentNode(3, "standalone", "develop")}
	got, parents := orderedRecentNodes(nodes, 701, time.Now())
	if !slices.Equal(componentNumbers(got), []int64{3, 9, 1, 2}) || parents[2] != 1 {
		t.Fatal(got, parents)
	}
}
func TestExecutionTopologyUsesOnlyConfiguredMembership(t *testing.T) {
	f := newAPIFixture(t)
	nodes := []queueNode{componentNode(2, "child", "root"), componentNode(9, "external-child", "unenrolled"), componentNode(1, "root", "develop"), componentNode(3, "independent", "develop"), componentNode(99, "historical", "unknown")}
	pulls := []PullInput{}
	for _, n := range nodes {
		p := samplePull(n.number, n.metadata.Branches.HeadRef)
		p.State = "open"
		p.BaseRef = n.base
		pulls = append(pulls, p)
	}
	f.observe(t, reviewRequest(0, pulls), "component-order")
	for _, n := range nodes {
		raw, _ := json.Marshal(n.metadata)
		if _, err := f.store.DB().Exec(`UPDATE review_pull_versions SET metadata_json=? WHERE project_id=? AND number=?`, string(raw), f.project, n.number); err != nil {
			t.Fatal(err)
		}
	}
	// Configured missing row 88 retains its slot; unenrolled historical99 cannot
	// invalidate the independent components or become a dependency by position.
	configured := []int64{2, 9, 88, 1, 3}
	tx, err := f.store.DB().BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	got, err := OrderedExecutionQueue(t.Context(), tx, f.project, configured)
	if err != nil || !slices.Equal(got, []int64{3, 9, 88, 1, 2}) {
		t.Fatal(got, err)
	}
	if !slices.Equal(configured, []int64{2, 9, 88, 1, 3}) {
		t.Fatal("configured order rewritten")
	}
}

func TestTopologyUnknownChildKeepsConnectedParentUnresolved(t *testing.T) {
	root := componentNode(1, "root", "develop")
	child := componentNode(2, "child", "root")
	child.state = "unknown"
	nodes := []queueNode{root, child, componentNode(4, "stack-child", "stack"), componentNode(5, "stack", "develop"), componentNode(6, "standalone", "develop")}
	got, _, complete := topologyOrders(nodes, 701)
	if complete || !slices.Equal(componentNumbers(got), []int64{1, 2, 6, 5, 4}) {
		t.Fatal(got, complete)
	}
}

func TestTopologyDisconnectedConflictingDeliveryRefsRemainUncertain(t *testing.T) {
	nodes := []queueNode{componentNode(2, "child", "root"), componentNode(1, "root", "develop"), componentNode(3, "other", "main")}
	nodes[2].metadata.Branches.DeliveryRef = "main"
	got, _, complete := topologyOrders(nodes, 701)
	if complete || !slices.Equal(componentNumbers(got), componentNumbers(nodes)) {
		t.Fatal("conflicting roots promoted", got, complete)
	}
}

func shortenedStackNodes() []queueNode {
	nodes := []queueNode{componentNode(83, "old-root", "main"), componentNode(84, "remaining-root", "old-root"), componentNode(102, "child", "remaining-root"), componentNode(87, "tip", "child"), componentNode(45, "draft", "main"), componentNode(108, "review-closed", "main")}
	for i := range nodes {
		nodes[i].metadata.Branches.DeliveryRef = "main"
	}
	nodes[0].state = "merged"
	nodes[0].metadata.MergedAt = "2020-01-01T00:00:00Z"
	nodes[4].metadata.IsDraft = new(true)
	return nodes
}

func TestTopologyMergedParentAnchorsOnlyShortenedStackOrder(t *testing.T) {
	for _, soleChild := range []bool{false, true} {
		t.Run(map[bool]string{false: "stack", true: "sole-child"}[soleChild], func(t *testing.T) {
			nodes := shortenedStackNodes()
			want := []int64{83, 108, 45, 84, 102, 87}
			wantParents := map[int64]int64{102: 84, 87: 102}
			if soleChild {
				nodes = append(nodes[:2], nodes[4:]...)
				want = []int64{83, 108, 45, 84}
				wantParents = map[int64]int64{}
			}
			snapshot := func() []byte {
				type retained struct {
					Base     string
					Metadata PullDisplayMetadata
				}
				facts := make([]retained, len(nodes))
				for i, n := range nodes {
					facts[i] = retained{n.base, n.metadata}
				}
				raw, err := json.Marshal(facts)
				if err != nil {
					t.Fatal(err)
				}
				return raw
			}
			before := snapshot()
			got, parents, _ := topologyOrders(nodes, 701)
			if !slices.Equal(componentNumbers(got), want) || !reflect.DeepEqual(parents, wantParents) {
				t.Fatalf("execution order %v parents %v; want %v parents %v", componentNumbers(got), parents, want, wantParents)
			}
			for _, mode := range []string{"auto", "manual"} {
				recent, display := orderedRecentNodesMode(nodes, 701, time.Now(), mode)
				expected := want
				if mode == "manual" {
					expected = componentNumbers(nodes)
				}
				if !slices.Equal(componentNumbers(recent), expected) || !reflect.DeepEqual(display, wantParents) {
					t.Fatalf("%s browser order %v parents %v", mode, componentNumbers(recent), display)
				}
			}
			after := snapshot()
			if string(before) != string(after) || nodes[1].base != "old-root" {
				t.Fatal("sorting changed retained metadata/base")
			}
			again, _, _ := topologyOrders(got, 701)
			if !reflect.DeepEqual(got, again) {
				t.Fatal("unstable shortened stack order")
			}
		})
	}
}

func TestTopologyMergedAnchorRequiresUniqueMatchingIdentity(t *testing.T) {
	for _, kind := range []string{"absent", "closed", "unknown", "fork", "missing-metadata", "missing-delivery", "stale-delivery", "reused-merged", "reused-closed", "reused-unknown"} {
		t.Run(kind, func(t *testing.T) {
			nodes := shortenedStackNodes()
			switch kind {
			case "absent":
				nodes = nodes[1:]
			case "closed", "unknown":
				nodes[0].state = kind
				nodes[0].metadata.MergedAt = ""
			case "fork":
				nodes[0].metadata.Branches.HeadRepositoryID = 702
			case "missing-metadata":
				nodes[0].metadata.Branches = nil
			case "missing-delivery":
				nodes[0].metadata.Branches.DeliveryRef = ""
			case "stale-delivery":
				nodes[0].metadata.Branches.DeliveryRef = "develop"
			default:
				duplicate := componentNode(90, "old-root", "main")
				duplicate.metadata.Branches.DeliveryRef = "main"
				duplicate.state = map[string]string{"reused-merged": "merged", "reused-closed": "closed", "reused-unknown": "unknown"}[kind]
				nodes = append(nodes, duplicate)
			}
			got, parents, complete := topologyOrders(nodes, 701)
			// The unanchored stack keeps its slots; ready #108 still sorts above draft #45.
			want := componentNumbers(nodes)
			a, b := slices.Index(want, 45), slices.Index(want, 108)
			want[a], want[b] = want[b], want[a]
			if complete || !slices.Equal(componentNumbers(got), want) || parents[84] != 0 {
				t.Fatalf("%s incorrectly anchored: %v %v %v", kind, componentNumbers(got), parents, complete)
			}
		})
	}
}

func TestTopologyStaleTerminalDeliveryDoesNotFreezeActiveComponents(t *testing.T) {
	nodes := []queueNode{componentNode(2, "child", "root"), componentNode(90, "historical", "main"), componentNode(1, "root", "develop"), componentNode(3, "standalone", "develop")}
	for _, state := range []string{"merged", "closed"} {
		nodes[1].state = state
		nodes[1].metadata.Branches.DeliveryRef = "main"
		got, _, _ := topologyOrders(nodes, 701)
		if !slices.Equal(componentNumbers(got), []int64{3, 90, 1, 2}) {
			t.Fatalf("%s stale terminal delivery froze active order: %v", state, componentNumbers(got))
		}
		nodes[1].metadata.Branches.DeliveryRef = "root"
		if parents := displayParents(nodes, 701); parents[2] != 1 {
			t.Fatalf("%s stale terminal delivery hid the active parent: %v", state, parents)
		}
	}
}

func TestRecentTopologyMergedAnchorOutsideRecentHistory(t *testing.T) {
	nodes := shortenedStackNodes()
	for i, number := range []int64{91, 92} {
		n := componentNode(number, "newer-merge", "develop")
		n.state = "merged"
		n.metadata.MergedAt = time.Date(2026, 1, 1+i, 0, 0, 0, 0, time.UTC).Format(time.RFC3339Nano)
		nodes = append(nodes, n)
	}
	got, parents := orderedRecentNodes(nodes, 701, time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC))
	if !slices.Equal(componentNumbers(got), []int64{92, 91, 108, 45, 84, 102, 87}) || !reflect.DeepEqual(parents, map[int64]int64{102: 84, 87: 102}) {
		t.Fatalf("old merged anchor lost when excluded from recent history: %v %v", componentNumbers(got), parents)
	}
	if !slices.Equal(componentNumbers(mergedQueueNodes(nodes)), []int64{92, 91, 83}) {
		t.Fatal("merged history lost its anchor row")
	}
}

func TestExecutionTopologyMergedParentRetainsConfiguredSlot(t *testing.T) {
	f := newAPIFixture(t)
	nodes := shortenedStackNodes()
	// History can occupy any configured slot, not only a merged prefix.
	nodes[0], nodes[1] = nodes[1], nodes[0]
	pulls := []PullInput{}
	for _, n := range nodes {
		p := samplePull(n.number, n.metadata.Branches.HeadRef)
		p.State, p.BaseRef = n.state, n.base
		p.IsDraft, p.MergedAt = n.metadata.IsDraft, n.metadata.MergedAt
		pulls = append(pulls, p)
	}
	f.observe(t, reviewRequest(0, pulls), "shortened-stack")
	publish := func(nodes ...queueNode) {
		t.Helper()
		values := make([]PullInput, 0, len(nodes))
		for _, n := range nodes {
			p := sourcePull(n.number, "Verified source")
			p.State, p.BaseRef, p.IsDraft, p.MergedAt, p.Branches = n.state, n.base, n.metadata.IsDraft, n.metadata.MergedAt, n.metadata.Branches
			values = append(values, p)
		}
		if _, err := sourcePublish(f, sourcePins(t, f, componentNumbers(nodes)...), values...); err != nil {
			t.Fatal(err)
		}
	}
	publish(nodes...)
	r := httptest.NewRequest(http.MethodGet, "/api/v1/projects/"+f.project+"/reviews/queue?view=recent&limit=100", nil)
	r.Header.Set("Authorization", "Bearer "+f.readToken)
	r.Header.Set("X-FC-Queue-Topology", "v1")
	w := httptest.NewRecorder()
	f.mux.ServeHTTP(w, r)
	var page QueueResponse
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &page) != nil {
		t.Fatalf("browser queue: %d %s", w.Code, w.Body.String())
	}
	var browserOrder []int64
	parents := map[int64]int64{}
	for _, p := range page.Items {
		browserOrder = append(browserOrder, p.Number)
		if p.ParentPullNumber != 0 {
			parents[p.Number] = p.ParentPullNumber
		}
		if p.Number == 84 && p.BaseRef != "old-root" {
			t.Fatalf("browser rewrote retained base: %q", p.BaseRef)
		}
	}
	if !slices.Equal(browserOrder, []int64{83, 108, 45, 84, 102, 87}) || !reflect.DeepEqual(parents, map[int64]int64{102: 84, 87: 102}) {
		t.Fatalf("browser order %v parents %v", browserOrder, parents)
	}
	tx, err := f.store.DB().BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	configured := componentNumbers(nodes)
	got, err := OrderedExecutionQueue(t.Context(), tx, f.project, configured)
	if err != nil || !slices.Equal(got, []int64{108, 83, 45, 84, 102, 87}) {
		t.Fatalf("execution order %v: %v", got, err)
	}
	if !slices.Equal(configured, componentNumbers(nodes)) {
		t.Fatal("configured membership/order changed")
	}
	openOnly := []int64{87, 99, 102, 84, 45, 108}
	anchored := []int64{108, 99, 45, 84, 102, 87}
	unresolved := []int64{87, 99, 102, 84, 108, 45}
	check := func(tx *sql.Tx, want []int64) {
		t.Helper()
		got, err := OrderedExecutionQueue(t.Context(), tx, f.project, openOnly)
		if err != nil || !slices.Equal(got, want) {
			t.Fatalf("execution without configured merged parent: got %v, want %v: %v", got, want, err)
		}
		if !slices.Equal(openOnly, []int64{87, 99, 102, 84, 45, 108}) {
			t.Fatal("configured membership/order changed")
		}
	}
	check(tx, anchored)
	var id, parent, unused int
	var plan string
	if err := tx.QueryRowContext(t.Context(), "EXPLAIN QUERY PLAN "+executionAllHeadClaimSQL, f.project, 701, "old-root").
		Scan(&id, &parent, &unused, &plan); err != nil ||
		!strings.Contains(plan, "SEARCH review_topology_claims USING INDEX review_topology_claims_open") ||
		!strings.Contains(plan, "project_id=? AND kind=? AND repository_id=? AND ref=?") {
		t.Fatalf("merged anchor query does not seek an exact current branch: %q %v", plan, err)
	}
	var base, state string
	if err := tx.QueryRow(`SELECT base_ref,state FROM review_current_pulls p
 JOIN review_pull_memberships m USING(project_id,number,start_revision)
 JOIN review_pull_versions v USING(project_id,number,version_revision)
 WHERE p.project_id=? AND p.number=84`, f.project).Scan(&base, &state); err != nil || base != "old-root" || state != "open" {
		t.Fatalf("stored child changed: %q %q %v", base, state, err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	// A true browser-visible retired competitor would not be a claim;
	// an ordinary closed row still participates in ambiguity, despite
	// never appearing in the scheduler's configured open list.
	competitor := componentNode(91, "old-root", "main")
	competitor.state = "closed"
	competitor.metadata.Branches.DeliveryRef = "main"
	f.observe(t, reviewRequest(2, append(pulls, samplePull(91, "Competing pull"))), "shortened-stack-competing")
	publish(append(nodes, competitor)...)
	checkCurrent := func(want []int64) {
		t.Helper()
		tx, err := f.store.DB().BeginTx(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		check(tx, want)
	}
	checkCurrent(unresolved)
	competitor.metadata.Branches.HeadRepositoryID = 702
	publish(competitor)
	checkCurrent(anchored)
	// Do not use the prior proof when the canonical claimant has same
	// branch name in a foreign repository.
	merged := nodes[1]
	merged.metadata.Branches.HeadRepositoryID = 703
	publish(merged)
	checkCurrent(unresolved)
}

func TestTopologyUnknownCompetingClaimantKeepsChildUnresolved(t *testing.T) {
	child := componentNode(2, "child", "root")
	parent := componentNode(1, "root", "develop")
	unknown := componentNode(9, "root", "develop")
	unknown.state = "unknown"
	nodes := []queueNode{child, parent, unknown}
	got, parents, complete := topologyOrders(nodes, 701)
	if complete || parents[2] != 0 || !slices.Equal(componentNumbers(got), []int64{2, 1, 9}) {
		t.Fatalf("ambiguous component reordered or resolved: %v %v %v", componentNumbers(got), parents, complete)
	}
	if parents := displayParents(nodes, 701); parents[2] != 0 {
		t.Fatalf("display disagrees about ambiguous parent: %v", parents)
	}
}
