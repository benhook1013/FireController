package backup

import (
	"context"
	"database/sql"
	"encoding/json"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/benhook1013/FireController/internal/core"
	"github.com/benhook1013/FireController/internal/reviewexec"
	"github.com/benhook1013/FireController/internal/reviews"
)

func externalHostedInventoryFixture(t *testing.T) *restoreFixture {
	t.Helper()
	f := currentSummaryInventoryFixture(t)
	if err := reviewexec.EnsureSchema(t.Context(), f.store); err != nil {
		t.Fatal(err)
	}
	err := f.store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
		_, err := reviews.InitializeExternalHostedFrontier(ctx, tx, f.project, 991, 7)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	run := reviews.RunInput{SourceRunID: "run:00000000-0000-0000-0000-000000000001", Channel: "hosted", HeadSHA: strings.Repeat("c", 40), Scope: "Original external source comparison", Outcome: "completed", Complete: true, Attributable: true, StartedAt: "2026-10-20T00:00:00Z", FinishedAt: "2026-10-20T00:01:00Z", Found: 1, Findings: []reviews.Finding{{SourceFindingID: "github-comment-1", Title: "Original external finding", Detail: "Literal retained provider detail", Severity: "medium"}}}
	err = f.store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
		_, changed, err := reviews.PublishExternalHosted(ctx, tx, core.Scope{ProjectID: f.project, PrincipalID: "synthetic-observer"}, 991, 7, []reviews.RunInput{run})
		if err == nil && !changed {
			t.Fatal("external fixture must append")
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return f
}
func TestExternalHostedCanonicalBackupAndInactiveRestore(t *testing.T) {
	f := externalHostedInventoryFixture(t)
	const source = "run:00000000-0000-0000-0000-000000000001"
	const requestedAt, completedAt = "2026-10-20T00:00:30Z", "2026-10-20T00:01:00Z"
	var timedRunID string
	if err := f.store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
		var err error
		timedRunID, err = reviews.RecordExternalHostedRequestTime(ctx, tx, f.project, 991, 7, strings.Repeat("c", 40), source, requestedAt, completedAt)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	before := backupRows(t, f.store.DB())
	bundle := restoreBundle(t, f)
	immutable := restoreTree(t, bundle.Path)
	if _, err := Inspect(t.Context(), bundle.Path); err != nil {
		t.Fatal(err)
	}
	destination := filepath.Join(t.TempDir(), "inactive-external-hosted")
	restored, err := Restore(t.Context(), bundle.Path, destination)
	if err != nil || restored.State != "inactive" {
		t.Fatal(restored, err)
	}
	db, err := openSnapshot(t.Context(), filepath.Join(destination, "firecontroller.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	after := backupRows(t, db)
	for table, rows := range before {
		if table != "metadata" && table != "credentials" && after[table] != rows {
			t.Fatal("restore changed source", table)
		}
	}
	var count int
	if err = db.QueryRow(`SELECT count(*) FROM review_hosted_discovery_state`).Scan(&count); err != nil || count != 1 {
		t.Fatal(count, err)
	}
	var restoredPull int64
	var restoredTime string
	if err = db.QueryRow(`SELECT pull_number,requested_at FROM review_hosted_request_times WHERE project_id=? AND run_id=?`, f.project, timedRunID).Scan(&restoredPull, &restoredTime); err != nil || restoredPull != 7 || restoredTime != requestedAt {
		t.Fatal("restore changed Hosted timing", restoredPull, restoredTime, err)
	}
	var detail, head string
	var finalized, hosted int
	if err = db.QueryRow(`SELECT t.detail FROM review_finding_versions f JOIN review_finding_texts t USING(project_id,run_id,source_finding_id,text_revision) WHERE f.source_finding_id='github-comment-1'`).Scan(&detail); err != nil || detail != "Literal retained provider detail" {
		t.Fatal(detail, err)
	}
	if err = db.QueryRow(`SELECT head_sha,finalized FROM review_run_versions WHERE source='github-hosted-observer'`).Scan(&head, &finalized); err != nil || head != strings.Repeat("c", 40) || finalized != 0 {
		t.Fatal(head, finalized, err)
	}
	if err = db.QueryRow(`SELECT hosted_run_count FROM review_current_totals WHERE pull_number=7`).Scan(&hosted); err != nil || hosted != 1 {
		t.Fatal(hosted, err)
	}
	if err = reviews.ValidateExternalHostedFrontiers(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before, backupRows(t, f.store.DB())) || !reflect.DeepEqual(immutable, restoreTree(t, bundle.Path)) {
		t.Fatal("backup proof changed original source")
	}
}
func TestExternalHostedRehashedFrontierAndEvidenceIndexCorruptionRefused(t *testing.T) {
	for _, tc := range []struct {
		name, sql string
		physical  bool
	}{
		{"malformed-cutoff", `UPDATE review_hosted_discovery_state SET cutoff_at='invalid'`, true},
		{"noncanonical-cutoff", `UPDATE review_hosted_discovery_state SET cutoff_at='2026-10-20T01:00:00+01:00'`, true},
		{"oversized-cutoff", `UPDATE review_hosted_discovery_state SET cutoff_at=hex(zeroblob(16384))`, true},
		{"missing-initialized", `UPDATE review_hosted_discovery_state SET initialized_at=''`, true},
		{"frontier-index", `DROP INDEX review_run_versions_external_source; CREATE INDEX review_run_versions_external_source ON review_run_versions(source_run_id,project_id)`, false},
		{"evidence-index", `DROP INDEX review_evidence_hosted_run; CREATE INDEX review_evidence_hosted_run ON review_execution_evidence(project_id,body_json)`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := externalHostedInventoryFixture(t)
			bundle := restoreBundle(t, f)
			mutateBundleSQL(t, bundle.Path, tc.sql)
			assertCurrentSummaryInventoryRefused(t, bundle, tc.physical)
		})
	}
}
func TestExternalHostedAuthenticSchemaNineBackupRemainsSupported(t *testing.T) {
	testAuthenticChannelCountSchemaBackup(t, 9)
}
func TestExternalHostedAuthenticSchemaTenBackupRemainsSupported(t *testing.T) {
	testAuthenticChannelCountSchemaBackup(t, 10)
}

func TestExternalHostedEvidenceThreeBackupRemainsSupported(t *testing.T) {
	f := externalHostedInventoryFixture(t)
	if _, err := f.store.DB().Exec(`DROP TABLE review_cli_evidence_recovery; DROP TABLE review_activity_evidence; DROP INDEX review_evidence_hosted_publication; DROP INDEX review_evidence_hosted_run; UPDATE metadata SET value='3' WHERE key='schema:review_evidence'`); err != nil {
		t.Fatal(err)
	}
	before := backupRows(t, f.store.DB())
	bundle := restoreBundle(t, f)
	if _, err := Inspect(t.Context(), bundle.Path); err != nil {
		t.Fatal(err)
	}
	destination := filepath.Join(t.TempDir(), "inactive-evidence-three")
	if _, err := Restore(t.Context(), bundle.Path, destination); err != nil {
		t.Fatal(err)
	}
	db, err := openSnapshot(t.Context(), filepath.Join(destination, "firecontroller.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	versions, err := validateSchema(t.Context(), db, true)
	if err != nil || versions["review_evidence"] != 3 {
		t.Fatal(versions, err)
	}
	if !reflect.DeepEqual(before, backupRows(t, f.store.DB())) {
		t.Fatal("old evidence proof rewrote source")
	}
}

func TestUninstalledReviewTimingAndCacheRemainAbsentAcrossBackup(t *testing.T) {
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "source")
	store, err := core.Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	check := func(db *sql.DB) {
		t.Helper()
		var stamp, epoch, timingTable bool
		err := db.QueryRowContext(ctx, `SELECT
			EXISTS(SELECT 1 FROM metadata WHERE key=?),
			EXISTS(SELECT 1 FROM metadata WHERE key='review:queue_window_epoch'),
			EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='review_hosted_request_times')`,
			"schema:"+reviews.QueueWindowCacheDomain).Scan(&stamp, &epoch, &timingTable)
		if err != nil || stamp || epoch || timingTable {
			t.Fatal("uninstalled domains changed", stamp, epoch, timingTable, err)
		}
	}
	check(store.DB())
	bundle, err := Create(ctx, store, dir, filepath.Join(t.TempDir(), "bundles"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Inspect(ctx, bundle.Path); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(t.TempDir(), "inactive")
	if result, err := Restore(ctx, bundle.Path, dest); err != nil || result.State != "inactive" {
		t.Fatal(result, err)
	}
	db, err := openSnapshot(ctx, filepath.Join(dest, "firecontroller.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	check(db)
}

func TestExternalHostedIdentityCanonicalBackupAndInactiveRestore(t *testing.T) {
	f := externalHostedInventoryFixture(t) // Also retains a readable legacy observer run.
	ctx := t.Context()
	tuple := reviews.ExternalHostedIdentityTuple{
		SourceRunID: "publication:24890636-bda3-4920-9354-902f85a8a198",
		HeadSHA:     strings.Repeat("c", 40), ProviderAttemptID: "bbce5383-c5a0-4586-8aec-af6d586d2412",
		ReviewIDs: []int64{1041, 1058},
	}
	run := reviews.RunInput{
		SourceRunID: tuple.SourceRunID, Channel: "hosted", HeadSHA: tuple.HeadSHA,
		Reviewer: "CodeRabbit", Scope: "Original external source comparison", Outcome: "completed",
		Complete: true, Attributable: true, StartedAt: "2026-10-20T00:02:00Z", FinishedAt: "2026-10-20T00:03:00Z",
		Found: 1, Findings: []reviews.Finding{
			{SourceFindingID: "github-comment-2", Title: "Manual source finding", Detail: "Original provider finding", Severity: "medium"},
		},
	}
	var published reviews.Receipt
	err := f.store.BackgroundWrite(ctx, func(ctx context.Context, tx *sql.Tx) error {
		var changed bool
		var err error
		published, changed, err = reviews.PublishObservedExternalHosted(ctx, tx, core.Scope{
			ProjectID: f.project, PrincipalID: "service-hosted-observer",
		}, 991, 7, []reviews.RunInput{run}, map[string]reviews.ExternalHostedIdentityTuple{tuple.SourceRunID: tuple})
		if err == nil && !changed {
			t.Fatal("trusted observer fixture must append")
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	const identityTable = "review_external_hosted_identities"
	before := backupRows(t, f.store.DB())[identityTable]
	bundle := restoreBundle(t, f)
	immutable := restoreTree(t, bundle.Path)
	if _, err := Inspect(ctx, bundle.Path); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "inactive-observer-identity")
	restored, err := Restore(ctx, bundle.Path, target)
	if err != nil || restored.State != "inactive" {
		t.Fatal(restored, err)
	}
	db, err := openSnapshot(ctx, filepath.Join(target, "firecontroller.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if after := backupRows(t, db)[identityTable]; before == "" || after != before {
		t.Fatal("restore did not preserve the exact observer identity")
	}
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	id := reviews.ExternalHostedRunID(f.project, tuple.SourceRunID)
	detail, err := reviews.ExternalHostedSettlementRun(ctx, tx, f.project, 991, 7, id)
	if err != nil || detail.Run.Finalized || len(detail.Findings) != 1 {
		t.Fatal("ordinary restored observer review was not readable as pending", detail, err)
	}
	got, err := reviews.ReadExternalHostedIdentity(ctx, tx, f.project, 991, 7, detail.Run)
	if err != nil || !reflect.DeepEqual(got, tuple) {
		t.Fatal("restored observer custody changed", got, err)
	}
	var count int
	var snapshot string
	var revision int64
	if err := tx.QueryRowContext(ctx, `SELECT count(*),min(origin_snapshot_id),min(origin_revision)
 FROM review_external_hosted_identities WHERE project_id=?`, f.project).Scan(&count, &snapshot, &revision); err != nil ||
		count != 1 || snapshot != published.ID || revision != published.Revision {
		t.Fatal("archive changed observer origin or manufactured a legacy witness", count, snapshot, revision, err)
	}
	if !reflect.DeepEqual(immutable, restoreTree(t, bundle.Path)) {
		t.Fatal("inspect or restore changed the signed source bundle")
	}
}

func TestExternalHostedRoundCreditRestoresExactSelectedRun(t *testing.T) {
	f := externalHostedInventoryFixture(t)
	ctx := t.Context()
	const pull = 7
	tuple := reviews.ExternalHostedIdentityTuple{
		SourceRunID: "publication:24890636-bda3-4920-9354-902f85a8a198",
		HeadSHA:     strings.Repeat("c", 40), ProviderAttemptID: "bbce5383-c5a0-4586-8aec-af6d586d2412",
		ReviewIDs: []int64{1041},
	}
	run := reviews.RunInput{
		SourceRunID: tuple.SourceRunID, Channel: "hosted", HeadSHA: tuple.HeadSHA,
		Reviewer: "CodeRabbit", Scope: "Original external source comparison", Outcome: "completed",
		Complete: true, Attributable: true, StartedAt: "2026-10-20T00:02:00Z", FinishedAt: "2026-10-20T00:03:00Z",
		Findings: []reviews.Finding{},
	}
	if err := f.store.BackgroundWrite(ctx, func(ctx context.Context, tx *sql.Tx) error {
		_, _, err := reviews.PublishObservedExternalHosted(ctx, tx,
			core.Scope{ProjectID: f.project, PrincipalID: "service-hosted-observer"},
			991, pull, []reviews.RunInput{run}, map[string]reviews.ExternalHostedIdentityTuple{tuple.SourceRunID: tuple})
		return err
	}); err != nil {
		t.Fatal(err)
	}

	e, err := reviewexec.New(f.store, nil)
	if err != nil {
		t.Fatal(err)
	}
	scope := routePolicyInventoryScope(t, f)
	zero, max := int64(0), int64(2)
	if _, err = e.ConfigureRoundControl(ctx, scope, "restore-external-round-grant", pull, "hosted",
		reviewexec.RoundControlRequest{ExpectedRevision: &zero, Action: "grant", Minimum: &zero, Maximum: &max}); err != nil {
		t.Fatal(err)
	}
	runID := reviews.ExternalHostedRunID(f.project, tuple.SourceRunID)
	count := true
	raw, err := e.SettleExternalHosted(ctx, scope, "restore-external-round-settle", pull, reviewexec.ExternalHostedSettlement{
		CountRound: &count, Runs: []reviewexec.ExternalHostedSelectedRun{{RunID: runID, Findings: []reviewexec.ExternalHostedDecision{}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	var receipt struct {
		ID           string `json:"id"`
		RoundCounted bool   `json:"round_counted"`
	}
	if err = json.Unmarshal(raw, &receipt); err != nil || receipt.ID == "" || !receipt.RoundCounted {
		t.Fatal("settlement must count the selected run", string(raw), err)
	}

	before := backupRows(t, f.store.DB())
	bundle := restoreBundle(t, f)
	if _, err = Inspect(ctx, bundle.Path); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "inactive-external-round")
	restored, err := Restore(ctx, bundle.Path, target)
	if err != nil || restored.State != "inactive" {
		t.Fatal(restored, err)
	}
	db, err := openSnapshot(ctx, filepath.Join(target, "firecontroller.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	var used, members int64
	var restoredRun, batch string
	if err = db.QueryRowContext(ctx, `SELECT used FROM review_round_controls WHERE project_id=? AND pull_number=? AND channel='hosted'`,
		f.project, pull).Scan(&used); err != nil || used != 1 {
		t.Fatal("restored round control must retain one used round", used, err)
	}
	if err = db.QueryRowContext(ctx, `SELECT count(*), coalesce(min(run_id),''), coalesce(min(batch_id),'') FROM review_round_external_members WHERE project_id=?`,
		f.project).Scan(&members, &restoredRun, &batch); err != nil || members != 1 || restoredRun != runID || batch != receipt.ID {
		t.Fatal("restored credit must belong to exactly the selected run and batch", members, restoredRun, batch, err)
	}
	after := backupRows(t, db)
	for _, table := range []string{"review_round_controls", "review_round_changes", "review_round_external_credits", "review_round_external_members"} {
		if before[table] != after[table] {
			t.Fatal("restore changed retained credit state", table)
		}
	}
}
