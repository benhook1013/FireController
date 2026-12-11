//go:build unix

package backup

import (
	"os"
	"path/filepath"
	"testing"
)

// Custody recorded under one spelling of a destination holds every other
// spelling of the same directory; a different directory stays independent.
func TestManagedDeletionCustodyFollowsDestinationAliases(t *testing.T) {
	f, m := newManagedFixture(t, 24)
	if reports := runManaged(t, m, 2); len(reports) != 0 {
		t.Fatal(reports)
	}
	if _, err := f.store.DB().Exec(`UPDATE managed_backup_bundles SET state='cleanup_failed' WHERE sequence=(SELECT min(sequence) FROM managed_backup_bundles)`); err != nil {
		t.Fatal(err)
	}
	real := m.config.Destination
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(filepath.Dir(real), alias); err != nil {
		t.Fatal(err)
	}
	m.config.Destination = filepath.Join(alias, filepath.Base(real))
	if held, err := m.deletionCustodyHeld(t.Context()); err != nil || !held {
		t.Fatal("alias reopened a held destination", held, err)
	}
	m.config.Destination = filepath.Join(t.TempDir(), "other")
	if err := os.Mkdir(m.config.Destination, 0700); err != nil {
		t.Fatal(err)
	}
	if held, err := m.deletionCustodyHeld(t.Context()); err != nil || held {
		t.Fatal("a different destination inherited custody", held, err)
	}
	m.config.Destination = filepath.Join(t.TempDir(), "not-created-yet")
	if held, err := m.deletionCustodyHeld(t.Context()); err != nil || held {
		t.Fatal("a fresh destination inherited custody", held, err)
	}
}
