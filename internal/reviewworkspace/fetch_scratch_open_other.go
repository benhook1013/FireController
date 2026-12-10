//go:build !darwin && !dragonfly && !freebsd && !linux && !netbsd && !openbsd && !solaris

package reviewworkspace

import "os"

// Windows retains the rooted local-file path and descriptor checks. Platforms
// without a supported scratch lease fail closed before provisioning.
const scratchPackReadFlags = os.O_RDONLY
