package reviewprovider

import "context"

type githubCallerKey struct{}

// WithGitHubCaller attaches a recognized GitHub request origin to the
// context without changing deadlines, cancellation, or outbound headers.
func WithGitHubCaller(ctx context.Context, caller string) context.Context {
	switch caller {
	case "review_selection", "cli_preparation", "hosted_preparation", "hosted_recovery", "lifecycle_metadata", "lifecycle_enrichment", "lifecycle_enrichment_hint", "lifecycle_enrichment_comparison", "lifecycle_enrichment_periodic", "ci_watch", "source_refresh", "history_import":
		return context.WithValue(ctx, githubCallerKey{}, caller)
	default:
		return ctx
	}
}
