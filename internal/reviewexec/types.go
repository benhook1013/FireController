// Package reviewexec owns the durable local request and attempt journal. Provider
// calls and subprocess waits never run inside its transaction callbacks.
package reviewexec

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"regexp"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/benhook1013/FireController/internal/core"
	"github.com/benhook1013/FireController/internal/reviewsize"
)

// Capability names an operator-owned adapter/account without exposing secrets.
// Clients cannot supply capabilities, executable paths or provider identities.
type Capability struct {
	ID, Provider, Account string
	Channels              []string
	Fingerprint           string
	CLIAccounts           []CLIAccount
	cliPoolFingerprint    string
	// Earlier releases hashed public-repository logins into the pool binding.
	// Work queued under that exact current set still matches.
	cliPoolLegacyFingerprint string
}

type CLIAccount struct {
	Account, Fingerprint string
	PublicRepositoryID   int64 `json:",omitempty"`
}

type Configuration struct {
	ExpectedRevision *int64   `json:"expected_revision"`
	CapabilityID     string   `json:"capability_id"`
	Mode             string   `json:"mode"`
	QueueSortMode    string   `json:"queue_sort_mode,omitempty"`
	Queue            []int64  `json:"queue"`
	Channels         []string `json:"channels"`
	Paused           bool     `json:"paused"`
}

type Request struct {
	ExpectedConfigurationRevision int64  `json:"expected_configuration_revision"`
	PullNumber                    int64  `json:"pull_number"`
	Channel                       string `json:"channel"`
	HeadSHA                       string `json:"head_sha"`
	AllowOutOfOrder               bool   `json:"allow_out_of_order,omitempty"`
	OverrideFileLimit             bool   `json:"override_file_limit,omitempty"`
}

type Receipt struct {
	ReviewSize *reviewsize.Assessment `json:"review_size,omitempty"`
	ID         string                 `json:"id"`
	State      string                 `json:"state"`
	Revision   int64                  `json:"revision"`
}

// Anchor is supplied only by the trusted admission worker after fresh provider
// and Git checks. It never derives applicability from an old count or title.
type Anchor struct {
	RepositoryID     int64  `json:"repository_id"`
	Repository       string `json:"repository"`
	PullNumber       int64  `json:"pull_number"`
	CandidateSHA     string `json:"candidate_sha"`
	BaseSHA          string `json:"base_sha"`
	ParentSHA        string `json:"parent_sha"`
	ParentPullNumber int64  `json:"parent_pull_number"`
	BaseRef          string `json:"base_ref"`
	MergeBaseSHA     string `json:"merge_base_sha"`
	PatchSHA256      string `json:"patch_sha256"`
	ObservedAt       string `json:"observed_at"`
}

type AllowanceObservation struct {
	Kind             string `json:"kind"`
	ObservedAt       string `json:"observed_at"`
	Remaining        *int64 `json:"remaining,omitempty"`
	Limit            *int64 `json:"limit,omitempty"`
	FullCapacityInMS *int64 `json:"full_capacity_in_ms,omitempty"`
	RollingWindowMS  *int64 `json:"rolling_window_ms,omitempty"`
	RetryNotBefore   string `json:"retry_not_before,omitempty"`
}

type Operation struct {
	Intent                *IntentProgress        `json:"intent,omitempty"`
	Observer              *HostedObserverStatus  `json:"observer,omitempty"`
	HostedQuery           *HostedQueryDiagnostic `json:"hosted_query,omitempty"`
	Wait                  *OperationWait         `json:"wait,omitempty"`
	SourceRefusal         *SourceRefusal         `json:"source_refusal,omitempty"`
	EvidenceID            string                 `json:"evidence_id,omitempty"`
	PendingEvidence       *PendingEvidence       `json:"pending_evidence,omitempty"`
	Allowance             *AllowanceObservation  `json:"allowance,omitempty"`
	ID                    string                 `json:"id"`
	ProjectID             string                 `json:"project_id"`
	ActorID               string                 `json:"actor_id"`
	WorkerID              string                 `json:"worker_id"`
	ConfigurationRevision int64                  `json:"configuration_revision"`
	PolicyRevision        int64                  `json:"policy_revision"`
	CapabilityFingerprint string                 `json:"capability_fingerprint"`
	PullNumber            int64                  `json:"pull_number"`
	Channel               string                 `json:"channel"`
	HeadSHA               string                 `json:"head_sha"`
	AllowOutOfOrder       bool                   `json:"allow_out_of_order,omitempty"`
	OverrideFileLimit     bool                   `json:"override_file_limit,omitempty"`
	State                 string                 `json:"state"`
	Revision              int64                  `json:"revision"`
	Reason                string                 `json:"reason"`
	AttemptID             string                 `json:"attempt_id"`
	CreatedAt             string                 `json:"created_at"`
	UpdatedAt             string                 `json:"updated_at"`
}

type Attempt struct {
	ID          string  `json:"id"`
	OperationID string  `json:"operation_id"`
	ProjectID   string  `json:"project_id"`
	Provider    string  `json:"provider"`
	Account     string  `json:"account"`
	State       string  `json:"state"`
	Revision    int64   `json:"revision"`
	Anchor      *Anchor `json:"anchor"`
	Intent      string  `json:"-"`
	ExternalID  string  `json:"external_id"`
}

type Engine struct {
	actionsDiagnosticMu      sync.Mutex
	actionsDiagnosticQueue   chan *actionsDiagnosticRequest
	actionsDiagnosticActive  bool
	actionsDiagnosticCurrent *actionsDiagnosticRequest
	actionsDiagnosticProject string
	queueSortingWrites       bool
	restartEndsCLI           bool
	cliParallelLimit         int64
	decisionOmissions        decisionOmissionBuffer
	decisionHistory          decisionHistoryWriter
	decisionHistoryBudget    time.Duration
	queuedHintBudget         time.Duration
	selection                selectionBudgets
	hostedRetainedDecoder    HostedRetainedDecoder
	sourceReadGroups         map[string]string
	draftProbeCursor         string
	draftProbePermit         atomic.Bool
	// dispatchStarts counts attempts the supervisor started; an unchanged
	// count after a pass means the pass found nothing to run.
	dispatchStarts             atomic.Int64
	draftProbeMu               sync.Mutex
	draftProbeNext             map[string]time.Time
	cliExhaustionRecovery      CLIExhaustionRecoverySource
	automaticCursor            string
	automaticCLICursor         string
	automaticMu                sync.Mutex
	automaticNext              time.Time
	schedulingBasis            schedulingBasisCache
	hostedObserverMu           sync.Mutex
	hostedObservers            map[hostedObserverKey]*hostedObserverEntry
	hostedAccountNext          map[hostedAccountKey]time.Time
	schedulingNow              func() time.Time
	configurationFailureMu     sync.Mutex
	retainedCLIMu              sync.Mutex
	retainedCLICursor          map[string]string
	configurationFailureNext   map[string]time.Time
	deploymentMu               sync.Mutex
	deploymentDraining         bool
	deploymentActive           int
	runWake                    chan struct{}
	runRunning                 atomic.Bool
	operationMu                sync.Mutex
	operationWaiters           map[string]map[*operationWaiter]struct{}
	operationWaiterPrincipals  map[string]int
	operationWaiterCount       int
	attemptNow                 func() time.Time
	routeNow                   func() time.Time
	checkpointNow              func() time.Time
	resultWaitLifetime         context.Context
	checkpointWake             chan struct{}
	checkpointRunning          atomic.Bool
	checkpointMu               sync.Mutex
	checkpointWaiters          map[string]map[*checkpointWaiter]struct{}
	checkpointWaiterPrincipals map[string]int
	checkpointWaiterCount      int
	store                      *core.Store
	capabilities               map[string]Capability
	cliPoolsByFingerprint      map[string]Capability
	managerSelectable          map[string]bool
	wake                       chan struct{}
	sourceWake                 chan struct{}
	sourceRunning              atomic.Bool
	lifecycleRunning           atomic.Bool
	lifecycleMu                sync.RWMutex
	lifecycleSchedule          *lifecycleSchedule
	sourceMu                   sync.Mutex
	sourceWaiters              map[string]map[*sourceRefreshWaiter]struct{}
	sourceWaiterPrincipals     map[string]int
	sourceWaiterCount          int
	running                    atomic.Bool
	publishAdjudication        func(context.Context, *sql.Tx, core.Scope, ReviewAdjudication) error
	publishAttempt             func(context.Context, *sql.Tx, Attempt) error
	publishQueue               func(context.Context, *sql.Tx, core.Scope, []int64, []int64, int64) (bool, error)
	routeThreads               routeThreadReaders
}

// EngineOption composes trusted application integrations before an engine is
// exposed to handlers or supervised workers.
type EngineOption func(*Engine)

// WithManagerSelectableCapabilities names the operator capabilities that a
// project manager may bind to their own project (docs/review-execution.md).
func WithManagerSelectableCapabilities(ids []string) EngineOption {
	return func(e *Engine) {
		e.managerSelectable = make(map[string]bool, len(ids))
		for _, id := range ids {
			e.managerSelectable[id] = true
		}
	}
}

// WithQueueSortingWrites enables new retained sorting fields only after the operator
// has qualified the backup/restore and rollback reader generation. Default is off.
func WithQueueSortingWrites(enabled bool) EngineOption {
	return func(e *Engine) { e.queueSortingWrites = enabled }
}

// WithRestartEndsCLIProcesses declares that this daemon's start proves every
// CLI process of a previous instance has ended, for example because the daemon
// is the init process of its own PID namespace. Startup recovery then releases
// interrupted CLI capacity and later settles results that cannot complete.
func WithRestartEndsCLIProcesses() EngineOption {
	return func(e *Engine) { e.restartEndsCLI = true }
}

// WithExecutionClock selects the trusted scheduling clock. Journal/provider
// timestamps and observation freshness retain their independent clocks.
func WithExecutionClock(now func() time.Time) EngineOption {
	return func(e *Engine) { e.schedulingNow = now }
}

// WithResultWaitLifetime binds only HTTP result waits to an application
// lifecycle. It never cancels an accepted operation or its provider work.
func WithResultWaitLifetime(ctx context.Context) EngineOption {
	return func(e *Engine) { e.resultWaitLifetime = ctx }
}

var identifier = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)
var sha = regexp.MustCompile(`^[0-9a-f]{40}$`)
var hash = regexp.MustCompile(`^[0-9a-f]{64}$`)
var repository = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,100}/[A-Za-z0-9_.-]{1,100}$`)

func New(store *core.Store, capabilities []Capability, options ...EngineOption) (*Engine, error) {
	e := &Engine{selection: defaultSelectionBudgets, runWake: make(chan struct{}, 1), checkpointWake: make(chan struct{}, 1), checkpointWaiters: make(map[string]map[*checkpointWaiter]struct{}), checkpointWaiterPrincipals: make(map[string]int), store: store, capabilities: map[string]Capability{}, wake: make(chan struct{}, 1), sourceWake: make(chan struct{}, 1), sourceWaiters: make(map[string]map[*sourceRefreshWaiter]struct{}), sourceWaiterPrincipals: make(map[string]int)}
	e.decisionHistory.inline = decisionHistoryInline
	for _, input := range capabilities {
		c, err := normalizedCapability(input)
		if err != nil {
			return nil, err
		}
		if _, exists := e.capabilities[c.ID]; exists {
			return nil, invalid()
		}
		e.capabilities[c.ID] = c
		if c.cliPoolFingerprint != "" {
			if e.cliPoolsByFingerprint == nil {
				e.cliPoolsByFingerprint = make(map[string]Capability)
			}
			e.cliPoolsByFingerprint[c.cliPoolFingerprint] = c
			if c.cliPoolLegacyFingerprint != "" {
				e.cliPoolsByFingerprint[c.cliPoolLegacyFingerprint] = c
			}
		}
	}
	for _, option := range options {
		if option == nil {
			return nil, invalid()
		}
		option(e)
	}
	for id, group := range e.sourceReadGroups {
		if _, ok := e.capabilities[id]; !ok || !hash.MatchString(group) {
			return nil, invalid()
		}
	}
	return e, nil
}

// MatchesCapability verifies trusted runtime composition against the same
// canonical binding used by New. It performs no storage or provider work.
func (e *Engine) MatchesCapability(expected Capability) bool {
	if e == nil {
		return false
	}
	current, exists := e.capabilities[expected.ID]
	normalized, err := normalizedCapability(expected)
	if !exists || err != nil || current.Provider != normalized.Provider {
		return false
	}
	if current.Fingerprint == normalized.Fingerprint {
		return true
	}
	return slices.Equal(normalized.Channels, []string{"cli"}) && slices.ContainsFunc(current.CLIAccounts, func(account CLIAccount) bool {
		return account.Account == expected.Account && account.Fingerprint == expected.Fingerprint
	})
}

func normalizedCapability(c Capability) (Capability, error) {
	if !identifier.MatchString(c.ID) || !identifier.MatchString(c.Provider) || !identifier.MatchString(c.Account) || len(c.Channels) == 0 || len(c.Channels) > 2 {
		return Capability{}, invalid()
	}
	seen := map[string]bool{}
	for _, channel := range c.Channels {
		if !validChannel(channel) || seen[channel] {
			return Capability{}, invalid()
		}
		seen[channel] = true
	}
	c.Channels = append([]string(nil), c.Channels...)
	slices.Sort(c.Channels)
	if c.Fingerprint != "" && !hash.MatchString(c.Fingerprint) {
		return Capability{}, invalid()
	}
	canonical := struct {
		ID, Provider, Account    string
		Channels                 []string
		ConfigurationFingerprint string
	}{c.ID, c.Provider, c.Account, c.Channels, c.Fingerprint}
	digest := sha256.Sum256([]byte(encoded(canonical)))
	c.Fingerprint = hex.EncodeToString(digest[:])
	if len(c.CLIAccounts) > 0 {
		if !slices.Contains(c.Channels, "cli") || len(c.CLIAccounts) > 32 {
			return Capability{}, invalid()
		}
		c.CLIAccounts = slices.Clone(c.CLIAccounts)
		seen := make(map[string]bool, len(c.CLIAccounts))
		for _, login := range c.CLIAccounts {
			if !identifier.MatchString(login.Account) || !hash.MatchString(login.Fingerprint) || seen[login.Account] || login.PublicRepositoryID < 0 || login.PublicRepositoryID > 0 && login.Account == c.Account {
				return Capability{}, invalid()
			}
			seen[login.Account] = true
		}
		// Logins limited to one public repository are dispatch-time additions:
		// the driver rechecks visibility and allowance for each. Adding or
		// removing one must not hold work queued for other repositories, so
		// only unrestricted logins form the pool binding.
		unrestricted := make([]CLIAccount, 0, len(c.CLIAccounts))
		for _, login := range c.CLIAccounts {
			if login.PublicRepositoryID == 0 {
				unrestricted = append(unrestricted, login)
			}
		}
		c.cliPoolFingerprint = cliPoolBinding(c.Fingerprint, unrestricted)
		if len(unrestricted) != len(c.CLIAccounts) {
			c.cliPoolLegacyFingerprint = cliPoolBinding(c.Fingerprint, c.CLIAccounts)
		}
	}
	return c, nil
}

func cliPoolBinding(primary string, members []CLIAccount) string {
	pool := sha256.Sum256([]byte(encoded(struct {
		Primary string
		Members []CLIAccount
	}{primary, members})))
	return hex.EncodeToString(pool[:])
}

func validChannel(s string) bool { return s == "cli" || s == "hosted" }
func invalid() error {
	return core.Fail("validation_failed", "Use valid bounded review execution fields.", http.StatusBadRequest)
}
func configurationRevisionConflict(revision int64) error {
	return &core.Error{Code: "review_configuration_revision_conflict", Message: "The review execution configuration revision changed.", Status: 409, Details: map[string]int64{"current_revision": revision}}
}

func conflict() error {
	return core.Fail("review_conflict", "The review state changed; read its current revision before continuing.", http.StatusConflict)
}
func stamp() string        { return time.Now().UTC().Format(time.RFC3339Nano) }
func encoded(v any) string { b, _ := json.Marshal(v); return string(b) }

func actorAllowed(ctx context.Context, tx *sql.Tx, project, actor, worker string) (bool, error) {
	var n int
	err := tx.QueryRowContext(ctx, `SELECT count(*) FROM credentials c
		LEFT JOIN connector_credentials b ON b.credential_id=c.id
		WHERE c.principal_id=? AND c.revoked=0
		AND (b.credential_id IS NULL OR (c.is_admin=0 AND b.project_id=? AND b.worker_id IN (?,'*') AND NOT EXISTS(
			SELECT 1 FROM worker_retirements r WHERE r.project_id=b.project_id AND r.worker_id=?)))
		AND (c.is_admin=1 OR EXISTS(SELECT 1 FROM grants g WHERE g.credential_id=c.id AND g.project_id=? AND g.can_write=1
			AND (b.credential_id IS NULL OR g.can_read=1)))
		AND (?='' OR EXISTS(SELECT 1 FROM workers w WHERE w.project_id=? AND w.id=?))`, actor, project, worker, worker, project, worker, project, worker).Scan(&n)
	return n == 1, err
}
