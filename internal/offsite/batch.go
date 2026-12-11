package offsite

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/benhook1013/FireController/internal/backup"
	"github.com/benhook1013/FireController/internal/backupphase"
	"github.com/benhook1013/FireController/internal/core"
	"github.com/benhook1013/FireController/internal/strictjson"
)

// BatchConfig explicitly opts a finite set of destinations into serial work.
// Destination configurations and their durable ownership ledgers stay separate.
type BatchConfig struct {
	PhaseLease   string   `json:"phase_lease,omitempty"`
	Version      int      `json:"version"`
	StateDir     string   `json:"state_dir"`
	Configs      []string `json:"configs"`
	MinFreeBytes int64    `json:"min_free_bytes"`
	configPath   string
}
type BatchDestinationResult struct {
	Index  int    `json:"index"`
	Result Result `json:"result"`
	Reason string `json:"reason,omitempty"`
}
type BatchResult struct {
	Destinations []BatchDestinationResult `json:"destinations"`
}

type batchPreparation struct {
	destination int
	work        string
	archive     string
	selected    *backup.Summary
	receipt     *Receipt
	floor       int64
	space       func(string) (uint64, error)
	verified    map[Receipt]bool
}

func (p *batchPreparation) selectSource(ctx context.Context, c Config) (backup.Summary, error) {
	if ctx.Err() != nil {
		return backup.Summary{}, failure("offsite_cancelled")
	}
	if p.selected != nil {
		return *p.selected, nil
	}
	finish := beginBatchPhase(ctx, p.destination, "source_inspection")
	s, err := newest(ctx, c)
	finish(err)
	if err != nil {
		return s, err
	}
	p.selected = &s
	return s, nil
}
func (p *batchPreparation) linkArchive(ctx context.Context, s backup.Summary, target string, c Config) (Receipt, error) {
	archive := p.archive
	if p.receipt == nil {
		if err := p.admit(p.work, c.MaxBundleBytes); err != nil {
			return Receipt{}, err
		}
		attempt, err := os.MkdirTemp(p.work, "archive-")
		if err != nil {
			return Receipt{}, failure("offsite_storage_unavailable")
		}
		// Use a new exclusive name for each attempt. Cleanup refusal cannot
		// make the next eligible destination reuse the abandoned filename.
		defer func() {
			if p.receipt == nil {
				_ = os.RemoveAll(attempt)
			}
		}()
		archive = filepath.Join(attempt, "shared.tar.gz")
		finishPack := beginBatchPhase(ctx, p.destination, "archive_pack")
		r, err := packVerified(ctx, s, archive, c)
		finishPack(err)
		if err != nil {
			return r, err
		}
		stage, err := os.MkdirTemp(attempt, "inspect-")
		if err != nil {
			return Receipt{}, failure("offsite_storage_unavailable")
		}
		finishValidation := beginBatchPhase(ctx, p.destination, "archive_validation")
		err = p.validateArchive(ctx, archive, stage, r, c)
		finishValidation(err)
		cleanup := os.RemoveAll(stage)
		if err != nil {
			return Receipt{}, err
		}
		if cleanup != nil {
			return Receipt{}, failure("offsite_storage_unavailable")
		}
		p.archive, p.receipt = archive, &r
	}
	if ctx.Err() != nil {
		return Receipt{}, failure("offsite_cancelled")
	}
	// A hard link is the destination's durable reference. Renaming/removing one
	// provider's spool never removes another provider's pending bytes. Fail closed
	// across filesystems rather than silently multiplying archive storage.
	if os.Link(archive, target) != nil || syncDir(filepath.Dir(target)) != nil {
		return Receipt{}, failure("offsite_storage_unavailable")
	}
	return *p.receipt, nil
}
func pathsOverlap(a, b string) bool {
	return pathsOverlapResolved(a, b, resolveBatchPrefix, resolveBatchPrefix)
}

// Only the configured source may be a dangling symlink. Read its target
// and prove it disjoint without weakening validation of mutation paths.
func sourcePathOverlaps(source, other string) bool {
	return pathsOverlapResolved(source, other, resolveSourcePrefix, resolveBatchPrefix)
}

func resolveSourcePrefix(path string) (string, bool) {
	if resolved, ok := resolveBatchPrefix(path); ok {
		return resolved, true
	}
	target, err := os.Readlink(path)
	if err != nil {
		return "", false
	}
	// Leading current-directory components are relative to the link's
	// parent. Don't strip one if the remainder could change the volume
	// or turn into an absolute path.
	for len(target) > 2 && target[0] == '.' && os.IsPathSeparator(target[1]) &&
		!os.IsPathSeparator(target[2]) && filepath.VolumeName(target[2:]) == "" {
		target = target[2:]
	}
	// Removing only trailing separators preserves the directory target.
	for len(target) > len(filepath.VolumeName(target))+1 && os.IsPathSeparator(target[len(target)-1]) {
		target = target[:len(target)-1]
	}
	if target != filepath.Clean(target) {
		return "", false
	}
	if !filepath.IsAbs(target) {
		parent, err := filepath.EvalSymlinks(filepath.Dir(path))
		if err != nil {
			return "", false
		}
		target = filepath.Join(parent, target)
	}
	// No recursive interpretation of another dangling link or cycle.
	// The current supported case is the original link to a removed volume.
	return resolveBatchPrefix(filepath.Clean(target))
}

func pathsOverlapResolved(a, b string, resolveA, resolveB func(string) (string, bool)) bool {
	if a == "" || b == "" {
		return false
	}
	if pathWithin(a, b) || pathWithin(b, a) {
		return true
	}
	a, okA := resolveA(a)
	b, okB := resolveB(b)
	if !okA || !okB {
		// An unresolved alias is not proof that scratch and operator data are disjoint.
		return true
	}
	if pathWithin(a, b) || pathWithin(b, a) {
		return true
	}
	// Existing case aliases (and other aliases to the same inode) can have
	// different string spellings. Compare actual existing path ancestors.
	aa, bb := pathAncestors(a), pathAncestors(b)
	for i, x := range aa {
		for j, y := range bb {
			if !os.SameFile(x.info, y.info) {
				continue
			}
			if pathWithin(x.tail, y.tail) || pathWithin(y.tail, x.tail) {
				return true
			}
			// Uncreated names reveal no lookup semantics. Linux can
			// case-fold per directory, so only trust real identity and
			// conservatively reject case aliases at either unresolved
			// boundary. Known distinct existing ancestors stay distinct.
			if (i == 0 && x.missing || j == 0 && y.missing) &&
				(foldedPathWithin(x.tail, y.tail) || foldedPathWithin(y.tail, x.tail)) {
				return true
			}
		}
	}
	return false
}

func resolveBatchPrefix(path string) (string, bool) {
	var tail []string
	for {
		resolved, err := filepath.EvalSymlinks(path)
		if err == nil {
			for i := len(tail) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, tail[i])
			}
			return resolved, true
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", false
		}
		if _, statErr := os.Lstat(path); !errors.Is(statErr, os.ErrNotExist) {
			return "", false
		}
		parent := filepath.Dir(path)
		if parent == path {
			return "", false
		}
		tail = append(tail, filepath.Base(path))
		path = parent
	}
}

func pathWithin(path, root string) bool {
	if root == "." || path == root {
		return true
	}
	if !strings.HasSuffix(root, string(filepath.Separator)) {
		root += string(filepath.Separator)
	}
	return strings.HasPrefix(path, root)
}

// Compare whole path components, not a byte prefix: Unicode case-equivalent
// components can contain different byte counts.
func foldedPathWithin(path, root string) bool {
	if root == "." {
		return true
	}
	path, root = filepath.ToSlash(path), filepath.ToSlash(root)
	for {
		part, pathTail, pathMore := strings.Cut(path, "/")
		expected, rootTail, rootMore := strings.Cut(root, "/")
		if !strings.EqualFold(part, expected) {
			return false
		}
		if !rootMore {
			return true
		}
		if !pathMore {
			return false
		}
		path, root = pathTail, rootTail
	}
}

type existingAncestor struct {
	info    os.FileInfo
	tail    string
	missing bool
}

func pathAncestors(path string) []existingAncestor {
	var out []existingAncestor
	missing := false
	for parent := path; ; parent = filepath.Dir(parent) {
		if info, err := os.Stat(parent); err == nil {
			// dir and path came from the same clean absolute path.
			tail, _ := filepath.Rel(parent, path)
			out = append(out, existingAncestor{info, tail, missing})
		} else {
			missing = true
		}
		if filepath.Dir(parent) == parent {
			return out
		}
	}
}

// LoadBatchConfiguration reads the batch and its provider configurations using
// the same validation as PushBatch, without creating directories, acquiring
// locks, reading credential contents, executing transports or contacting remotes.
// Returned paths describe dependencies, not verified executable provenance or
// recovery compatibility. Callers must not treat this as installation readiness.
func LoadBatchConfiguration(path string) (BatchConfig, []Config, error) {
	b, configs, err := loadBatchConfiguration(path)
	if err != nil {
		return BatchConfig{}, nil, err
	}
	if err := validateBatchConfiguration(b, configs); err != nil {
		return BatchConfig{}, nil, err
	}
	return b, configs, nil
}

// loadBatchConfiguration preserves runtime parsing before context admission;
// cross-configuration validation follows the context check in pushBatch.
func loadBatchConfiguration(path string) (BatchConfig, []Config, error) {
	var b BatchConfig
	if !absolute(path) {
		return BatchConfig{}, nil, failure("offsite_configuration_invalid")
	}
	raw, err := privateRead(path, 16<<10)
	if err != nil {
		return BatchConfig{}, nil, err
	}
	if strictjson.Decode(raw, &b) != nil || b.Version != 1 || !absolute(b.StateDir) || len(b.Configs) < 1 || len(b.Configs) > 8 || b.MinFreeBytes <= 0 || b.MinFreeBytes > maxBundleBytes || pathsOverlap(b.StateDir, path) {
		return BatchConfig{}, nil, failure("offsite_configuration_invalid")
	}
	b.configPath = path
	configs := make([]Config, len(b.Configs))
	for i, path := range b.Configs {
		if !absolute(path) {
			return BatchConfig{}, nil, failure("offsite_configuration_invalid")
		}
		c, e := loadConfig(path)
		if e != nil {
			return BatchConfig{}, nil, e
		}
		configs[i] = c
	}
	return b, configs, nil
}
func PushBatch(ctx context.Context, path string) (BatchResult, error) {
	b, configs, err := loadBatchConfiguration(path)
	if err != nil {
		return BatchResult{}, err
	}
	return pushBatch(ctx, b, configs, nil)
}

// canonicalBatchWorkspaceOwner binds shared scratch to the full destination set without
// changing per-destination bindings or the requested execution order.
func canonicalBatchWorkspaceOwner(b BatchConfig, configs []Config) Config {
	members := make([][3]string, len(configs))
	for i, c := range configs {
		members[i] = [3]string{b.Configs[i], binding(c), c.StateDir}
	}
	sort.Slice(members, func(i, j int) bool { return members[i][0] < members[j][0] })
	body, _ := json.Marshal(members)
	sum := sha256.Sum256(body)
	return Config{StateDir: b.StateDir, InstanceID: configs[0].InstanceID, SourceRoot: configs[0].SourceRoot, Remote: "batch-v2:" + hex.EncodeToString(sum[:])}
}

func legacyBatchWorkspaceOwner(paths []string, first Config) string {
	body, _ := json.Marshal(paths)
	sum := sha256.Sum256(body)
	first.Remote = "batch:" + hex.EncodeToString(sum[:])
	return binding(first)
}

// The v1 marker used the original order and first destination credential
// path. Verify exact published markers for the same enrolled paths, at most
// eight factorial candidates under the existing batch lock. Never use this
// proof for a partial marker, a different destination set, or a ledger.
func ownsLegacyBatchWorkspace(ctx context.Context, paths []string, configs []Config, owner string) bool {
	if len(paths) == 0 || len(paths) > 8 || len(configs) != len(paths) || len(owner) != sha256.Size*2 {
		return false
	}
	order := append([]string(nil), paths...)
	var match func(int, Config) bool
	match = func(start int, first Config) bool {
		if ctx.Err() != nil {
			return false
		}
		if start == len(order) {
			return owner == legacyBatchWorkspaceOwner(order, first)
		}
		for i := start; i < len(order); i++ {
			order[start], order[i] = order[i], order[start]
			if match(start+1, first) {
				return true
			}
			order[start], order[i] = order[i], order[start]
		}
		return false
	}
	for i, first := range configs {
		order[0], order[i] = order[i], order[0]
		if match(1, first) {
			return true
		}
		order[0], order[i] = order[i], order[0]
	}
	return false
}

// validateBatchConfiguration is shared by read-only inspection and execution.
func validateBatchConfiguration(b BatchConfig, configs []Config) error {
	if len(configs) == 0 || len(configs) > 8 || len(configs) != len(b.Configs) || !absolute(b.StateDir) || b.MinFreeBytes <= 0 || b.MinFreeBytes > maxBundleBytes {
		return failure("offsite_configuration_invalid")
	}
	for i, c := range configs {
		if c.SourceRoot != configs[0].SourceRoot || c.InstanceID != configs[0].InstanceID || c.MaxBundleBytes != configs[0].MaxBundleBytes || sourcePathOverlaps(c.SourceRoot, b.StateDir) || pathsOverlap(b.StateDir, c.StateDir) || pathsOverlap(b.StateDir, b.Configs[i]) || pathsOverlap(b.StateDir, c.RcloneConfig) || pathsOverlap(b.StateDir, c.RcloneBinary) {
			return failure("offsite_configuration_invalid")
		}
		for j := 0; j < i; j++ {
			if pathsOverlap(c.StateDir, configs[j].StateDir) || binding(c) == binding(configs[j]) || sameRemoteCredential(c, configs[j]) {
				return failure("offsite_configuration_invalid")
			}
		}
	}
	// Every mutable workspace must be disjoint from every protected input,
	// not just its own configuration. A provider can otherwise reclaim another
	// provider's credentials (or the top-level batch config) before using them.
	mutable := []string{b.StateDir}
	protected := append([]string{}, b.Configs...)
	if b.configPath != "" {
		protected = append(protected, b.configPath)
	}
	for _, c := range configs {
		mutable = append(mutable, c.StateDir)
		protected = append(protected, c.RcloneConfig, c.RcloneBinary)
	}
	for _, dir := range mutable {
		for _, path := range protected {
			if pathsOverlap(dir, path) {
				return failure("offsite_configuration_invalid")
			}
		}
	}
	if b.PhaseLease != "" {
		if backupphase.ValidatePath(b.PhaseLease) != nil {
			return failure("offsite_configuration_invalid")
		}
		if sourcePathOverlaps(configs[0].SourceRoot, b.PhaseLease) {
			return failure("offsite_configuration_invalid")
		}
		for _, input := range append(mutable, protected...) {
			if pathsOverlap(input, b.PhaseLease) {
				return failure("offsite_configuration_invalid")
			}
		}
	}
	return nil
}

// A credential-file alias must not create a second ownership ledger for the
// same selector. Keep the persisted binding keyed by its original path.
func sameRemoteCredential(a, b Config) bool {
	an, ap, aok := strings.Cut(a.Remote, ":")
	bn, bp, bok := strings.Cut(b.Remote, ":")
	if !aok || !bok || an != bn || !strings.EqualFold(ap, bp) {
		return false
	}
	ai, ae := os.Stat(a.RcloneConfig)
	bi, be := os.Stat(b.RcloneConfig)
	return ae == nil && be == nil && ai.Mode().IsRegular() && bi.Mode().IsRegular() && os.SameFile(ai, bi)
}

func pushBatch(ctx context.Context, b BatchConfig, configs []Config, transports []transport) (BatchResult, error) {
	return pushBatchWithSpace(ctx, b, configs, transports, availableBytes)
}

func pushBatchWithSpace(ctx context.Context, b BatchConfig, configs []Config, transports []transport, space func(string) (uint64, error)) (BatchResult, error) {
	var result BatchResult
	if space == nil {
		space = availableBytes
	}
	if ctx == nil || ctx.Err() != nil {
		return result, failure("offsite_cancelled")
	}
	if err := validateBatchConfiguration(b, configs); err != nil {
		return result, err
	}
	// One group owns preparation and serial verification. Old independent timer
	// units must be drained before enabling this command; their per-destination
	// locks remain an additional guard, not a global resource reservation.
	if err := privateDir(b.StateDir, true); err != nil {
		return result, err
	}
	lockPath := filepath.Join(b.StateDir, "batch.lock")
	if info, err := os.Lstat(lockPath); err == nil && !info.Mode().IsRegular() {
		return result, failure("offsite_state_invalid")
	}
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return result, failure("offsite_storage_unavailable")
	}
	defer f.Close()
	if err := validateBatchLeaseIdentity(b.PhaseLease, f, configs); err != nil {
		return result, err
	}
	// Preserve immediate refusal for an active batch without holding the lock
	// while waiting on an unrelated storage producer. Reacquire after the wait.
	if lock(f) != nil {
		return result, failure("offsite_busy")
	}
	if err := unlock(f); err != nil {
		return result, failure("offsite_storage_unavailable")
	}
	ctx, cancel := context.WithTimeout(ctx, 24*time.Hour)
	defer cancel()
	release, leaseErr := backupphase.Acquire(ctx, b.PhaseLease)
	if leaseErr != nil {
		if ctx.Err() != nil {
			return result, failure("offsite_cancelled")
		}
		return result, failure("offsite_storage_unavailable")
	}
	defer release()
	if err := validateBatchLeaseIdentity(b.PhaseLease, f, configs); err != nil {
		return result, err
	}
	if lock(f) != nil {
		return result, failure("offsite_busy")
	}
	marker := canonicalBatchWorkspaceOwner(b, configs)
	legacy := legacyBatchWorkspaceOwner(b.Configs, configs[0])
	if ctx.Err() != nil {
		return result, failure("offsite_cancelled")
	}
	if err := reclaimWorkspace(marker.StateDir, binding(marker), legacy, func(owner string) bool {
		return ownsLegacyBatchWorkspace(ctx, b.Configs, configs, owner)
	}); err != nil {
		if ctx.Err() != nil {
			return result, failure("offsite_cancelled")
		}
		return result, err
	}
	if err := checkBatchHeadroom(space, b.StateDir, b.MinFreeBytes, 0); err != nil {
		var ce *core.Error
		if !errors.As(err, &ce) || ce.Code != "offsite_storage_headroom" {
			return result, err
		}
		// A crashed destination may share this volume. Reclaim only owned
		// interrupted work under one destination lock at a time. Busy or
		// unrecognized work stays intact and will be reported when visited.
		for _, c := range configs {
			if ctx.Err() != nil {
				return result, failure("offsite_cancelled")
			}
			_ = reclaimInterruptedDestination(ctx, c)
		}
		if ctx.Err() != nil {
			return result, failure("offsite_cancelled")
		}
		if err := checkBatchHeadroom(space, b.StateDir, b.MinFreeBytes, 0); err != nil {
			return result, err
		}
	}
	work, err := createWork(marker)
	if err != nil {
		return result, err
	}
	defer os.RemoveAll(work)
	shared := &batchPreparation{work: work, floor: b.MinFreeBytes, space: space}
	failed := false
	for i, c := range configs {
		if ctx.Err() != nil {
			return result, failure("offsite_cancelled")
		}
		var tr transport
		if transports != nil {
			tr = transports[i]
		}
		shared.destination = i
		finish := beginBatchPhase(ctx, i, "destination")
		r, e := pushPrepared(ctx, c, tr, shared)
		finish(e)
		item := BatchDestinationResult{Index: i, Result: r}
		if e != nil {
			failed = true
			item.Reason = "offsite_failed"
			var ce *core.Error
			if errors.As(e, &ce) {
				item.Reason = ce.Code
			}
		}
		result.Destinations = append(result.Destinations, item)
		if ctx.Err() != nil {
			return result, failure("offsite_cancelled")
		}
	}
	if failed {
		return result, failure("offsite_batch_failed")
	}
	return result, nil
}

// The optional phase lease must be independent of the mutation locks.
func validateBatchLeaseIdentity(phase string, batch *os.File, configs []Config) error {
	if phase == "" {
		return nil
	}
	lease, err := os.Lstat(phase)
	if err != nil {
		return failure("offsite_storage_unavailable")
	}
	batchInfo, err := batch.Stat()
	if err != nil {
		return failure("offsite_storage_unavailable")
	}
	if os.SameFile(lease, batchInfo) {
		return failure("offsite_configuration_invalid")
	}
	for _, c := range configs {
		destination, err := os.Lstat(filepath.Join(c.StateDir, "transfer.lock"))
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return failure("offsite_storage_unavailable")
		}
		if os.SameFile(lease, destination) {
			return failure("offsite_configuration_invalid")
		}
	}
	return nil
}

// Prospective phase admission, not an atomic reservation against unrelated
// writers. Already allocated shared and pending archives are in available space.
func checkBatchHeadroom(space func(string) (uint64, error), path string, floor, bound int64) error {
	available, err := space(path)
	if err != nil {
		return failure("offsite_storage_unavailable")
	}
	if bound < 0 || bound > 2*maxBundleBytes || available < uint64(floor)+uint64(bound) {
		return failure("offsite_storage_headroom")
	}
	return nil
}
