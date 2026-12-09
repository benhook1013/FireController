package reviewprocess

import "golang.org/x/sys/unix"

// The immediate parent is only a directory-relative lookup base. A known
// child can be opened without requiring permission to list that directory.
const homeParentAccessFlags = unix.O_PATH
