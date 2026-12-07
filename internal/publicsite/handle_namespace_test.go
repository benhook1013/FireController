package publicsite

import (
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/benhook1013/FireController/internal/core"
)

func TestPublicationRejectsForeignHandleAfterCanonicalStartup(t *testing.T) {
	f := newPublicationFixture(t)
	owned, err := f.store.ProjectHandle(t.Context(), f.other)
	if err != nil || owned == "" {
		t.Fatalf("project creation did not assign its public handle: %q, %v", owned, err)
	}
	manifest := testPublicManifest()
	manifest.Slug = owned
	w := f.apply(t, Approved{0, true, manifest}, "colliding-handle")
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "publication_slug_conflict") || strings.Contains(w.Body.String(), f.other) {
		t.Fatal("foreign handle did not give an opaque conflict", w.Code)
	}
	// Retain an opaque ID distinct from its own canonical handle. The
	// publication reservation must apply to the ID even when the handle exists.
	const reservedID = "foreign-opaque-id"
	tx, err := f.store.DB().BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(t.Context(), `INSERT INTO projects(id,name,github_repository_id,repository) VALUES(?,?,?,?)`, reservedID, "Foreign", 9001, "owner/foreign"); err != nil {
		t.Fatal(err)
	}
	const foreignHandle = "foreign-canonical-handle"
	if handle, err := core.AssignProjectHandle(t.Context(), tx, reservedID, "Foreign", foreignHandle); err != nil || handle != foreignHandle {
		t.Fatalf("assign distinct handle to foreign project: %q, %v", handle, err)
	}
	if err := tx.Commit(); err != nil {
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
	// Retain the publication and reopen a predecessor without the handle domain.
	if _, err := tx.ExecContext(t.Context(), "DROP TABLE project_handles; DELETE FROM metadata WHERE key='schema:project_handles'"); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(t.Context(), "UPDATE projects SET name=? WHERE id=?", "Unique Public", f.other); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	var sequence int
	var schema, dbPath string
	if err := f.store.DB().QueryRowContext(t.Context(), "PRAGMA database_list").Scan(&sequence, &schema, &dbPath); err != nil {
		t.Fatal(err)
	}
	if err := f.store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := core.Open(t.Context(), filepath.Dir(dbPath))
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	var backfilled string
	if err := reopened.DB().QueryRowContext(t.Context(), "SELECT handle FROM project_handles WHERE project_id=?", f.other).Scan(&backfilled); err != nil || !strings.HasPrefix(backfilled, manifest.Slug+"-") {
		t.Fatalf("startup backfill did not avoid the retained public slug: %q, %v", backfilled, err)
	}
}
