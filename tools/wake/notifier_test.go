package main

import (
	"errors"
	"testing"
	"time"

	"github.com/benhook1013/FireController/internal/client"
)

func TestQuietUntil(t *testing.T) {
	day := func(h, m int) time.Time { return time.Date(2026, 12, 4, h, m, 0, 0, time.UTC) }
	overnight := &Config{QuietHours: &QuietHours{Start: "23:00", End: "07:30"}}
	daytime := &Config{QuietHours: &QuietHours{Start: "12:00", End: "13:00"}}
	for _, tc := range []struct {
		name   string
		config *Config
		now    time.Time
		want   time.Time
	}{
		{"before overnight start", overnight, day(22, 59), time.Time{}},
		{"after overnight start", overnight, day(23, 30), time.Date(2026, 12, 5, 7, 30, 0, 0, time.UTC)},
		{"after midnight", overnight, day(3, 0), day(7, 30)},
		{"overnight end is awake", overnight, day(7, 30), time.Time{}},
		{"inside daytime window", daytime, day(12, 15), day(13, 0)},
		{"none configured", &Config{}, day(3, 0), time.Time{}},
	} {
		if got := tc.config.quietUntil(tc.now); !got.Equal(tc.want) {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestNotifierCoalescesAndSpacesWakes(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	config := &Config{SettleSeconds: 10, MinIntervalSeconds: 120}
	n := newNotifier(config, &Worker{Name: "w"})
	n.now = func() time.Time { return now }

	if _, ok := n.due(); ok {
		t.Fatal("nothing pending yet")
	}
	n.signal(1, 0)
	now = now.Add(8 * time.Second)
	n.signal(1, 1) // burst extends the settle window
	if wait, _ := n.due(); wait != 10*time.Second {
		t.Fatalf("settle wait = %v, want 10s", wait)
	}
	now = now.Add(20 * time.Second)
	n.signal(0, 1) // a steady trickle is capped at 3x settle from the first signal
	if wait, _ := n.due(); wait != 2*time.Second {
		t.Fatalf("capped wait = %v, want 2s", wait)
	}
	if m, j := n.take(); m != 2 || j != 2 {
		t.Fatalf("took %d/%d, want 2/2", m, j)
	}
	n.signal(1, 0)
	if wait, _ := n.due(); wait != 120*time.Second {
		t.Fatalf("min interval wait = %v, want 120s", wait)
	}
}

func TestDeliverOnlyWakesChatsThisHelperOwns(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	config := &Config{Host: "BENDESKTOP", RoutineTokens: map[string]string{}, RoutineRuns: []string{"trig_login"}}
	for _, tc := range []struct {
		name     string
		location client.WakeLocation
		want     error
	}{
		{"unclaimed", client.WakeLocation{}, errUnclaimed},
		{"other machine", client.WakeLocation{Revision: 1, Kind: "codex", Host: "LAPTOP", Target: "t"}, errElsewhere},
		{"routine without token", client.WakeLocation{Revision: 1, Kind: "routine", Target: "trig_x"}, errElsewhere},
		{"routine run without login", client.WakeLocation{Revision: 1, Kind: "routine", Target: "trig_login"}, errPermanent},
	} {
		if err := deliver(t.Context(), config, tc.location, "wake"); !errors.Is(err, tc.want) {
			t.Errorf("%s: err=%v, want %v", tc.name, err, tc.want)
		}
	}
}
