package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/FireController-FireDevOps/FireController/internal/apiroutes"
	"github.com/FireController-FireDevOps/FireController/internal/backup"
	"github.com/FireController-FireDevOps/FireController/internal/backuphealth"
	"github.com/FireController-FireDevOps/FireController/internal/coordimport"
	"github.com/FireController-FireDevOps/FireController/internal/core"
	"github.com/FireController-FireDevOps/FireController/internal/githubhook"
	"github.com/FireController-FireDevOps/FireController/internal/historycollect"
	"github.com/FireController-FireDevOps/FireController/internal/inbox"
	"github.com/FireController-FireDevOps/FireController/internal/instancehealth"
	"github.com/FireController-FireDevOps/FireController/internal/jobs"
	"github.com/FireController-FireDevOps/FireController/internal/logring"
	"github.com/FireController-FireDevOps/FireController/internal/mcpadapter"
	"github.com/FireController-FireDevOps/FireController/internal/oauth"
	"github.com/FireController-FireDevOps/FireController/internal/opvars"
	"github.com/FireController-FireDevOps/FireController/internal/presentation"
	"github.com/FireController-FireDevOps/FireController/internal/projectmap"
	"github.com/FireController-FireDevOps/FireController/internal/publicsite"
	"github.com/FireController-FireDevOps/FireController/internal/retention"
	"github.com/FireController-FireDevOps/FireController/internal/reviewexec"
	"github.com/FireController-FireDevOps/FireController/internal/reviewruntime"
	"github.com/FireController-FireDevOps/FireController/internal/reviews"
	"github.com/FireController-FireDevOps/FireController/internal/server"
	"github.com/FireController-FireDevOps/FireController/internal/tracking"
	"github.com/FireController-FireDevOps/FireController/internal/webui"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	os.Exit(run(ctx, os.Args[1:], os.Stdout, os.Stderr))
}

var teeLogsOnce sync.Once

func run(ctx context.Context, args []string, stdout, stderr io.Writer) (exitCode int) {
	stderr = &daemonDiagnosticWriter{writer: stderr}
	if len(args) > 0 && (args[0] == "backup-installation-inspect" || args[0] == "backup-push-batch" || args[0] == "backup-push" || args[0] == "backup-fetch" || args[0] == "backup-offsite-status") {
		return runOffsiteCommand(ctx, args[0], args[1:], stdout, stderr)
	}
	if len(args) > 0 && args[0] == "migrate" {
		return runMigrateCommand(ctx, args[1:], stdout, stderr)
	}
	if len(args) > 0 && args[0] == "restore-resume-providers" {
		return runProviderResumptionCommand(ctx, args[1:], stdout, stderr)
	}
	if len(args) > 0 && (args[0] == "backup" || args[0] == "backup-inspect" || args[0] == "backup-status" || args[0] == "restore" || args[0] == "restore-activate") {
		return runBackupCommand(ctx, args[0], args[1:], stdout, stderr)
	}
	flags := flag.NewFlagSet("fcd", flag.ContinueOnError)
	flags.SetOutput(stderr)
	dataDir := flags.String("data-dir", "", "private local data directory (required)")
	listen := flags.String("listen", "127.0.0.1:8080", "loopback HTTP listen address")
	var remoteMCP mcpadapter.RemoteConfig
	flags.StringVar(&remoteMCP.Origin, "remote-mcp-origin", "", "canonical HTTPS origin; explicitly enables worker-bound Streamable HTTP at /mcp")
	flags.Func("remote-mcp-allowed-origin", "additional permitted HTTPS Origin header (repeatable)", func(origin string) error {
		remoteMCP.AllowedOrigins = append(remoteMCP.AllowedOrigins, origin)
		return nil
	})
	tokenFile := flags.String("github-token-file", "", "optional private GitHub credential file")
	githubWebhookSecretFile := flags.String("github-webhook-secret-file", "", "optional private GitHub webhook secret file; enables signed observation hints")
	mergeGateConfigPath := flags.String("merge-gate-config", "", "optional private GitHub App configuration for the review merge gate")
	historyEnabled := flags.Bool("history-collection", false, "enable explicitly requested GitHub history collection")
	cliParallel := flags.Int("review-cli-parallel", 2, "most CLI reviews one provider account may run at once (1-16); the observed allowance can lower it")
	queueSortingWrites := flags.Bool("queue-sorting-writes", false, "allow project sorting writes only after compatible backup and rollback readers are qualified")
	cadenceShadow := flags.Bool("lifecycle-cadence-shadow", false, "enable bounded aggregate lifecycle diagnostics; does not change observation cadence")
	batchMetadata := flags.Bool("lifecycle-metadata-batching", false, "pair naturally due source metadata reads; preserves polling cadence and CI authority")
	batchCIWitnesses := flags.Bool("lifecycle-ci-batching", false, "batch same-phase CI witnesses for existing periodic cohorts; preserves polling cadence")
	qualifyMetadataPair := flags.Bool("lifecycle-metadata-qualification", false, "one bounded natural-cohort metadata compatibility diagnostic per account; does not enable metadata batching")
	qualifyCIBatching := flags.Bool("lifecycle-ci-batching-qualification", false, "one bounded natural-cohort compatibility diagnostic per account; does not enable batching")
	reviewCatalog := flags.String("review-catalog", "", "optional private native CLI capability catalog")
	backupDestination := flags.String("backup-destination", "", "explicit managed backup root")
	backupInterval := flags.Duration("backup-interval", 0, "managed backup interval, 1m through 720h")
	backupPhaseLease := flags.String("backup-phase-lease", "", "preprovisioned shared backup storage phase lease file")
	backupMaxBytes := flags.Int64("backup-max-bytes", 0, "retained managed backup byte budget; default 5 GiB")
	backupKeep := flags.Int("backup-keep", 0, "managed verified bundles to retain, 1 through 1000")
	var backupHealthFiles server.BackupHealthFiles
	flags.Var(&backupHealthFiles, "backup-offsite-health-file", "optional redacted offsite status file (repeatable, maximum eight)")
	restoreProofFile := flags.String("restore-proof-health-file", "", "optional redacted restore-proof result file written by the host restore-proof unit")
	healthPushFile := flags.String("health-push-url-file", "", "optional private file holding one https ntfy topic URL for critical instance health pushes")
	retentionInterval := flags.Duration("retention-interval", retention.DefaultInterval, "database history maintenance interval; 0 disables maintenance")
	retentionDryRun := flags.Bool("retention-dry-run", false, "report eligible database history without pruning or incremental reclamation")
	retentionReviewHistory := flags.Duration("retention-review-history", retention.DefaultHistory, "review history horizon (default 720h)")
	retentionJobHistory := flags.Duration("retention-job-history", retention.DefaultHistory, "job and note history horizon (default 720h)")
	retentionReceipts := flags.Duration("retention-receipts", retention.DefaultHistory, "idempotency receipt horizon (default 720h)")
	retentionDiagnostics := flags.Duration("retention-diagnostics", retention.DefaultDiagnostics, "review diagnostic history horizon (default 336h)")
	retentionReviewInternals := flags.Duration("retention-review-internals", retention.DefaultReviewInternals, "how long raw review internals of a closed PR are kept after it closed and the review finished (default 2160h)")
	backupTimeout := flags.Duration("backup-timeout", 0, "managed attempt deadline, default 5m and maximum 24h")
	schemaMigrationTimeout := flags.String("schema-migration-timeout", core.DefaultSchemaMigrationTimeout.String(), "startup deadline per domain schema including backfill, positive and at most 24h (does not change live write deadlines)")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	// Keep recent log and diagnostic lines in memory so a controller_fault
	// report can quote the ones that match it (instance health triage).
	teeLogsOnce.Do(func() { log.SetOutput(io.MultiWriter(log.Writer(), logring.Default)) })
	stderr = io.MultiWriter(stderr, logring.Default)
	if flags.NArg() != 0 || *dataDir == "" || !loopback(*listen) {
		diagnostic(stderr, "configuration_invalid", "Provide --data-dir and a loopback --listen address.")
		return 2
	}
	if err := remoteMCP.Validate(); err != nil {
		diagnostic(stderr, "configuration_invalid", err.Error())
		return 2
	}
	if *cliParallel < 1 || *cliParallel > 16 {
		diagnostic(stderr, "configuration_invalid", "Use a --review-cli-parallel value from 1 through 16.")
		return 2
	}
	retentionConfig := retention.Config{Interval: *retentionInterval, DryRun: *retentionDryRun, ReviewHistory: *retentionReviewHistory, JobHistory: *retentionJobHistory, Receipts: *retentionReceipts, Diagnostics: *retentionDiagnostics, ReviewInternals: *retentionReviewInternals, PhaseLease: *backupPhaseLease}
	if err := retentionConfig.Validate(); err != nil {
		diagnosticError(stderr, err)
		return 2
	}
	migrationTimeout, parseErr := time.ParseDuration(*schemaMigrationTimeout)
	if parseErr != nil {
		diagnostic(stderr, "configuration_invalid", "Use a positive --schema-migration-timeout of at most 24h.")
		return 2
	}
	if err := core.ValidateSchemaMigrationTimeout(migrationTimeout); err != nil {
		diagnosticError(stderr, err)
		return 2
	}
	storeOption := core.WithSchemaMigrationTimeout(migrationTimeout)
	providedBackupFlags := map[string]bool{}
	flags.Visit(func(f *flag.Flag) { providedBackupFlags[f.Name] = true })
	hasSchedule := providedBackupFlags["backup-destination"] || providedBackupFlags["backup-interval"] || providedBackupFlags["backup-keep"]
	if providedBackupFlags["backup-phase-lease"] && (!hasSchedule || *backupPhaseLease == "") || hasSchedule && (!providedBackupFlags["backup-destination"] || !providedBackupFlags["backup-interval"] || !providedBackupFlags["backup-keep"] || *backupDestination == "" || *backupInterval <= 0 || *backupKeep <= 0) || providedBackupFlags["backup-timeout"] && (!hasSchedule || *backupTimeout <= 0) || providedBackupFlags["backup-max-bytes"] && (!hasSchedule || *backupMaxBytes <= 0) {
		diagnostic(stderr, "configuration_invalid", "Configure --backup-destination, --backup-interval and --backup-keep together; --backup-timeout and --backup-max-bytes require a schedule and positive values.")
		return 2
	}
	schedule, err := backup.ValidateScheduleConfig(*dataDir, backup.ScheduleConfig{PhaseLease: *backupPhaseLease, Destination: *backupDestination, Interval: *backupInterval, Keep: *backupKeep, Timeout: *backupTimeout, MaxBytes: *backupMaxBytes})
	if err != nil {
		diagnosticError(stderr, err)
		return 2
	}
	if err := backup.CheckDataDirectory(*dataDir); err != nil {
		diagnosticError(stderr, err)
		return 3
	}
	// Existing restores must be fenced before reading any operator credential.
	// New installations still validate optional credentials before creating state.
	var store *core.Store
	var boot *instancehealth.Boot
	orderlyShutdown := false
	openAndRecordBoot := func(stage instancehealth.BootStage) error {
		var openErr error
		store, openErr = openGuardedDaemonStore(ctx, *dataDir, storeOption)
		if openErr != nil {
			return openErr
		}
		boot, openErr = instancehealth.RecordBoot(ctx, store, time.Now(), stage)
		return openErr
	}
	// Registered before the worker joins below, so it runs after all of them.
	defer func() {
		if store == nil {
			return
		}
		defer store.Close()
		if orderlyShutdown && exitCode == 0 {
			if err := boot.CleanShutdown(ctx, time.Now()); err != nil {
				diagnosticError(stderr, err)
			}
		}
	}()
	_, existingErr := os.Lstat(filepath.Join(*dataDir, "firecontroller.sqlite"))
	if existingErr == nil {
		if err = openAndRecordBoot(instancehealth.BootConfiguration); err != nil {
			diagnosticError(stderr, err)
			return 3
		}
	} else if !errors.Is(existingErr, os.ErrNotExist) {
		diagnostic(stderr, "storage_unavailable", "The private database file is unavailable or unsafe.")
		return 3
	}
	var recovery backup.RecoveryStatus
	if store != nil {
		recovery, err = backup.ReadRecoveryStatus(ctx, store)
		if err != nil {
			diagnosticError(stderr, err)
			return 3
		}
	}
	var webhookSecret []byte
	var catalog reviewruntime.Catalog
	var resolver server.RepositoryResolver
	var historyProvider historycollect.Provider
	var historyFingerprint string
	var mergeGate mergeGateConfig
	if !recovery.ProvidersHeld {
		webhookSecret, err = loadGitHubWebhookSecret(*githubWebhookSecretFile)
		if err != nil {
			diagnosticError(stderr, err)
			return 3
		}
		catalog, err = reviewruntime.LoadCatalog(*reviewCatalog)
		if err != nil {
			diagnosticError(stderr, err)
			return 3
		}
		mergeGate, err = loadMergeGateConfig(*mergeGateConfigPath, *dataDir)
		if err != nil {
			diagnosticError(stderr, err)
			return 3
		}
		resolver, err = server.GitHubResolver(*tokenFile)
		if err != nil {
			diagnosticError(stderr, err)
			return 3
		}
		if *historyEnabled {
			historyProvider, historyFingerprint, err = server.GitHubHistoryReader(*tokenFile)
			if err != nil {
				diagnosticError(stderr, err)
				return 3
			}
		}
	}
	address := *listen
	if host, port, _ := net.SplitHostPort(address); host == "localhost" {
		address = net.JoinHostPort("127.0.0.1", port)
	}
	if store == nil {
		err = openAndRecordBoot(instancehealth.BootSchemas)
	} else {
		err = boot.SetStage(ctx, instancehealth.BootSchemas)
	}
	if err != nil {
		diagnosticError(stderr, err)
		return 3
	}
	if err = ensureDaemonSchemas(ctx, store); err != nil {
		diagnosticError(stderr, err)
		return 3
	}
	if err = boot.SetStage(ctx, instancehealth.BootBackups); err != nil {
		diagnosticError(stderr, err)
		return 3
	}
	backupManager, err := backup.NewManager(store, *dataDir, schedule)
	if err != nil {
		diagnosticError(stderr, err)
		return 3
	}
	if err = boot.SetStage(ctx, instancehealth.BootService); err != nil {
		diagnosticError(stderr, err)
		return 3
	}
	resultWaitLifetime, cancelOperationWaits := context.WithCancel(ctx)
	defer cancelOperationWaits()
	execution, drivers, caches, err := buildReviewExecution(store, *dataDir, catalog, reviewexec.WithResultWaitLifetime(resultWaitLifetime), reviewexec.WithQueueSortingWrites(*queueSortingWrites), reviewexec.WithCLIParallelLimit(*cliParallel))
	if err != nil {
		diagnosticError(stderr, err)
		return 3
	}
	// Registered before the review worker joins, so the final snapshot is
	// written after they settle and holds their last responses.
	cacheSaves, stopCacheSaves := context.WithCancel(context.Background())
	cacheSavesDone := make(chan struct{})
	go func() { defer close(cacheSavesDone); caches.run(cacheSaves) }()
	defer func() { stopCacheSaves(); <-cacheSavesDone }()
	collection, err := historycollect.New(store, historyProvider, historyFingerprint, historycollect.WithWaitLifetime(resultWaitLifetime))
	if err != nil {
		diagnosticError(stderr, err)
		return 3
	}
	var hook http.Handler
	if len(webhookSecret) > 0 {
		hook, err = githubhook.New(webhookSecret, execution.QueueGitHubHint)
		if err != nil {
			diagnostic(stderr, "configuration_invalid", "The GitHub webhook configuration is invalid.")
			return 3
		}
	}
	var pusher *instancehealth.Pusher
	if *healthPushFile != "" {
		if pusher, err = instancehealth.LoadPusher(*healthPushFile); err != nil {
			diagnostic(stderr, "configuration_invalid", "The --health-push-url-file must be an owner-private file holding one https URL.")
			return 2
		}
	}
	if *restoreProofFile != "" && backuphealth.ValidateFiles([]string{*restoreProofFile}) != nil {
		diagnostic(stderr, "configuration_invalid", "The --restore-proof-health-file must be a clean absolute path.")
		return 2
	}
	monitor := instancehealth.New(store, instancehealth.Config{DataDir: *dataDir, OffsiteFiles: backupHealthFiles, RestoreProofFile: *restoreProofFile, LocalBackup: backup.ReadHealthRecord, Pusher: pusher, BranchCI: branchCIReaders(execution, drivers), Report: func(err error) { diagnosticError(stderr, err) }})
	if err = boot.ReportPrevious(ctx); err != nil {
		diagnosticError(stderr, err)
		return 3
	}
	mux := newDaemonRoutes(ctx, store, execution, collection, hook, monitor, server.WithRepositoryResolver(resolver), server.WithBrowser(webui.Handler()), server.WithBackupHealthFiles(backupHealthFiles), server.WithBackupHealthReader(backup.ReadHealthRecord))
	var listenConfig net.ListenConfig
	listener, err := listenConfig.Listen(ctx, "tcp", address)
	if err != nil {
		diagnostic(stderr, "listen_failed", "The loopback listener could not be started.")
		return 3
	}
	if !validateLoopbackListener(listener) {
		diagnostic(stderr, "configuration_invalid", "The bound listener must use a loopback TCP address.")
		return 2
	}
	defer listener.Close()
	if remoteMCP.Origin != "" {
		handler, closeRemote, err := mcpadapter.NewRemoteHandler(ctx, store, remoteMCP, listener.Addr().String())
		if err != nil {
			diagnostic(stderr, "configuration_invalid", err.Error())
			return 2
		}
		defer closeRemote()
		mux.Handle("/mcp", handler)
		oauth.New(store, remoteMCP.Origin).Register(mux)
	}
	reviewCtx, cancelReviews := context.WithCancel(ctx)
	var reviewDone <-chan error
	if !recovery.ProvidersHeld {
		reviewDone, err = startReviewWorkers(reviewCtx, execution, drivers, stderr, reviewexec.LifecycleSyncOptions{StatePath: filepath.Join(*dataDir, "lifecycle-state", "schedule.gob"), WebhookHints: len(webhookSecret) > 0, CadenceShadow: *cadenceShadow, BatchMetadata: *batchMetadata, QualifyMetadataPair: *qualifyMetadataPair, BatchCIWitnesses: *batchCIWitnesses, QualifyCIBatching: *qualifyCIBatching})
	}
	defer func() {
		cancelReviews()
		if reviewDone == nil {
			return
		}
		select {
		case reviewErr := <-reviewDone:
			if reviewErr != nil {
				diagnosticError(stderr, reviewErr)
				exitCode = 3
			}
		case <-time.After(40 * time.Second):
			diagnostic(stderr, "shutdown_failed", "Native review workers did not settle within the shutdown budget; inspect retained evidence before restarting.")
			exitCode = 3
		}
	}()
	if err != nil {
		cancelReviews()
		diagnosticError(stderr, err)
		return 3
	}
	mergeGateDone := startMergeGate(reviewCtx, mergeGate, execution, drivers, stderr)
	defer func() {
		cancelReviews()
		if mergeGateDone != nil {
			select {
			case <-mergeGateDone:
			case <-time.After(12 * time.Second):
				diagnostic(stderr, "shutdown_failed", "The GitHub merge gate did not settle within the shutdown budget.")
				exitCode = 3
			}
		}
	}()
	var retentionDone <-chan struct{}
	if !recovery.ProvidersHeld {
		// Review capture files are removed with the database maintenance pass:
		// superseded Hosted polls after 72 hours, and every Hosted and CLI capture
		// of a finished review after 30 days. Findings and evidence rows stay.
		var hostedCaptures *reviewruntime.HostedCaptureStore
		capturesDir := filepath.Join(*dataDir, "hosted-review-captures")
		if info, statErr := os.Lstat(capturesDir); statErr == nil && info.IsDir() {
			if captures, captureErr := reviewruntime.NewHostedCaptureStore(capturesDir); captureErr == nil {
				hostedCaptures = captures
			}
		}
		retentionConfig.Captures = func(ctx context.Context, now time.Time) (int64, error) {
			hosted, err := reviewruntime.PruneHostedCaptures(ctx, store, hostedCaptures, now)
			if err != nil {
				return hosted, err
			}
			cli, err := reviewruntime.PruneCLICaptures(ctx, store, *dataDir, now)
			return hosted + cli, err
		}
		retentionConfig.Internals = func(ctx context.Context, cutoff time.Time, dryRun bool) (map[string]int64, error) {
			counts, err := reviewexec.PruneReviewInternals(ctx, store, cutoff, dryRun)
			if err != nil {
				return counts, err
			}
			messages, err := inbox.PruneAcknowledgedConversations(ctx, store, cutoff, dryRun)
			for table, n := range messages {
				counts[table] += n
			}
			return counts, err
		}
		retentionDone = retention.Run(reviewCtx, store, retentionConfig, func(report retention.Report) {
			_ = json.NewEncoder(stderr).Encode(struct {
				Event        string `json:"event"`
				FailurePhase string `json:"failure_phase,omitempty"`
				FailureClass string `json:"failure_class,omitempty"`
				retention.Report
			}{Event: "retention_pass", FailurePhase: report.HistoryFailurePhase, FailureClass: report.HistoryFailureClass, Report: report})
		}, func(err error) {
			diagnostic(stderr, "retention_unavailable", "Database retention could not acquire the configured backup phase lease.")
		})
	}
	defer func() {
		cancelReviews()
		if retentionDone != nil {
			select {
			case <-retentionDone:
			case <-time.After(12 * time.Second):
				diagnostic(stderr, "shutdown_failed", "Database retention did not settle within the shutdown budget.")
				exitCode = 3
			}
		}
	}()
	backupDone := startBackupWorker(reviewCtx, backupManager, schedule.Destination != "", func(err error) { diagnosticError(stderr, err) })
	defer func() {
		cancelReviews()
		if err := waitBackupWorker(backupDone, 12*time.Second); err != nil {
			diagnosticError(stderr, err)
			exitCode = 3
		}
	}()
	healthDone := monitor.Run(reviewCtx)
	defer func() {
		cancelReviews()
		select {
		case <-healthDone:
		case <-time.After(12 * time.Second):
			diagnostic(stderr, "shutdown_failed", "The instance health monitor did not settle within the shutdown budget.")
			exitCode = 3
		}
	}()
	var collectionDone <-chan error
	if historyProvider != nil {
		collectionDone, err = collection.Run(reviewCtx)
		if err != nil {
			diagnosticError(stderr, err)
			return 3
		}
	}
	defer func() {
		cancelReviews()
		if collectionDone == nil {
			return
		}
		select {
		case err := <-collectionDone:
			if err != nil {
				diagnosticError(stderr, err)
				exitCode = 3
			}
		case <-time.After(12 * time.Second):
			diagnostic(stderr, "shutdown_failed", "History collection did not settle within the shutdown budget.")
			exitCode = 3
		}
	}()
	// Ensure result collectors detach before the worker and HTTP shutdown waits
	// on every exit path, while ordinary in-flight mutations keep draining.
	defer cancelOperationWaits()
	if err = boot.SetStage(ctx, instancehealth.BootServing); err != nil {
		diagnosticError(stderr, err)
		return 3
	}
	srv := newHTTPServer(ctx, core.CompressJSON(mux))
	_ = json.NewEncoder(stdout).Encode(map[string]string{"event": "listening", "address": listener.Addr().String(), "instance_id": store.InstanceID()})
	done := make(chan error, 1)
	startLoopbackProfiler()
	go func() { done <- srv.Serve(listener) }()
	select {
	case err := <-done:
		if !errors.Is(err, http.ErrServerClosed) {
			diagnostic(stderr, "serve_failed", "The HTTP service stopped unexpectedly.")
			return 3
		}
	case <-ctx.Done():
		cancelOperationWaits()
		if err = shutdownHTTPServer(srv, 5*time.Second); err != nil {
			diagnostic(stderr, "shutdown_failed", "The HTTP service required forced shutdown.")
			return 3
		}
		<-done
	case backupErr := <-backupDone:
		cancelOperationWaits()
		cancelReviews()
		shutdownErr := shutdownHTTPServer(srv, 5*time.Second)
		<-done
		if backupErr != nil {
			diagnosticError(stderr, backupErr)
			return 3
		}
		if shutdownErr != nil || ctx.Err() == nil {
			diagnostic(stderr, "backup_worker_stopped", "The managed backup worker stopped unexpectedly.")
			return 3
		}
	case reviewErr := <-reviewDone:
		cancelOperationWaits()
		cancelReviews()
		shutdownErr := shutdownHTTPServer(srv, 5*time.Second)
		<-done
		if reviewErr != nil {
			diagnosticError(stderr, reviewErr)
			return 3
		}
		if shutdownErr != nil || ctx.Err() == nil {
			diagnostic(stderr, "review_execution_stopped", "The native review supervisor stopped unexpectedly.")
			return 3
		}
	case collectionErr := <-collectionDone:
		cancelOperationWaits()
		cancelReviews()
		shutdownErr := shutdownHTTPServer(srv, 5*time.Second)
		<-done
		if collectionErr != nil {
			diagnosticError(stderr, collectionErr)
			return 3
		}
		if shutdownErr != nil || ctx.Err() == nil {
			diagnostic(stderr, "history_collection_stopped", "The history collection worker stopped unexpectedly.")
			return 3
		}
	}
	orderlyShutdown = true
	return 0
}

// newDaemonRoutes is the shared production composition, also exercised without
// listeners, background workers, provider credentials or provider calls in tests.
func newDaemonRoutes(ctx context.Context, store *core.Store, execution *reviewexec.Engine, collection *historycollect.Engine, hook http.Handler, monitor *instancehealth.Monitor, options ...server.Option) *apiroutes.Recorder {
	mux := apiroutes.New()
	server.Register(mux, store, options...)
	apiroutes.RegisterIndex(mux, store)
	jobs.Register(mux, store, jobs.WithPublicProjection(func(ctx context.Context, tx *sql.Tx, project, job string) error {
		return publicsite.RefreshForJob(ctx, tx, project, job, reviews.PublicSiteReviewFacts)
	}))
	projectmap.Register(mux, store)
	tracking.Register(mux, store)
	presentation.Register(mux, store)
	opvars.Register(mux, store)
	inbox.Register(mux, store)
	coordimport.Register(mux, store)
	instancehealth.Register(mux, store, monitor)
	reviews.Register(mux, store, execution.ObservationHealth)
	for _, path := range []string{"/about", "/privacy", "/backup-info.css"} {
		mux.Handle(path, webui.BackupInfoHandler())
	}
	publicsite.New(store, reviews.PublicSiteReviewFacts).Register(mux, ctx)
	execution.Register(mux)
	if hook != nil {
		apiroutes.Private(mux).Handle("POST /api/v1/hooks/github", hook)
	}
	collection.Register(mux)
	server.RegisterMessageStream(mux, store, ctx)
	server.RegisterProjectStream(mux, store, ctx)
	return mux
}

func validateLoopbackListener(listener net.Listener) bool {
	address, ok := listener.Addr().(*net.TCPAddr)
	if ok && address != nil && address.IP.IsLoopback() {
		return true
	}
	_ = listener.Close()
	return false
}

func newHTTPServer(signalContext context.Context, handler http.Handler) *http.Server {
	return &http.Server{Handler: handler, BaseContext: func(net.Listener) context.Context { return context.WithoutCancel(signalContext) }, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 10 * time.Second, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 16 << 10}
}

func shutdownHTTPServer(srv *http.Server, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		_ = srv.Close()
		return err
	}
	return nil
}

func loopback(address string) bool {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return false
	}
	n, err := strconv.Atoi(port)
	if err != nil || n < 0 || n > 65535 {
		return false
	}
	return host == "localhost" || net.ParseIP(host).IsLoopback()
}
func diagnostic(w io.Writer, code, message string) {
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{"code": code, "message": message}})
}
func diagnosticError(w io.Writer, err error) {
	var failure *core.Error
	if errors.As(err, &failure) {
		if details := safePersistenceDetails(failure); len(details) != 0 {
			_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": failure.Code, "message": failure.Message, "details": details}})
		} else {
			diagnostic(w, failure.Code, failure.Message)
		}
	} else {
		diagnostic(w, "internal_error", "The service could not be started.")
	}
}

var persistenceOperationID = regexp.MustCompile(`^review_operation_[0-9a-f]{32}$`)
var persistenceAttemptID = regexp.MustCompile(`^review_attempt_[0-9a-f]{32}$`)

func safePersistenceDetails(failure *core.Error) map[string]string {
	if failure.Code != "review_persistence_failed" {
		return nil
	}
	details, ok := failure.Details.(map[string]string)
	if !ok {
		return nil
	}
	safe := make(map[string]string)
	switch value := details["stage"]; value {
	case "pending_read", "attempt_start", "configuration_read", "cooldown_schedule", "admission", "outcome_write":
		safe["stage"] = value
	}
	switch value := details["cause"]; value {
	case "other", "overloaded", "storage_unavailable", "review_conflict", "validation_failed", "not_found", "review_held", "review_projection_missing":
		safe["cause"] = value
	}
	if value := details["operation_id"]; persistenceOperationID.MatchString(value) {
		safe["operation_id"] = value
	}
	if value := details["attempt_id"]; persistenceAttemptID.MatchString(value) {
		safe["attempt_id"] = value
	}
	return safe
}
