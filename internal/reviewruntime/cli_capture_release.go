package reviewruntime

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/FireController-FireDevOps/FireController/internal/core"
	"github.com/FireController-FireDevOps/FireController/internal/reviewexec"
)

var cliCaptureName = regexp.MustCompile(`^review_attempt_[0-9a-f]{32}\.json$`)

const cliReleaseBatch = 500

// PruneCLICaptures removes the CLI capture (review-captures) and CLI exhaustion
// capture (cli-exhaustion-captures) files of finished attempts past
// reviewexec.HostedCaptureRetention. A CLI capture can be referenced by
// evidence, so its release row commits before the file goes; exhaustion files
// are recovery sources only for running attempts and are never referenced by
// rows. Missing directories are skipped. The caller holds the backup phase
// lease. It returns the files removed.
func PruneCLICaptures(ctx context.Context, store *core.Store, dataDir string, now time.Time) (int64, error) {
	if store == nil || dataDir == "" {
		return 0, nil
	}
	var removed int64
	for _, dir := range []struct {
		name     string
		recorded bool
	}{{"review-captures", true}, {"cli-exhaustion-captures", false}} {
		root := filepath.Join(dataDir, dir.name)
		info, err := os.Lstat(root)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return removed, captureError("capture_unavailable")
		}
		n, err := pruneCLIDirectory(ctx, store, root, dir.recorded, now)
		removed += n
		if err != nil {
			return removed, err
		}
	}
	return removed, nil
}

func pruneCLIDirectory(ctx context.Context, store *core.Store, root string, recorded bool, now time.Time) (int64, error) {
	f, err := os.Open(root)
	if err != nil {
		return 0, captureError("capture_unavailable")
	}
	defer f.Close()
	var removed int64
	for {
		if err := ctx.Err(); err != nil {
			return removed, err
		}
		entries, readErr := f.ReadDir(cliReleaseBatch)
		var ids []string
		for _, e := range entries {
			if cliCaptureName.MatchString(e.Name()) && e.Type().IsRegular() {
				ids = append(ids, strings.TrimSuffix(e.Name(), ".json"))
			}
		}
		var gone []string
		if recorded {
			gone, err = reviewexec.ReleaseCLICaptures(ctx, store, ids, now)
		} else {
			gone, err = reviewexec.AgedFinishedAttempts(ctx, store.DB(), ids, now)
		}
		if err != nil {
			return removed, err
		}
		for _, id := range gone {
			if err := os.Remove(filepath.Join(root, id+".json")); err != nil && !errors.Is(err, os.ErrNotExist) {
				return removed, captureError("capture_unavailable")
			}
			removed++
		}
		if errors.Is(readErr, io.EOF) || len(entries) == 0 {
			break
		}
		if readErr != nil {
			return removed, captureError("capture_unavailable")
		}
	}
	if removed > 0 {
		if err := syncCaptureDirectory(root); err != nil {
			return removed, captureError("capture_unavailable")
		}
	}
	return removed, nil
}
