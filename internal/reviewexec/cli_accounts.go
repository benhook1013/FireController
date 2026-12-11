package reviewexec

import (
	"context"
	"slices"
	"time"
)

func (c Capability) operationFingerprint(channel string) string {
	if channel == "cli" && c.cliPoolFingerprint != "" {
		return c.cliPoolFingerprint
	}
	return c.Fingerprint
}

// A CLI request on a login list binds to the capability, not to the logins
// configured when it was queued: it starts on whichever listed login is free
// at that time. A started attempt keeps its own recorded account.
func (c Capability) matchesOperation(channel, fingerprint string) bool {
	return c.cliPooled(channel) || fingerprint != "" && fingerprint == c.Fingerprint && (channel != "cli" || len(c.CLIAccounts) == 0)
}

func (c Capability) cliPooled(channel string) bool {
	return channel == "cli" && c.cliPoolFingerprint != ""
}

func (c Capability) legacyCLIAvailable() bool {
	return len(c.CLIAccounts) == 0 || slices.ContainsFunc(c.CLIAccounts, func(login CLIAccount) bool {
		return login.Account == c.Account
	})
}

func (c Capability) matchesAttempt(o Operation, a Attempt) bool {
	if !c.matchesOperation(o.Channel, o.CapabilityFingerprint) || a.Provider != c.Provider {
		return false
	}
	if c.cliPooled(o.Channel) {
		return slices.ContainsFunc(c.CLIAccounts, func(login CLIAccount) bool {
			return login.Account == a.Account
		})
	}
	return a.Account == c.Account
}

// CLI account order is operator policy. Check only as many accounts as needed
// to find a free one; the selected driver's fresh allowance remains mandatory.
func (c Capability) cliAccounts(pooled bool) []Capability {
	if !pooled {
		return []Capability{c}
	}
	result := make([]Capability, 0, len(c.CLIAccounts))
	for _, login := range c.CLIAccounts {
		account := c
		account.Account = login.Account
		result = append(result, account)
	}
	return result
}

// Project-specific selection never offers a restricted login for another
// repository. The backup solver can inspect all accounts for its coarse scan;
// only the exact project path can reserve a login.
func cliAccountsForProject(ctx context.Context, q EvidenceQuery, capability Capability, pooled bool, project string) ([]Capability, error) {
	if !pooled || project == "" || !slices.ContainsFunc(capability.CLIAccounts, func(login CLIAccount) bool { return login.PublicRepositoryID != 0 }) {
		return capability.cliAccounts(pooled), nil
	}
	var repository int64
	if err := q.QueryRowContext(ctx, `SELECT github_repository_id FROM projects WHERE id=?`, project).Scan(&repository); err != nil {
		return nil, err
	}
	eligible := capability
	eligible.CLIAccounts = make([]CLIAccount, 0, len(capability.CLIAccounts))
	for _, login := range capability.CLIAccounts {
		if login.PublicRepositoryID == 0 || login.PublicRepositoryID == repository {
			eligible.CLIAccounts = append(eligible.CLIAccounts, login)
		}
	}
	return eligible.cliAccounts(true), nil
}

func (e *Engine) availableCLIAccount(ctx context.Context, q EvidenceQuery, capability Capability, pooled bool, now time.Time, project string) (string, time.Time, error) {
	logins, err := cliAccountsForProject(ctx, q, capability, pooled, project)
	if err != nil {
		return "", time.Time{}, err
	}
	var retryAt time.Time
	for _, login := range logins {
		due, err := cliAccountRetryDeadline(ctx, q, login, now)
		if err != nil {
			return "", time.Time{}, err
		}
		if now.Before(due) {
			if retryAt.IsZero() || due.Before(retryAt) {
				retryAt = due
			}
			continue
		}
		free, err := e.cliAccountFree(ctx, q, login.Provider, login.Account)
		if err != nil {
			return "", time.Time{}, err
		}
		if free > 0 {
			return login.Account, time.Time{}, nil
		}
	}
	return "", retryAt, nil
}

// These bindings select local recovery only. The persisted operation still
// owns its original source, attempt, and reservation.
// A removed legacy login can still settle its original local evidence. This
// path never dispatches or grants provider access.
func (c Capability) matchesCLIRecovery(o Operation, a Attempt) bool {
	return o.Channel == "cli" && (c.matchesAttempt(o, a) ||
		o.CapabilityFingerprint == c.Fingerprint && a.Provider == c.Provider && a.Account == c.Account)
}

// A listed login recovers any CLI attempt of a project configured for this
// capability, whatever login list was current when the request was queued.
const cliRecoveryAccounts = `a.provider=? AND ((a.account=? AND o.capability_fingerprint=?) OR (o.channel='cli' AND a.account IN (SELECT value FROM json_each(?)) AND EXISTS (SELECT 1 FROM review_execution_config rc WHERE rc.project_id=o.project_id AND rc.revision=o.configuration_revision AND json_valid(rc.body_json) AND json_extract(rc.body_json,'$.capability_id')=?)))`

func (c Capability) cliRecoveryArguments() []any {
	accounts := make([]string, 0, len(c.CLIAccounts))
	for _, login := range c.CLIAccounts {
		accounts = append(accounts, login.Account)
	}
	return []any{c.Provider, c.Account, c.Fingerprint, encoded(accounts), c.ID}
}

// A queued operation keeps its original negative evidence, but the client
// view describes the active account set. A single user's reset estimate
// cannot predict when this project can use another login.
func (e *Engine) operationWaitView(ctx context.Context, q EvidenceQuery, o Operation) (*OperationWait, error) {
	wait := currentOperationWait(o)
	if wait == nil || o.Channel != "cli" || wait.BaselineAttemptID == "" {
		return wait, nil
	}
	var capabilityID string
	if err := q.QueryRowContext(ctx, `SELECT COALESCE(json_extract(body_json,'$.capability_id'),'') FROM review_execution_config WHERE project_id=? AND revision=? AND json_valid(body_json)`, o.ProjectID, o.ConfigurationRevision).Scan(&capabilityID); err != nil {
		return wait, nil
	}
	capability, ok := e.capabilities[capabilityID]
	if !ok || !capability.cliPooled(o.Channel) {
		return wait, nil
	}
	_, retryAt, err := e.availableCLIAccount(ctx, q, capability, true, e.sampleExecutionTime(), o.ProjectID)
	if err != nil {
		return nil, err
	}
	if retryAt.IsZero() {
		if !wait.Paused && wait.SourceRetry == nil {
			return nil, nil
		}
		return &OperationWait{Paused: wait.Paused, SourceRetry: wait.SourceRetry}, nil
	}
	view := *wait
	view.RetryNotBefore = retryAt.UTC().Format(time.RFC3339Nano)
	view.CLIAllowance = nil
	return &view, nil
}
