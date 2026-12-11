package reviewprocess

import "golang.org/x/sys/unix"

// The immediate parent is only a directory-relative lookup base. A known
// child can be opened without requiring permission to list that directory.
const homeParentAccessFlags = unix.O_PATH

func publishHomeLeaseNoReplace(from, to string) error {
	return unix.Renameat2(unix.AT_FDCWD, from, unix.AT_FDCWD, to, unix.RENAME_NOREPLACE)
}
