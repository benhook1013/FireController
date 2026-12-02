package backup

import (
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/benhook1013/FireController/internal/inbox"
)

func TestInboxSenderV3BackupPreservesPopulatedPredecessorPage(t *testing.T) {
	f := newRestoreFixture(t)
	f.request(t, "POST", "/api/v1/projects/"+f.project+"/messages", map[string]any{"recipient_worker_id": f.worker, "body": "Second retained worker message"})
	// The v3 migration only appends the sender index. Undo that one additive
	// step to reconstruct the populated canonical v2 schema.
	if _, err := f.store.DB().Exec(`DROP INDEX inbox_sender_page; UPDATE metadata SET value='2' WHERE key='schema:inbox'`); err != nil {
		t.Fatal(err)
	}
	query := `SELECT sequence,id,body FROM inbox_messages WHERE project_id='` + f.project + `' AND sender_worker_id='` + f.worker + `' AND sequence<100 ORDER BY sequence DESC LIMIT 20`
	before := restoreRows(t, f.store.DB(), query)
	if len(before) != 2 {
		t.Fatalf("populated predecessor sender page has %d rows", len(before))
	}
	older := restoreBundle(t, f)
	olderDestination := filepath.Join(t.TempDir(), "inactive-v2")
	if _, err := Restore(t.Context(), older.Path, olderDestination); err != nil {
		t.Fatal(err)
	}
	if version := generationRead(t, olderDestination, `SELECT value FROM metadata WHERE key='schema:inbox'`); !reflect.DeepEqual(version, [][]any{{"2"}}) {
		t.Fatal("inactive restore upgraded the Inbox v2 schema", version)
	}
	if err := inbox.EnsureSchema(t.Context(), f.store); err != nil {
		t.Fatal(err)
	}
	newer := restoreBundle(t, f)
	immutable := restoreTree(t, newer.Path)
	newerDestination := filepath.Join(t.TempDir(), "inactive-v3")
	if _, err := Restore(t.Context(), newer.Path, newerDestination); err != nil {
		t.Fatal(err)
	}
	if version := generationRead(t, newerDestination, `SELECT value FROM metadata WHERE key='schema:inbox'`); !reflect.DeepEqual(version, [][]any{{"3"}}) {
		t.Fatal("inactive restore changed the Inbox v3 schema", version)
	}
	if after := generationRead(t, newerDestination, query); !reflect.DeepEqual(after, before) {
		t.Fatal("inbox migration or inactive restore changed the sender page", after)
	}
	plan := generationRead(t, newerDestination, "EXPLAIN QUERY PLAN "+query)
	if len(plan) != 1 || len(plan[0]) != 4 || !strings.Contains(plan[0][3].(string), "USING INDEX inbox_sender_page") {
		t.Fatal("restored sender page cannot use the sender index", plan)
	}
	if !reflect.DeepEqual(immutable, restoreTree(t, newer.Path)) {
		t.Fatal("restore changed the sealed bundle")
	}
}
