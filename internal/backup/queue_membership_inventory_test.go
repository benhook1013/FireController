package backup

import (
	"crypto/sha256"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/benhook1013/FireController/internal/core"
	"github.com/benhook1013/FireController/internal/reviews"
)

func TestCanonicalQueueMembershipBackupPreservesHistory(t *testing.T) {
	f := newRestoreFixture(t)
	workspace := "/api/v1/projects/" + f.project + "/reviews/observations"
	revision := int64(2)
	merged := reviews.PullInput{Number: 1, Title: "Retained merged history", State: "merged", BaseRef: "main", CIState: "success", Mergeability: "mergeable"}
	open := reviews.PullInput{Number: 2, Title: "Current source", State: "open", HeadSHA: strings.Repeat("a", 40), BaseSHA: strings.Repeat("b", 40), BaseRef: "main", CIState: "pending", Mergeability: "unknown"}
	observation := reviews.ObservationRequest{ExpectedRevision: &revision, RepositoryID: 991, Source: "fixture-gap", ObservedAt: time.Now().UTC().Format(time.RFC3339Nano), Queue: []reviews.PullInput{open}, Retired: []reviews.RetiredPull{{Number: 1, Reason: "superseded"}}}
	f.request(t, "POST", workspace, observation)
	revision++
	observation.Queue = []reviews.PullInput{merged, open}
	observation.Retired = nil
	f.request(t, "POST", workspace, observation)

	legacy := restoreBundle(t, f)
	legacyBefore := restoreTree(t, legacy.Path)
	if err := reviews.EnsureQueueMembershipSchema(t.Context(), f.store); err != nil {
		t.Fatal(err)
	}
	transitional := restoreBundle(t, f)
	if _, err := Inspect(t.Context(), transitional.Path); err != nil {
		t.Fatal("installed but inactive membership schema rejected", err)
	}
	if err := reviews.MigrateQueueMembership(t.Context(), f.store); err != nil {
		t.Fatal(err)
	}
	bundle := restoreBundle(t, f)
	if _, err := Inspect(t.Context(), bundle.Path); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(t.TempDir(), "restored")
	if _, err := Restore(t.Context(), bundle.Path, dest); err != nil {
		t.Fatal(err)
	}
	history := `SELECT s.revision,v.queue_json
 FROM review_snapshots s JOIN review_queue_snapshots q ON q.project_id=s.project_id AND q.snapshot_id=s.snapshot_id
 JOIN review_queue_versions v ON v.project_id=q.project_id AND v.id=q.queue_version
 WHERE s.revision<=4 ORDER BY s.revision`
	want := [][]any{{int64(1), "[1,2]"}, {int64(2), "[1,2]"}, {int64(3), "[2]"}, {int64(4), "[1,2]"}}
	if got := generationRead(t, dest, history); !reflect.DeepEqual(got, want) {
		t.Fatal("restore changed canonical historical order", got)
	}
	if got := generationRead(t, dest, `SELECT count(*) FROM pragma_table_info('review_pull_versions') WHERE name='delivery_selected'`); !reflect.DeepEqual(got, [][]any{{int64(0)}}) {
		t.Fatal("restore reintroduced legacy selection storage", got)
	}
	if _, err := Inspect(t.Context(), legacy.Path); err != nil || !reflect.DeepEqual(restoreTree(t, legacy.Path), legacyBefore) {
		t.Fatal("old backup stopped working or was changed", err)
	}

	const linkOrderAcrossGap = `UPDATE review_queue_snapshots SET queue_version=(
 SELECT q.queue_version FROM review_queue_snapshots q JOIN review_snapshots s ON s.project_id=q.project_id AND s.snapshot_id=q.snapshot_id WHERE s.revision=1
 ) WHERE snapshot_id=(SELECT snapshot_id FROM review_snapshots WHERE revision=3)`
	archived := restoreModifiedBundle(t, bundle, linkOrderAcrossGap+`;INSERT INTO metadata(key,value) SELECT '`+core.ReviewHistoryFloorPrefix+`'||id,'4' FROM projects;
 INSERT INTO metadata(key,value) VALUES('retention:last_pass','{"started_at":"2026-12-01T00:00:00Z","finished_at":"2026-12-01T00:00:01Z","dry_run":false,"deleted":{"review_queue_versions":2},"error":""}')`)
	if _, err := Inspect(t.Context(), archived); err != nil {
		t.Fatal("anchor below the published historical visibility floor was rejected", err)
	}

	badOrder := "[2,2]"
	noncanonical := "[2 ]"
	for name, query := range map[string]string{
		"malformed_legacy_floor":            `UPDATE metadata SET value='0004' WHERE key GLOB 'review_queue_membership:legacy_positions:*'`,
		"missing_marker":                    `DELETE FROM metadata WHERE key='review_queue_membership:active'`,
		"missing_ref":                       `DELETE FROM review_queue_snapshots WHERE snapshot_id=(SELECT snapshot_id FROM review_snapshots WHERE revision=1)`,
		"incorrect_digest":                  `UPDATE review_queue_versions SET queue_json='[2000]' WHERE queue_json='[1,2]'`,
		"duplicate_member":                  fmt.Sprintf("INSERT INTO review_queue_versions SELECT id,'%x','%s' FROM projects LIMIT 1", sha256.Sum256([]byte(badOrder)), badOrder),
		"noncanonical":                      fmt.Sprintf("INSERT INTO review_queue_versions SELECT id,'%x','%s' FROM projects LIMIT 1", sha256.Sum256([]byte(noncanonical)), noncanonical),
		"migrated_config_with_legacy_array": `UPDATE review_execution_config SET body_json=json_set(body_json,'$.queue',json('[2]'))`,
		"queue_member_missing_inside_range": linkOrderAcrossGap,
		"current_execution_workspace_disagree": `UPDATE review_queue_snapshots SET queue_version=(
 SELECT id FROM review_queue_versions WHERE queue_json='[2]'
 ) WHERE snapshot_id=(SELECT snapshot_id FROM review_workspace)`,
		"invalid_view": `DROP VIEW review_queue_pulls; CREATE VIEW review_queue_pulls AS SELECT * FROM review_pull_versions`,
	} {
		t.Run(name, func(t *testing.T) {
			path := restoreModifiedBundle(t, bundle, query)
			_, err := Inspect(t.Context(), path)
			backupCode(t, err, "backup_invalid")
		})
	}
}
