package reviewworkspace

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestFetchVerifiedWarmObjectsDoNotProvisionAbsentScratch(t *testing.T) {
	f := realFetch(t, true, true)
	scratch := filepath.Join(f.manager.root, "fetch-scratch")
	if _, err := os.Lstat(scratch); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("expected no scratch before the warm check", err)
	}
	if err := f.manager.Fetch(t.Context(), 77, "owner/repo", f.candidate, f.base, ""); err != nil {
		t.Fatal("warm source required scratch", err)
	}
	if _, err := os.Lstat(scratch); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("warm check provisioned scratch", err)
	}
	for _, ref := range []string{"candidate", "base"} {
		if _, err := os.Lstat(filepath.Join(f.cache, "refs", "firecontroller", "cache", ref)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("warm check wrote advisory pin %s: %v", ref, err)
		}
	}
	w, err := f.manager.Prepare(t.Context(), 77, "warm_without_scratch", f.candidate, f.base)
	if err != nil || w.CandidateSHA != f.candidate || w.BaseSHA != f.base {
		t.Fatal("warm check did not retain checkout authority", err)
	}
	if len(f.fetchCalls(t)) != 0 {
		t.Fatal("warm check attempted provider work")
	}
}
