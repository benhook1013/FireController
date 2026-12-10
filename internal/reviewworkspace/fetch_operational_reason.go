package reviewworkspace

import "errors"

// IsRetainedUnindexedPackLimit reports when the cache cannot publish a new pack
// name until retained unindexed publication is recovered.
func IsRetainedUnindexedPackLimit(err error) bool {
	return errors.Is(err, errRetainedUnindexedPackLimit)
}
