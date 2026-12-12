package opvars_test

import (
	"database/sql"
	"errors"
	"strings"
	"testing"

	"github.com/benhook1013/FireController/internal/core"
	"github.com/benhook1013/FireController/internal/opvars"
)

func TestSnapshotSeparatesUnsetFromInvalidStoredVariable(t *testing.T) {
	f := setup(t)
	const key = "bound"
	const at = "2026-12-03T00:00:00Z"
	const actor = "ordinary-operator"
	ctx := t.Context()
	for i, value := range []any{strings.Repeat("雪", 80), nil} {
		if _, err := f.store.DB().ExecContext(ctx, `INSERT INTO operator_variable_history(project_id,key,revision,value,actor_id,created_at) VALUES(?,?,?,?,?,?)`, f.project, key, i+1, value, actor, at); err != nil {
			t.Fatal(err)
		}
	}
	check := func() error {
		t.Helper()
		tx, err := f.store.DB().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		return opvars.ValidateSnapshot(ctx, tx)
	}
	if err := check(); err != nil {
		t.Fatal("valid TEXT value and explicit unset must survive", err)
	}
	for _, value := range []any{strings.Repeat("雪", 80) + "x", []byte("stored as blob")} {
		if _, err := f.store.DB().ExecContext(ctx, `UPDATE operator_variable_history SET value=? WHERE project_id=? AND key=? AND revision=2`, value, f.project, key); err != nil {
			t.Fatal(err)
		}
		var fail *core.Error
		if err := check(); !errors.As(err, &fail) || fail.Code != "storage_unavailable" {
			t.Fatalf("damaged snapshot value was not refused: %v", err)
		}
	}
	if _, err := f.store.DB().ExecContext(ctx, `DELETE FROM operator_variable_history WHERE project_id=? AND key=?`, f.project, key); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.DB().ExecContext(ctx, `INSERT INTO operator_variable_history(project_id,key,revision,value,actor_id,created_at) VALUES(?,?,1,?,?,?)`, f.project, []byte(key), "stored", actor, at); err != nil {
		t.Fatal(err)
	}
	var fail *core.Error
	if err := check(); !errors.As(err, &fail) || fail.Code != "storage_unavailable" {
		t.Fatalf("non-TEXT key was not refused: %v", err)
	}

}
