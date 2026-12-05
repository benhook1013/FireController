package reviewworkspace

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestMaintainCachesRepacksOnlyIdleCachesAndKeepsPinnedHistory(t *testing.T) {
	f := realFetch(t, false, false)
	path := filepath.Join(f.source, "source.txt")
	tip := f.candidate
	// fetch.unpackLimit=1 in the fixture: every fetch of a new tip adds a pack.
	for i := 0; i <= cacheMaintenancePacks; i++ {
		if err := os.WriteFile(path, []byte(fmt.Sprintf("tip %d\n", i)), 0o600); err != nil {
			t.Fatal(err)
		}
		fetchFixtureGit(t, f.source, "commit", "--quiet", "-am", fmt.Sprintf("tip %d", i))
		tip = fetchFixtureGit(t, f.source, "rev-parse", "HEAD")
		if err := f.manager.Fetch(context.Background(), 77, "owner/repo", tip, f.base, ""); err != nil {
			t.Fatal(err)
		}
	}
	packs := func() int {
		found, _ := filepath.Glob(filepath.Join(f.cache, "objects", "pack", "*.pack"))
		return len(found)
	}
	if packs() <= cacheMaintenancePacks {
		t.Fatal("fixture did not accumulate packs", packs())
	}
	now := time.Now()
	// Pins just moved: not idle yet.
	if n, err := f.manager.MaintainCaches(t.Context(), now); err != nil || n != 0 {
		t.Fatal("repacked a cache whose pins just moved", n, err)
	}
	// A live workspace borrows cache objects: never repack under it.
	busy := filepath.Join(f.manager.root, "workspaces", "review_attempt_"+fmt.Sprintf("%032x", 1))
	if err := os.Mkdir(busy, 0o700); err != nil {
		t.Fatal(err)
	}
	later := now.Add(2 * cacheIdle)
	if n, err := f.manager.MaintainCaches(t.Context(), later); err != nil || n != 0 {
		t.Fatal("repacked under a live workspace", n, err)
	}
	if err := os.Remove(busy); err != nil {
		t.Fatal(err)
	}
	// A running fetch holds the gate.
	f.manager.fetchGate <- struct{}{}
	if n, err := f.manager.MaintainCaches(t.Context(), later); err != nil || n != 0 {
		t.Fatal("repacked during a fetch", n, err)
	}
	<-f.manager.fetchGate
	if n, err := f.manager.MaintainCaches(t.Context(), later); err != nil || n != 1 {
		t.Fatal("idle cache not repacked", n, err)
	}
	if got := packs(); got > 2 {
		t.Fatal("repack left too many packs", got)
	}
	for _, sha := range []string{tip, f.base} {
		fetchFixtureGit(t, f.source, "--git-dir="+f.cache, "cat-file", "-e", sha+"^{tree}")
	}
	// The pinned tips still satisfy a fetch without the network.
	if err := f.manager.Fetch(context.Background(), 77, "owner/repo", tip, f.base, ""); err != nil {
		t.Fatal(err)
	}
}
