package backup

import (
	"strings"
	"testing"

	"github.com/benhook1013/FireController/internal/reviewexec"
)

func TestFrontInventoryRejectsResealedCorruptionAndSupportsPredecessor(t *testing.T) {
	held, _ := selectionInventoryFixture(t, "held")
	copyBundle := historyInventoryBundleCopies(restoreBundle(t, held))
	for _, query := range []string{
		`UPDATE review_front_frames SET prefix_json='null'`,
		`CREATE INDEX invented_front_history ON review_front_frames(checked_at)`,
	} {
		t.Run(query[:min(50, len(query))], func(t *testing.T) {
			bundle := copyBundle(t)
			mutateBundleSQL(t, bundle.Path, query)
			assertCurrentSummaryInventoryRefused(t, bundle, false)
		})
	}
	t.Run("missing-optional-domain", func(t *testing.T) {
		f := newRestoreFixture(t)
		if _, err := f.store.DB().Exec(`DROP TABLE review_front_frames;DELETE FROM metadata WHERE key='schema:review_fronts'`); err != nil {
			t.Fatal(err)
		}
		bundle := restoreBundle(t, f)
		if _, err := Inspect(t.Context(), bundle.Path); err != nil {
			t.Fatal("valid predecessor refused", err)
		}
	})
	t.Run("nullable-project-key", func(t *testing.T) {
		f := newRestoreFixture(t)
		bundle := restoreBundle(t, f)
		ddl := strings.Replace(reviewexec.FrontSchemaSQL()[0], "project_id TEXT NOT NULL REFERENCES", "project_id TEXT REFERENCES", 1)
		mutateBundleSQL(t, bundle.Path, `DROP TABLE review_front_frames;`+ddl)
		assertCurrentSummaryInventoryRefused(t, bundle, false)
	})
}

func TestFrontInventoryRejectsEmptyTableWithoutPrimaryKey(t *testing.T) {
	f := newRestoreFixture(t)
	bundle := restoreBundle(t, f)
	ddl := strings.Replace(reviewexec.FrontSchemaSQL()[0], "PRIMARY KEY(project_id,channel),", "", 1)
	mutateBundleSQL(t, bundle.Path, `DROP TABLE review_front_frames;`+ddl)
	assertCurrentSummaryInventoryRefused(t, bundle, false)
}
