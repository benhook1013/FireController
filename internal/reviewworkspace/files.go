package reviewworkspace

import (
	"bytes"
	"context"
	"sort"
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
	var output bytes.Buffer
	if err := m.run(ctx, w.Directory, &output, changedFilesOutputLimit, "diff", "--no-ext-diff", "--no-textconv", "--no-renames", "--name-only", "-z", w.MergeBaseSHA, w.CandidateSHA, "--"); err != nil {
		return nil, err
	}
	paths, err := parseChangedPaths(output.Bytes())
	if err != nil {
		return nil, err
	}
	if err = m.verify(ctx, w); err != nil {
		return nil, err
	}
	return paths, nil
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
	raw, err := m.ChangedFiles(ctx, w)
	if err != nil {
		return 0, err
	}
	logical, err := m.reviewPaths(ctx, w, raw)
	return int64(len(logical)), err
}

// CoversChangedFiles checks complete raw coverage, allowing only the old side
// of a materialized Git-detected rename to be omitted. Claims cannot introduce
// paths, repeat paths or omit any remaining new, modified or deleted path.
func (m *Manager) CoversChangedFiles(ctx context.Context, w Workspace, claims []string) (bool, error) {
	coverage, err := m.QualifyChangedFileCoverage(ctx, w, claims)
	return coverage == ChangedFileCoverageComplete, err
}

// QualifyChangedFileCoverage distinguishes complete raw/logical comparison
// coverage from a positive proper subset of the verified raw path set.
// Unclaimed binary paths do not count against coverage. It
// never accepts duplicate or foreign claims. Source/workspace failures are
// returned as unavailable with an error; invalid claims return invalid without
// an error so callers can retain them as an ordinary failed capture.
func (m *Manager) QualifyChangedFileCoverage(ctx context.Context, w Workspace, claims []string) (ChangedFileCoverage, error) {
	if m == nil || ctx == nil {
		return ChangedFileCoverageUnavailable, errInput
	}
	ctx, cancel := context.WithTimeout(ctx, materializationBudget)
	defer cancel()
	raw, err := m.ChangedFiles(ctx, w)
	if err != nil {
		return ChangedFileCoverageUnavailable, errVerification
	}
	if len(raw) == 0 || len(claims) == 0 || len(claims) > len(raw) {
		return ChangedFileCoverageInvalid, nil
	}
	allowed := make(map[string]struct{}, len(raw))
	for _, path := range raw {
		allowed[path] = struct{}{}
	}
	seen := make(map[string]struct{}, len(claims))
	for _, path := range claims {
		if _, ok := allowed[path]; !ok {
			return ChangedFileCoverageInvalid, nil
		}
		if _, ok := seen[path]; ok {
			return ChangedFileCoverageInvalid, nil
		}
		seen[path] = struct{}{}
	}
	// ChangedFiles has already verified the complete original path set and final
	// workspace. An exact set needs no additional Git collection.
	if len(seen) == len(raw) {
		if ctx.Err() != nil {
			return ChangedFileCoverageUnavailable, errVerification
		}
		return ChangedFileCoverageComplete, nil
	}
	logical, err := m.reviewPaths(ctx, w, raw)
	if err != nil {
		return ChangedFileCoverageUnavailable, err
	}
	var missing []string
	for _, path := range logical {
		if _, ok := seen[path]; !ok {
			missing = append(missing, path)
		}
	}
	if len(missing) == 0 {
		return ChangedFileCoverageComplete, nil
	}
	// Review providers skip binary content such as images, so an unclaimed
	// binary path does not make coverage partial. Every text path must still
	// be claimed.
	binary, err := m.binaryPaths(ctx, w, raw)
	if err != nil {
		return ChangedFileCoverageUnavailable, err
	}
	for _, path := range missing {
		if !binary[path] {
			return ChangedFileCoveragePartial, nil
		}
	}
	return ChangedFileCoverageComplete, nil
}

// binaryPaths returns the changed paths Git reports as binary ("-\t-" in
// --numstat), honouring the comparison's own attributes but no textconv.
func (m *Manager) binaryPaths(ctx context.Context, w Workspace, raw []string) (map[string]bool, error) {
	var output bytes.Buffer
	if err := m.run(ctx, w.Directory, &output, changedFilesOutputLimit, "diff", "--no-ext-diff", "--no-textconv", "--no-renames", "--numstat", "-z", w.MergeBaseSHA, w.CandidateSHA, "--"); err != nil {
		return nil, err
	}
	data := output.Bytes()
	if len(data) != 0 && data[len(data)-1] != 0 || bytes.Count(data, []byte{0}) > changedFilesCountLimit {
		return nil, errVerification
	}
	allowed := make(map[string]bool, len(raw))
	for _, path := range raw {
		allowed[path] = true
	}
	binary := make(map[string]bool)
	if len(data) == 0 {
		return binary, nil
	}
	for _, entry := range bytes.Split(data[:len(data)-1], []byte{0}) {
		fields := bytes.SplitN(entry, []byte{'\t'}, 3)
		if len(fields) != 3 || !allowed[string(fields[2])] {
			return nil, errVerification
		}
		if string(fields[0]) == "-" && string(fields[1]) == "-" {
			binary[string(fields[2])] = true
		}
	}
	if err := m.verify(ctx, w); err != nil {
		return nil, err
	}
	return binary, nil
}

// The caller first validates every raw path under this same total deadline.
func (m *Manager) reviewPaths(ctx context.Context, w Workspace, raw []string) ([]string, error) {
	var output bytes.Buffer
	if err := m.run(ctx, w.Directory, &output, changedFilesOutputLimit, "diff", "--no-ext-diff", "--no-textconv", "--find-renames=50%", "--name-only", "-z", w.MergeBaseSHA, w.CandidateSHA, "--"); err != nil {
		return nil, err
	}
	logical, err := parseChangedPaths(output.Bytes())
	if err != nil || len(logical) > len(raw) || len(raw) > 0 && len(logical) == 0 {
		return nil, errVerification
	}
	allowed := make(map[string]bool, len(raw))
	for _, path := range raw {
		allowed[path] = true
	}
	for _, path := range logical {
		if !allowed[path] {
			return nil, errVerification
		}
	}
	if err := m.verify(ctx, w); err != nil {
		return nil, err
	}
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
