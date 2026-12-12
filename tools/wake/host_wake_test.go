package main

import (
	"context"
	"errors"
	"testing"

	"github.com/FireController-FireDevOps/FireController/internal/client"
	"github.com/FireController-FireDevOps/FireController/internal/profile"
)

type hostWakeTestService struct {
	lookup func(string, string, int64) (client.HostWakeClaim, error)
}

func (s hostWakeTestService) HostWakeAttention(context.Context, string, string, int) (client.HostWakeAttentionPage, error) {
	panic("unexpected feed lookup")
}

func (s hostWakeTestService) WaitForHostWake(context.Context, string, string, int, int) (client.HostWakeAttentionPage, error) {
	panic("unexpected stream wait")
}

func (s hostWakeTestService) RevalidateHostWake(_ context.Context, host, worker string, generation int64) (client.HostWakeClaim, error) {
	return s.lookup(host, worker, generation)
}

func TestHostWakeLocationUsesOnlyCurrentHostClaim(t *testing.T) {
	item := client.HostWakeAttentionItem{WorkerID: "worker", ClaimGeneration: 9, Kind: "codex", Target: "thread"}
	current := client.HostWakeClaim{WorkerID: "worker", ClaimGeneration: 9, Kind: "codex", Target: "thread"}
	for _, tc := range []struct {
		name string
		edit func(*client.HostWakeClaim)
		err  error
		want error
	}{
		{name: "current"},
		{name: "paused or removed", err: &client.Error{Code: "wake_claim_unavailable"}, want: errUnclaimed},
		{name: "replaced generation", edit: func(c *client.HostWakeClaim) { c.ClaimGeneration++ }, want: errUnclaimed},
		{name: "different target", edit: func(c *client.HostWakeClaim) { c.Target = "other-thread" }, want: errUnclaimed},
		{name: "different worker", edit: func(c *client.HostWakeClaim) { c.WorkerID = "other-worker" }, want: errUnclaimed},
		{name: "different kind", edit: func(c *client.HostWakeClaim) { c.Kind = "claude" }, want: errUnclaimed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			claim := current
			if tc.edit != nil {
				tc.edit(&claim)
			}
			service := hostWakeTestService{lookup: func(host, worker string, generation int64) (client.HostWakeClaim, error) {
				if host != "Desktop" || worker != "worker" || generation != 9 {
					t.Fatalf("wrong lookup: %q %q %d", host, worker, generation)
				}
				return claim, tc.err
			}}
			got, err := hostWakeLocation(t.Context(), service, "Desktop", item)
			if !errors.Is(err, tc.want) {
				t.Fatalf("error = %v, want %v", err, tc.want)
			}
			if tc.want == nil && (got.Host != "Desktop" || got.Target != "thread" || got.Revision != 9) {
				t.Fatalf("wrong location: %+v", got)
			}
			if tc.want != nil && got.Kind != "" {
				t.Fatalf("unavailable claim returned a location: %+v", got)
			}
		})
	}
}

func TestHostWakeCursorSeparatesProjectAndManager(t *testing.T) {
	first := profile.Context{InstanceID: "instance", ProjectID: "project", WorkerID: "manager-one"}
	second := first
	second.WorkerID = "manager-two"
	if hostWakeKey(first, "Desktop") != hostWakeKey(first, "desktop") ||
		hostWakeKey(first, "Desktop") == hostWakeKey(second, "Desktop") ||
		hostWakeKey(first, "Desktop") == hostWakeKey(first, "Laptop") {
		t.Fatal("unexpected cursor namespace")
	}
}

type hostWakeScriptService struct {
	hostWakeTestService
	pages  []client.HostWakeAttentionPage
	cursor []string
	done   func()
}

func (s *hostWakeScriptService) HostWakeAttention(context.Context, string, string, int) (client.HostWakeAttentionPage, error) {
	return client.HostWakeAttentionPage{NextCursor: "c1"}, nil
}

func (s *hostWakeScriptService) WaitForHostWake(ctx context.Context, _ string, cursor string, _ int, _ int) (client.HostWakeAttentionPage, error) {
	s.cursor = append(s.cursor, cursor)
	if len(s.pages) == 0 {
		s.done()
		return client.HostWakeAttentionPage{}, ctx.Err()
	}
	page := s.pages[0]
	s.pages = s.pages[1:]
	return page, nil
}

// A restart while a host wake is still settling must replay its event: the
// saved cursor stays before it until the wake is handed off.
func TestHostWakeCursorHeldWhileWakeSettles(t *testing.T) {
	old := cursors
	cursors = openCursorStore(t.TempDir() + "/cursors.json")
	defer func() { cursors = old }()
	ctx, cancel := context.WithCancel(t.Context())
	service := &hostWakeScriptService{
		pages: []client.HostWakeAttentionPage{
			{Items: []client.HostWakeAttentionItem{{WorkerID: "scout", ClaimGeneration: 1, EventType: "message.sent"}}, NextCursor: "c2"},
			{NextCursor: "c3"},
		},
		done: cancel,
	}
	config := &Config{Host: "host", SettleSeconds: 3600, MinIntervalSeconds: 120}
	identity := profile.Context{InstanceID: "i", ProjectID: "p", WorkerID: "manager"}
	if err := followHostWake(ctx, config, identity, service); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if got := cursors.get(hostWakeKey(identity, "host")); got != "c1" {
		t.Fatalf("saved cursor = %q, want c1 (before the settling wake)", got)
	}
	if len(service.cursor) != 3 || service.cursor[1] != "c2" || service.cursor[2] != "c3" {
		t.Fatalf("stream reads = %v", service.cursor)
	}
}
