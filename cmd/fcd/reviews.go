package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"log/slog"
	"path/filepath"
	"slices"
	"time"

	"github.com/FireController-FireDevOps/FireController/internal/core"
	"github.com/FireController-FireDevOps/FireController/internal/reviewexec"
	"github.com/FireController-FireDevOps/FireController/internal/reviewprocess"
	"github.com/FireController-FireDevOps/FireController/internal/reviewprovider"
	"github.com/FireController-FireDevOps/FireController/internal/reviewruntime"
	"github.com/FireController-FireDevOps/FireController/internal/reviewworkspace"
)

// Operator configuration is composed once, before accepting requests. Ordinary
// installations have no provider drivers or review-workspace directories.
func buildReviewExecution(store *core.Store, dataDir string, catalog reviewruntime.Catalog, options ...reviewexec.EngineOption) (*reviewexec.Engine, map[string]reviewexec.Driver, conditionalCaches, error) {
	groups := make(map[string]string, len(catalog.Capabilities))
	capabilities := make([]reviewexec.Capability, 0, len(catalog.Capabilities))
	var selectable []string
	for _, capability := range catalog.Capabilities {
		if capability.ManagerSelectable {
			selectable = append(selectable, capability.ID)
		}
		digest := sha256.Sum256([]byte("firecontroller-source-read-v1\x00" + capability.GitHubCredential()))
		groups[capability.ID] = hex.EncodeToString(digest[:])
		binding := reviewexec.Capability{ID: capability.ID, Provider: "coderabbit", Account: capability.Account, Channels: capability.Channels, Fingerprint: capability.Fingerprint}
		for _, account := range capability.CLIAccounts {
			binding.CLIAccounts = append(binding.CLIAccounts, reviewexec.CLIAccount{Account: account.Account, Fingerprint: account.Fingerprint, PublicRepositoryID: account.PublicRepositoryID})
		}
		capabilities = append(capabilities, binding)
	}
	var hostedCaptures *reviewruntime.HostedCaptureStore
	for _, capability := range catalog.Capabilities {
		if slices.Contains(capability.Channels, "hosted") {
			var err error
			hostedCaptures, err = reviewruntime.NewHostedCaptureStore(filepath.Join(dataDir, "hosted-review-captures"))
			if err != nil {
				return nil, nil, nil, err
			}
			options = append(options, reviewexec.WithHostedRetainedDecoder(reviewruntime.HostedRetainedDecoder(hostedCaptures)))
			options = append(options, reviewexec.WithHostedUnreadReader(reviewruntime.HostedUnreadReader(hostedCaptures)))
			break
		}
	}
	options = append(options, reviewexec.WithNativeProjection(), reviewexec.WithSourceReadGroups(groups), reviewexec.WithManagerSelectableCapabilities(selectable))
	recoveryStore, err := reviewruntime.NewCLIExhaustionStore(filepath.Join(dataDir, "cli-exhaustion-captures"))
	if err != nil {
		return nil, nil, nil, err
	}
	options = append(options, reviewexec.WithCLIExhaustionRecovery(recoveryStore))
	// Successor PID 1 is not proof about the predecessor's CLI processes.
	// Retained runner evidence, not the replacement topology, can free capacity.
	engine, err := reviewexec.New(store, capabilities, options...)
	if err != nil {
		return nil, nil, nil, err
	}
	drivers := make(map[string]reviewexec.Driver, len(capabilities))
	if len(capabilities) == 0 {
		return engine, drivers, nil, nil
	}
	root, err := filepath.Abs(dataDir)
	if err != nil {
		return nil, nil, nil, core.Fail("configuration_invalid", "The private review data directory is unavailable.", 500)
	}
	quotas := make(map[string]*reviewprovider.GitHubQuota)
	var caches conditionalCaches
	var captures *reviewruntime.CaptureStore
	for _, capability := range catalog.Capabilities {
		manager, err := reviewworkspace.New(filepath.Join(root, "review-workspaces", capability.ID), capability.GitExecutable)
		if err != nil {
			return nil, nil, nil, err
		}
		provider, err := reviewprovider.NewGitHub(capability.GitHubCredential())
		if err != nil {
			return nil, nil, nil, err
		}
		group := groups[capability.ID]
		if _, ok := quotas[group]; !ok {
			quotas[group] = reviewprovider.NewGitHubQuota()
		}
		provider.SetQuotaTelemetry(quotas[group])
		caches = append(caches, provider)
		if restored := provider.LoadConditional(filepath.Join(root, "github-conditional-cache", capability.ID+".gob")); restored > 0 {
			slog.Info("GitHub conditional cache restored", "capability", capability.ID, "entries", restored)
		}
		provider.SetReadGate(func(ctx context.Context) error { return engine.SourceReadGate(ctx, group) })
		engine.SetRestacker(capability.ID, reviewruntime.NewRestacker(provider, manager, capability.GitHubCredential()))
		engine.SetRestackPermission(capability.ID, reviewruntime.NewRestackPermission(store, provider, capability.ID))
		var cli *reviewruntime.CLIDriver
		var cliAccounts map[string]*reviewruntime.CLIDriver
		var hosted *reviewruntime.HostedDriver
		if slices.Contains(capability.Channels, "cli") {
			if captures == nil {
				captures, err = reviewruntime.NewCaptureStore(filepath.Join(root, "review-captures"))
				if err != nil {
					return nil, nil, nil, err
				}
			}
			if len(capability.CLIAccounts) == 0 {
				cli, err = buildCLIDriver(store, engine, capability, manager, captures, provider, filepath.Join(root, "review-cli-homes", capability.ID))
				if err != nil {
					return nil, nil, nil, err
				}
			} else {
				cliAccounts = make(map[string]*reviewruntime.CLIDriver, len(capability.CLIAccounts))
				for _, account := range capability.CLIAccounts {
					driver, err := buildCLIDriver(store, engine, account, manager, captures, provider, filepath.Join(root, "review-cli-account-homes", capability.ID, account.Account))
					if err != nil {
						return nil, nil, nil, err
					}
					cliAccounts[account.Account] = driver
				}
				// All accounts share the same source reader and retained
				// workspace, so recovery and maintenance need one worker.
				cli = cliAccounts[capability.CLIAccounts[0].Account]
			}
		}
		if slices.Contains(capability.Channels, "hosted") {
			if hostedCaptures == nil {
				hostedCaptures, err = reviewruntime.NewHostedCaptureStore(filepath.Join(root, "hosted-review-captures"))
				if err != nil {
					return nil, nil, nil, err
				}
			}
			hosted, err = reviewruntime.NewHostedDriver(store, engine, capability, manager, hostedCaptures, provider)
			if err != nil {
				return nil, nil, nil, err
			}
		}
		switch {
		case cli != nil && hosted != nil:
			drivers[capability.ID] = &reviewChannelDriver{cli: cli, hosted: hosted, cliAccounts: cliAccounts}
		case cli != nil && len(cliAccounts) > 0:
			// The CLI-only wrapper exposes only its actual recovery workers.
			drivers[capability.ID] = cliOnlyReviewDriver{&reviewChannelDriver{cli: cli, cliAccounts: cliAccounts}}
		case cli != nil:
			drivers[capability.ID] = cli
		case hosted != nil:
			drivers[capability.ID] = hosted
		default:
			return nil, nil, nil, core.Fail("configuration_invalid", "The private review capability has no supported channel.", 500)
		}
	}
	return engine, drivers, caches, nil
}

func buildCLIDriver(store *core.Store, engine *reviewexec.Engine, capability reviewruntime.OperatorCapability, manager *reviewworkspace.Manager, captures *reviewruntime.CaptureStore, provider *reviewprovider.GitHub, homes string) (*reviewruntime.CLIDriver, error) {
	var processOptions []reviewprocess.Option
	if capability.CLIAllowanceTimeoutSeconds != 0 {
		processOptions = append(processOptions, reviewprocess.WithUsageTimeout(time.Duration(capability.CLIAllowanceTimeoutSeconds)*time.Second))
	}
	if capability.AuthenticationEnvironment["HOME"] != "" {
		processOptions = append(processOptions, reviewprocess.WithIsolatedHomes(homes))
	}
	runner, err := reviewprocess.New(manager, capability.CLIExecutable, capability.AuthenticationEnvironment, processOptions...)
	if err != nil {
		return nil, err
	}
	return reviewruntime.NewCLIDriver(store, engine, capability, manager, captures, provider, runner)
}

// Both channels share the original capability/account binding while retaining
// independent drivers and reservations. No channel falls back to another.
type cliReviewDriver interface {
	reviewexec.Driver
	sourceReaderProvider
	cliRecoveryStarter
	workspaceCleanupStarter
}

type cliOnlyReviewDriver struct{ cliReviewDriver }

type reviewChannelDriver struct {
	cli         *reviewruntime.CLIDriver
	hosted      *reviewruntime.HostedDriver
	cliAccounts map[string]*reviewruntime.CLIDriver
}

// The capability has one configured provider even when both review channels
// are enabled. Source reads do not fall back between adapters.
func (d *reviewChannelDriver) SourceReader() reviewexec.TargetReader {
	if d == nil {
		return nil
	}
	if d.cli != nil {
		return d.cli.SourceReader()
	}
	return d.hosted.SourceReader()
}

func (d *reviewChannelDriver) selectChannel(channel, account string) reviewexec.Driver {
	switch channel {
	case "cli":
		if d.cliAccounts != nil {
			if driver := d.cliAccounts[account]; driver != nil {
				return driver
			}
			return nil
		}
		if d.cli != nil {
			return d.cli
		}
	case "hosted":
		if d.hosted != nil {
			return d.hosted
		}
	}
	return nil
}

func (d *reviewChannelDriver) Prepare(ctx context.Context, operation reviewexec.Operation, configuration reviewexec.Configuration, attempt reviewexec.Attempt) (reviewexec.Preparation, error) {
	driver := d.selectChannel(operation.Channel, attempt.Account)
	if driver == nil {
		return reviewexec.Preparation{}, core.Fail("review_held", "The selected review channel is unavailable.", 409)
	}
	return driver.Prepare(ctx, operation, configuration, attempt)
}

func (d *reviewChannelDriver) Dispatch(ctx context.Context, operation reviewexec.Operation, attempt reviewexec.Attempt, record func(context.Context, string) error) (reviewexec.Result, error) {
	driver := d.selectChannel(operation.Channel, attempt.Account)
	if driver == nil {
		return reviewexec.Result{State: "failed", Reason: "execution_binding_changed"}, nil
	}
	return driver.Dispatch(ctx, operation, attempt, record)
}

func (d *reviewChannelDriver) StartRecovery(ctx context.Context) (<-chan error, error) {
	return d.hosted.StartRecovery(ctx)
}

func (d *reviewChannelDriver) StartCLIRecovery(ctx context.Context) (<-chan error, error) {
	return d.cli.StartCLIRecovery(ctx)
}

func (d *reviewChannelDriver) StartWorkspaceCleanup(ctx context.Context) (<-chan error, error) {
	if d.cli != nil {
		return d.cli.StartWorkspaceCleanup(ctx)
	}
	return d.hosted.StartWorkspaceCleanup(ctx)
}

// GitHub ETag caches survive restarts so a deploy revalidates with uncharged
// 304s instead of refilling every entry against the hourly quota.
type conditionalCaches []*reviewprovider.GitHub

const conditionalSaveInterval = 15 * time.Minute

func (c conditionalCaches) save() {
	for _, provider := range c {
		if err := provider.SaveConditional(); err != nil {
			slog.Warn("GitHub conditional cache snapshot not saved", "error", err)
		}
	}
}

// run saves periodically, so a crash loses at most one interval of entries,
// and once more when ctx ends.
func (c conditionalCaches) run(ctx context.Context) {
	if len(c) == 0 {
		return
	}
	ticker := time.NewTicker(conditionalSaveInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			c.save()
			return
		case <-ticker.C:
			c.save()
		}
	}
}
