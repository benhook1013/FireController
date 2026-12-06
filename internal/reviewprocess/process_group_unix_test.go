//go:build unix

package reviewprocess

import (
	"errors"
	"syscall"
	"testing"
)

func TestOwnedGroupAbsenceRequiresESRCH(t *testing.T) {
	for _, tc := range []struct {
		name    string
		err     error
		absent  bool
		wantErr error
	}{
		{"group still exists", nil, false, nil},
		{"group inaccessible", syscall.EPERM, false, syscall.EPERM},
		{"group absent", syscall.ESRCH, true, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			absent, err := ownedGroupAbsent(42, func(group int, sig syscall.Signal) error {
				if group != -42 || sig != 0 {
					t.Fatalf("wrong group or mutating probe: %d %v", group, sig)
				}
				return tc.err
			})
			if absent != tc.absent || !errors.Is(err, tc.wantErr) {
				t.Fatalf("got (%t, %v), want (%t, %v)", absent, err, tc.absent, tc.wantErr)
			}
		})
	}
}
