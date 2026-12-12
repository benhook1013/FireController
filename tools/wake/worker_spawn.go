package main

import (
	"context"
	"crypto/rand"
	"errors"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/FireController-FireDevOps/FireController/internal/client"
	"github.com/FireController-FireDevOps/FireController/internal/workerspawn"
)

type workerLaunchService interface {
	NextWorkerLaunch(context.Context, string) (string, error)
	ClaimWorkerLaunch(context.Context, string, string, string) (workerspawn.Claim, error)
	FinishWorkerLaunch(context.Context, string, string, workerspawn.Finish) error
}

func followWorkerLaunches(ctx context.Context, host string, roots []string, service workerLaunchService) {
	missingRoute := false
	for ctx.Err() == nil {
		id, err := service.NextWorkerLaunch(ctx, host)
		if ctx.Err() != nil {
			return
		}
		var failure *client.Error
		if errors.As(err, &failure) && failure.Status == http.StatusNotFound && failure.Code == "unsupported_operation" {
			if !missingRoute {
				log.Print("WARNING: FireController worker launch route unavailable; retrying every 5 minutes")
				missingRoute = true
			}
			if !hostWakeWait(ctx, 5*time.Minute) {
				return
			}
			continue
		}
		if err == nil {
			missingRoute = false
			if id != "" {
				err = deliverWorkerLaunch(ctx, service, host, id, roots, startWorkerChat)
			}
		}
		if err != nil && ctx.Err() == nil {
			log.Printf("worker launch %s: %s", id, describe(err))
			if !hostWakeWait(ctx, 5*time.Second) {
				return
			}
		}
	}
}

func deliverWorkerLaunch(ctx context.Context, service workerLaunchService, host, id string, roots []string, start func(context.Context, launchRequest) (string, error)) error {
	key := rand.Text()
	claim, err := service.ClaimWorkerLaunch(ctx, id, host, key)
	if outcomeUnknown(err) && ctx.Err() == nil {
		claim, err = service.ClaimWorkerLaunch(ctx, id, host, key)
	}
	if err != nil || claim.Launch == nil {
		return err
	}
	launch := claim.Launch
	result := workerspawn.Finish{Host: host, Claim: key}
	cwd, permitted := launchDirectory(launch.Cwd, roots)
	if !permitted {
		result.Reason = "directory_unavailable"
	} else {
		runCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
		chat, err := start(runCtx, launchRequest{
			Kind: launch.Kind, Permission: launch.PermissionMode, Cwd: cwd,
			Model: launch.Model, Effort: launch.Effort, Name: launch.Name, Message: launch.Message,
		})
		cancel()
		if workerspawn.Token(chat, 128) {
			result.ChatID = chat
		}
		if err != nil || result.ChatID == "" {
			result.Reason = "launch_unconfirmed"
			// Launcher output can contain private prompt text.
			log.Printf("worker launch %s: %s could not confirm its first turn", id, launch.Kind)
		}
	}
	// The helper may be stopping after the external operation was attempted.
	// Give it a finite opportunity to record that outcome.
	recordCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 12*time.Second)
	defer cancel()
	finishKey := rand.Text()
	err = service.FinishWorkerLaunch(recordCtx, id, finishKey, result)
	if outcomeUnknown(err) && recordCtx.Err() == nil {
		err = service.FinishWorkerLaunch(recordCtx, id, finishKey, result)
	}
	return err
}

func outcomeUnknown(err error) bool {
	var failure *client.Error
	return errors.As(err, &failure) && failure.OutcomeUnknown
}

func launchDirectory(cwd string, roots []string) (string, bool) {
	resolved, err := filepath.EvalSymlinks(cwd)
	if err != nil {
		return "", false
	}
	info, err := os.Stat(resolved)
	if err != nil || !info.IsDir() {
		return "", false
	}
	for _, root := range roots {
		if relative, err := filepath.Rel(root, resolved); err == nil && filepath.IsLocal(relative) {
			return resolved, true
		}
	}
	return "", false
}

func (c *Config) validateSpawnRoots() error {
	if len(c.SpawnRoots) != 0 && len(c.HostWakeProfiles) == 0 {
		return errors.New("spawn_roots requires a host_wake_profiles manager login")
	}
	for scope, roots := range c.SpawnRoots {
		instance, project, found := strings.Cut(scope, "/")
		if !found || !strings.HasPrefix(instance, "instance_") || !strings.HasPrefix(project, "project_") ||
			!workerspawn.Token(instance, 128) || !workerspawn.Token(project, 128) || len(roots) == 0 {
			return errors.New("spawn_roots requires instance_id/project_id keys and at least one directory per project")
		}
		for i, root := range roots {
			resolved, ok := launchDirectory(root, []string{root})
			if !filepath.IsAbs(root) || filepath.Clean(root) != root || root == string(filepath.Separator) || !ok {
				return errors.New("spawn_roots directories must exist as absolute canonical paths below the filesystem root")
			}
			roots[i] = resolved
		}
	}
	return nil
}
