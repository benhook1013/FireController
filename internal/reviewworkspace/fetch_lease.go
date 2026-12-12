package reviewworkspace

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

const fetchScratchLeaseName = ".owner.lock"

var errFetchScratchLeaseBusy = errors.New("review workspace fetch ownership is busy")

type fetchScratchLease struct{ *os.File }

func (l *fetchScratchLease) Close() error {
	// Close still runs on unlock failure; never leave the descriptor open.
	return errors.Join(unlockFetchScratchLease(l.File), l.File.Close())
}

// The inode is permanent. Closing the lease releases ownership; removing
// the filename would permit independent owners.
func lockFetchScratch(ctx context.Context, quarantine string) (*fetchScratchLease, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	path := filepath.Join(quarantine, fetchScratchLeaseName)
	before, err := os.Lstat(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) || err == nil && !before.Mode().IsRegular() {
		return nil, errConfiguration
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		if fetchDiskFull(err) {
			return nil, errors.Join(errMaterialize, errFetchScratchDiskFull)
		}
		return nil, errMaterialize
	}
	keep := false
	defer func() {
		if !keep {
			f.Close()
		}
	}()
	opened, statErr := f.Stat()
	current, pathErr := os.Lstat(path)
	if statErr != nil || pathErr != nil || !current.Mode().IsRegular() || !os.SameFile(opened, current) ||
		before != nil && !os.SameFile(before, current) {
		return nil, errConfiguration
	}
	if err := tryFetchScratchLease(f); err != nil {
		var failure error = errMaterialize
		if errors.Is(err, errFetchScratchLeaseBusy) {
			failure = fmt.Errorf("%w: %w", errMaterialize, errFetchScratchLeaseBusy)
		} else if errors.Is(err, errConfiguration) {
			failure = errConfiguration
		}
		if stopped := ctx.Err(); stopped != nil {
			failure = errors.Join(failure, stopped)
		}
		return nil, failure
	}
	lease := &fetchScratchLease{f}
	keep = true
	if err := ctx.Err(); err != nil {
		_ = lease.Close()
		return nil, err
	}
	return lease, nil
}
