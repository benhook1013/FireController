package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/FireController-FireDevOps/FireController/internal/core"
	"github.com/FireController-FireDevOps/FireController/internal/reviewexec"
)

type reviewRecoveryStarter interface {
	StartRecovery(context.Context) (<-chan error, error)
}

type workspaceCleanupStarter interface {
	StartWorkspaceCleanup(context.Context) (<-chan error, error)
}

type cliRecoveryStarter interface {
	StartCLIRecovery(context.Context) (<-chan error, error)
}

type sourceReaderProvider interface {
	SourceReader() reviewexec.TargetReader
}

type externalHostedSourceProvider interface {
	HostedObservationReader() reviewexec.ExternalHostedReader
}

func lifecycleReader(driver reviewexec.Driver, fallback reviewexec.TargetReader) reviewexec.TargetReader {
	if provider, ok := driver.(externalHostedSourceProvider); ok {
		if reader := provider.HostedObservationReader(); reader != nil {
			return reader
		}
	}
	if combined, ok := driver.(*reviewChannelDriver); ok && combined.hosted != nil {
		if reader := combined.hosted.HostedObservationReader(); reader != nil {
			return reader
		}
	}
	return fallback
}

// Review-attempt recovery commits before any observer starts. All worker
// startup completes before HTTP accepts work; the returned owner joins the
// supervisor, source/publication workers and observers.
func startReviewWorkers(ctx context.Context, execution *reviewexec.Engine, drivers map[string]reviewexec.Driver, diagnostics io.Writer, lifecycleOptions ...reviewexec.LifecycleSyncOptions) (<-chan error, error) {
	if len(drivers) == 0 {
		return nil, execution.RecoverInterrupted(ctx)
	}
	workerCtx, cancel := context.WithCancel(ctx)
	supervisor, err := execution.Start(workerCtx, drivers)
	if err != nil {
		cancel()
		return nil, err
	}
	// Every start (each deploy) rereads unread Hosted reviews from their
	// retained captures, so a decoder repair clears their lane holds without
	// an agent. Best effort: a review that still cannot be read stays held.
	go execution.RecoverUnreadHosted(workerCtx, diagnostics)
	// Stacked PRs held on a moved or merged parent are restacked for
	// projects that opted in (auto_restack=on).
	go execution.RunRestacks(workerCtx, diagnostics)
	type worker struct {
		done             <-chan error
		recoveryObserver bool
		capabilityID     string
		// name and restart mark a coordination worker that restarts in place
		// with backoff instead of stopping the supervisor and every in-flight
		// review. The supervisor itself has neither and remains fatal.
		name    string
		restart func(context.Context) (<-chan error, error)
	}
	channels := []worker{{done: supervisor}}
	var startupErr error
	for capabilityID, driver := range drivers {
		if starter, ok := driver.(workspaceCleanupStarter); ok {
			done, err := starter.StartWorkspaceCleanup(workerCtx)
			if err != nil || done == nil {
				startupErr = err
				if startupErr == nil {
					startupErr = core.Fail("configuration_invalid", "The checkout maintenance worker could not be started.", 500)
				}
				cancel()
				break
			}
			channels = append(channels, worker{done: done, name: "checkout maintenance", restart: starter.StartWorkspaceCleanup})
		}
		if starter, ok := driver.(cliRecoveryStarter); ok {
			done, err := starter.StartCLIRecovery(workerCtx)
			if err != nil || done == nil {
				startupErr = err
				if startupErr == nil {
					startupErr = core.Fail("configuration_invalid", "The retained CLI recovery observer could not be started.", 500)
				}
				cancel()
				break
			}
			channels = append(channels, worker{done: done, recoveryObserver: true, capabilityID: capabilityID})
		}
		if starter, ok := driver.(reviewRecoveryStarter); ok {
			done, err := starter.StartRecovery(workerCtx)
			if err != nil || done == nil {
				startupErr = err
				if startupErr == nil {
					startupErr = core.Fail("configuration_invalid", "The native recovery observer could not be started.", 500)
				}
				cancel()
				break
			}
			channels = append(channels, worker{done: done, recoveryObserver: true, capabilityID: capabilityID})
		}
	}
	if startupErr == nil {
		readers := make(map[string]reviewexec.TargetReader)
		publications := make(map[string]reviewexec.CheckpointProvider)
		for id, driver := range drivers {
			if provider, ok := driver.(sourceReaderProvider); ok {
				reader := provider.SourceReader()
				readers[id] = reader
				if publisher, ok := reader.(reviewexec.CheckpointProvider); ok {
					publications[id] = publisher
				}
			}
		}
		startRuns := func(ctx context.Context) (<-chan error, error) { return execution.StartReviewRuns(ctx, readers) }
		done, err := startRuns(workerCtx)
		if err != nil {
			startupErr = err
			cancel()
		} else if done != nil {
			channels = append(channels, worker{done: done, name: "review selection", restart: startRuns})
		}
		if startupErr == nil {
			startRefresh := func(ctx context.Context) (<-chan error, error) { return execution.StartSourceRefresh(ctx, readers) }
			done, err = startRefresh(workerCtx)
			if err != nil {
				startupErr = err
				cancel()
			} else if done != nil {
				channels = append(channels, worker{done: done, name: "source refresh", restart: startRefresh})
				// Routed findings' GitHub conversations, resolved once per start
				// now that the source readers are known.
				go execution.ResolveRoutedThreads(workerCtx)
			}
		}
		if startupErr == nil {
			lifecycleReaders := make(map[string]reviewexec.TargetReader, len(readers))
			for id, reader := range readers {
				lifecycleReaders[id] = lifecycleReader(drivers[id], reader)
			}
			startLifecycle := func(ctx context.Context) (<-chan error, error) {
				return execution.StartLifecycleSync(ctx, lifecycleReaders, lifecycleOptions...)
			}
			done, err = startLifecycle(workerCtx)
			if err != nil {
				startupErr = err
				cancel()
			} else if done != nil {
				channels = append(channels, worker{done: done, name: "lifecycle sync", restart: startLifecycle})
			}
		}
		if startupErr == nil {
			startPublications := func(ctx context.Context) (<-chan error, error) {
				return execution.StartCheckpointPublications(ctx, publications)
			}
			done, err = startPublications(workerCtx)
			if err != nil {
				startupErr = err
				cancel()
			} else if done != nil {
				channels = append(channels, worker{done: done, name: "checkpoint publication", restart: startPublications})
			}
		}
	}
	result := make(chan error, 1)
	var workers sync.WaitGroup
	var mu sync.Mutex
	var failure error
	for _, owned := range channels {
		workers.Go(func() {
			err := <-owned.done
			if owned.restart != nil && startupErr == nil {
				err = superviseRestarts(workerCtx, owned.name, owned.restart, err, func(code, message string) {
					mu.Lock()
					diagnostic(diagnostics, code, message)
					mu.Unlock()
				})
			}
			if owned.recoveryObserver {
				// An observer has no authority to settle uncertain work or stop
				// unrelated coordination. Report only its unexpected termination,
				// never the retained error's provider text or private details.
				if workerCtx.Err() == nil {
					mu.Lock()
					diagnostic(diagnostics, "review_recovery_stopped", "The native review recovery observer for capability "+owned.capabilityID+" stopped; inspect retained uncertain work before recovery.")
					mu.Unlock()
				}
				return
			}
			if err != nil {
				mu.Lock()
				if failure == nil {
					failure = err
				}
				mu.Unlock()
			}
			// The supervisor remains fatal; normal daemon cancellation joins
			// every observer through the same owner without restarting it.
			cancel()
		})
	}
	go func() {
		defer cancel()
		workers.Wait()
		result <- failure
		close(result)
	}()
	return result, startupErr
}

// Restart budget for a failing coordination worker. A worker that stays up
// for workerHealthyAfter starts a fresh budget; maxWorkerRestarts consecutive
// quick failures are returned as fatal, as before.
var (
	workerRestartDelay = 5 * time.Second
	workerRestartLimit = 2 * time.Minute
	workerHealthyAfter = 10 * time.Minute
	maxWorkerRestarts  = 8
)

// superviseRestarts keeps one coordination worker running. Its startup
// recovery requeues interrupted work, as a daemon restart would, without
// cancelling the supervisor or in-flight CLI reviews. It returns only on
// cancellation (nil) or when the restart budget is exhausted (the last error).
func superviseRestarts(ctx context.Context, name string, start func(context.Context) (<-chan error, error), err error, report func(code, message string)) error {
	delay, failures := workerRestartDelay, 0
	var started time.Time // Zero until a restart succeeds; a failed start is never healthy.
	for ctx.Err() == nil {
		if !started.IsZero() && time.Since(started) >= workerHealthyAfter {
			delay, failures = workerRestartDelay, 0
		}
		failures++
		if failures > maxWorkerRestarts {
			if err == nil {
				err = core.Fail("review_worker_stopped", "The "+name+" review worker kept stopping.", 503)
			}
			return err
		}
		report("review_worker_restarting", "The "+name+" review worker stopped ("+workerErrorCode(err)+"); restarting it in "+delay.String()+".")
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil
		case <-timer.C:
		}
		delay = min(delay*2, workerRestartLimit)
		done, startErr := start(ctx)
		if startErr != nil {
			err, started = startErr, time.Time{}
			continue
		}
		if done == nil {
			return nil
		}
		started = time.Now()
		err = <-done
	}
	return nil
}

func workerErrorCode(err error) string {
	var failure *core.Error
	switch {
	case err == nil:
		return "stopped"
	case errors.As(err, &failure):
		return failure.Code
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline"
	default:
		return fmt.Sprintf("%T", err)
	}
}
