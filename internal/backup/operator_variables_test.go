package backup

import (
	"net/http"
	"testing"

	"github.com/FireController-FireDevOps/FireController/internal/opvars"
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

func TestOperatorVariableBundleRejectsCorruption(t *testing.T) {
	for _, change := range []string{
		`DELETE FROM operator_variable_history WHERE project_id='' AND revision=1`,
		`UPDATE operator_variable_history SET key='Upper' WHERE project_id=''`,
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
