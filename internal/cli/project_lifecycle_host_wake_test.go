package cli

import "testing"

func TestLifecycleHostWakeClaimFlag(t *testing.T) {
	for _, tc := range []struct {
		kind, flag        string
		allowed, enrolled bool
	}{
		{"codex", "", true, false},
		{"codex", "--host-wake", true, true},
		{"claude", "--host-wake", false, false},
		{"codex", "--host-wake=true", false, false},
	} {
		args := []string{"--kind", tc.kind, "--target", "thread", "--host", "desktop", "--key", "test"}
		if tc.flag != "" {
			args = append(args, tc.flag)
		}
		got, ok := parseLifecycle("workers wake-claim", args)
		if ok != tc.allowed || (ok && got.claim.HostWake != tc.enrolled) {
			t.Fatalf("%q %q: parse=%t, claim=%+v", tc.kind, tc.flag, ok, got)
		}
	}
}
