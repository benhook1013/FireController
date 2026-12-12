package offsite

import (
	"errors"
	"math"

	"golang.org/x/sys/unix"
)

func availableBytes(path string) (uint64, error) {
	var stat unix.Statfs_t
	if err := unix.Statfs(path, &stat); err != nil {
		return 0, err
	}
	return linuxAvailableBytes(uint64(stat.Bavail), int64(stat.Frsize), int64(stat.Bsize))
}
func linuxAvailableBytes(blocks uint64, fragment, block int64) (uint64, error) {
	if fragment == 0 {
		fragment = block
	}
	if fragment <= 0 {
		return 0, errors.New("filesystem reported an invalid fragment size")
	}
	if blocks > math.MaxUint64/uint64(fragment) {
		return math.MaxUint64, nil
	}
	return blocks * uint64(fragment), nil
}
