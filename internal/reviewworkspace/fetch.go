package reviewworkspace

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const fetchBudget = 60 * time.Second
const fetchOutputLimit = 64 << 10
const fetchProcessWaitDelay = time.Second
const maxQuarantinedFetches = 4

// Fetch provisions or refreshes this manager's private bare cache from one
// fixed GitHub repository URL. It fetches only the two caller-pinned commits;
// no remote refs, credentials, or provider metadata are retained.
func (m *Manager) Fetch(ctx context.Context, repositoryID int64, canonicalRepository, candidateSHA, baseSHA, token string) (result error) {
	if m == nil || ctx == nil || repositoryID <= 0 || !validCanonicalRepository(canonicalRepository) || !validSHA(candidateSHA) || !validSHA(baseSHA) || !validGitHubToken(token) {
		return errInput
	}
	cache, err := m.CachePath(repositoryID)
	if err != nil {
		return errInput
	}
	if m.fetchGate == nil {
		return errConfiguration
	}
	operationCtx, cancel := context.WithTimeout(ctx, fetchBudget)
	defer cancel()
	verified := false
	defer func() {
		// Successful provisioning already checked the operation deadline.
		// Best-effort scratch cleanup must not overwrite that result.
		if err := operationCtx.Err(); err != nil && !verified {
			result = errors.Join(errMaterialize, result, err)
		}
	}()
	select {
	case m.fetchGate <- struct{}{}:
		defer func() { <-m.fetchGate }()
	case <-operationCtx.Done():
		return errMaterialize
	}
	if operationCtx.Err() != nil || m.layout() != nil {
		return errMaterialize
	}

	// An exact warm read uses only published immutable objects. Scratch
	// admission and negotiation pins are needed only for the writer path.
	tryWarm := func() bool {
		if operationCtx.Err() != nil ||
			!m.completeWarmFetchObjects(operationCtx, cache, candidateSHA, baseSHA) ||
			operationCtx.Err() != nil {
			return false
		}
		verified = true
		return true
	}
	quarantine := filepath.Join(m.root, "fetch-scratch")
	if _, err := os.Lstat(quarantine); errors.Is(err, os.ErrNotExist) && tryWarm() {
		return nil
	}
	if err := operationCtx.Err(); err != nil {
		return err
	}
	if err := privateDirectory(quarantine, true); err != nil {
		if tryWarm() {
			return nil
		}
		if fetchDiskFull(err) {
			return errors.Join(errMaterialize, errFetchScratchDiskFull)
		}
		return err
	}
	// If the lock has not been provisioned, an invalid scratch layout
	// should not cause even lock-file creation for a warm reader. The
	// authoritative layout check for writers remains under the lease.
	if _, err := os.Lstat(filepath.Join(quarantine, fetchScratchLeaseName)); errors.Is(err, os.ErrNotExist) {
		if _, layoutErr := fetchScratchDirs(quarantine); layoutErr != nil && tryWarm() {
			return nil
		}
	}
	lease, err := lockFetchScratch(operationCtx, quarantine)
	if errors.Is(err, errFetchScratchLeaseBusy) {
		if tryWarm() {
			return nil
		}
		if stop := operationCtx.Err(); stop != nil {
			return errors.Join(err, stop)
		}
		lease, err = waitFetchScratch(operationCtx, quarantine)
	}
	if err != nil {
		if tryWarm() {
			return nil
		}
		return err
	}
	defer lease.Close()
	dirs, err := fetchScratchDirs(quarantine)
	if err != nil {
		if tryWarm() {
			return nil
		}
		return err
	}
	removeScratch := func(path string) error { return m.removeTrackedFetchScratch(operationCtx, path) }
	// Reclaim only older manager-owned residue under the same lease and
	// deadline. This assists the next attempt; it does not retry the provider.
	reclaimAfterDiskPressure := func() {
		_ = cleanFetchScratchDirs(operationCtx, quarantine, dirs, removeScratch)
	}
	_, statErr := os.Lstat(cache)
	if errors.Is(statErr, os.ErrNotExist) {
		if err = os.Mkdir(cache, 0o700); err != nil {
			if fetchDiskFull(err) {
				reclaimAfterDiskPressure()
				return errors.Join(errMaterialize, errFetchScratchDiskFull)
			}
			return errMaterialize
		}
	} else if statErr != nil {
		return errConfiguration
	}
	if privateDirectory(cache, false) != nil {
		return errConfiguration
	}
	directory, err := os.Open(cache)
	if err != nil {
		return errMaterialize
	}
	entries, readErr := directory.ReadDir(1)
	closeErr := directory.Close()
	if readErr != nil && !errors.Is(readErr, io.EOF) || closeErr != nil {
		return errMaterialize
	}
	// An empty cache from an interrupted setup is retryable. Initialize
	// under the scratch lease, so a partially written .git directory never
	// occupies the durable cache path.
	if len(entries) == 0 {
		if len(dirs) >= maxQuarantinedFetches {
			dirs, err = freeFetchScratchSlot(operationCtx, quarantine, dirs, removeScratch)
			if err != nil {
				return err
			}
		}
		if err := m.initializeFetchCache(operationCtx, quarantine, cache); err != nil {
			// Git does not expose a typed ENOSPC exit. The same bounded
			// reclamation helps the next attempt without retrying Git.
			reclaimAfterDiskPressure()
			return err
		}
		// A failed cleanup of the initialization tree still consumes a
		// slot and must be included when reserving the fetch workspace.
		dirs, err = fetchScratchDirs(quarantine)
		if err != nil {
			return err
		}
	}
	gitDir := "--git-dir=" + cache
	bare, verifyErr := m.fetchOutput(operationCtx, cache, "", gitDir, "rev-parse", "--is-bare-repository")
	if verifyErr != nil || bare != "true" {
		return errMaterialize
	}
	if err := validateFetchCachePackPath(cache); err != nil {
		return err
	}

	if !m.completeFetchObjects(operationCtx, cache, gitDir, candidateSHA, baseSHA) {
		if err := operationCtx.Err(); err != nil {
			return err
		}
		if len(dirs) >= maxQuarantinedFetches {
			// Free only the slot provisioning needs. Retrying the rest now
			// could exhaust the operation budget after space is available.
			var err error
			dirs, err = freeFetchScratchSlot(operationCtx, quarantine, dirs, removeScratch)
			if err != nil {
				return err
			}
		}
		if err := operationCtx.Err(); err != nil {
			return err
		}
		root, err := os.MkdirTemp(quarantine, "fetch-")
		if err != nil {
			if fetchDiskFull(err) {
				reclaimAfterDiskPressure()
				return errors.Join(errMaterialize, errFetchScratchDiskFull)
			}
			return errMaterialize
		}
		custody := newFetchScratchCustody(root)
		defer m.finishFetchScratch(operationCtx, root, custody)
		plan := scratchFetchPlan{
			scratchRoot: root, frozenObjects: filepath.Join(cache, "objects"),
			packDir: filepath.Join(cache, "objects", "pack"), repository: canonicalRepository,
			candidateSHA: candidateSHA, baseSHA: baseSHA, maxPackBytes: math.MaxInt64,
		}
		// Qualify the actual publication destination before downloading.
		// Scratch and pack destination must share a hard-link-capable filesystem.
		if err := qualifyFetchLinks(root, plan.packDir); err != nil {
			if errors.Is(err, errFetchProbeDiskFull) {
				reclaimAfterDiskPressure()
			}
			return err
		}
		if !m.setProvenFetchNegotiation(operationCtx, cache, &plan) {
			// Start from an empty local view: dropping refs alone would
			// still let Git discover history through the alternate.
			plan.frozenObjects = ""
		}
		if err := operationCtx.Err(); err != nil {
			return err
		}
		scratchWriteFailed := false
		runScratch := func(ctx context.Context, directory, token string, args ...string) (string, scratchFetchCompletion, error) {
			out, completion, err := m.scratchFetchOutputWithCustody(ctx, directory, token, custody, args...)
			// Git setup and transfer failures do not expose a reliable
			// ENOSPC classification. Read-only proof failures do not
			// trigger reclamation.
			if len(args) >= 1 && args[0] == "init" ||
				len(args) >= 2 && (args[1] == "update-ref" || args[1] == "fetch") {
				scratchWriteFailed = err != nil || completion != scratchFetchCompleted
			}
			return out, completion, err
		}
		if err := provisionVerifiedFetchScratch(operationCtx, plan, token, runScratch, m.pinFetchObjects(cache)); err != nil {
			if operationCtx.Err() == nil && errors.Is(err, errRetainedUnindexedPackLimit) {
				return errors.Join(errMaterialize, errRetainedUnindexedPackLimit)
			}
			if operationCtx.Err() == nil && errors.Is(err, errFetchSealDiskFull) {
				reclaimAfterDiskPressure()
				return errors.Join(errMaterialize, errFetchSealDiskFull)
			}
			if operationCtx.Err() == nil && errors.Is(err, errFetchPublishDiskFull) {
				reclaimAfterDiskPressure()
				return errors.Join(errMaterialize, errFetchPublishDiskFull)
			}
			if scratchWriteFailed && len(dirs) != 0 && operationCtx.Err() == nil {
				// Git failures do not reliably identify disk pressure. Give
				// the next attempt some headroom by reclaiming only previously
				// retained scratch, under the current lease and deadline.
				cleanupCtx, cancelCleanup := context.WithTimeout(operationCtx, time.Second)
				_ = cleanFetchScratchDirs(cleanupCtx, quarantine, dirs, func(path string) error {
					return m.removeTrackedFetchScratch(cleanupCtx, path)
				})
				cancelCleanup()
			}
			return errors.Join(errMaterialize, operationCtx.Err())
		}
	} else if err := m.pinFetchObjects(cache)(operationCtx, candidateSHA, baseSHA); err != nil {
		return err
	}
	if operationCtx.Err() != nil {
		return errMaterialize
	}
	verified = true
	return nil
}

func (m *Manager) initializeFetchCache(ctx context.Context, quarantine, cache string) error {
	root, err := os.MkdirTemp(quarantine, "fetch-")
	if err != nil {
		if fetchDiskFull(err) {
			return errors.Join(errMaterialize, errFetchScratchDiskFull)
		}
		return errMaterialize
	}
	custody := newFetchScratchCustody(root)
	defer m.finishFetchScratch(ctx, root, custody)
	staged := filepath.Join(root, ".fetch-cache")
	if err := os.Mkdir(staged, 0o700); err != nil {
		if fetchDiskFull(err) {
			return errors.Join(errMaterialize, errFetchScratchDiskFull)
		}
		return errMaterialize
	}
	if _, _, err := m.scratchFetchOutputWithCustody(ctx, m.root, "", custody, "init", "--bare", "--template=", "--", staged); err != nil || !custody.confirmed() {
		return errMaterialize
	}
	if privateDirectory(staged, false) != nil || validateFetchCachePackPath(staged) != nil {
		return errConfiguration
	}
	bare, err := m.fetchOutput(ctx, staged, "", "--git-dir="+staged, "rev-parse", "--is-bare-repository")
	if err != nil || bare != "true" || ctx.Err() != nil {
		return errMaterialize
	}
	// Remove only the empty placeholder; never replace nonempty cache
	// state. The shared quarantine lease serializes cooperating writers.
	if privateDirectory(cache, false) != nil {
		return errConfiguration
	}
	if err := os.Remove(cache); err != nil {
		return errMaterialize
	}
	if err := ctx.Err(); err != nil {
		return errMaterialize
	}
	if err := os.Rename(staged, cache); err != nil {
		if fetchDiskFull(err) {
			return errors.Join(errMaterialize, errFetchScratchDiskFull)
		}
		return errMaterialize
	}
	return nil
}

func waitFetchScratch(ctx context.Context, quarantine string) (*fetchScratchLease, error) {
	retry := time.NewTicker(25 * time.Millisecond)
	defer retry.Stop()
	var busy error
	for {
		lease, err := lockFetchScratch(ctx, quarantine)
		if !errors.Is(err, errFetchScratchLeaseBusy) {
			if busy != nil && err != nil && ctx.Err() != nil {
				return lease, errors.Join(busy, err)
			}
			return lease, err
		}
		busy = err
		select {
		case <-ctx.Done():
			return nil, errors.Join(err, ctx.Err())
		case <-retry.C:
		}
	}
}

// Both retained pins must have complete closures before any cached object
// store becomes a scratch alternate. Missing pins use ordinary cold fetch.
func (m *Manager) setProvenFetchNegotiation(ctx context.Context, cache string, plan *scratchFetchPlan) bool {
	gitDir := "--git-dir=" + cache
	candidate, candidateErr := m.fetchOutput(ctx, cache, "", gitDir, "rev-parse", "--verify", "refs/firecontroller/cache/candidate^{commit}")
	base, baseErr := m.fetchOutput(ctx, cache, "", gitDir, "rev-parse", "--verify", "refs/firecontroller/cache/base^{commit}")
	if candidateErr != nil || baseErr != nil || !validSHA(candidate) || !validSHA(base) ||
		!m.completeFetchObjects(ctx, cache, gitDir, candidate, base) {
		return false
	}
	plan.priorCandidate, plan.priorBase = candidate, base
	return true
}

func fetchScratchDirs(quarantine string) ([]string, error) {
	f, err := os.Open(quarantine)
	if err != nil {
		return nil, errMaterialize
	}
	// Four owned scratch directories plus the permanent lease file are
	// possible. Read one extra entry to refuse unexpected layout before
	// deleting anything without unbounded enumeration.
	entries, readErr := f.ReadDir(maxQuarantinedFetches + 2)
	if closeErr := f.Close(); closeErr != nil || readErr != nil && !errors.Is(readErr, io.EOF) || len(entries) > maxQuarantinedFetches+1 {
		return nil, errConfiguration
	}
	var dirs []string
	for _, entry := range entries {
		if entry.Name() == fetchScratchLeaseName && entry.Type().IsRegular() {
			continue
		}
		if !strings.HasPrefix(entry.Name(), "fetch-") || !entry.IsDir() {
			return nil, errConfiguration
		}
		dirs = append(dirs, entry.Name())
	}
	if len(dirs) > maxQuarantinedFetches {
		return nil, errConfiguration
	}
	return dirs, nil
}

func freeFetchScratchSlot(ctx context.Context, quarantine string, dirs []string, remove func(string) error) ([]string, error) {
	for _, dir := range dirs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := remove(filepath.Join(quarantine, dir)); err == nil {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			// A previous removal can already have renamed a known directory
			// before failing. Keep its present name in disk-pressure cleanup.
			return fetchScratchDirs(quarantine)
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return nil, fmt.Errorf("%w: all %d fetch scratch quarantine slots are occupied", errMaterialize, maxQuarantinedFetches)
}

func cleanFetchScratchDirs(ctx context.Context, quarantine string, dirs []string, remove func(string) error) error {
	left, unconfirmed, permission, other := 0, 0, 0, 0
	for _, dir := range dirs {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := remove(filepath.Join(quarantine, dir)); err != nil {
			left++
			switch {
			case errors.Is(err, errFetchScratchWriterUnconfirmed):
				unconfirmed++
			case errors.Is(err, os.ErrPermission):
				permission++
			default:
				other++
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if left == 0 {
		return nil
	}
	// Report only bounded categories, never filesystem names or raw errors.
	causes := fmt.Sprintf("%d writer exit unconfirmed, %d permission denied, %d other", unconfirmed, permission, other)
	if left >= maxQuarantinedFetches {
		return fmt.Errorf("%w: all %d fetch scratch quarantine slots are occupied (%s)", errMaterialize, maxQuarantinedFetches, causes)
	}
	return fmt.Errorf("%w: %d fetch scratch quarantine directories could not be removed (%s)", errMaterialize, left, causes)
}

func (m *Manager) pinFetchObjects(cache string) func(context.Context, string, string) error {
	return func(operationCtx context.Context, candidateSHA, baseSHA string) error {
		if operationCtx.Err() != nil {
			return errMaterialize
		}
		pinCtx := operationCtx
		if deadline, ok := operationCtx.Deadline(); ok {
			// Pinning is advisory. Let a lock wait and bounded child
			// shutdown finish before the fetch's own delivery deadline.
			cutoff := deadline.Add(-fetchProcessWaitDelay - 100*time.Millisecond)
			if !time.Now().Before(cutoff) {
				return nil
			}
			var cancel context.CancelFunc
			pinCtx, cancel = context.WithDeadline(operationCtx, cutoff)
			defer cancel()
		}
		gitDir := "--git-dir=" + cache
		// Fixed private refs let a genuinely new pinned fetch negotiate retained
		// ancestry. They never select source, track a remote branch or store a token.
		for _, pin := range []struct{ ref, sha string }{{"refs/firecontroller/cache/candidate", candidateSHA}, {"refs/firecontroller/cache/base", baseSHA}} {
			current, readErr := m.fetchOutput(pinCtx, cache, "", gitDir, "show-ref", "--verify", "--hash", pin.ref)
			if operationCtx.Err() != nil {
				return errMaterialize
			}
			if pinCtx.Err() != nil {
				break
			}
			if readErr == nil && current == pin.sha {
				continue
			}
			if _, err := m.fetchOutput(pinCtx, cache, "", gitDir, "update-ref", pin.ref, pin.sha); err != nil {
				if operationCtx.Err() != nil {
					return errMaterialize
				}
				// These are negotiation hints only. The exact source
				// objects have already been verified; an unwritable hint
				// must not prevent checkout, and any lock is left alone.
			}
		}
		if operationCtx.Err() != nil {
			return errMaterialize
		}
		return nil
	}
}

func (m *Manager) completeWarmFetchObjects(ctx context.Context, cache, candidateSHA, baseSHA string) bool {
	if privateDirectory(cache, false) != nil || validateFetchCachePackPath(cache) != nil {
		return false
	}
	gitDir := "--git-dir=" + cache
	bare, err := m.fetchOutput(ctx, cache, "", gitDir, "rev-parse", "--is-bare-repository")
	return err == nil && bare == "true" && m.completeFetchObjects(ctx, cache, gitDir, candidateSHA, baseSHA)
}

func (m *Manager) completeFetchObjects(ctx context.Context, cache, gitDir, candidateSHA, baseSHA string) bool {
	shallow, err := m.fetchOutput(ctx, cache, "", gitDir, "rev-parse", "--is-shallow-repository")
	if err != nil || shallow != "false" {
		return false
	}
	for _, sha := range []string{candidateSHA, baseSHA} {
		commit, err := m.fetchOutput(ctx, cache, "", gitDir, "rev-parse", "--verify", sha+"^{commit}")
		if err != nil || commit != sha {
			return false
		}
	}
	// Quiet suppresses object/path output, but --missing=error still verifies
	// reachable blobs as well as commits/trees. No implicit partial-clone fetch.
	_, err = m.fetchOutput(ctx, cache, "", gitDir, "rev-list", "--objects", "--missing=error", "--quiet", candidateSHA, baseSHA)
	return err == nil
}

func validCanonicalRepository(value string) bool {
	if !utf8.ValidString(value) {
		return false
	}
	parts := strings.Split(value, "/")
	if len(parts) != 2 {
		return false
	}
	for _, part := range parts {
		if len(part) < 1 || len(part) > 100 || strings.Trim(part, ".") == "" {
			return false
		}
		for _, r := range part {
			if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '.' || r == '_' || r == '-') {
				return false
			}
		}
	}
	return true
}

func validGitHubToken(token string) bool {
	if len(token) > 256 || !utf8.ValidString(token) {
		return false
	}
	for _, r := range token {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return false
		}
	}
	return true
}

func (m *Manager) fetchOutput(ctx context.Context, directory, token string, args ...string) (string, error) {
	return m.boundedFetchOutput(ctx, directory, token, args...)
}

// scratchFetchOutput reports the bounded invocation result. Physical writer
// custody is a separate witness, and never replaces sealed-copy verification.
func (m *Manager) scratchFetchOutput(ctx context.Context, directory, token string, args ...string) (string, scratchFetchCompletion, error) {
	return m.scratchFetchOutputWithCustody(ctx, directory, token, &fetchScratchCustody{}, args...)
}

func (m *Manager) scratchFetchOutputWithCustody(ctx context.Context, directory, token string, custody *fetchScratchCustody, args ...string) (string, scratchFetchCompletion, error) {
	output, err := m.boundedFetchOutputWithCustody(ctx, directory, token, custody, args...)
	if err != nil || ctx.Err() != nil {
		return "", scratchFetchUnknown, errors.Join(err, ctx.Err())
	}
	return output, scratchFetchCompleted, nil
}

func (m *Manager) boundedFetchOutput(ctx context.Context, directory, token string, args ...string) (string, error) {
	return m.boundedFetchOutputWithCustody(ctx, directory, token, nil, args...)
}

func (m *Manager) boundedFetchOutputWithCustody(ctx context.Context, directory, token string, custody *fetchScratchCustody, args ...string) (string, error) {
	commandCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	fixed := []string{"-c", "core.hooksPath=" + os.DevNull, "-c", "core.fsmonitor=false", "-c", "core.autocrlf=false", "-c", "gc.auto=0", "-c", "maintenance.auto=false", "-c", "credential.helper=", "-c", "http.followRedirects=false", "-c", "fetch.unpackLimit=1", "-c", "pack.writeReverseIndex=false"}
	command := exec.CommandContext(commandCtx, m.git, append(fixed, args...)...)
	command.Dir = directory
	command.Env = append(append([]string(nil), m.env...), "GIT_NO_LAZY_FETCH=1")
	if token != "" {
		basic := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + token))
		command.Env = append(command.Env, "GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=http.extraHeader", "GIT_CONFIG_VALUE_0=Authorization: Basic "+basic)
	}
	command.WaitDelay = fetchProcessWaitDelay

	var stdout bytes.Buffer
	command.Stdout = &boundedWriter{writer: &stdout, remaining: fetchOutputLimit, cancel: cancel}
	command.Stderr = &boundedWriter{writer: ioDiscard{}, remaining: fetchOutputLimit, cancel: cancel}
	var err error
	if custody == nil {
		err = command.Run()
	} else {
		var disposed bool
		var observe func() bool
		disposed, observe, err = runFetchWithObservation(command)
		if !disposed {
			if observe == nil {
				custody.unknown = true
			} else {
				custody.pending = append(custody.pending, observe)
			}
		}
	}
	if err != nil || commandCtx.Err() != nil {
		return "", errMaterialize
	}
	if !utf8.Valid(stdout.Bytes()) {
		return "", errMaterialize
	}
	return strings.TrimSuffix(stdout.String(), "\n"), nil
}

type ioDiscard struct{}

func (ioDiscard) Write(p []byte) (int, error) { return len(p), nil }

// scratchFetchCompletion reports the bounded invocation outcome, not physical
// process-tree disposal. Zero is deliberately unknown; a clean direct-child
// exit by itself is not a license to consume mutable scratch files.
type scratchFetchCompletion uint8

const (
	scratchFetchUnknown scratchFetchCompletion = iota
	scratchFetchCompleted
)

type scratchFetchPlan struct {
	scratchRoot, frozenObjects, packDir string
	repository, candidateSHA, baseSHA   string
	priorCandidate, priorBase           string
	maxPackBytes                        int64
}

type scratchPackPair struct{ pack, index string }

type scratchFetchSteps struct {
	run func(ctx context.Context, directory, token string, args ...string) (string, scratchFetchCompletion, error)
	// Seal copies only candidate pack pairs into a distinct private directory.
	// It returns after closing and verifying those copies, never the source
	// paths in the checkout passed to the Git process.
	seal        func(ctx context.Context, packRoot *os.Root, sealed string) ([]scratchPackPair, error)
	publish     func(ctx context.Context, packDir, pack, index string, maxBytes int64, verify func(context.Context, string, string) error) error
	verifyPair  func(ctx context.Context, pack, index string) error
	verifyExact func(ctx context.Context, candidate, base string) error
	updatePins  func(ctx context.Context, candidate, base string) error
}

// provisionFetchScratch sequences closed-copy, exact verification, and publication. Callers must hold
// the fetch gate and provide one existing operation deadline throughout.
// A caller must only supply previously verified immutable objects as
// alternates. The operator-provided Git executable remains trusted; the
// alternates configuration is not an operating-system permission boundary.
//
// Production callers defer cleanup of the unique parent after this returns.
// Neither cache nor workspaces references it; only independently verified
// copies from the sealed view can be published.
func provisionFetchScratch(ctx context.Context, p scratchFetchPlan, token string, steps scratchFetchSteps) error {
	if ctx == nil || steps.run == nil || steps.seal == nil || steps.publish == nil ||
		steps.verifyPair == nil || steps.verifyExact == nil || steps.updatePins == nil ||
		!validCanonicalRepository(p.repository) || !validSHA(p.candidateSHA) || !validSHA(p.baseSHA) ||
		!validGitHubToken(token) || p.maxPackBytes <= 0 || !filepath.IsAbs(p.scratchRoot) ||
		!filepath.IsAbs(p.packDir) || fetchPathsOverlap(p.scratchRoot, p.packDir) ||
		p.frozenObjects != "" && (!validFetchAlternatePath(p.frozenObjects) || fetchPathsOverlap(p.scratchRoot, p.frozenObjects)) ||
		p.priorCandidate != "" && !validSHA(p.priorCandidate) || p.priorBase != "" && !validSHA(p.priorBase) ||
		p.frozenObjects == "" && (p.priorCandidate != "" || p.priorBase != "") {
		return errConfiguration
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := privateDirectory(p.scratchRoot, false); err != nil {
		return err
	}
	scratch, err := os.MkdirTemp(p.scratchRoot, ".fetch-")
	if err != nil {
		return sealedFetchSetupError(ctx, err)
	}
	// Keep sealing tied to the directory created by this attempt.
	scratchRoot, err := os.OpenRoot(scratch)
	if err != nil {
		return errMaterialize
	}
	defer scratchRoot.Close()
	// Pin the freshly created pack directory before invoking any Git writer.
	// Sealing must not resolve the writer's pack path after it has run.
	packPath := filepath.Join("objects", "pack")
	if err := scratchRoot.MkdirAll(packPath, 0o700); err != nil {
		return sealedFetchSetupError(ctx, err)
	}
	packRoot, err := scratchRoot.OpenRoot(packPath)
	if err != nil {
		return errMaterialize
	}
	defer packRoot.Close()
	run := func(secret string, args ...string) (string, error) {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		output, completion, err := steps.run(ctx, scratch, secret, args...)
		if ctx.Err() != nil || err != nil || completion != scratchFetchCompleted {
			return "", errors.Join(errMaterialize, ctx.Err())
		}
		return output, nil
	}
	if _, err := run("", "init", "--bare", "--template=", "--", scratch); err != nil {
		return err
	}
	if p.frozenObjects != "" {
		if err := writeFetchScratchAlternate(scratch, p.frozenObjects); err != nil {
			return sealedFetchSetupError(ctx, err)
		}
	}
	gitDir := "--git-dir=" + scratch
	for _, pin := range []struct{ ref, sha string }{
		{"refs/firecontroller/cache/candidate", p.priorCandidate}, {"refs/firecontroller/cache/base", p.priorBase},
	} {
		if pin.sha != "" {
			if _, err := run("", gitDir, "update-ref", pin.ref, pin.sha); err != nil {
				return err
			}
		}
	}

	remote := "https://github.com/" + p.repository + ".git"
	fetchArgs := []string{gitDir, "fetch", "--no-tags", "--no-recurse-submodules", "--no-write-fetch-head"}
	for _, tip := range []string{p.priorCandidate, p.priorBase} {
		if tip != "" {
			fetchArgs = append(fetchArgs, "--negotiation-tip="+tip)
		}
	}
	if _, err := run(token, append(fetchArgs, "--", remote, p.candidateSHA, p.baseSHA)...); err != nil {
		return err
	}
	if err := checkFetchObjectClosure(func(args ...string) (string, error) {
		return run("", args...)
	}, scratch, p.candidateSHA, p.baseSHA); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	sealed, err := os.MkdirTemp(p.scratchRoot, ".sealed-fetch-")
	if err != nil {
		return sealedFetchSetupError(ctx, err)
	}
	pairs, err := steps.seal(ctx, packRoot, sealed)
	if ctx.Err() != nil || err != nil {
		return errors.Join(errMaterialize, err, ctx.Err())
	}
	// Validate the entire handoff before publishing a single pair. The
	// publisher must independently authenticate opened/closed copies; lexical
	// containment here is only the path-level precondition.
	for _, pair := range pairs {
		if filepath.Dir(pair.pack) != sealed || pair.pack != filepath.Join(sealed, filepath.Base(pair.pack)) ||
			filepath.Dir(pair.index) != sealed || pair.index != filepath.Join(sealed, filepath.Base(pair.index)) || pair.pack == pair.index {
			return errVerification
		}
	}
	for _, pair := range pairs {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := steps.publish(ctx, p.packDir, pair.pack, pair.index, p.maxPackBytes, steps.verifyPair); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := steps.verifyExact(ctx, p.candidateSHA, p.baseSHA); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return steps.updatePins(ctx, p.candidateSHA, p.baseSHA)
}

// The alternates record is one filesystem path on one line.
func validFetchAlternatePath(path string) bool {
	return filepath.IsAbs(path) && !strings.ContainsAny(path, "\r\n\x00")
}

var errFetchScratchDiskFull = errors.New("review fetch volume lacks space for the scratch directory")
var errFetchProbeDiskFull = errors.New("review fetch volume lacks space for the hard-link probe")

func fetchLinkProbeError(err error) error {
	if fetchDiskFull(err) {
		return errors.Join(errMaterialize, errFetchProbeDiskFull)
	}
	return errConfiguration
}

// Check each component before object inspection or the link probe.
// Git creates these children itself; they need not have the private root's mode.
func validateFetchCachePackPath(cache string) error {
	objects := filepath.Join(cache, "objects")
	for _, path := range []string{objects, filepath.Join(objects, "pack")} {
		info, err := os.Lstat(path)
		if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return errConfiguration
		}
	}
	return nil
}

// qualifyFetchLinks checks the actual primitive required for publication.
// The probe uses unique private names, never a Git-discoverable pack name.
func qualifyFetchLinks(sourceDir, destinationDir string) error {
	return qualifyFetchLinksWithCreate(sourceDir, destinationDir, os.CreateTemp)
}

func qualifyFetchLinksWithCreate(sourceDir, destinationDir string, createTemp func(string, string) (*os.File, error)) error {
	for _, dir := range []string{sourceDir, destinationDir} {
		info, err := os.Lstat(dir)
		if err != nil || !info.IsDir() {
			return errConfiguration
		}
	}
	// This exact private destination name is reserved for the probe under
	// the owning fetch lease. Recover it after an interrupted invocation;
	// never sweep directory prefixes or remove unknown contents.
	destination := filepath.Join(destinationDir, ".firecontroller-link-probe")
	if err := recoverFetchLinkProbe(destination); err != nil {
		return err
	}
	probe, err := createTemp(sourceDir, ".link-probe-")
	if err != nil {
		return fetchLinkProbeError(err)
	}
	name := probe.Name()
	closeErr := probe.Close()
	if closeErr != nil {
		_ = os.Remove(name)
		return fetchLinkProbeError(closeErr)
	}
	if err := os.Mkdir(destination, 0o700); err != nil {
		_ = os.Remove(name)
		return fetchLinkProbeError(err)
	}
	target := filepath.Join(destination, "probe")
	linkErr := os.Link(name, target)
	var unlinkErr error
	if linkErr == nil {
		unlinkErr = os.Remove(target)
	}
	destErr := os.Remove(destination)
	sourceErr := os.Remove(name)
	if probeErr := errors.Join(linkErr, unlinkErr, destErr, sourceErr); fetchDiskFull(probeErr) {
		return fetchLinkProbeError(probeErr)
	}
	if linkErr != nil {
		return fmt.Errorf("%w: review fetch scratch and cache packs must support hard links between them", errConfiguration)
	}
	if errors.Join(unlinkErr, destErr, sourceErr) != nil {
		return errConfiguration
	}
	return nil
}

func recoverFetchLinkProbe(path string) error {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil || privateDirectory(path, false) != nil {
		return errConfiguration
	}
	root, err := os.OpenRoot(path)
	if err != nil {
		return errConfiguration
	}
	if opened, err := root.Stat("."); err != nil || !os.SameFile(info, opened) {
		_ = root.Close()
		return errConfiguration
	}
	dir, err := root.Open(".")
	if err != nil {
		_ = root.Close()
		return errConfiguration
	}
	entries, readErr := dir.ReadDir(2)
	if err := dir.Close(); err != nil || readErr != nil && !errors.Is(readErr, io.EOF) ||
		len(entries) > 1 || len(entries) == 1 && (entries[0].Name() != "probe" || !entries[0].Type().IsRegular()) {
		_ = root.Close()
		return errConfiguration
	}
	if len(entries) == 1 {
		if err := root.Remove("probe"); err != nil {
			_ = root.Close()
			return errConfiguration
		}
	}
	now, statErr := os.Lstat(path)
	closeErr := root.Close()
	if statErr != nil || closeErr != nil || !os.SameFile(info, now) || os.Remove(path) != nil {
		return errConfiguration
	}
	return nil
}

func writeFetchScratchAlternate(scratch, objects string) error {
	root, err := os.OpenRoot(scratch)
	if err != nil {
		return err
	}
	defer root.Close()
	f, err := root.OpenFile("objects/info/alternates", os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = io.WriteString(f, filepath.ToSlash(objects)+"\n")
	return errors.Join(err, f.Close())
}

func fetchPathsOverlap(a, b string) bool {
	within := func(root, child string) bool {
		r, err := filepath.Rel(root, child)
		return err == nil && r != ".." && !strings.HasPrefix(r, ".."+string(filepath.Separator))
	}
	return within(a, b) || within(b, a)
}

func checkFetchObjectClosure(output func(...string) (string, error), directory, candidate, base string) error {
	gitDir := "--git-dir=" + directory
	for _, check := range []struct {
		args []string
		want string
	}{
		{[]string{"rev-parse", "--is-bare-repository"}, "true"},
		{[]string{"rev-parse", "--is-shallow-repository"}, "false"},
		{[]string{"rev-parse", "--verify", candidate + "^{commit}"}, candidate},
		{[]string{"rev-parse", "--verify", base + "^{commit}"}, base},
	} {
		value, err := output(append([]string{gitDir}, check.args...)...)
		if err != nil {
			return err
		}
		if value != check.want {
			return errMaterialize
		}
	}
	if _, err := output(gitDir, "rev-list", "--objects", "--missing=error", "--quiet", candidate, base); err != nil {
		return err
	}
	return nil
}
