package reviewexec

import (
	"context"
	"time"
)

func (c Capability) operationFingerprint(channel string) string {
	if channel == "cli" && c.cliPoolFingerprint != "" {
		return c.cliPoolFingerprint
	}
	return c.Fingerprint
}

func (c Capability) matchesOperation(channel, fingerprint string) bool {
	return fingerprint != "" && (fingerprint == c.Fingerprint || channel == "cli" && fingerprint == c.cliPoolFingerprint)
}

func (c Capability) usesCLIPool(channel, fingerprint string) bool {
	return channel == "cli" && c.cliPoolFingerprint != "" && fingerprint == c.cliPoolFingerprint
}

func (c Capability) matchesAttempt(o Operation, a Attempt) bool {
	if !c.matchesOperation(o.Channel, o.CapabilityFingerprint) || a.Provider != c.Provider {
		return false
	}
	if a.Account == c.Account {
		return true
	}
	if c.usesCLIPool(o.Channel, o.CapabilityFingerprint) {
		for _, login := range c.CLIAlternates {
			if a.Account == login.Account {
				return true
			}
		}
	}
	return false
}

// CLI account order is operator policy. Check only as many accounts as needed
// to find a free one; the selected driver's fresh allowance remains mandatory.
func (c Capability) cliAccounts(pooled bool) []Capability {
	result := []Capability{c}
	if pooled {
		for _, login := range c.CLIAlternates {
			alternate := c
			alternate.Account = login.Account
			result = append(result, alternate)
		}
	}
	return result
}

func (e *Engine) availableCLIAccount(ctx context.Context, q EvidenceQuery, capability Capability, pooled bool, now time.Time) (string, time.Time, error) {
	var retryAt time.Time
	for _, login := range capability.cliAccounts(pooled) {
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
const cliRecoveryAccounts = `a.provider=? AND ((a.account=? AND o.capability_fingerprint=?) OR (o.capability_fingerprint=? AND a.account IN (SELECT value FROM json_each(?))))`

func (c Capability) cliRecoveryArguments() []any {
	accounts := []string{c.Account}
	for _, login := range c.CLIAlternates {
		accounts = append(accounts, login.Account)
	}
	return []any{c.Provider, c.Account, c.Fingerprint, c.cliPoolFingerprint, encoded(accounts)}
}

// A queued operation keeps its original negative evidence, but the client
// view describes the active account set. A single user's reset estimate
// cannot predict when this project can use another login.
func (e *Engine) operationWaitView(ctx context.Context, q EvidenceQuery, o Operation) (*OperationWait, error) {
	wait := currentOperationWait(o)
	if wait == nil || o.Channel != "cli" || wait.BaselineAttemptID == "" {
		return wait, nil
	}
	capability, ok := e.cliPoolsByFingerprint[o.CapabilityFingerprint]
	if !ok {
		return wait, nil
	}
	_, retryAt, err := e.availableCLIAccount(ctx, q, capability, true, e.sampleExecutionTime())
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
