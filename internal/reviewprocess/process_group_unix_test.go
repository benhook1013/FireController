//go:build unix

package reviewprocess

import (
	"errors"
	"syscall"
	"testing"
	"time"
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

func TestOwnedGroupExitGraceObservesOrdinaryExitWithoutSignalingAgain(t *testing.T) {
	now := time.Now()
	start := now
	probes := 0
	absent, err := waitOwnedGroupAbsent(42, func(group int, sig syscall.Signal) error {
		if group != -42 || sig != 0 {
			t.Fatalf("wrong group or mutating probe: %d %v", group, sig)
		}
		probes++
		if probes < 3 {
			return nil
		}
		return syscall.ESRCH
	}, func() time.Time { return now }, func(d time.Duration) { now = now.Add(d) })
	if !absent || err != nil || probes != 3 || now.Sub(start) > ownedGroupExitGrace {
		t.Fatalf("ordinary process-group exit was not observed: absent=%t err=%v probes=%d", absent, err, probes)
	}
}

func TestOwnedGroupExitGraceObservesExitDuringFinalSleep(t *testing.T) {
	start := time.Now()
	now := start
	exitAt := start.Add(ownedGroupExitGrace - time.Millisecond)
	lastProbe := time.Time{}
	sleepCount := 0
	absent, err := waitOwnedGroupAbsent(42, func(group int, sig syscall.Signal) error {
		if group != -42 || sig != 0 {
			t.Fatalf("wrong group or mutating probe: %d %v", group, sig)
		}
		lastProbe = now
		if now.Before(exitAt) {
			return nil
		}
		return syscall.ESRCH
	}, func() time.Time { return now }, func(d time.Duration) {
		sleepCount++
		if now.Add(d).Equal(start.Add(ownedGroupExitGrace)) {
			d += time.Millisecond // An ordinary timer wakes slightly late.
		}
		now = now.Add(d)
	})
	if !absent || err != nil || !lastProbe.Equal(start.Add(ownedGroupExitGrace+time.Millisecond)) ||
		sleepCount != int(ownedGroupExitGrace/ownedGroupProbeInterval) {
		t.Fatalf("exit after final sleep: absent=%t err=%v last probe=%s sleeps=%d", absent, err, lastProbe.Sub(start), sleepCount)
	}
}

func TestOwnedGroupExitGraceRetainsPresentGroupWithoutAnotherSleep(t *testing.T) {
	start := time.Unix(0, 0)
	now := start
	deadline := start.Add(ownedGroupExitGrace)
	lastProbe := start
	absent, err := waitOwnedGroupAbsent(42, func(group int, sig syscall.Signal) error {
		if group != -42 || sig != 0 {
			t.Fatalf("wrong group or mutating probe: %d %v", group, sig)
		}
		lastProbe = now
		return nil // The ordinary read-only existence probe still sees the group.
	}, func() time.Time { return now }, func(d time.Duration) {
		if d <= 0 || !now.Before(deadline) || now.Add(d).After(deadline) {
			t.Fatalf("slept beyond grace: elapsed=%s sleep=%s", now.Sub(start), d)
		}
		now = now.Add(d)
	})
	if absent || err != nil || !lastProbe.Equal(deadline) || !now.Equal(deadline) {
		t.Fatalf("still-present group: absent=%t err=%v last probe=%s elapsed=%s", absent, err, lastProbe.Sub(start), now.Sub(start))
	}
}
