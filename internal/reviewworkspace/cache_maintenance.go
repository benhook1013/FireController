package reviewworkspace

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Fetches run with gc.auto=0, and every fetch of new pins adds a pack, so a
// cache grows for ever unless something repacks it. Cache maintenance repacks
// an idle cache into one pack; unreachable objects older than
// cacheUnreachableExpiry are dropped, newer ones stay loose until they expire.
const (
	cacheMaintenancePacks  = 20
	cacheIdle              = time.Hour
	cacheUnreachableExpiry = "2.days.ago"
	cacheMaintenanceSpan   = 10 * time.Minute
)

// MaintainCaches repacks each idle bare cache with more than
// cacheMaintenancePacks packs. A cache is idle when no attempt workspace
// exists (workspaces borrow cache objects through --shared) and its pins
// have not moved for cacheIdle. The fetch gate is held throughout, so no fetch
// or new pin can interleave. It returns the caches repacked.
func (m *Manager) MaintainCaches(ctx context.Context, now time.Time) (int, error) {
	if m == nil || ctx == nil || m.layout() != nil {
		return 0, errConfiguration
	}
	select {
	case m.fetchGate <- struct{}{}:
		defer func() { <-m.fetchGate }()
	default:
		return 0, nil // A fetch is running; the cache is not idle.
	}
	busy, err := m.workspacesPresent()
	if err != nil || busy {
		return 0, err
	}
	entries, err := os.ReadDir(filepath.Join(m.root, "repositories"))
	if err != nil {
		return 0, err
	}
	repacked := 0
	for _, entry := range entries {
		if ctx.Err() != nil {
			return repacked, ctx.Err()
		}
		name := entry.Name()
		if !entry.IsDir() || entry.Type()&os.ModeSymlink != 0 || !strings.HasSuffix(name, ".git") {
			continue
		}
		cache := filepath.Join(m.root, "repositories", name)
		if privateDirectory(cache, false) != nil {
			continue
		}
		due, err := cacheMaintenanceDue(cache, now)
		if err != nil {
			return repacked, err
		}
		if !due {
			continue
		}
		// -A loosens recently unreachable objects instead of dropping them, and
		// prune then removes only loose unreachable objects past the expiry.
		// One pack thread: delta reuse makes extra threads no faster (live
		// FireMUD cache, ~12 s, ~300 MB peak either way), and Git would
		// otherwise start one per host CPU against the pod's CPU limit.
		if _, err := m.output(ctx, cache, "--git-dir="+cache, "-c", "pack.threads=1", "repack", "-A", "-d", "-q", "--unpack-unreachable="+cacheUnreachableExpiry); err != nil {
			return repacked, err
		}
		if _, err := m.output(ctx, cache, "--git-dir="+cache, "prune", "--expire="+cacheUnreachableExpiry); err != nil {
			return repacked, err
		}
		repacked++
	}
	return repacked, nil
}

func (m *Manager) workspacesPresent() (bool, error) {
	entries, err := os.ReadDir(filepath.Join(m.root, "workspaces"))
	if err != nil {
		return false, err
	}
	return len(entries) > 0, nil
}

func cacheMaintenanceDue(cache string, now time.Time) (bool, error) {
	packs, err := filepath.Glob(filepath.Join(cache, "objects", "pack", "*.pack"))
	if err != nil || len(packs) <= cacheMaintenancePacks {
		return false, err
	}
	for _, ref := range []string{"candidate", "base"} {
		info, err := os.Lstat(filepath.Join(cache, "refs", "firecontroller", "cache", ref))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return false, err
		}
		if now.Sub(info.ModTime()) < cacheIdle {
			return false, nil
		}
	}
	return true, nil
}
