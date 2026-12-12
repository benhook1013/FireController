package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/benhook1013/FireController/internal/client"
	"github.com/benhook1013/FireController/internal/workerspawn"
)

type workerLaunchFixture struct {
	launch   workerspawn.Launch
	claims   []string
	finishes []string
	result   workerspawn.Finish
}

func (*workerLaunchFixture) NextWorkerLaunch(context.Context, string) (string, error) {
	panic("unexpected read")
}

func (f *workerLaunchFixture) ClaimWorkerLaunch(_ context.Context, _, _, key string) (workerspawn.Claim, error) {
	f.claims = append(f.claims, key)
	if len(f.claims) == 1 {
		return workerspawn.Claim{}, &client.Error{Code: "connection_failed", OutcomeUnknown: true}
	}
	return workerspawn.Claim{Launch: &f.launch}, nil
}

func (f *workerLaunchFixture) FinishWorkerLaunch(_ context.Context, _, key string, result workerspawn.Finish) error {
	f.finishes = append(f.finishes, key)
	f.result = result
	if len(f.finishes) == 1 {
		return &client.Error{Code: "connection_failed", OutcomeUnknown: true}
	}
	return nil
}

func TestWorkerLaunchHostDelivery(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	escape := filepath.Join(root, "outside")
	if err := os.Symlink(outside, escape); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, kind, mode, cwd, id, reason string
		err                               error
	}{
		{name: "codex", kind: "codex", cwd: root, id: "chat"},
		{name: "claude", kind: "claude", mode: "acceptEdits", cwd: root, id: "session"},
		{name: "uncertain", kind: "codex", cwd: root, id: "partial-thread", reason: "launch_unconfirmed", err: errors.New("turn response lost")},
		{name: "symlink outside the project", kind: "claude", mode: "plan", cwd: escape, reason: "directory_unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &workerLaunchFixture{launch: workerspawn.Launch{
				Host: "workstation", Kind: tc.kind, PermissionMode: tc.mode, Cwd: tc.cwd, Model: "fixture-model",
				Effort: "high", Name: "Worker", Message: "First message",
			}}
			starts := 0
			err := deliverWorkerLaunch(t.Context(), f, "workstation", "launch", []string{root}, func(_ context.Context, req launchRequest) (string, error) {
				starts++
				if req.Kind != tc.kind || req.Permission != tc.mode || req.Cwd != root || req.Model != f.launch.Model ||
					req.Effort != f.launch.Effort || req.Name != f.launch.Name || req.Message != f.launch.Message {
					t.Fatal(req)
				}
				return tc.id, tc.err
			})
			if err != nil || len(f.claims) != 2 || f.claims[0] != f.claims[1] || len(f.finishes) != 2 || f.finishes[0] != f.finishes[1] ||
				f.result.Claim != f.claims[0] || f.result.ChatID != tc.id || f.result.Reason != tc.reason || !f.result.Valid() {
				t.Fatalf("result %+v, err %v", f.result, err)
			}
			if (tc.cwd == escape && starts != 0) || (tc.cwd != escape && starts != 1) {
				t.Fatalf("unexpected number of launcher calls: %d", starts)
			}
		})
	}
}
