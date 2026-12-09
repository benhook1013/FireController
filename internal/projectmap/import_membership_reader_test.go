package projectmap

import (
	"database/sql"
	"errors"
	"strings"
	"testing"

	"github.com/benhook1013/FireController/internal/core"
)

func TestImportMembershipReaderDistinguishesMalformedAndMissing(t *testing.T) {
	ctx := t.Context()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.ExecContext(ctx, ImportMembershipSchemaSQL()); err != nil {
		t.Fatal(err)
	}
	validID := "map_entry_" + strings.Repeat("a", 32)
	// The fixture needs only the membership projection, not a full import.
	if _, err := db.ExecContext(ctx, insertImportMembership, "project", "source", "valid", validID, 1); err != nil {
		t.Fatal(err)
	}
	for _, fixture := range []struct {
		key, id  string
		revision any
	}{
		{"malformed", validID + "0", 1},
		{"blob-revision", "map_entry_" + strings.Repeat("b", 32), []byte("1")},
	} {
		if _, err := db.ExecContext(ctx, insertImportMembership, "project", "source", fixture.key, fixture.id, fixture.revision); err != nil {
			t.Fatal(err)
		}
	}
	if id, revision, found, err := readImportMembership(ctx, db, "project", "source", "valid"); err != nil || !found || id != validID || revision != 1 {
		t.Fatalf("valid membership: %q %d %t %v", id, revision, found, err)
	}
	if id, revision, found, err := readImportMembership(ctx, db, "project", "source", "missing"); err != nil || found || id != "" || revision != 0 {
		t.Fatalf("missing membership: %q %d %t %v", id, revision, found, err)
	}
	for _, key := range []string{"malformed", "blob-revision"} {
		id, revision, found, err := readImportMembership(ctx, db, "project", "source", key)
		var domain *core.Error
		if id != "" || revision != 0 || found || !errors.As(err, &domain) || domain.Code != "storage_unavailable" {
			t.Fatalf("malformed membership %q must fail closed: %q %d %t %v", key, id, revision, found, err)
		}
	}
}

func TestImportIdentityReaderDistinguishesMalformedAndMissing(t *testing.T) {
	ctx := t.Context()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.ExecContext(ctx, ImportIdentitySchemaSQL()); err != nil {
		t.Fatal(err)
	}
	validID := "map_entry_" + strings.Repeat("a", 32)
	for _, fixture := range []struct {
		key string
		id  any
	}{
		{"valid", validID},
		{"oversized", strings.Repeat("x", 128<<10)},
		{"blob", []byte(validID)},
	} {
		if _, err := db.ExecContext(ctx, insertImportIdentity, "project", "source", fixture.key, fixture.id); err != nil {
			t.Fatal(err)
		}
	}
	if id, found, err := readImportIdentity(ctx, db, "project", "source", "valid"); err != nil || !found || id != validID {
		t.Fatalf("valid identity: %q %t %v", id, found, err)
	}
	if id, found, err := readImportIdentity(ctx, db, "project", "source", "missing"); err != nil || found || id != "" {
		t.Fatalf("missing identity: %q %t %v", id, found, err)
	}
	for _, key := range []string{"oversized", "blob"} {
		id, found, err := readImportIdentity(ctx, db, "project", "source", key)
		var domain *core.Error
		if id != "" || found || !errors.As(err, &domain) || domain.Code != "storage_unavailable" {
			t.Fatalf("malformed identity %q must fail closed: %q %t %v", key, id, found, err)
		}
	}
}
