package backup

import (
	"net/http"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/benhook1013/FireController/internal/opvars"
)

func operatorVariableRestoreFixture(t *testing.T) *restoreFixture {
	t.Helper()
	f := newRestoreFixture(t)
	seedOperatorVariableRestore(t, f)
	return f
}

func seedOperatorVariableRestore(t *testing.T, f *restoreFixture) {
	t.Helper()
	if err := opvars.EnsureSchema(t.Context(), f.store); err != nil {
		t.Fatal(err)
	}
	opvars.Register(f.handler.(*http.ServeMux), f.store)
	base := "/api/v1/projects/" + f.project + "/vars/provider_mode"
	f.request(t, "PUT", base, map[string]any{"scope": "instance", "value": "both"})
	f.request(t, "PUT", base, map[string]any{"scope": "instance", "value": "codex-low"})
	f.request(t, "PUT", base, map[string]any{"scope": "project", "value": "claude-low"})
	f.request(t, "PUT", base, map[string]any{"scope": "project", "value": nil})
}

func TestOperatorVariableBundlePreservesHistory(t *testing.T) {
	f := operatorVariableRestoreFixture(t)
	historySQL := `SELECT project_id,key,revision,value,actor_id,created_at
		FROM operator_variable_history ORDER BY project_id,key,revision`
	currentSQL := `SELECT h.project_id,h.key,h.revision,h.value FROM operator_variable_history h
		WHERE h.revision=(SELECT max(newer.revision) FROM operator_variable_history newer
			WHERE newer.project_id=h.project_id AND newer.key=h.key)
		ORDER BY h.project_id,h.key`
	history := restoreRows(t, f.store.DB(), historySQL)
	if len(history) != 4 {
		t.Fatalf("expected four source revisions, got %d", len(history))
	}
	current := [][]any{{"", "provider_mode", int64(2), "codex-low"}, {f.project, "provider_mode", int64(2), nil}}
	if got := restoreRows(t, f.store.DB(), currentSQL); !reflect.DeepEqual(got, current) {
		t.Fatalf("source current values = %#v, want %#v", got, current)
	}
	bundle := restoreBundle(t, f)
	if _, err := Inspect(t.Context(), bundle.Path); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "restored")
	if _, err := Restore(t.Context(), bundle.Path, target); err != nil {
		t.Fatal(err)
	}
	if got := generationRead(t, target, historySQL); !reflect.DeepEqual(got, history) {
		t.Fatalf("restored history = %#v, want %#v", got, history)
	}
	if got := generationRead(t, target, currentSQL); !reflect.DeepEqual(got, current) {
		t.Fatalf("restored current values = %#v, want %#v", got, current)
	}
}

func TestOperatorVariableBundleRejectsCorruption(t *testing.T) {
	for _, change := range []string{
		`DELETE FROM operator_variable_history WHERE project_id='' AND revision=1`,
		`UPDATE operator_variable_history SET value='Bad Value ' WHERE project_id='' AND revision=2`,
		`UPDATE operator_variable_history SET key='Upper' WHERE project_id=''`,
		`UPDATE operator_variable_history SET project_id='missing-project' WHERE project_id<>''`,
		`UPDATE operator_variable_history SET value=NULL WHERE project_id='' AND revision=1`,
	} {
		t.Run(change, func(t *testing.T) {
			f := operatorVariableRestoreFixture(t)
			bundle := restoreBundle(t, f)
			mutateBundleSQL(t, bundle.Path, change)
			_, err := Inspect(t.Context(), bundle.Path)
			backupCode(t, err, "backup_invalid")
		})
	}
}
