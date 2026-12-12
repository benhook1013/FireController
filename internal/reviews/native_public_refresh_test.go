package reviews

import (
	"context"
	"database/sql"
	"fmt"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/FireController-FireDevOps/FireController/internal/presentationmodel"
	"github.com/FireController-FireDevOps/FireController/internal/publicsite"
)

func TestNativePrivateAttemptSkipsPublicBuilderButPublicFactsRefresh(t *testing.T) {
	f := newAPIFixture(t)
	if err := publicsite.EnsureSchema(t.Context(), f.store); err != nil {
		t.Fatal(err)
	}
	pull := nativePull(1)
	pull.State = "open"
	f.observe(t, reviewRequest(0, []PullInput{pull}), "initial-public-lifecycle")
	site := publicsite.New(f.store, PublicSiteReviewFacts)
	r := httptest.NewRequest("PUT", "/", nil)
	r.SetPathValue("project_id", f.project)
	r.Header.Set("Authorization", "Bearer "+f.admin)
	r.Header.Set("X-FC-Instance", f.store.InstanceID())
	scope, err := f.store.AdminScope(r)
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := publicsite.NormalizeManifest(publicsite.Manifest{Slug: "native-public-noop", Presentation: presentationmodel.Config{Name: "Native public test"}, Reviews: []publicsite.EnrolledReview{{Number: 1, Title: "First PR", URL: "https://github.com/owner/reviews/pull/1"}, {Number: 2, Title: "Second PR", URL: "https://github.com/owner/reviews/pull/2"}}})
	if err != nil {
		t.Fatal(err)
	}
	approved := publicsite.Approved{ExpectedRevision: 0, Enabled: true, Manifest: manifest}
	preview, err := site.Preview(t.Context(), scope, approved)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := site.Apply(t.Context(), scope, "enable-native-public", approved, preview.SHA256); err != nil {
		t.Fatal(err)
	}
	for _, statement := range []string{`CREATE TABLE native_public_probe(calls INTEGER NOT NULL)`, `INSERT INTO native_public_probe VALUES(0)`, `CREATE TRIGGER native_public_refresh_probe AFTER UPDATE ON project_publications BEGIN UPDATE native_public_probe SET calls=calls+1; END`} {
		if _, err := f.store.DB().Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	read := func() publicsite.Snapshot {
		t.Helper()
		value, err := site.Current(t.Context(), manifest.Slug)
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	probe := func() int {
		t.Helper()
		var value int
		if err := f.store.DB().QueryRow(`SELECT calls FROM native_public_probe`).Scan(&value); err != nil {
			t.Fatal(err)
		}
		return value
	}
	first := read()
	attempt := nativeAttempt("private-active", "active")
	privateBefore := nativeCurrentRevision(t, f)
	mustNativePublish(t, f, NativePublication{Pull: pull, Attempt: &attempt})
	if nativeCurrentRevision(t, f) <= privateBefore || probe() != 0 || !reflect.DeepEqual(first, read()) {
		t.Fatal("private attempt rebuilt or changed public projection")
	}
	// Qualify the probe against the real full builder, even when it computes
	// identical content: successful no-op cleanup still updates publication.
	if err := f.store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
		return publicsite.Refresh(ctx, tx, f.project, PublicSiteReviewFacts)
	}); err != nil {
		t.Fatal(err)
	}
	if probe() != 1 || !reflect.DeepEqual(first, read()) {
		t.Fatal("probe did not observe the actual unchanged-content builder")
	}
	pull.State = "closed"
	attempt = nativeAttempt("lifecycle-change", "active")
	mustNativePublish(t, f, NativePublication{Pull: pull, Attempt: &attempt})
	closed := read()
	if closed.Revision != first.Revision+1 || closed.Content.Reviews[0].Lifecycle != "closed" || probe() <= 1 {
		t.Fatal("attempt publication hid a lifecycle change", closed)
	}
	newPull := nativePull(2)
	newPull.State = "open"
	attempt = nativeAttempt("initial-second-pr", "active")
	mustNativePublish(t, f, NativePublication{Pull: newPull, Attempt: &attempt})
	introduced := read()
	if introduced.Revision != closed.Revision+1 || introduced.Content.Reviews[1].Lifecycle != "open" {
		t.Fatal("new PR attempt did not publish its initial lifecycle", introduced)
	}
	run := nativeRun("new-public-finalized")
	mustNativePublish(t, f, NativePublication{Pull: pull, Run: &run})
	finalized := read()
	if finalized.Revision != introduced.Revision+1 || len(finalized.Content.Reviews[0].CLI) != 1 {
		t.Fatal("finalized run did not refresh public facts", finalized)
	}
	// Optional malformed public configuration must not turn an unrelated
	// private attempt into projection work or a fresh projection error.
	if _, err := f.store.DB().Exec(`UPDATE project_publications SET manifest_json='{' WHERE project_id=?`, f.project); err != nil {
		t.Fatal(err)
	}
	priorProbe := probe()
	attempt = nativeAttempt("private-after-invalid-public-record", "active")
	mustNativePublish(t, f, NativePublication{Pull: pull, Attempt: &attempt})
	var refreshError string
	if err := f.store.DB().QueryRow(`SELECT refresh_error FROM project_publications WHERE project_id=?`, f.project).Scan(&refreshError); err != nil {
		t.Fatal(err)
	}
	if refreshError != "" || probe() != priorProbe || !reflect.DeepEqual(finalized, read()) {
		t.Fatal("private attempt touched malformed optional public projection", refreshError)
	}
}

func nativeCurrentRevision(t *testing.T, f *apiFixture) int64 {
	t.Helper()
	var revision int64
	if err := f.store.DB().QueryRow(`SELECT revision FROM review_workspace WHERE project_id=?`, f.project).Scan(&revision); err != nil {
		t.Fatal(err)
	}
	return revision
}

func TestNativePublicOverflowRetainsPrivateWorkAndRefreshesBoundedWindow(t *testing.T) {
	f := newAPIFixture(t)
	if err := publicsite.EnsureSchema(t.Context(), f.store); err != nil {
		t.Fatal(err)
	}
	pull := nativePull(1)
	for i := 0; i < 100; i++ {
		pull.Runs = append(pull.Runs, nativeRun(fmt.Sprintf("public-boundary-%d", i)))
	}
	f.observe(t, reviewRequest(0, []PullInput{pull}), "public-capacity-100")
	site := publicsite.New(f.store, PublicSiteReviewFacts)
	request := httptest.NewRequest("PUT", "/", nil)
	request.SetPathValue("project_id", f.project)
	request.Header.Set("Authorization", "Bearer "+f.admin)
	request.Header.Set("X-FC-Instance", f.store.InstanceID())
	scope, err := f.store.AdminScope(request)
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := publicsite.NormalizeManifest(publicsite.Manifest{Slug: "native-public-overflow", Presentation: presentationmodel.Config{Name: "Public boundary"}, Reviews: []publicsite.EnrolledReview{{Number: 1, Title: "Retained PR", URL: "https://github.com/owner/reviews/pull/1"}}})
	if err != nil {
		t.Fatal(err)
	}
	approved := publicsite.Approved{ExpectedRevision: 0, Enabled: true, Manifest: manifest}
	preview, err := site.Preview(t.Context(), scope, approved)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = site.Apply(t.Context(), scope, "enable-public-boundary", approved, preview.SHA256); err != nil {
		t.Fatal(err)
	}
	before, err := site.Current(t.Context(), manifest.Slug)
	if err != nil || len(before.Content.Reviews) != 1 || len(before.Content.Reviews[0].CLI) != 100 {
		t.Fatal("exact capacity did not publish normally", before, err)
	}
	pull.Runs = nil
	run := nativeRun("native-beyond-public-capacity")
	// Public refresh preserves earlier rounds before bounding the chronological
	// window. Give this new completion a later time; equal timestamps use
	// salted opaque keys and do not establish which round is newest.
	run.StartedAt, run.FinishedAt = "2026-01-01T00:01:00Z", "2026-01-01T00:02:00Z"
	receipt := mustNativePublish(t, f, NativePublication{Pull: pull, Run: &run})
	var current PullResponse
	nativeRead(t, f, "/pulls/1", &current)
	if current.SnapshotID != receipt.ID || current.Pull.RunCount != 101 {
		t.Fatal("public overflow erased native history", current, receipt)
	}
	var detail RunDetailResponse
	nativeRead(t, f, "/runs/"+runOpaqueID(f.project, nativeSource, run.SourceRunID), &detail)
	if detail.Run.Source != nativeSource || detail.Run.SourceRunID != run.SourceRunID || !detail.Run.Finalized || len(detail.Findings) != 1 || !reflect.DeepEqual(detail.Findings[0].Finding, run.Findings[0]) {
		t.Fatal("native result, finding detail or fix proof not retained", detail)
	}
	after, err := site.Current(t.Context(), manifest.Slug)
	if err != nil || after.Revision != before.Revision+1 || len(after.Content.Reviews) != 1 {
		t.Fatal("native result did not refresh public history", after, err)
	}
	window := after.Content.Reviews[0]
	if len(window.CLI) != 100 || !window.CLIHasMore || len(window.Hosted) != 0 || window.HostedHasMore {
		t.Fatalf("native result did not advance the bounded public window: CLI%d more%t Hosted%d more%t", len(window.CLI), window.CLIHasMore, len(window.Hosted), window.HostedHasMore)
	}
	// Published content sorts chronologically, with opaque identity breaking
	// ties, independently of source position. Exactly one new native result
	// replaces one older public round.
	oldRounds := make(map[string]publicsite.PublicRound)
	for _, old := range before.Content.Reviews[0].CLI {
		oldRounds[old.Key] = old
	}
	introduced := 0
	for _, round := range window.CLI {
		if old, exists := oldRounds[round.Key]; exists {
			if !reflect.DeepEqual(round, old) {
				t.Fatal("native publication changed an existing public round")
			}
		} else {
			introduced++
			if round.Found != run.Found || round.Accepted != run.Accepted || round.Routed != run.Routed || round.Complete != run.Complete {
				t.Fatal("new public round lost native counts", round)
			}
		}
	}
	if introduced != 1 {
		t.Fatalf("native publication introduced %d public rounds, want1", introduced)
	}
	var reason string
	if err = f.store.DB().QueryRow(`SELECT refresh_error FROM project_publications WHERE project_id=?`, f.project).Scan(&reason); err != nil || reason != "" {
		t.Fatal("bounded native public refresh reported a projection error", reason, err)
	}
}
