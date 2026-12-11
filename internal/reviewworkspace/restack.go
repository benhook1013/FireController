package reviewworkspace

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// RestackRequest moves one PR branch's own commits (OldBase..Head) onto
// NewBase. OldBase may be empty. Branch is the PR's head branch in the same repository.
type RestackRequest struct {
	RepositoryID int64
	Repository   string // canonical owner/name
	Branch       string
	Head         string
	OldBase      string
	NewBase      string
	// QuietFor skips a head committed more recently than this: its owner is
	// probably still working on it.
	QuietFor time.Duration
}

// RestackResult is what happened. Conflicts lists the files that did not
// apply cleanly; nothing was pushed then.
type RestackResult struct {
	Outcome   string // pushed, conflict, busy
	NewHead   string
	Conflicts []string
}

var (
	restackBranch = regexp.MustCompile(`^[A-Za-z0-9._/-]{1,200}$`)
	restackSHA    = regexp.MustCompile(`^[0-9a-f]{40}$`)
	restackRepo   = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,100}/[A-Za-z0-9_.-]{1,100}$`)
	errRestack    = errors.New("restack failed")
)

const restackCommitter = "FireController"

// Restack rebases in a private scratch clone and pushes with a lease on the
// exact head it read, so it never overwrites commits pushed meanwhile. It
// never merges and never touches any other branch.
func (m *Manager) Restack(ctx context.Context, token string, r RestackRequest) (RestackResult, error) {
	if m == nil || token == "" || !restackRepo.MatchString(r.Repository) || !restackBranch.MatchString(r.Branch) || strings.Contains(r.Branch, "..") || strings.HasPrefix(r.Branch, "-") ||
		!restackSHA.MatchString(r.Head) || r.OldBase != "" && !restackSHA.MatchString(r.OldBase) || !restackSHA.MatchString(r.NewBase) {
		return RestackResult{}, errConfiguration
	}
	// The private bare cache holds the objects; the scratch clone borrows
	// them, so a large repository is not fetched again.
	if err := m.Fetch(ctx, r.RepositoryID, r.Repository, r.Head, r.NewBase, token); err != nil {
		return RestackResult{}, errRestack
	}
	cache, err := m.CachePath(r.RepositoryID)
	if err != nil {
		return RestackResult{}, errRestack
	}
	return m.restackFrom(ctx, token, cache, "https://github.com/"+r.Repository+".git", r)
}

func (m *Manager) restackFrom(ctx context.Context, token, cache, remote string, r RestackRequest) (RestackResult, error) {
	scratch, err := os.MkdirTemp(m.root, ".restack-")
	if err != nil {
		return RestackResult{}, errRestack
	}
	defer os.RemoveAll(scratch)
	if err = os.Chmod(scratch, 0o700); err != nil {
		return RestackResult{}, errRestack
	}
	git := func(token string, args ...string) (string, error) {
		return m.restackOutput(ctx, scratch, token, args...)
	}
	if _, err = git("", "init", "--quiet", "--template=", "."); err != nil {
		return RestackResult{}, errRestack
	}
	if err = os.MkdirAll(filepath.Join(scratch, ".git", "objects", "info"), 0o700); err != nil {
		return RestackResult{}, errRestack
	}
	if err = os.WriteFile(filepath.Join(scratch, ".git", "objects", "info", "alternates"), []byte(filepath.Join(cache, "objects")+"\n"), 0o600); err != nil {
		return RestackResult{}, errRestack
	}
	// OldBase is where the PR's own commits start: the parent head it was
	// built on. Without a usable one, fall back to the merge base; git then
	// drops commits already upstream by patch id.
	if _, err = git("", "merge-base", "--is-ancestor", r.OldBase, r.Head); r.OldBase == "" || err != nil {
		if r.OldBase, err = git("", "merge-base", r.Head, r.NewBase); err != nil || !restackSHA.MatchString(r.OldBase) {
			return RestackResult{}, errRestack
		}
	}
	if r.QuietFor > 0 {
		committed, err := git("", "log", "-1", "--format=%ct", r.Head)
		seconds, parseErr := strconv.ParseInt(committed, 10, 64)
		if err != nil || parseErr != nil {
			return RestackResult{}, errRestack
		}
		if time.Since(time.Unix(seconds, 0)) < r.QuietFor {
			return RestackResult{Outcome: "busy"}, nil
		}
	}
	if _, err = git("", "checkout", "--quiet", "--detach", r.Head); err != nil {
		return RestackResult{}, errRestack
	}
	if _, err = git("", "rebase", "--quiet", "--no-autosquash", "--onto", r.NewBase, r.OldBase); err != nil {
		conflicts, _ := git("", "diff", "--name-only", "--diff-filter=U")
		_, _ = git("", "rebase", "--abort")
		var files []string
		for _, f := range strings.Split(conflicts, "\n") {
			if f = strings.TrimSpace(f); f != "" && len(files) < 20 {
				files = append(files, f)
			}
		}
		if len(files) == 0 {
			return RestackResult{}, errRestack
		}
		return RestackResult{Outcome: "conflict", Conflicts: files}, nil
	}
	head, err := git("", "rev-parse", "HEAD")
	if err != nil || !restackSHA.MatchString(head) {
		return RestackResult{}, errRestack
	}
	if head == r.Head {
		return RestackResult{Outcome: "pushed", NewHead: head}, nil
	}
	if _, err = git(token, "push", "--quiet", "--no-verify", "--force-with-lease=refs/heads/"+r.Branch+":"+r.Head, "--", remote, head+":refs/heads/"+r.Branch); err != nil {
		return RestackResult{}, errRestack
	}
	return RestackResult{Outcome: "pushed", NewHead: head}, nil
}

func (m *Manager) restackOutput(ctx context.Context, directory, token string, args ...string) (string, error) {
	identity := []string{"-c", "user.name=" + restackCommitter, "-c", "user.email=firecontroller@localhost", "-c", "commit.gpgsign=false", "-c", "rebase.autoStash=false", "-c", "advice.detachedHead=false"}
	env := []string{"GIT_COMMITTER_NAME=" + restackCommitter, "GIT_COMMITTER_EMAIL=firecontroller@localhost", "GIT_EDITOR=true", "GIT_SEQUENCE_EDITOR=true"}
	return m.gitOutput(ctx, filepath.Clean(directory), token, env, append(identity, args...)...)
}
