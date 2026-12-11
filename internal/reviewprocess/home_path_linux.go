package reviewprocess

import (
	"io/fs"
	"os"

	"golang.org/x/sys/unix"
)

// The immediate parent is only a directory-relative lookup base. A known
// child can be opened without requiring permission to list that directory.
const homeParentAccessFlags = unix.O_PATH

func publishHomeLeaseNoReplace(from, to string) error {
	return unix.Renameat2(unix.AT_FDCWD, from, unix.AT_FDCWD, to, unix.RENAME_NOREPLACE)
}

func repairUnreadableRunDirectory(root *os.Root, name string, identity fs.FileInfo) error {
	// O_PATH pins the actual child without needing directory-list permission.
	// fchmodat2 with AT_EMPTY_PATH changes that pinned object, not its name.
	d, err := root.OpenFile(name, unix.O_PATH|unix.O_DIRECTORY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer d.Close()
	info, err := d.Stat()
	if err != nil {
		return err
	}
	if !os.SameFile(identity, info) {
		return fs.ErrInvalid
	}
	return unix.Fchmodat(int(d.Fd()), "", 0o700, unix.AT_EMPTY_PATH)
}
