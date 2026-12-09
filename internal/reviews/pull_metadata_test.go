package reviews

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"testing"

	"github.com/benhook1013/FireController/internal/core"
)

func metadataRead(t *testing.T, f *apiFixture, number int64, snapshot string) PullResponse {
	t.Helper()
	route := fmt.Sprintf("/pulls/%d", number)
	if snapshot != "" {
		route += "?snapshot=" + url.QueryEscape(snapshot)
	}
	var got PullResponse
	nativeRead(t, f, route, &got)
	return got
}
func TestPullMetadataHTTPUnknownZeroAndNativeHeadRetention(t *testing.T) {
	f := newAPIFixture(t)
	pull := nativePull(1)
	zero := false
	pull.Diff = &PullDiff{}
	pull.IsDraft = &zero
	pull.MergedAt = "2026-01-01T00:02:03.123456789Z"
	first := f.observe(t, reviewRequest(0, []PullInput{pull, nativePull(2)}), "metadata-initial")["id"].(string)
	saved := metadataRead(t, f, 1, first)
	if saved.Pull.Diff == nil || *saved.Pull.Diff != (PullDiff{}) || saved.Pull.IsDraft == nil || *saved.Pull.IsDraft || saved.Pull.MergedAt != pull.MergedAt {
		t.Fatal("known zero/false/time lost", saved.Pull)
	}
	unknown := metadataRead(t, f, 2, "")
	if unknown.Pull.Diff != nil || unknown.Pull.IsDraft != nil || unknown.Pull.MergedAt != "" {
		t.Fatal("unknown metadata fabricated")
	}
	body := nativeRead(t, f, "/pulls/1?snapshot="+url.QueryEscape(first), &PullResponse{})
	incoming := pull
	incoming.Diff = nil
	incoming.IsDraft = nil
	incoming.MergedAt = ""
	a := nativeAttempt("metadata-wait", "prepared")
	mustNativePublish(t, f, NativePublication{Pull: incoming, Attempt: &a})
	same := metadataRead(t, f, 1, "")
	if !reflect.DeepEqual(same.Pull.Diff, pull.Diff) || !reflect.DeepEqual(same.Pull.IsDraft, pull.IsDraft) || same.Pull.MergedAt != pull.MergedAt {
		t.Fatal("unrelated native attempt discarded known metadata")
	}
	incoming.HeadSHA = strings.Repeat("c", 40)
	incoming.State = "open"
	a = nativeAttempt("metadata-new-head", "prepared")
	a.HeadSHA = incoming.HeadSHA
	mustNativePublish(t, f, NativePublication{Pull: incoming, Attempt: &a})
	changed := metadataRead(t, f, 1, "")
	if changed.Pull.Diff != nil || changed.Pull.IsDraft != nil || changed.Pull.MergedAt != "" {
		t.Fatal("new head inherited old metadata")
	}
	incoming.Diff = &PullDiff{3, 5, 7}
	draft := true
	incoming.IsDraft = &draft
	a = nativeAttempt("metadata-fresh-head", "prepared")
	a.HeadSHA = incoming.HeadSHA
	mustNativePublish(t, f, NativePublication{Pull: incoming, Attempt: &a})
	fresh := metadataRead(t, f, 1, "")
	if !reflect.DeepEqual(fresh.Pull.Diff, incoming.Diff) || fresh.Pull.IsDraft == nil || !*fresh.Pull.IsDraft {
		t.Fatal("fresh same-head known facts lost")
	}
	if !reflect.DeepEqual(body, nativeRead(t, f, "/pulls/1?snapshot="+url.QueryEscape(first), &PullResponse{})) {
		t.Fatal("pinned metadata changed")
	}
	if err := EnsureSchema(t.Context(), f.store); err != nil {
		t.Fatal(err)
	}
	if got := metadataRead(t, f, 1, ""); !reflect.DeepEqual(got.Pull.Diff, incoming.Diff) {
		t.Fatal("startup lost metadata")
	}
	if err := ValidatePullMetadataHistory(t.Context(), f.store.DB()); err != nil {
		t.Fatal(err)
	}
}
func TestPullMetadataHTTPInvalidAndIsolation(t *testing.T) {
	f := newAPIFixture(t)
	p := nativePull(1)
	base := "/api/v1/projects/" + f.project + "/reviews/observations"
	cases := []map[string]any{{"diff": map[string]any{}}, {"diff": map[string]any{"files": 0, "additions": 0}}, {"diff": map[string]any{"files": 0, "additions": nil, "deletions": 0}}, {"diff": map[string]any{"files": -1, "additions": 0, "deletions": 0}}, {"diff": map[string]any{"files": 2147483648, "additions": 0, "deletions": 0}}, {"diff": map[string]any{"files": 1.5, "additions": 0, "deletions": 0}}, {"is_draft": "false"}, {"merged_at": "not-a-time"}, {"state": "open", "merged_at": "2026-01-01T00:00:00Z"}}
	raw, _ := json.Marshal(reviewRequest(0, []PullInput{p}))
	for i, change := range cases {
		var document map[string]any
		json.Unmarshal(raw, &document)
		item := document["queue"].([]any)[0].(map[string]any)
		for key, value := range change {
			item[key] = value
		}
		w := f.call("POST", base, f.admin, fmt.Sprint("bad-meta-", i), document)
		if w.Code != 400 {
			t.Fatalf("invalid case %d admitted: %d", i, w.Code)
		}
	}
	for _, table := range []string{"review_snapshots", "review_pull_versions", "events", "receipts"} {
		var count int
		f.store.DB().QueryRow("SELECT count(*) FROM " + table).Scan(&count)
		if count != 0 {
			t.Fatal("invalid input wrote", table, count)
		}
	}
	f.observe(t, reviewRequest(0, []PullInput{p}), "metadata-own")
	if _, err := f.store.DB().Exec(`INSERT INTO projects(id,name,github_repository_id,repository) VALUES('metadata-other','Other',702,'owner/other')`); err != nil {
		t.Fatal(err)
	}
	w := f.call(http.MethodGet, "/api/v1/projects/metadata-other/reviews/pulls/1", f.readToken, "", nil)
	if w.Code != 403 {
		t.Fatal("cross-project read admitted", w.Code)
	}
}
func TestPullMetadataSchema6UpgradePreservesIdentityAndOldFacts(t *testing.T) {
	f := newAPIFixtureWithSchema(t, func(ctx context.Context, s *core.Store) error {
		m := append(reviewSchemaMigrations(), historyMigrationSQL(), CurrentSummarySchemaSQLV8(), CurrentRunOrderSchemaSQL())
		return s.EnsureSchemaWithBackfill(ctx, "reviews", m, backfillCurrentReviewIndexes)
	})
	var instance, signing string
	f.store.DB().QueryRow(`SELECT value FROM metadata WHERE key='instance_id'`).Scan(&instance)
	f.store.DB().QueryRow(`SELECT value FROM metadata WHERE key='signing_key'`).Scan(&signing)
	// Genuine predecessor physical row, not a version-number relabel of a new schema.
	if err := f.store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO review_snapshots VALUES(?, 'metadata-v6',1,701,'old-import','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z',?)`, f.project, strings.Repeat("a", 64))
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO review_pull_versions VALUES(?,1,1,'Before metadata','merged',?,'main',?,'success','unknown',1,0,0,'[]','[]')`, f.project, strings.Repeat("a", 40), strings.Repeat("b", 40))
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO review_pull_memberships VALUES(?,1,1,NULL,1,0)`, f.project)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO review_current_pulls VALUES(?,1,1,0)`, f.project)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO review_workspace VALUES(?,1,'metadata-v6')`, f.project)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO review_current_totals VALUES(?,1,0,0,0)`, f.project)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	before := metadataLegacyRows(t, f)
	if err := EnsureSchema(t.Context(), f.store); err != nil {
		t.Fatal(err)
	}
	var frontiers int
	if err := f.store.DB().QueryRow(`SELECT count(*) FROM review_hosted_discovery_state`).Scan(&frontiers); err != nil || frontiers != 0 {
		t.Fatal("migration fabricated discovery state", frontiers, err)
	}
	got := metadataRead(t, f, 1, "metadata-v6")
	if got.Pull.Title != "Before metadata" || got.Pull.Diff != nil || got.Pull.IsDraft != nil || got.Pull.MergedAt != "" {
		t.Fatal("old facts fabricated or changed")
	}
	var nextInstance, nextSigning, version string
	f.store.DB().QueryRow(`SELECT value FROM metadata WHERE key='instance_id'`).Scan(&nextInstance)
	f.store.DB().QueryRow(`SELECT value FROM metadata WHERE key='signing_key'`).Scan(&nextSigning)
	f.store.DB().QueryRow(`SELECT value FROM metadata WHERE key='schema:reviews'`).Scan(&version)
	if version != fmt.Sprint(ReviewTopologySchemaVersion) || instance != nextInstance || signing != nextSigning {
		t.Fatal("migration changed identity/version")
	}
	for _, table := range []string{"review_nonworker_front_pulls", "review_nonworker_run_front", "review_external_hosted_identities"} {
		var count int
		if err := f.store.DB().QueryRow("SELECT count(*) FROM " + table).Scan(&count); err != nil || count != 0 {
			t.Fatalf("migration fabricated facts in %s: %d, %v", table, count, err)
		}
	}
	for _, domain := range []string{CurrentNonworkerFrontDomain, ExternalHostedIdentityDomain} {
		var installed string
		if err := f.store.DB().QueryRow("SELECT value FROM metadata WHERE key=?", "schema:"+domain).Scan(&installed); err != nil || installed != "1" {
			t.Fatalf("expected schema version 1 for %s: %q, %v", domain, installed, err)
		}
	}
	if after := metadataLegacyRows(t, f); !metadataLegacyRowsEqual(before, after) {
		t.Fatal("schema7 migration changed old logical facts or identity/grants/receipts/events")
	}
	var preferences int
	var preferenceVersion string
	if err := f.store.DB().QueryRow(`SELECT count(*) FROM review_pr_followers`).Scan(&preferences); err != nil || preferences != 0 {
		t.Fatal("new preference domain inferred historical followers", preferences, err)
	}
	if err := f.store.DB().QueryRow(`SELECT value FROM metadata WHERE key='schema:review_notifications'`).Scan(&preferenceVersion); err != nil || preferenceVersion != "1" {
		t.Fatal("independent preference schema not installed", preferenceVersion, err)
	}
	var metadata string
	f.store.DB().QueryRow(`SELECT metadata_json FROM review_pull_versions`).Scan(&metadata)
	if metadata != "{}" {
		t.Fatal("old metadata not unknown")
	}
	after := historyMigrationDatabaseDigest(t, f)
	if err := EnsureSchema(t.Context(), f.store); err != nil {
		t.Fatal(err)
	}
	if after != historyMigrationDatabaseDigest(t, f) {
		t.Fatal("second startup changed data")
	}
}

func TestPullMetadataQueueEditAndAdditivePreserve(t *testing.T) {
	f := newAPIFixture(t)
	p := nativePull(1)
	draft := false
	p.Diff = &PullDiff{2, 3, 4}
	p.IsDraft = &draft
	p.MergedAt = "2026-01-01T00:00:00Z"
	f.observe(t, reviewRequest(0, []PullInput{p}), "metadata-additive")
	omitted := p
	omitted.Diff = nil
	omitted.IsDraft = nil
	omitted.MergedAt = ""
	transferApplyFor(t, f, transferRequest(1, TransferGroup{Source: "added-producer", Pulls: []PullInput{omitted}}), "metadata-transfer")
	q := QueuePullInput{Number: p.Number, Title: p.Title, State: p.State, HeadSHA: p.HeadSHA, BaseSHA: p.BaseSHA, BaseRef: p.BaseRef, CIState: p.CIState, Mergeability: p.Mergeability}
	w := queueEditHTTP(f, queueEditRequest(2, []QueuePullInput{q}, nil), "metadata-queue-edit")
	if w.Code != 201 {
		t.Fatal(w.Code, w.Body.String())
	}
	kept := metadataRead(t, f, 1, "")
	if !reflect.DeepEqual(kept.Pull.Diff, p.Diff) || kept.Pull.IsDraft == nil || *kept.Pull.IsDraft != draft || kept.Pull.MergedAt != p.MergedAt {
		t.Fatal("additive/edit discarded metadata")
	}
	q.HeadSHA = strings.Repeat("d", 40)
	q.State = "open"
	w = queueEditHTTP(f, queueEditRequest(3, []QueuePullInput{q}, nil), "metadata-queue-move")
	if w.Code != 201 {
		t.Fatal(w.Code, w.Body.String())
	}
	moved := metadataRead(t, f, 1, "")
	if moved.Pull.Diff != nil || moved.Pull.IsDraft != nil || moved.Pull.MergedAt != "" {
		t.Fatal("metadata followed old head")
	}
}

// Compare every pre-existing logical table, omitting only the authorized schema
// markers, new metadata column and independently validated derived projections;
// no historical body or operational row may change.
func metadataLegacyRows(t *testing.T, f *apiFixture) map[string]string {
	t.Helper()
	names, err := f.store.DB().Query(`SELECT name FROM sqlite_schema WHERE type='table' AND name NOT LIKE 'sqlite_%' AND name NOT IN ('review_hosted_discovery_state','review_pr_followers','review_activity_current','review_activity_undated','review_size_completions','review_topology_claims','review_run_order_bases','review_run_order_transitions','review_worker_run_front','review_worker_run_totals','review_delivery_child_candidates') ORDER BY name`)
	if err != nil {
		t.Fatal(err)
	}
	var tables []string
	for names.Next() {
		var name string
		if err = names.Scan(&name); err != nil {
			t.Fatal(err)
		}
		tables = append(tables, name)
	}
	if err = names.Err(); err != nil {
		t.Fatal(err)
	}
	names.Close()
	// The activity index is new derived state, not retained history. Verify
	// the exact projection separately whenever the schema has been installed.
	var activitySchema int
	if err := f.store.DB().QueryRow(`SELECT EXISTS(SELECT 1 FROM metadata WHERE key=?)`, "schema:"+ActivityIndexDomain).Scan(&activitySchema); err != nil {
		t.Fatal(err)
	}
	if activitySchema == 1 {
		if err := checkActivityIndexTestSnapshot(t, f.store.DB(), nil); err != nil {
			t.Fatal("migration produced an invalid review activity index", err)
		}
	}
	basisInstalled, err := runOrderBasisInstalled(t.Context(), f.store.DB())
	if err != nil {
		t.Fatal(err)
	}
	if basisInstalled {
		if err := ValidateRunOrderBasis(t.Context(), f.store.DB()); err != nil {
			t.Fatal("migration produced an invalid review run order basis", err)
		}
		var fences int
		if err := f.store.DB().QueryRow(`SELECT count(*) FROM review_run_order_bases`).Scan(&fences); err != nil || fences != 0 {
			t.Fatal("migration reinterpreted historical run ordinals", fences, err)
		}
	}
	if err := ValidateQueueWindowCacheEpoch(t.Context(), f.store.DB()); err != nil {
		t.Fatal("invalid queue window invalidation domain", err)
	}
	var reviewVersion int
	if err := f.store.DB().QueryRow(`SELECT CAST(value AS INTEGER) FROM metadata WHERE key='schema:reviews'`).Scan(&reviewVersion); err != nil {
		t.Fatal(err)
	}
	if reviewVersion >= ReviewSizeCompletionSchemaVersion {
		if err := ValidateReviewSizeCompletion(t.Context(), f.store.DB()); err != nil {
			t.Fatal("migration produced an invalid review size projection", err)
		}
	}
	if err := ReviewTopologyLayout(t.Context(), f.store.DB(), reviewVersion >= ReviewTopologySchemaVersion); err != nil {
		t.Fatal("migration produced an invalid review topology layout", err)
	}
	result := map[string]string{}
	split := false
	for _, table := range tables {
		split = split || table == "review_finding_texts"
	}
	for _, table := range tables {
		if table == "review_finding_texts" {
			continue // Compared through the logical finding rows below.
		}
		query := `SELECT * FROM "` + table + `" ORDER BY rowid`
		if table == "review_finding_versions" && split {
			// The text split is physical only: compare each version's full logical value.
			query = `SELECT f.project_id,f.run_id,f.run_version_revision,f.pull_number,f.position,f.source_finding_id,t.title,t.detail,t.severity,f.disposition,f.decision_reason,f.actor,f.decided_at,f.fix_sha,f.proof_note,f.resolved_at,f.route_json,f.operational_proof_json FROM review_finding_versions f` + historyFindingTextJoin + ` ORDER BY f.project_id,f.run_id,f.run_version_revision,f.position`
		} else if table == "review_finding_versions" {
			query = `SELECT * FROM review_finding_versions ORDER BY project_id,run_id,run_version_revision,position`
		}
		rows, err := f.store.DB().Query(query)
		if err != nil {
			t.Fatal(err)
		}
		columns, err := rows.Columns()
		if err != nil {
			t.Fatal(err)
		}
		var retained [][]any
		for rows.Next() {
			values := make([]any, len(columns))
			targets := make([]any, len(columns))
			for i := range values {
				targets[i] = &values[i]
			}
			if err = rows.Scan(targets...); err != nil {
				t.Fatal(err)
			}
			if table == "metadata" && (values[0] == "schema:"+CurrentNonworkerFrontDomain || values[0] == "schema:"+ExternalHostedIdentityDomain) {
				result[values[0].(string)] = mustJSON(values[1])
				continue
			}
			if table == "metadata" && (values[0] == "schema:reviews" || values[0] == "schema:review_notifications" || values[0] == "schema:review_retention_indexes" || values[0] == "schema:review_hosted_request_times" || values[0] == "schema:"+ActivityIndexDomain || values[0] == "schema:"+RunOrderBasisDomain || values[0] == "schema:"+QueueWindowCacheDomain || values[0] == queueWindowEpochKey) {
				continue
			}
			var old []any
			for i, column := range columns {
				if !(table == "review_finding_versions" && column == "operational_proof_json" && values[i] == "null") && column != "metadata_json" && column != "delivery_selected" && !(table == "review_current_totals" && oneOf(column, "hosted_run_count", "cli_run_count", "subagent_run_count", "manual_run_count")) {
					old = append(old, values[i])
				}
			}
			retained = append(retained, old)
		}
		if err = rows.Err(); err != nil {
			t.Fatal(err)
		}
		rows.Close()
		// An empty request-time table adds no historical evidence. Include it
		// if migration unexpectedly writes timestamps into it.
		if table == "review_hosted_request_times" && len(retained) == 0 {
			continue
		}
		result[table] = mustJSON(retained)
	}
	return result
}

// These independent domains install empty storage on this migration path.
// Ignore only a new v1 stamp accompanied by newly empty tables. Existing
// stamps, tables and all nonempty data remain part of the retained witness.
func metadataLegacyRowsEqual(before, after map[string]string) bool {
	for domain, tables := range map[string][]string{
		CurrentNonworkerFrontDomain:  {"review_nonworker_front_pulls", "review_nonworker_run_front"},
		ExternalHostedIdentityDomain: {"review_external_hosted_identities"},
	} {
		key := "schema:" + domain
		if _, existed := before[key]; existed || after[key] != mustJSON("1") {
			continue
		}
		newEmpty := true
		for _, table := range tables {
			if _, existed := before[table]; existed || after[table] != "null" {
				newEmpty = false
			}
		}
		if newEmpty {
			delete(after, key)
			for _, table := range tables {
				delete(after, table)
			}
		}
	}
	return reflect.DeepEqual(before, after)
}

// Native publication is an independent metadata writer from administrator transfer and queue edits.
func TestPullMetadataNativePublicationPreservesOptionalFactsAndClearsOnHeadChange(t *testing.T) {
	f := newAPIFixture(t)
	p := nativePull(1)
	draft := false
	p.Diff = &PullDiff{2, 3, 4}
	p.IsDraft = &draft
	p.MergedAt = "2026-01-01T00:00:00Z"
	f.observe(t, reviewRequest(0, []PullInput{p}), "metadata-additive")
	omitted := p
	omitted.Diff = nil
	omitted.IsDraft = nil
	omitted.MergedAt = ""
	attempt := nativeAttempt("metadata-native-preserve", "prepared")
	mustNativePublish(t, f, NativePublication{Pull: omitted, Attempt: &attempt})
	kept := metadataRead(t, f, 1, "")
	if !reflect.DeepEqual(kept.Pull.Diff, p.Diff) || kept.Pull.IsDraft == nil || *kept.Pull.IsDraft != draft || kept.Pull.MergedAt != p.MergedAt {
		t.Fatal("native publication discarded metadata")
	}
	omitted.HeadSHA = strings.Repeat("d", 40)
	omitted.State = "open"
	next := nativeAttempt("metadata-native-move", "prepared")
	next.HeadSHA = omitted.HeadSHA
	mustNativePublish(t, f, NativePublication{Pull: omitted, Attempt: &next})
	moved := metadataRead(t, f, 1, "")
	if moved.Pull.Diff != nil || moved.Pull.IsDraft != nil || moved.Pull.MergedAt != "" {
		t.Fatal("metadata followed old head")
	}
}

func TestPullMetadataNativeDiffPreservesLongBranchIdentity(t *testing.T) {
	f := newAPIFixture(t)
	pull := nativePull(1)
	historyObservationPost(t, f, reviewRequest(0, []PullInput{pull}), "long-branch-initial")
	branches := PullBranches{HeadRepositoryID: 701, HeadRef: strings.Repeat("h", 218), DeliveryRef: strings.Repeat("d", 218)}
	sourcePull := pull
	sourcePull.Branches = &branches
	pinned := publishTopologyFacts(t, f, sourcePull)
	pull.Diff = &PullDiff{Files: 2147483647, Additions: 2147483647, Deletions: 2147483647}
	attempt := nativeAttempt("long-branch-diff", "prepared")
	mustNativePublish(t, f, NativePublication{Pull: pull, Attempt: &attempt})
	var state, raw string
	if err := f.store.DB().QueryRow(`SELECT state,metadata_json FROM review_pull_versions WHERE project_id=? AND number=1 ORDER BY version_revision DESC LIMIT 1`, f.project).Scan(&state, &raw); err != nil {
		t.Fatal(err)
	}
	meta, err := ReadPullMetadata(raw, state)
	if err != nil || len(raw) <= 512 || !reflect.DeepEqual(meta.Branches, &branches) || !reflect.DeepEqual(meta.Diff, pull.Diff) {
		t.Fatalf("same-comparison update did not retain exact diff and identity (%d bytes): %#v, %v", len(raw), meta, err)
	}
	if got := metadataRead(t, f, 1, pinned.ID); got.Pull.Diff != nil {
		t.Fatal("pinned branch-bearing snapshot gained the later diff")
	}
	// Retained branch identity is internal metadata, not exposed by the
	// compact pull response. Verify the same pinned version in storage.
	if err := f.store.DB().QueryRow(`SELECT state,metadata_json FROM review_pull_versions
 WHERE project_id=? AND number=1 AND version_revision=?`, f.project, pinned.Revision).Scan(&state, &raw); err != nil {
		t.Fatal(err)
	}
	meta, err = ReadPullMetadata(raw, state)
	if err != nil || meta.Diff != nil || !reflect.DeepEqual(meta.Branches, &branches) {
		t.Fatalf("pinned snapshot lost branch identity or gained the later diff: %#v, %v", meta, err)
	}
	if got := metadataRead(t, f, 1, ""); !reflect.DeepEqual(got.Pull.Diff, pull.Diff) {
		t.Fatal("current read lost the diff")
	}
	if err := ValidatePullMetadataHistory(t.Context(), f.store.DB()); err != nil {
		t.Fatal(err)
	}
	if err := ValidateLegacyPullMetadataHistory(t.Context(), f.store.DB()); err == nil {
		t.Fatal("wide row was accepted by the predecessor backup validator")
	}
}
