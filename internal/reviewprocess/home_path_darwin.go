package reviewprocess

import "golang.org/x/sys/unix"

// The parent descriptor is only a lookup base, not a directory listing.
const homeParentAccessFlags = unix.O_SEARCH
