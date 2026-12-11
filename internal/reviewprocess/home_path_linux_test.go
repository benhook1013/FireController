package reviewprocess

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

func TestProcDescriptorRepairKeepsOriginalIdentity(t *testing.T) {
	directory := t.TempDir()
	old := filepath.Join(directory, "original")
	moved := filepath.Join(directory, "moved")
	if err := os.Mkdir(old, 0500); err != nil {
		t.Fatal(err)
	}
	descriptor, err := unix.Open(old, unix.O_PATH|unix.O_DIRECTORY|unix.O_NOFOLLOW, 0)
	if err != nil {
		t.Fatal(err)
	}
	pinned := os.NewFile(uintptr(descriptor), "owned-run")
	defer pinned.Close()
	if err := os.Rename(old, moved); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(old, 0500); err != nil {
		t.Fatal(err)
	}
	if err := repairRunDirectoryViaProcFD(pinned); err != nil {
		t.Fatal(err)
	}
	for name, mode := range map[string]os.FileMode{old: 0500, moved: 0700} {
		info, err := os.Stat(name)
		if err != nil || info.Mode().Perm() != mode {
			t.Fatal("descriptor fallback repaired the wrong path", err)
		}
	}
}
