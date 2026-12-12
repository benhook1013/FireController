package publicsite

import (
	"database/sql"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/FireController-FireDevOps/FireController/internal/core"
)

func TestPublicationRejectsForeignHandleAfterCanonicalStartup(t *testing.T) {
	f := newPublicationFixture(t)
	tx, err := f.store.DB().BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var owned string
	err = tx.QueryRowContext(t.Context(), `SELECT handle FROM project_handles WHERE project_id=?`, f.other).Scan(&owned)
	if errors.Is(err, sql.ErrNoRows) {
		owned, err = core.AssignProjectHandle(t.Context(), tx, f.other, "Other", "held-handle")
	}
	if err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	manifest := testPublicManifest()
	manifest.Slug = owned
	w := f.apply(t, Approved{0, true, manifest}, "colliding-handle")
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "publication_slug_conflict") || strings.Contains(w.Body.String(), f.other) {
		t.Fatal("foreign handle did not give an opaque conflict", w.Code)
	}
	manifest.Slug = "unique-public"
	w = f.apply(t, Approved{0, true, manifest}, "unique-publication")
	if w.Code != http.StatusOK {
		t.Fatal("available slug failed on fresh store", w.Code, w.Body.String())
	}
}
