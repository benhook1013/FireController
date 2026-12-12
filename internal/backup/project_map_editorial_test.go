package backup

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/FireController-FireDevOps/FireController/internal/projectmap"
)

// Historical bundles stay byte-identical during inspection and inactive restore;
// opening an older artifact does not start the live approval backfill.
func TestProjectMapEditorialBundleRetainsSectionsPositionsAndImportHistory(t *testing.T) {
	f := mapImportRestoreFixture(t)
	base := "/api/v1/projects/" + f.project + "/map/entries"
	section := projectmap.Editable{Kind: "section", Title: "Narrative", Description: "# Literal Markdown <tag>", Position: 19}
	created := f.request(t, "POST", base, section)
	id := created["id"].(string)
	section.Position = 2
	section.Description = "Updated **Markdown**"
	f.request(t, "PUT", base+"/"+id, map[string]any{"expected_revision": 1, "entry": section})
	queries := map[string]string{
		"entries":         `SELECT * FROM project_map_entries ORDER BY project_id,id`,
		"history":         `SELECT * FROM project_map_entry_history ORDER BY project_id,entry_id,revision`,
		"sources":         `SELECT * FROM project_map_import_sources ORDER BY project_id,source_key`,
		"provenance":      `SELECT * FROM project_map_import_history ORDER BY project_id,source_key,revision`,
		"bindings":        `SELECT * FROM project_map_import_items ORDER BY project_id,source_key,item_key`,
		"identities":      `SELECT * FROM project_map_import_identities ORDER BY project_id,source_key,item_key`,
		"approvalHistory": `SELECT * FROM project_map_import_approval_history ORDER BY project_id,source_key,item_key,source_revision`,
		"membership":      `SELECT * FROM project_map_import_membership ORDER BY project_id,source_key,item_key`,
		"jobs":            `SELECT * FROM jobs ORDER BY project_id,id`,
		"messages":        `SELECT * FROM inbox_messages ORDER BY sequence`,
	}
	before := map[string][][]any{}
	for name, query := range queries {
		before[name] = restoreRows(t, f.store.DB(), query)
	}
	bundle := restoreBundle(t, f)
	sealed := restoreTree(t, bundle.Path)
	if _, err := Inspect(t.Context(), bundle.Path); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "restored")
	if _, err := Restore(t.Context(), bundle.Path, target); err != nil {
		t.Fatal(err)
	}
	db, err := openSnapshot(t.Context(), filepath.Join(target, "firecontroller.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for name, query := range queries {
		if !reflect.DeepEqual(before[name], restoreRows(t, db, query)) || !reflect.DeepEqual(before[name], restoreRows(t, f.store.DB(), query)) {
			t.Fatal("map section/import/private state changed", name)
		}
	}
	var version, state string
	if err = db.QueryRow(`SELECT value FROM metadata WHERE key='schema:project_map'`).Scan(&version); err != nil || version != "7" {
		t.Fatal(version, err)
	}
	if err = db.QueryRow(`SELECT value FROM metadata WHERE key='restore:state'`).Scan(&state); err != nil || state != "inactive" {
		t.Fatal(state, err)
	}
	if !reflect.DeepEqual(sealed, restoreTree(t, bundle.Path)) {
		t.Fatal("sealed input mutated")
	}
}

func TestProjectMapEditorialBundleRejectsResealedEditorialSchemaDamage(t *testing.T) {
	f, _, _ := mapRestoreFixture(t)
	for name, change := range map[string]string{
		"old-kind-check":          `PRAGMA writable_schema=ON;UPDATE sqlite_schema SET sql=replace(sql,'''workstream'',''return_point'',''section''','''workstream'',''return_point''') WHERE name='project_map_entries'`,
		"missing-editorial-index": `DROP INDEX project_map_entries_editorial_order`,
	} {
		t.Run(name, func(t *testing.T) {
			bundle := restoreBundle(t, f)
			mutateBundleSQL(t, bundle.Path, change)
			before := restoreTree(t, bundle.Path)
			_, err := Inspect(t.Context(), bundle.Path)
			backupCode(t, err, "backup_invalid")
			target := filepath.Join(t.TempDir(), "must-not-exist")
			_, err = Restore(t.Context(), bundle.Path, target)
			backupCode(t, err, "backup_invalid")
			if _, err = os.Lstat(target); !os.IsNotExist(err) {
				t.Fatal("invalid schema created destination", err)
			}
			if !reflect.DeepEqual(before, restoreTree(t, bundle.Path)) {
				t.Fatal("schema refusal mutated bundle")
			}
		})
	}
}
