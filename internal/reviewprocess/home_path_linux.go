package reviewprocess

import (
	"errors"
	"io/fs"
	"os"
	"strconv"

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
	err = unix.Fchmodat(int(d.Fd()), "", 0o700, unix.AT_EMPTY_PATH)
	if !errors.Is(err, unix.EOPNOTSUPP) && !errors.Is(err, unix.ENOSYS) && !errors.Is(err, unix.EINVAL) {
		return err
	}
	return repairRunDirectoryViaProcFD(d)
}

// Older Linux kernels cannot apply mode changes to O_PATH descriptors with
// AT_EMPTY_PATH. Follow the descriptor through genuine procfs (not through
// the run directory's old pathname) while the checked descriptor is open.
func repairRunDirectoryViaProcFD(d *os.File) error {
	proc, err := os.Open("/proc/self/fd")
	if err != nil {
		return err
	}
	defer proc.Close()
	var stat unix.Statfs_t
	if err := unix.Fstatfs(int(proc.Fd()), &stat); err != nil || stat.Type != unix.PROC_SUPER_MAGIC {
		return fs.ErrPermission
	}
	return unix.Fchmodat(int(proc.Fd()), strconv.FormatUint(uint64(d.Fd()), 10), 0o700, 0)
}
