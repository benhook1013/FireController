package reviewprovider

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"sync/atomic"
	"time"
)

type githubDispatchKey struct{}

var githubDispatchDeadline = errors.New("GitHub request budget exhausted")

type githubDispatchBudget struct {
	lifetime          context.Context
	started           time.Time
	gateNanos         atomic.Int64
	httpNanos         atomic.Int64
	completedRequests atomic.Int64
}

// WithGitHubDispatchBudget lets an automatic collector finish an already
// admitted read with its own request budget. The collector deadline still
// bounds local work and the admission of every subsequent read.
func WithGitHubDispatchBudget(ctx, lifetime context.Context) context.Context {
	return context.WithValue(ctx, githubDispatchKey{}, &githubDispatchBudget{lifetime: lifetime, started: time.Now()})
}

// LogGitHubCollectionTiming reports one finished budgeted collection: wall
// time, completed reads and their summed in-flight time (which exceeds wall
// time when reads overlap). It is a no-op without a dispatch budget.
func LogGitHubCollectionTiming(ctx context.Context, scope string, members int, err error) {
	budget, _ := ctx.Value(githubDispatchKey{}).(*githubDispatchBudget)
	if budget == nil {
		return
	}
	caller, _ := ctx.Value(githubCallerKey{}).(string)
	slog.InfoContext(ctx, "GitHub CI collection timing", "caller", caller, "scope", scope, "members", members, "failed", err != nil,
		"elapsed_ms", time.Since(budget.started).Milliseconds(), "requests", budget.completedRequests.Load(),
		"http_ms", time.Duration(budget.httpNanos.Load()).Milliseconds(), "source_gate_ms", time.Duration(budget.gateNanos.Load()).Milliseconds())
}

type githubDispatchContext struct {
	context.Context
	values context.Context
}

func (c githubDispatchContext) Value(key any) any {
	if value := c.Context.Value(key); value != nil {
		return value
	}
	return c.values.Value(key)
}

func (g *GitHub) checkSourceReadGate(ctx context.Context, path string) error {
	if g.readGate == nil {
		return nil
	}
	started := time.Now()
	err := g.readGate(ctx)
	if budget, _ := ctx.Value(githubDispatchKey{}).(*githubDispatchBudget); budget != nil {
		budget.gateNanos.Add(int64(time.Since(started)))
	}
	if err != nil {
		now := time.Now()
		g.quota.observe(ctx, now, path, nil, false, true)
		if ctx.Err() != nil {
			if budget, _ := ctx.Value(githubDispatchKey{}).(*githubDispatchBudget); budget != nil {
				budget.report(ctx, path, now, 0, 0, "source_gate_deadline")
			}
			return providerTransportError(ctx, nil, false)
		}
	}
	return err
}

// beginGitHubRead is called after the local gates and immediately before
// sending. Manual reads retain their initiating caller's deadline.
func beginGitHubRead(ctx context.Context, path string, started time.Time, limit time.Duration) (context.Context, func(error), error) {
	budget, _ := ctx.Value(githubDispatchKey{}).(*githubDispatchBudget)
	if err := ctx.Err(); err != nil {
		if budget != nil {
			budget.report(ctx, path, started, 0, 0, "before_send")
		}
		return nil, nil, providerTransportError(ctx, nil, false)
	}
	if budget == nil {
		if limit <= 0 {
			return ctx, func(error) {}, nil
		}
		requestCtx, cancel := context.WithTimeoutCause(ctx, limit, githubDispatchDeadline)
		return requestCtx, func(error) { cancel() }, nil
	}
	if limit <= 0 {
		limit = githubRequestLimit
	}
	requestCtx, cancel := context.WithTimeoutCause(budget.lifetime, limit, githubDispatchDeadline)
	stop := context.AfterFunc(ctx, func() {
		if errors.Is(ctx.Err(), context.Canceled) {
			cancel()
		}
	})
	if errors.Is(ctx.Err(), context.Canceled) {
		cancel()
	}
	deadline, hasDeadline := ctx.Deadline()
	remaining := deadline.Sub(started)
	return githubDispatchContext{requestCtx, ctx}, func(err error) {
		stop()
		cancel()
		elapsed := time.Since(started)
		if hasDeadline && elapsed > remaining {
			budget.report(ctx, path, started, elapsed, remaining, "past_collection_deadline")
		} else if IsGitHubRequestDeadline(err) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
			budget.report(ctx, path, started, elapsed, remaining, "local_request_end")
		}
		budget.httpNanos.Add(int64(elapsed))
		budget.completedRequests.Add(1)
	}, nil
}

func (b *githubDispatchBudget) report(ctx context.Context, path string, started time.Time, elapsed, remaining time.Duration, outcome string) {
	caller, _ := ctx.Value(githubCallerKey{}).(string)
	gate := time.Duration(b.gateNanos.Load())
	priorHTTP := time.Duration(b.httpNanos.Load())
	before := started.Sub(b.started)
	slog.InfoContext(ctx, "GitHub read dispatch timing", "caller", caller, "endpoint_detail", observedGitHubDetail(ctx, path),
		"outcome", outcome, "collection_before_send_ms", before.Milliseconds(), "source_gate_ms", gate.Milliseconds(),
		"prior_http_ms", priorHTTP.Milliseconds(), "other_before_send_ms", max(0, before-gate-priorHTTP).Milliseconds(),
		"prior_requests", b.completedRequests.Load(), "collection_remaining_ms", remaining.Milliseconds(), "in_flight_ms", elapsed.Milliseconds())
}

func doGitHubRead(client *http.Client, request *http.Request, ctx context.Context) (*http.Response, error) {
	clientWithRequestBudget := *client
	clientWithRequestBudget.Timeout = 0
	return clientWithRequestBudget.Do(request.WithContext(ctx))
}

// GitHubBackoffEligible admits only provider HTTP refusals, server failures and
// transport failures. Explicit controller request and collection deadlines win.
func GitHubBackoffEligible(err error) bool {
	var failure *Error
	return !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) &&
		errors.As(err, &failure) && failure != nil && !failure.retainedLimit && !failure.requestDeadline &&
		(failure.transport || failure.Status == http.StatusForbidden || failure.Status == http.StatusTooManyRequests ||
			failure.Status >= 500 && failure.Status <= 599 ||
			failure.Code == "provider_rate_limited" && failure.RetryTiming.State == "proven")
}
