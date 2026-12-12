package reviewworkspace

import (
	"bytes"
	"context"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

const changedFilesOutputLimit = 8 << 20
const changedFilesCountLimit = 10000

// ChangedFileCoverage records how provider path claims relate to the owned
// comparison. Unavailable means Git/workspace proof could not be completed;
// invalid means the source was verified but the claims were empty, duplicated
// or outside the comparison.
type ChangedFileCoverage uint8

const (
	ChangedFileCoverageUnavailable ChangedFileCoverage = iota
	ChangedFileCoverageInvalid
	ChangedFileCoveragePartial
	ChangedFileCoverageComplete
)

// ChangedFiles returns the complete portable source paths in the admitted
// merge-base-to-candidate comparison. It does not establish review coverage.
func (m *Manager) ChangedFiles(ctx context.Context, w Workspace) ([]string, error) {
	if m == nil || ctx == nil {
		return nil, errInput
	}
	ctx, cancel := context.WithTimeout(ctx, materializationBudget)
	defer cancel()
	if err := m.verify(ctx, w); err != nil {
		return nil, err
	}
	paths, err := m.collectChangedPaths(ctx, w)
	if err != nil {
		return nil, err
	}
	if err := m.verify(ctx, w); err != nil {
		return nil, err
	}
	return paths, nil
}

// collectChangedPaths reads only the pinned comparison. The caller must
// verify the workspace before collecting and after its last comparison read.
func (m *Manager) collectChangedPaths(ctx context.Context, w Workspace) ([]string, error) {
	var output bytes.Buffer
	if err := m.run(ctx, w.Directory, &output, changedFilesOutputLimit, "diff", "--no-ext-diff", "--no-textconv", "--ignore-submodules=none", "--no-renames", "--name-only", "-z", w.MergeBaseSHA, w.CandidateSHA, "--"); err != nil {
		return nil, err
	}
	return parseChangedPaths(output.Bytes())
}

// ReviewFileCount counts a Git-detected rename once for the review budget,
// using Git's standard 50-percent similarity threshold explicitly.
// ChangedFiles remains the complete, independently validated old/new path set;
// neither this count nor rename detection changes the canonical patch anchor.
func (m *Manager) ReviewFileCount(ctx context.Context, w Workspace) (int64, error) {
	if m == nil || ctx == nil {
		return 0, errInput
	}
	ctx, cancel := context.WithTimeout(ctx, materializationBudget)
	defer cancel()
	if err := m.verify(ctx, w); err != nil {
		return 0, err
	}
	raw, err := m.collectChangedPaths(ctx, w)
	if err != nil {
		return 0, err
	}
	// With fewer than two distinct paths the raw read is the last one.
	// Otherwise reviewPaths verifies after the rename-aware read.
	if len(raw) < 2 {
		if err := m.verify(ctx, w); err != nil {
			return 0, err
		}
		if err := ctx.Err(); err != nil {
			return 0, &operationalError{err}
		}
		return int64(len(raw)), nil
	}
	logical, err := m.reviewPaths(ctx, w, raw)
	if err != nil {
		return 0, err
	}
	if err := ctx.Err(); err != nil {
		return 0, &operationalError{err}
	}
	return int64(len(logical)), nil
}

// CoversChangedFiles checks complete raw coverage, allowing only the old side
// of a materialized Git-detected rename to be omitted. Claims cannot introduce
// paths, repeat paths or omit any remaining new, modified or deleted path.
func (m *Manager) CoversChangedFiles(ctx context.Context, w Workspace, claims []string) (bool, error) {
	coverage, err := m.QualifyChangedFileCoverage(ctx, w, claims)
	return coverage == ChangedFileCoverageComplete, err
}

// QualifyChangedFileCoverage distinguishes complete raw/logical comparison
// coverage from a positive proper subset of the verified raw path set. It
// never accepts duplicate or foreign claims. Source/workspace failures are
// returned as unavailable with an error; invalid claims return invalid without
// an error so callers can retain them as an ordinary failed capture.
func (m *Manager) QualifyChangedFileCoverage(ctx context.Context, w Workspace, claims []string) (ChangedFileCoverage, error) {
	if m == nil || ctx == nil {
		return ChangedFileCoverageUnavailable, errInput
	}
	ctx, cancel := context.WithTimeout(ctx, materializationBudget)
	defer cancel()
	if err := m.verify(ctx, w); err != nil {
		return ChangedFileCoverageUnavailable, err
	}
	afterRawRead := func(result ChangedFileCoverage) (ChangedFileCoverage, error) {
		if err := m.verify(ctx, w); err != nil {
			return ChangedFileCoverageUnavailable, err
		}
		return changedFileCoverageResult(ctx, result)
	}
	raw, err := m.collectChangedPaths(ctx, w)
	if err != nil {
		return ChangedFileCoverageUnavailable, err
	}
	if len(raw) == 0 || len(claims) == 0 || len(claims) > len(raw) {
		return afterRawRead(ChangedFileCoverageInvalid)
	}
	allowed := make(map[string]struct{}, len(raw))
	for _, path := range raw {
		allowed[path] = struct{}{}
	}
	seen := make(map[string]struct{}, len(claims))
	for _, path := range claims {
		if _, ok := allowed[path]; !ok {
			return afterRawRead(ChangedFileCoverageInvalid)
		}
		if _, ok := seen[path]; ok {
			return afterRawRead(ChangedFileCoverageInvalid)
		}
		seen[path] = struct{}{}
	}
	// Exact coverage needs no rename read. For a subset, reviewPaths verifies
	// after its read, so there is no intermediate full workspace check.
	if len(seen) == len(raw) {
		return afterRawRead(ChangedFileCoverageComplete)
	}
	logical, err := m.reviewPaths(ctx, w, raw)
	if err != nil {
		return ChangedFileCoverageUnavailable, err
	}
	if err := ctx.Err(); err != nil {
		return ChangedFileCoverageUnavailable, &operationalError{err}
	}
	for _, path := range logical {
		if _, ok := seen[path]; !ok {
			return changedFileCoverageResult(ctx, ChangedFileCoveragePartial)
		}
	}
	return changedFileCoverageResult(ctx, ChangedFileCoverageComplete)
}

func changedFileCoverageResult(ctx context.Context, result ChangedFileCoverage) (ChangedFileCoverage, error) {
	if err := ctx.Err(); err != nil {
		return ChangedFileCoverageUnavailable, &operationalError{err}
	}
	return result, nil
}

// The caller first validates every raw path under this same total deadline.
func (m *Manager) reviewPaths(ctx context.Context, w Workspace, raw []string) ([]string, error) {
	var output bytes.Buffer
	// Raw bytes already include every path and its NUL. Name-status adds
	// two bytes for a one-path status or five bytes for each two-path rename.
	statusAllowance := int64(2*len(raw) + len(raw)/2)
	// Explicitly bound exhaustive rename detection, independent of local Git config.
	if err := m.run(ctx, w.Directory, &output, changedFilesOutputLimit+statusAllowance, "diff", "--no-ext-diff", "--no-textconv", "--ignore-submodules=none", "--find-renames=50%", "-l1000", "--name-status", "-z", w.MergeBaseSHA, w.CandidateSHA, "--"); err != nil {
		return nil, err
	}
	logical, err := reconcileRenamePaths(output.Bytes(), raw)
	if err != nil {
		return nil, err
	}
	if err := m.verify(ctx, w); err != nil {
		return nil, err
	}
	return logical, nil
}

// A logical record must account for every independently collected raw path.
// Only the old side of an explicit rename may be absent from the result.
func reconcileRenamePaths(data []byte, raw []string) ([]string, error) {
	logical := make([]string, 0, len(raw))
	if len(data) == 0 {
		if len(raw) != 0 {
			return nil, errVerification
		}
		return logical, nil
	}
	if data[len(data)-1] != 0 || bytes.Count(data, []byte{0}) > 2*changedFilesCountLimit {
		return nil, errVerification
	}
	remaining := make(map[string]struct{}, len(raw))
	for _, path := range raw {
		remaining[path] = struct{}{}
	}
	consume := func(path []byte) bool {
		value := string(path)
		if _, ok := remaining[value]; !ok {
			return false
		}
		delete(remaining, value)
		return true
	}
	records := bytes.Split(data[:len(data)-1], []byte{0})
	for len(records) > 0 {
		if len(records) < 2 {
			return nil, errVerification
		}
		status, first := string(records[0]), records[1]
		records = records[2:]
		switch status {
		case "A", "D", "M", "T":
			if !consume(first) {
				return nil, errVerification
			}
			logical = append(logical, string(first))
		default:
			if len(status) != 4 || status[0] != 'R' || len(records) == 0 {
				return nil, errVerification
			}
			for _, digit := range status[1:] {
				if digit < '0' || digit > '9' {
					return nil, errVerification
				}
			}
			score, err := strconv.Atoi(status[1:])
			if err != nil || score < 50 || score > 100 || !consume(first) || !consume(records[0]) {
				return nil, errVerification
			}
			logical, records = append(logical, string(records[0])), records[1:]
		}
	}
	if len(remaining) != 0 {
		return nil, errVerification
	}
	sort.Strings(logical)
	return logical, nil
}

func parseChangedPaths(data []byte) ([]string, error) {
	if len(data) != 0 && data[len(data)-1] != 0 || bytes.Count(data, []byte{0}) > changedFilesCountLimit {
		return nil, errVerification
	}
	paths := make([]string, 0)
	if len(data) != 0 {
		seen := make(map[string]bool)
		for _, raw := range bytes.Split(data[:len(data)-1], []byte{0}) {
			path := string(raw)
			if !portableChangedPath(path) {
				return nil, errVerification
			}
			if _, ok := seen[path]; !ok {
				seen[path] = true
				paths = append(paths, path)
			}
		}
	}
	sort.Strings(paths)
	return paths, nil
}

func portableChangedPath(path string) bool {
	if path == "" || !utf8.ValidString(path) || strings.ContainsAny(path, "\\:") || strings.IndexFunc(path, unicode.IsControl) >= 0 {
		return false
	}
	for _, segment := range strings.Split(path, "/") {
		if segment == "" || segment == "." || segment == ".." {
			return false
		}
	}
	return true
}
