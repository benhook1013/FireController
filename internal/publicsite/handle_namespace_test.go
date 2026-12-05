package publicsite

import (
	"database/sql"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/benhook1013/FireController/internal/core"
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
	const reservedID = "foreign-opaque-id"
	if _, err := f.store.DB().Exec(`INSERT INTO projects(id,name,github_repository_id,repository) VALUES(?,?,?,?)`, reservedID, "Foreign", 9001, "owner/foreign"); err != nil {
		t.Fatal(err)
	}
	manifest.Slug = reservedID
	w = f.apply(t, Approved{0, true, manifest}, "colliding-opaque-id")
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "publication_slug_conflict") || strings.Contains(w.Body.String(), reservedID) {
		t.Fatal("foreign project ID did not give an opaque conflict", w.Code)
	}
	manifest.Slug = "unique-public"
	w = f.apply(t, Approved{0, true, manifest}, "unique-publication")
	if w.Code != http.StatusOK {
		t.Fatal("available slug failed on fresh store", w.Code, w.Body.String())
	}
	// Check the reverse order on the same retained namespace. Both direct
	// assignment and startup backfill use this shared allocator.
	tx, err = f.store.DB().BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(t.Context(), "DELETE FROM project_handles WHERE project_id=?", f.other); err != nil {
		t.Fatal(err)
	}
	if _, err := core.AssignProjectHandle(t.Context(), tx, f.other, "Unique Public", manifest.Slug); err == nil {
		t.Fatal("explicit handle took a foreign publication reservation")
	} else {
		requirePublicationError(t, err, "project_handle_conflict")
	}
	if derived, err := core.AssignProjectHandle(t.Context(), tx, f.other, "Unique Public", ""); err != nil || !strings.HasPrefix(derived, manifest.Slug+"-") {
		t.Fatalf("derived handle did not avoid the public slug: %q, %v", derived, err)
	}

}
