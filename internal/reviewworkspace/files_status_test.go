package reviewworkspace

import (
	"slices"
	"testing"
)

func TestRenameStatusReconcilesEveryRawPath(t *testing.T) {
	raw := []string{"edited.md", "new name.go", "old name.go", "removed.md"}
	good := "M\x00edited.md\x00R095\x00old name.go\x00new name.go\x00D\x00removed.md\x00"
	want := []string{"edited.md", "new name.go", "removed.md"}
	if got, err := reconcileRenamePaths([]byte(good), raw); err != nil || !slices.Equal(got, want) {
		t.Fatalf("verified rename not counted once: %q %v", got, err)
	}
	for _, record := range []string{
		"M\x00edited.md\x00",
		"R095\x00old name.go\x00",
		"R095\x00old name.go\x00new name.go",
		"M\x00edited.md\x00R049\x00old name.go\x00new name.go\x00D\x00removed.md\x00",
		"M\x00edited.md\x00R095\x00edited.md\x00new name.go\x00D\x00removed.md\x00",
	} {
		if got, err := reconcileRenamePaths([]byte(record), raw); err == nil || got != nil {
			t.Fatalf("inconsistent comparison evidence returned a logical path set: %q %v", got, err)
		}
	}
}
