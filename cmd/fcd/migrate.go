package main

import (
	"context"
	"encoding/json"
	"flag"
	"io"
	"strings"
	"time"

	"github.com/FireController-FireDevOps/FireController/internal/backup"
	"github.com/FireController-FireDevOps/FireController/internal/coordimport"
	"github.com/FireController-FireDevOps/FireController/internal/core"
	"github.com/FireController-FireDevOps/FireController/internal/historycollect"
	"github.com/FireController-FireDevOps/FireController/internal/inbox"
	"github.com/FireController-FireDevOps/FireController/internal/instancehealth"
	"github.com/FireController-FireDevOps/FireController/internal/jobs"
	"github.com/FireController-FireDevOps/FireController/internal/opvars"
	"github.com/FireController-FireDevOps/FireController/internal/presentation"
	"github.com/FireController-FireDevOps/FireController/internal/projectmap"
	"github.com/FireController-FireDevOps/FireController/internal/publicsite"
	"github.com/FireController-FireDevOps/FireController/internal/reviewexec"
	"github.com/FireController-FireDevOps/FireController/internal/reviews"
	"github.com/FireController-FireDevOps/FireController/internal/tracking"
)

// ensureDaemonSchemas applies every storage migration the daemon needs, in
// startup order. The daemon and `fcd migrate` share it so a deploy can rehearse
// exactly the migrations the new binary will run.
func ensureDaemonSchemas(ctx context.Context, store *core.Store) error {
	steps := []func(context.Context, *core.Store) error{
		jobs.EnsureSchema, projectmap.EnsureSchema, tracking.EnsureSchema, presentation.EnsureSchema,
		opvars.EnsureSchema, inbox.EnsureSchema, coordimport.EnsureSchema, reviews.EnsureSchema,
		publicsite.EnsureSchema, reviewexec.EnsureSchema, reviewexec.EnsureEvidenceSchema,
		reviewexec.EnsureAdjudicationSchema, reviewexec.EnsurePolicySchema,
		reviews.MigrateQueueMembership, reviews.EnsureActiveQueueProjectionSchema,
		reviewexec.SeedNotificationFollowers, reviewexec.BackfillInboxAttention, inbox.RetireTerminalPullNotices, backup.EnsureManagedSchema, historycollect.EnsureSchema, instancehealth.EnsureSchema,
		func(ctx context.Context, store *core.Store) error { return store.EnsureOAuthSchema(ctx) },
		func(ctx context.Context, store *core.Store) error { return store.EnsureConnectorEventsSchema(ctx) },
	}
	for _, step := range steps {
		if err := step(ctx, store); err != nil {
			return err
		}
	}
	return store.EnsureIncrementalVacuum(ctx)
}

// runMigrateCommand migrates a data directory and exits without starting any
// worker, listener or provider client. Deploys run it on a copy of the
// pre-deploy snapshot before replacing the daemon.
func runMigrateCommand(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("fcd migrate", flag.ContinueOnError)
	flags.SetOutput(stderr)
	dataDir := flags.String("data-dir", "", "private data directory to migrate (required)")
	timeout := flags.Duration("timeout", 10*time.Minute, "maximum migration time")
	domainTimeout := flags.Duration("domain-timeout", 0, "per-domain schema deadline, as at daemon startup; defaults to --timeout")
	validateSource := flags.Bool("validate-source", false, "after migrating, run the daemon's startup backup-source validation, as a managed-backup daemon does")
	if flags.Parse(args) != nil || flags.NArg() != 0 || strings.TrimSpace(*dataDir) == "" || *timeout <= 0 || *domainTimeout < 0 {
		diagnostic(stderr, "configuration_invalid", "Use: fcd migrate --data-dir DIR [--timeout DURATION] [--domain-timeout DURATION].")
		return 2
	}
	if *domainTimeout == 0 {
		*domainTimeout = *timeout
	}
	ctx, cancel := context.WithTimeout(ctx, *timeout)
	defer cancel()
	store, err := openGuardedDaemonStore(ctx, *dataDir, core.WithSchemaMigrationTimeout(*domainTimeout))
	if err != nil {
		diagnosticError(stderr, err)
		return 3
	}
	closed := false
	defer func() {
		if !closed {
			store.Close()
		}
	}()
	if err = ensureDaemonSchemas(ctx, store); err != nil {
		diagnosticError(stderr, err)
		return 3
	}
	var check string
	if err = store.DB().QueryRowContext(ctx, `PRAGMA quick_check`).Scan(&check); err != nil || check != "ok" {
		diagnostic(stderr, "storage_unavailable", "The migrated database failed its integrity check.")
		return 3
	}
	result := map[string]string{"state": "migrated", "quick_check": check}
	if *validateSource {
		// A daemon with a backup destination refuses to start unless its data
		// directory passes this validation, so a deploy checks it on its copy.
		store.Close()
		closed = true
		if err = backup.ValidateSource(ctx, *dataDir); err != nil {
			diagnosticError(stderr, err)
			return 3
		}
		result["source_validation"] = "ok"
	}
	_ = json.NewEncoder(stdout).Encode(result)
	return 0
}
