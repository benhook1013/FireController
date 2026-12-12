package backup

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/FireController-FireDevOps/FireController/internal/adoptionholds"
	"github.com/FireController-FireDevOps/FireController/internal/coordimport"
	"github.com/FireController-FireDevOps/FireController/internal/core"
	"github.com/FireController-FireDevOps/FireController/internal/historycollect"
	"github.com/FireController-FireDevOps/FireController/internal/inbox"
	"github.com/FireController-FireDevOps/FireController/internal/jobs"
	"github.com/FireController-FireDevOps/FireController/internal/opvars"
	"github.com/FireController-FireDevOps/FireController/internal/presentation"
	"github.com/FireController-FireDevOps/FireController/internal/projectmap"
	"github.com/FireController-FireDevOps/FireController/internal/publicsite"
	"github.com/FireController-FireDevOps/FireController/internal/reviewexec"
	"github.com/FireController-FireDevOps/FireController/internal/reviewruntime"
	"github.com/FireController-FireDevOps/FireController/internal/reviews"
	"github.com/FireController-FireDevOps/FireController/internal/strictjson"
	"github.com/FireController-FireDevOps/FireController/internal/tracking"
)

const maxCLIExhaustionArtifactBytes int64 = reviewruntime.MaxCLIExhaustionArtifactBytes

var cliName = regexp.MustCompile(`^review_attempt_[0-9a-f]{32}\.json$`)
var hostedName = regexp.MustCompile(`^review_attempt_[0-9a-f]{32}-hosted-[0-9a-f]{64}\.json$`)

func artifactPath(path string) (string, int64, bool) {
	parts := strings.Split(path, "/")
	if len(parts) != 2 {
		return "", 0, false
	}
	switch parts[0] {
	case "cli-exhaustion-captures":
		if cliName.MatchString(parts[1]) {
			return strings.TrimSuffix(parts[1], ".json"), maxCLIExhaustionArtifactBytes, true
		}
	case "review-captures":
		if cliName.MatchString(parts[1]) {
			return strings.TrimSuffix(parts[1], ".json"), maxCLICaptureBytes, true
		}
	case "hosted-review-captures":
		if hostedName.MatchString(parts[1]) {
			return parts[1][:len("review_attempt_")+32], maxHostedCaptureBytes, true
		}
	}
	return "", 0, false
}

// Each managed-directory walk is bounded to maxArtifacts entries, including
// ignored temporary/unrelated names; the combined retained inventory has the
// same bound. Database bytes and artifact sums stream without a deployment cap.
func copyInventory(ctx context.Context, source, destination string) ([]Artifact, error) {
	items := make([]Artifact, 0)
	for _, name := range []string{"review-captures", "hosted-review-captures", "cli-exhaustion-captures"} {
		dir := filepath.Join(source, name)
		_, err := os.Lstat(dir)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil || privateDirectory(dir, false) != nil {
			return nil, invalid()
		}
		f, err := os.Open(dir)
		if err != nil {
			return nil, unavailable()
		}
		entries := 0
		for {
			batch, e := f.ReadDir(512)
			if e != nil && e != io.EOF {
				f.Close()
				return nil, unavailable()
			}
			for _, entry := range batch {
				entries++
				if entries > maxArtifacts || checkContext(ctx) != nil {
					f.Close()
					return nil, unavailable()
				}
				relative := name + "/" + entry.Name()
				_, limit, recognized := artifactPath(relative)
				if !recognized {
					continue
				}
				info, err := entry.Info()
				if err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
					f.Close()
					return nil, invalid()
				}
				if len(items) >= maxArtifacts {
					f.Close()
					return nil, invalid()
				}
				if privateDirectory(filepath.Join(destination, name), true) != nil {
					f.Close()
					return nil, invalid()
				}
				a, err := copyPrivate(ctx, filepath.Join(dir, entry.Name()), filepath.Join(destination, name, entry.Name()), limit)
				if err != nil {
					f.Close()
					return nil, err
				}
				a.Path = relative
				if name == "hosted-review-captures" && !strings.HasSuffix(relative, "-"+a.SHA256+".json") {
					f.Close()
					return nil, invalid()
				}
				items = append(items, a)
			}
			if e == io.EOF {
				break
			}
		}
		f.Close()
		if len(items) > 0 {
			if _, err := os.Lstat(filepath.Join(destination, name)); err == nil {
				if err = syncDirectory(filepath.Join(destination, name)); err != nil {
					return nil, err
				}
			}
		}
	}
	return items, nil
}
func checkBundleFiles(ctx context.Context, root string, expected map[string]bool) error {
	directory, err := os.Open(root)
	if err != nil {
		return unavailable()
	}
	var entries []os.DirEntry
	for {
		batch, e := directory.ReadDir(7)
		entries = append(entries, batch...)
		if len(entries) > 6 {
			directory.Close()
			return invalid()
		}
		if e == io.EOF {
			break
		}
		if e != nil {
			directory.Close()
			return unavailable()
		}
		if checkContext(ctx) != nil {
			directory.Close()
			return unavailable()
		}
	}
	directory.Close()
	found := map[string]bool{}
	for _, entry := range entries {
		if checkContext(ctx) != nil {
			return unavailable()
		}
		name := entry.Name()
		if name == "review-captures" || name == "hosted-review-captures" || name == "cli-exhaustion-captures" {
			dir := filepath.Join(root, name)
			if privateDirectory(dir, false) != nil {
				return invalid()
			}
			f, err := os.Open(dir)
			if err != nil {
				return unavailable()
			}
			count := 0
			for {
				batch, e := f.ReadDir(512)
				if e != nil && e != io.EOF {
					f.Close()
					return unavailable()
				}
				for _, child := range batch {
					count++
					if count > maxArtifacts {
						f.Close()
						return invalid()
					}
					if err := checkContext(ctx); err != nil {
						f.Close()
						return err
					}
					relative := name + "/" + child.Name()
					if !expected[relative] {
						f.Close()
						return invalid()
					}
					if _, err = privateFile(filepath.Join(dir, child.Name())); err != nil {
						f.Close()
						return err
					}
					found[relative] = true
				}
				if e == io.EOF {
					break
				}
			}
			f.Close()
		} else {
			if !expected[name] {
				return invalid()
			}
			if _, err = privateFile(filepath.Join(root, name)); err != nil {
				return err
			}
			found[name] = true
		}
	}
	for path := range expected {
		if !found[path] {
			return invalid()
		}
	}
	return nil
}

type sqlReader interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func validatePublicSiteIdentity(ctx context.Context, db sqlReader) error {
	var uniqueSlug bool
	if db.QueryRowContext(ctx, `SELECT EXISTS (
 SELECT 1 FROM pragma_index_list('project_publications') i WHERE i."unique"=1 AND i.partial=0
 AND (SELECT count(*) FROM pragma_index_xinfo(i.name) WHERE key=1)=1
 AND EXISTS (SELECT 1 FROM pragma_index_xinfo(i.name) WHERE key=1 AND name='slug' AND cid>=0 AND coll='BINARY')
)`).Scan(&uniqueSlug) != nil || !uniqueSlug {
		return invalid()
	}
	return nil
}

// SQLite exposes the primary-key shape through table_xinfo but not whether its
// generated rowid is AUTOINCREMENT. Verify the supported migration's leading
// declaration, rather than matching that keyword inside comments or strings.
var jobUpdateSequence = regexp.MustCompile(`(?i)^CREATE\s+TABLE\s+(?:job_updates|"job_updates")\s*\(\s*sequence\s+INTEGER\s+PRIMARY\s+KEY\s+AUTOINCREMENT\s*,`)

func validateJobUpdateIdentity(ctx context.Context, db sqlReader) error {
	var definition sql.NullString
	if db.QueryRowContext(ctx, `SELECT CASE WHEN length(CAST(sql AS BLOB))<=4096 THEN sql ELSE NULL END FROM sqlite_schema WHERE type='table' AND name='job_updates'`).Scan(&definition) != nil || !definition.Valid || !jobUpdateSequence.MatchString(definition.String) {
		return invalid()
	}
	// The generated opaque ID is independently unique; an index with extra
	// columns, an expression, a partial predicate or another collation cannot
	// substitute for that identity. Index names are not part of the contract.
	var uniqueID bool
	if db.QueryRowContext(ctx, `SELECT EXISTS (
 SELECT 1 FROM pragma_index_list('job_updates') i WHERE i."unique"=1 AND i.partial=0
 AND (SELECT count(*) FROM pragma_index_xinfo(i.name) WHERE key=1)=1
 AND EXISTS (SELECT 1 FROM pragma_index_xinfo(i.name) WHERE key=1 AND name='id' AND cid>=0 AND coll='BINARY')
)`).Scan(&uniqueID) != nil || !uniqueID {
		return invalid()
	}
	return nil
}

// validateSchema accepts only the schema a new database gets: the same
// tables, indexes, views and triggers, and the same domain versions. Backup and
// recovery share it, so they never read or restore any other layout.
func validateSchema(ctx context.Context, db sqlReader, allowInactive bool) (map[string]int, error) {
	var version int
	if db.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&version) != nil || version != core.SchemaVersion {
		return nil, invalid()
	}
	matches, err := core.MatchesBaselineSchema(ctx, db)
	if err != nil {
		return nil, classifySnapshotCheck(ctx)
	}
	if !matches {
		return nil, invalid()
	}
	rows, err := db.QueryContext(ctx, `SELECT CASE WHEN length(CAST(key AS BLOB))<=128 THEN key END,CASE WHEN length(CAST(value AS BLOB))<=4096 THEN value END FROM metadata WHERE key LIKE 'schema:%' LIMIT 129`)
	if err != nil {
		return nil, invalid()
	}
	versions := map[string]int{}
	for rows.Next() {
		var key, value string
		if rows.Scan(&key, &value) != nil || len(versions) >= 128 {
			rows.Close()
			return nil, invalid()
		}
		n, e := strconv.Atoi(value)
		if e != nil || strconv.Itoa(n) != value {
			rows.Close()
			return nil, invalid()
		}
		versions[strings.TrimPrefix(key, "schema:")] = n
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, invalid()
	}
	history, err := restoreHistoryPresent(ctx, db)
	if err != nil {
		return nil, err
	}
	want := core.BaselineDomainVersions()
	if history {
		want[core.RestoreHistoryDomain] = 1
	}
	if !maps.Equal(versions, want) {
		return nil, invalid()
	}
	// Triggers constrain new bindings, not rows written before a restore.
	// Recheck retained authority and cardinality independently. Revoked
	// credentials remain valid history, including after restore.
	var invalidBindings bool
	if err := db.QueryRowContext(ctx, `SELECT
		EXISTS(SELECT 1 FROM connector_credentials b JOIN credentials c ON c.id=b.credential_id WHERE c.is_admin<>0)
		OR EXISTS(SELECT 1 FROM connector_credentials GROUP BY credential_id HAVING count(DISTINCT project_id)>16)
		OR EXISTS(SELECT 1 FROM connector_credentials GROUP BY credential_id,project_id HAVING count(*)>16)
		OR EXISTS(SELECT 1 FROM connector_credentials b WHERE b.worker_id<>'*' AND NOT EXISTS(SELECT 1 FROM workers w WHERE w.project_id=b.project_id AND w.id=b.worker_id))
		OR EXISTS(SELECT 1 FROM connector_credentials b WHERE b.worker_id='*' AND EXISTS(SELECT 1 FROM connector_credentials o WHERE o.credential_id=b.credential_id AND o.project_id=b.project_id AND o.worker_id<>'*'))`).Scan(&invalidBindings); err != nil || invalidBindings {
		if checkContext(ctx) != nil {
			return nil, unavailable()
		}
		return nil, invalid()
	}
	if err = validatePublicSiteIdentity(ctx, db); err != nil {
		return nil, err
	}
	if err = validateJobUpdateIdentity(ctx, db); err != nil {
		return nil, err
	}
	if err = jobs.ValidateHistorySnapshot(ctx, db); err != nil {
		if checkContext(ctx) != nil {
			return nil, unavailable()
		}
		return nil, invalid()
	}
	if err = validateRetentionMetadata(ctx, db); err != nil {
		return nil, err
	}
	if err = validateLegacyQueuePositions(ctx, db); err != nil {
		return nil, classifySnapshotCheck(ctx)
	}
	var empty int
	err = db.QueryRowContext(ctx, `SELECT 1 FROM receipts WHERE instance_id='' LIMIT 1`).Scan(&empty)
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, invalid()
	}
	status, err := readRecoveryStatus(ctx, db)
	if err != nil || status.State == "inactive" && !allowInactive {
		return nil, invalid()
	}
	return versions, nil
}

// ValidateSource is a read-only preflight for operator commands before core.Open.
// Unlike immutable snapshots, a live source must read its current WAL.
func ValidateSource(ctx context.Context, dataDir string) error {
	if checkContext(ctx) != nil {
		return unavailable()
	}
	if strings.TrimSpace(dataDir) == "" || privateDirectory(dataDir, false) != nil {
		return invalid()
	}
	if err := CheckDataDirectory(dataDir); err != nil {
		return err
	}
	db, err := openDatabase(ctx, filepath.Join(dataDir, "firecontroller.sqlite"), false)
	if err != nil {
		return err
	}
	defer db.Close()
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return unavailable()
	}
	defer tx.Rollback()
	if _, err = validateSchema(ctx, tx, false); err != nil {
		return err
	}
	var identity, key string
	if tx.QueryRowContext(ctx, `SELECT value FROM metadata WHERE key='instance_id'`).Scan(&identity) != nil || !instanceID.MatchString(identity) || tx.QueryRowContext(ctx, `SELECT value FROM metadata WHERE key='signing_key'`).Scan(&key) != nil || !digest.MatchString(key) {
		return invalid()
	}
	return nil
}
func validateSnapshot(ctx context.Context, dataDir string, m Manifest) error {
	return validateSnapshotContent(ctx, dataDir, m, false)
}

// allowInactive is solely for Restore's post-transaction validation after its
// own exact inactive-marker/new-identity/revocation verification.
func validateSnapshotContent(ctx context.Context, dataDir string, m Manifest, allowInactive bool) (resultErr error) {
	diagnostics := beginValidationDiagnostics(ctx)
	defer func() { diagnostics.finish(resultErr) }()
	db, err := openSnapshot(ctx, filepath.Join(dataDir, "firecontroller.sqlite"))
	if err != nil {
		return err
	}
	defer db.Close()
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return unavailable()
	}
	defer tx.Rollback()
	diagnostics.next(validationSchema)
	versions, err := validateSchema(ctx, tx, allowInactive)
	if err != nil {
		return err
	}
	diagnostics.next(validationAdministration)
	if err := inbox.ValidateSnapshot(ctx, tx); err != nil {
		if checkContext(ctx) != nil {
			return unavailable()
		}
		return invalid()
	}
	if err := inbox.ValidateAttentionSnapshot(ctx, tx); err != nil {
		if checkContext(ctx) != nil {
			return unavailable()
		}
		return invalid()
	}
	if err := reviews.ValidateNotificationPreferences(ctx, tx); err != nil {
		if checkContext(ctx) != nil {
			return unavailable()
		}
		return invalid()
	}
	if err := validateAdministrationContent(ctx, tx); err != nil {
		return err
	}
	if err := coordimport.ValidateSnapshot(ctx, tx); err != nil {
		if checkContext(ctx) != nil {
			return unavailable()
		}
		return invalid()
	}
	// Published source bundles must leave room to archive their active source.
	// Live preflight/status/startup keep accepting a valid bounded history.
	if !allowInactive && versions["recovery_history"] != 0 {
		status, err := readRecoveryStatus(ctx, tx)
		var count int
		if err != nil || tx.QueryRowContext(ctx, `SELECT count(*) FROM restore_history`).Scan(&count) != nil || status.State == "coordination_active" && count >= maxRecoveryGenerations {
			return invalid()
		}
	}
	var identity, key string
	var sequence int64
	if tx.QueryRowContext(ctx, `SELECT value FROM metadata WHERE key='instance_id'`).Scan(&identity) != nil || identity != m.SourceInstanceID || !instanceID.MatchString(identity) || tx.QueryRowContext(ctx, `SELECT value FROM metadata WHERE key='signing_key'`).Scan(&key) != nil || !digest.MatchString(key) || tx.QueryRowContext(ctx, `SELECT coalesce(max(sequence),0) FROM events`).Scan(&sequence) != nil || sequence != m.EventSequence {
		return invalid()
	}
	diagnostics.next(validationIntegrity)
	integrity, err := tx.QueryContext(ctx, `PRAGMA integrity_check`)
	if err != nil {
		return invalid()
	}
	n := 0
	for integrity.Next() {
		var result string
		if integrity.Scan(&result) != nil || result != "ok" {
			integrity.Close()
			return invalid()
		}
		n++
	}
	err = integrity.Err()
	integrity.Close()
	if err != nil || n != 1 {
		return invalid()
	}
	diagnostics.next(validationForeignKeys)
	foreign, err := tx.QueryContext(ctx, `PRAGMA foreign_key_check`)
	if err != nil {
		return invalid()
	}
	bad := foreign.Next()
	err = foreign.Err()
	foreign.Close()
	if bad || err != nil {
		return invalid()
	}
	diagnostics.next(validationReviewHistory)
	for _, check := range []struct {
		since    int
		validate func(context.Context, reviews.HistoryQuery) error
	}{
		{4, reviews.ValidateHistoryReferences},
		{5, reviews.ValidateCurrentSummaries},
		{6, reviews.ValidateCurrentRunOrder},
		{8, reviews.ValidateAttemptReasonsHistory},
		{13, reviews.ValidateOperationalProofHistory},
		{7, reviews.ValidatePullMetadataHistory},
	} {
		if err = check.validate(ctx, tx); err != nil {
			if checkContext(ctx) != nil {
				return unavailable()
			}
			return invalid()
		}
	}
	hasHostedDiscovery, err := hostedDiscoveryPresent(ctx, tx)
	if err != nil {
		return err
	}
	if hasHostedDiscovery {
		if err = reviews.ValidateExternalHostedFrontiers(ctx, tx); err != nil {
			if checkContext(ctx) != nil {
				return unavailable()
			}
			return invalid()
		}
	}
	diagnostics.next(validationProjectsJobs)
	if err = validateSharedProjectRows(ctx, tx); err != nil {
		if checkContext(ctx) != nil {
			return unavailable()
		}
		return invalid()
	}
	if err = jobs.ValidateProgressSnapshot(ctx, tx); err != nil {
		if checkContext(ctx) != nil {
			return unavailable()
		}
		return invalid()
	}
	if err = jobs.ValidateNotesSnapshot(ctx, tx); err != nil {
		if checkContext(ctx) != nil {
			return unavailable()
		}
		return invalid()
	}
	if err = projectmap.ValidateSnapshot(ctx, tx); err != nil {
		if checkContext(ctx) != nil {
			return unavailable()
		}
		return invalid()
	}
	if err = tracking.ValidateSnapshot(ctx, tx); err != nil {
		if checkContext(ctx) != nil {
			return unavailable()
		}
		return invalid()
	}
	if err = presentation.ValidateSnapshot(ctx, tx); err != nil {
		if checkContext(ctx) != nil {
			return unavailable()
		}
		return invalid()
	}
	if err = opvars.ValidateSnapshot(ctx, tx); err != nil {
		if checkContext(ctx) != nil {
			return unavailable()
		}
		return invalid()
	}
	if err = publicsite.ValidateSnapshot(ctx, tx); err != nil {
		if checkContext(ctx) != nil {
			return unavailable()
		}
		return invalid()
	}
	if err = historycollect.ValidateSnapshot(ctx, tx); err != nil {
		if checkContext(ctx) != nil {
			return unavailable()
		}
		return invalid()
	}
	if err = reviews.ValidateActiveQueueProjectionBackup(ctx, tx); err != nil {
		return classifySnapshotCheck(ctx)
	}
	if err = reviews.ValidateActivityIndex(ctx, tx); err != nil {
		if checkContext(ctx) != nil {
			return unavailable()
		}
		return invalid()
	}
	diagnostics.next(validationArtifactReferences)
	refs := map[string]Artifact{}
	for _, a := range m.Artifacts {
		refs[a.Path] = a
		// Negative allowance artifacts precede SQL retention and survive without
		// a worktree. Inventory all of them, not only SQL-referenced records.
		if strings.HasPrefix(a.Path, "cli-exhaustion-captures/") {
			if err := validateCLIExhaustionArtifact(ctx, dataDir, a); err != nil {
				return err
			}
		}
	}
	released := captureReleases{ctx: ctx, db: tx}
	if err = releasedHostedCaptures(ctx, tx); err != nil {
		return err
	}
	released.hostedTable = true
	if err = releasedCLICaptures(ctx, tx); err != nil {
		return err
	}
	released.cliTable = true
	if err = prunedHostedObservations(ctx, tx); err != nil {
		return err
	}
	if err = releasedUnreadHosted(ctx, tx); err != nil {
		return err
	}
	if err = validateEvidenceReferences(ctx, tx, refs, released); err != nil {
		return err
	}
	if err = validateCLIEvidenceRecovery(ctx, tx, dataDir, refs, released); err != nil {
		return err
	}
	if err = validateObservationReferences(ctx, tx, refs, released); err != nil {
		return err
	}
	diagnostics.next(validationExecutionControls)
	if err := reviewexec.ValidateAllowanceSnapshot(ctx, tx); err != nil {
		if checkContext(ctx) != nil {
			return unavailable()
		}
		return invalid()
	}
	if err := reviewexec.ValidateHostedContinuationsSnapshot(ctx, tx); err != nil {
		return classifySnapshotCheck(ctx)
	}
	if err := reviewexec.ValidateSourceRetriesSnapshot(ctx, tx); err != nil {
		return classifySnapshotCheck(ctx)
	}
	if err := reviewexec.ValidateOperationWaitsSnapshot(ctx, tx); err != nil {
		if checkContext(ctx) != nil {
			return unavailable()
		}
		return invalid()
	}
	if err = reviewexec.ValidateSourceRefusalsSnapshot(ctx, tx); err != nil {
		if checkContext(ctx) != nil {
			return unavailable()
		}
		return invalid()
	}
	diagnostics.next(validationComparisonProofs)
	if err = reviewexec.ValidateComparisonProofs(ctx, tx); err != nil {
		if checkContext(ctx) != nil {
			return unavailable()
		}
		return invalid()
	}
	diagnostics.next(validationApplicability)
	if err = reviewexec.ValidateReviewApplicability(ctx, tx); err != nil {
		if checkContext(ctx) != nil {
			return unavailable()
		}
		return invalid()
	}
	diagnostics.next(validationRoutePolicy)
	if err = reviewexec.ValidateRoutePolicyFacts(ctx, tx); err != nil {
		if checkContext(ctx) != nil {
			return unavailable()
		}
		return invalid()
	}
	diagnostics.next(validationAdoptionObligations)
	if err = adoptionholds.ValidateSnapshot(ctx, tx); err != nil {
		if checkContext(ctx) != nil {
			return unavailable()
		}
		return invalid()
	}
	diagnostics.next(validationRounds)
	if err = reviewexec.ValidateRoundSnapshot(ctx, tx); err != nil {
		if checkContext(ctx) != nil {
			return unavailable()
		}
		return invalid()
	}
	diagnostics.next(validationIntentRebindings)
	if err = reviewexec.ValidateIntentRebindingSnapshot(ctx, tx); err != nil {
		return classifySnapshotCheck(ctx)
	}
	diagnostics.next(validationDecisionHistory)
	if err = reviewexec.ValidateDecisionHistorySnapshot(ctx, tx); err != nil {
		return classifySnapshotCheck(ctx)
	}
	diagnostics.next(validationQueueMembership)
	if err = validateQueueMembershipContent(ctx, tx); err != nil {
		return classifySnapshotCheck(ctx)
	}
	diagnostics.next(validationFronts)
	if err = reviewexec.ValidateFrontSnapshot(ctx, tx); err != nil {
		if checkContext(ctx) != nil {
			return unavailable()
		}
		return invalid()
	}
	diagnostics.next(validationSelection)
	if err = reviewexec.ValidateSelectionSnapshot(ctx, tx); err != nil {
		if checkContext(ctx) != nil {
			return unavailable()
		}
		return invalid()
	}
	diagnostics.next(validationScheduling)
	if err = reviewexec.ValidateSchedulingSnapshot(ctx, tx); err != nil {
		if checkContext(ctx) != nil {
			return unavailable()
		}
		return invalid()
	}
	if err = reviews.ValidateQueuePrioritySnapshot(ctx, tx); err != nil {
		if checkContext(ctx) != nil {
			return unavailable()
		}
		return invalid()
	}
	diagnostics.next(validationReviewOrder)
	if err = validateReviewOrderRows(ctx, tx); err != nil {
		if checkContext(ctx) != nil {
			return unavailable()
		}
		return invalid()
	}
	diagnostics.next(validationActivityEvidence)
	if err := reviewexec.ValidateActivityEvidenceSnapshot(ctx, tx); err != nil {
		if checkContext(ctx) != nil {
			return unavailable()
		}
		return invalid()
	}
	if err := reviewexec.ValidateHostedSubmissionEvidenceSnapshot(ctx, tx); err != nil {
		if checkContext(ctx) != nil {
			return unavailable()
		}
		return invalid()
	}
	return checkContext(ctx)
}
func hostedDiscoveryPresent(ctx context.Context, db sqlReader) (bool, error) {
	var present bool
	if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='review_hosted_discovery_state')`).Scan(&present); err != nil {
		return false, classifySnapshotCheck(ctx)
	}
	return present, nil
}

func classifySnapshotCheck(ctx context.Context) error {
	if err := checkContext(ctx); err != nil {
		return err
	}
	return invalid()
}

func reference(refs map[string]Artifact, attempt, captureID, hash string, size int64, hosted bool) bool {
	if !attemptID.MatchString(attempt) || !digest.MatchString(hash) || captureID != "review_capture_"+hash[:32] || size <= 0 {
		return false
	}
	path := "review-captures/" + attempt + ".json"
	limit := maxCLICaptureBytes
	if hosted {
		path = "hosted-review-captures/" + attempt + "-hosted-" + hash + ".json"
		limit = maxHostedCaptureBytes
	}
	a, ok := refs[path]
	return ok && size <= limit && a.SHA256 == hash && a.Bytes == size
}

// releasedReference checks a released capture's identifiers without its bytes.
func releasedReference(attempt, captureID, hash string, size int64) bool {
	return attemptID.MatchString(attempt) && digest.MatchString(hash) && captureID == "review_capture_"+hash[:32] && size > 0 && size <= maxHostedCaptureBytes
}

func validateEvidenceReferences(ctx context.Context, db sqlReader, refs map[string]Artifact, released captureReleases) error {
	rows, err := db.QueryContext(ctx, `SELECT id,project_id,attempt_id,operation_id,CASE WHEN length(CAST(body_json AS BLOB))<=2105344 THEN body_json ELSE NULL END,fingerprint FROM review_execution_evidence`)
	if err != nil {
		return invalid()
	}
	defer rows.Close()
	count := 0
	for rows.Next() {
		count++
		if count > maxReviewRows {
			return invalid()
		}
		if checkContext(ctx) != nil {
			return unavailable()
		}
		var id, project, attempt, operation, fingerprint string
		var body sql.NullString
		if rows.Scan(&id, &project, &attempt, &operation, &body, &fingerprint) != nil || !body.Valid {
			return invalid()
		}
		var evidence reviewexec.ReviewEvidence
		if strictjson.Decode([]byte(body.String), &evidence) != nil {
			return invalid()
		}
		encoded, e := json.Marshal(evidence)
		if e != nil || string(encoded) != body.String || evidence.ID != id || evidence.ProjectID != project || evidence.AttemptID != attempt || evidence.OperationID != operation {
			return invalid()
		}
		capture := evidence.Capture
		if reviewexec.ValidateRetainedReviewCapture(capture) != nil {
			return invalid()
		}
		owned, e := json.Marshal(capture)
		if e != nil {
			return invalid()
		}
		hash := sha256.Sum256(owned)
		if !digest.MatchString(fingerprint) || hex.EncodeToString(hash[:]) != fingerprint || !reference(refs, attempt, capture.CaptureID, capture.CaptureSHA256, capture.CaptureBytes, capture.Hosted != nil) && !(capture.Hosted != nil && releasedReference(attempt, capture.CaptureID, capture.CaptureSHA256, capture.CaptureBytes) && released.hosted(attempt, capture.CaptureSHA256)) && !(capture.Hosted == nil && releasedCLIReference(attempt, capture.CaptureID, capture.CaptureSHA256, capture.CaptureBytes) && released.cli(attempt)) {
			return invalid()
		}
	}
	if rows.Err() != nil {
		return invalid()
	}
	return nil
}

// releasedHostedCaptures lists captures deliberately removed by retention:
// a completed attempt's superseded, non-evidence observation, or any capture of
// a finished attempt released at least the retention period after its last
// transition. Any other release invalidates the snapshot.
func releasedHostedCaptures(ctx context.Context, db sqlReader) error {
	var bad bool
	if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM review_hosted_capture_releases r
JOIN review_hosted_observations o ON o.attempt_id=r.attempt_id AND o.capture_sha256=r.capture_sha256
LEFT JOIN review_execution_attempts a ON a.id=r.attempt_id
LEFT JOIN review_execution_evidence e ON e.attempt_id=r.attempt_id
WHERE NOT COALESCE(`+reviewexec.HostedCaptureReleaseValidSQL+`,0))`).Scan(&bad); err != nil {
		return classifySnapshotCheck(ctx)
	}
	if bad {
		return invalid()
	}
	return nil
}

// prunedHostedObservations checks every retention marker: a finished attempt
// whose observations up to pruned_through are gone and whose journal resumes at
// the next position. Any other marker invalidates the snapshot.
func prunedHostedObservations(ctx context.Context, db sqlReader) error {
	var bad bool
	if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM review_hosted_observation_prunes p
LEFT JOIN review_execution_attempts a ON a.id=p.attempt_id
WHERE NOT COALESCE(`+reviewexec.HostedObservationPruneValidSQL+`,0))`).Scan(&bad); err != nil {
		return classifySnapshotCheck(ctx)
	}
	if bad {
		return invalid()
	}
	return nil
}

// releasedUnreadHosted checks that every unread-review release names the
// failed (or later recovered) Hosted operation of its attempt.
func releasedUnreadHosted(ctx context.Context, db sqlReader) error {
	var bad bool
	if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM review_hosted_unread_releases r
LEFT JOIN review_operations o ON o.id=r.operation_id
WHERE NOT COALESCE(`+reviewexec.HostedUnreadReleaseValidSQL+`,0))`).Scan(&bad); err != nil {
		return classifySnapshotCheck(ctx)
	}
	if bad {
		return invalid()
	}
	return nil
}

// captureReleases answers whether one capture was released, by indexed lookup.
// Release rows grow with review history, so they are never loaded into memory.
type captureReleases struct {
	ctx                   context.Context
	db                    sqlReader
	hostedTable, cliTable bool
}

func (r captureReleases) hosted(attempt, hash string) bool {
	var found bool
	return r.hostedTable && r.db.QueryRowContext(r.ctx, `SELECT EXISTS(SELECT 1 FROM review_hosted_capture_releases WHERE attempt_id=? AND capture_sha256=?)`, attempt, hash).Scan(&found) == nil && found
}

func (r captureReleases) cli(attempt string) bool {
	var found bool
	return r.cliTable && r.db.QueryRowContext(r.ctx, `SELECT EXISTS(SELECT 1 FROM review_cli_capture_releases WHERE attempt_id=?)`, attempt).Scan(&found) == nil && found
}

// releasedCLICaptures checks that every CLI release is valid: a finished
// attempt released at least the retention period after its last transition.
func releasedCLICaptures(ctx context.Context, db sqlReader) error {
	var bad bool
	if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM review_cli_capture_releases r
LEFT JOIN review_execution_attempts a ON a.id=r.attempt_id
WHERE NOT COALESCE(`+reviewexec.CLICaptureReleaseValidSQL+`,0))`).Scan(&bad); err != nil {
		return classifySnapshotCheck(ctx)
	}
	if bad {
		return invalid()
	}
	return nil
}

// releasedCLIReference checks a released CLI capture's identifiers without its bytes.
func releasedCLIReference(attempt, captureID, hash string, size int64) bool {
	return attemptID.MatchString(attempt) && digest.MatchString(hash) && captureID == "review_capture_"+hash[:32] && size > 0 && size <= maxCLICaptureBytes
}

func validateObservationReferences(ctx context.Context, db sqlReader, refs map[string]Artifact, released captureReleases) error {
	rows, err := db.QueryContext(ctx, `SELECT id,project_id,attempt_id,operation_id,position,capture_sha256,capture_bytes,CASE WHEN length(CAST(body_json AS BLOB))<=24576 THEN body_json ELSE NULL END FROM review_hosted_observations`)
	if err != nil {
		return invalid()
	}
	defer rows.Close()
	count := 0
	for rows.Next() {
		count++
		if count > maxReviewRows {
			return invalid()
		}
		if checkContext(ctx) != nil {
			return unavailable()
		}
		var id, project, attempt, operation, hash string
		var position, size int64
		var body sql.NullString
		if rows.Scan(&id, &project, &attempt, &operation, &position, &hash, &size, &body) != nil || !body.Valid {
			return invalid()
		}
		var observation reviewexec.HostedObservation
		if strictjson.Decode([]byte(body.String), &observation) != nil {
			return invalid()
		}
		encoded, e := json.Marshal(observation)
		if e != nil || string(encoded) != body.String || observation.ID != id || observation.ProjectID != project || observation.AttemptID != attempt || observation.OperationID != operation || observation.Position != position || position < 1 || position > 200 || observation.Input.CaptureSHA256 != hash || observation.Input.CaptureBytes != size || !reference(refs, attempt, observation.Input.CaptureID, hash, size, true) && !(releasedReference(attempt, observation.Input.CaptureID, hash, size) && released.hosted(attempt, hash)) {
			return invalid()
		}
	}
	if rows.Err() != nil {
		return invalid()
	}
	return nil
}

// Keep administration validation queryable for cancellation and bounded-read proof.
func validateAdministrationContent(ctx context.Context, db sqlReader) error {
	if err := core.ValidateWorkerRetirementsSnapshot(ctx, db); err != nil {
		if checkContext(ctx) != nil {
			return unavailable()
		}
		return invalid()
	}
	var bad int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM grants WHERE typeof(can_manage)<>'integer' OR can_manage NOT IN (0,1) OR (can_manage=1 AND (can_read<>1 OR can_write<>1))`).Scan(&bad); err != nil || bad != 0 {
		if checkContext(ctx) != nil {
			return unavailable()
		}
		return invalid()
	}
	return nil
}

// Validate the exact copied private bytes, without opening a mutable runtime
// store or requiring an extant SQL preflight row or repository workspace.
func validateCLIExhaustionArtifact(ctx context.Context, root string, a Artifact) error {
	attempt, limit, ok := artifactPath(a.Path)
	if !ok || limit != maxCLIExhaustionArtifactBytes || a.Bytes <= 0 || a.Bytes > limit {
		return invalid()
	}
	path := filepath.Join(root, filepath.FromSlash(a.Path))
	before, err := privateFile(path)
	if err != nil || before.Size() != a.Bytes {
		return invalid()
	}
	f, err := os.Open(path)
	if err != nil {
		return unavailable()
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !os.SameFile(before, opened) {
		return invalid()
	}
	data, err := io.ReadAll(contextReader{ctx, io.LimitReader(f, limit+1)})
	if err != nil {
		return unavailable()
	}
	after, err := privateFile(path)
	if err != nil || !os.SameFile(before, after) || int64(len(data)) != a.Bytes {
		return invalid()
	}
	sum := sha256.Sum256(data)
	if hex.EncodeToString(sum[:]) != a.SHA256 {
		return invalid()
	}
	if _, err := reviewruntime.DecodeCLIExhaustionArtifact(attempt, data); err != nil {
		return invalid()
	}
	return checkContext(ctx)
}
