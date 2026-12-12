package reviewruntime

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/FireController-FireDevOps/FireController/internal/core"
	"github.com/FireController-FireDevOps/FireController/internal/reviewexec"
)

const (
	hostedReleaseBatch   = 500
	hostedReleaseBatches = 200
)

// remove deletes one released capture file. A missing file is already done.
func (s *HostedCaptureStore) remove(attemptID, sha string) (bool, error) {
	ref := CaptureReference{ID: "review_capture_" + safePrefix(sha), SHA256: sha, Bytes: 1}
	if s == nil || !validIdentifier(attemptID) || !validHostedReference(ref) {
		return false, captureError("validation_failed")
	}
	path := filepath.Join(s.root, hostedCaptureFilename(attemptID, ref))
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil || !privateRegular(info) {
		return false, captureError("capture_unavailable")
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, captureError("capture_unavailable")
	}
	return true, nil
}

func safePrefix(sha string) string {
	if len(sha) < 32 {
		return sha
	}
	return sha[:32]
}

// PruneHostedCaptures releases superseded polling captures of completed reviews
// (see reviewexec.ReleaseHostedCaptures) and removes their files. The release
// rows commit first, so a crash leaves only files that the sweep below removes
// on the next pass. The caller holds the backup phase lease, so no backup is
// copying the capture directory meanwhile. It returns the files removed.
func PruneHostedCaptures(ctx context.Context, store *core.Store, captures *HostedCaptureStore, now time.Time) (int64, error) {
	if store == nil || captures == nil {
		return 0, nil
	}
	if err := captureDirectories(captures.root, false); err != nil {
		return 0, err
	}
	for range hostedReleaseBatches {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		batch, err := reviewexec.ReleaseHostedCaptures(ctx, store, now, hostedReleaseBatch)
		if err != nil {
			return 0, err
		}
		if len(batch) < hostedReleaseBatch {
			break
		}
	}
	released, err := reviewexec.ReleasedHostedCaptures(ctx, store.DB())
	if err != nil {
		return 0, err
	}
	var removed int64
	for _, r := range released {
		if err := ctx.Err(); err != nil {
			return removed, err
		}
		gone, err := captures.remove(r.AttemptID, r.CaptureSHA256)
		if err != nil {
			return removed, err
		}
		if gone {
			removed++
		}
	}
	if removed > 0 {
		if err := syncCaptureDirectory(captures.root); err != nil {
			return removed, captureError("capture_unavailable")
		}
	}
	return removed, nil
}
