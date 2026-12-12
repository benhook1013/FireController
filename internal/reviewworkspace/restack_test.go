package reviewworkspace

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type restackFixture struct {
	t      *testing.T
	origin string // bare "GitHub" repository the PR branches live in
	work   string
}

func (r restackFixture) git(dir string, args ...string) string {
	r.t.Helper()
	command := exec.Command("git", args...)
	command.Dir = dir
	command.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1", "GIT_AUTHOR_NAME=Agent", "GIT_AUTHOR_EMAIL=agent@example.test", "GIT_COMMITTER_NAME=Agent", "GIT_COMMITTER_EMAIL=agent@example.test")
	out, err := command.CombinedOutput()
	if err != nil {
		r.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (r restackFixture) commit(file, content string) string {
	r.t.Helper()
	if err := os.WriteFile(filepath.Join(r.work, file), []byte(content), 0o600); err != nil {
		r.t.Fatal(err)
	}
	r.git(r.work, "add", file)
	r.git(r.work, "commit", "-q", "-m", file)
	return r.git(r.work, "rev-parse", "HEAD")
}

func newRestackRepo(t *testing.T) restackFixture {
	root := t.TempDir()
	r := restackFixture{t: t, origin: filepath.Join(root, "origin.git"), work: filepath.Join(root, "work")}
	r.git(root, "init", "-q", "--bare", r.origin)
	r.git(root, "init", "-q", "-b", "main", r.work)
	return r
}

// keepsEveryCommit fails unless every commit of the old head is still on the
// pushed one: a restack never drops or rewrites a published commit.
func (r restackFixture) keepsEveryCommit(oldHead, newHead string) {
	r.t.Helper()
	if lost := r.git(r.origin, "rev-list", newHead+".."+oldHead); lost != "" {
		r.t.Fatalf("restack dropped commits of %s:\n%s", oldHead, lost)
	}
}

// A clean restack merges the parent's new head into the child and pushes with
// a lease; a conflict pushes nothing and names files.
func TestRestackMergesTheMovedParentWithALease(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}
	r := newRestackRepo(t)
	r.commit("base.txt", "base\n")
	r.git(r.work, "checkout", "-q", "-b", "parent")
	r.commit("parent.txt", "one\n")
	r.git(r.work, "checkout", "-q", "-b", "child")
	child := r.commit("child.txt", "child\n")
	r.git(r.work, "checkout", "-q", "parent")
	newParent := r.commit("parent2.txt", "two\n")
	r.git(r.work, "push", "-q", r.origin, "main", "parent", "child")

	m, err := New(filepath.Join(t.TempDir(), "workspaces"), "git")
	if err != nil {
		t.Fatal(err)
	}
	req := RestackRequest{Repository: "owner/repo", Branch: "child", Head: child, NewBase: newParent}
	got, err := m.restackFrom(t.Context(), "token", r.origin, r.origin, req)
	if err != nil || got.Outcome != "pushed" || got.NewHead == child {
		t.Fatalf("restack: %+v %v", got, err)
	}
	if head := r.git(r.origin, "rev-parse", "refs/heads/child"); head != got.NewHead {
		t.Fatalf("pushed head %s, want %s", head, got.NewHead)
	}
	if parents := r.git(r.origin, "log", "-1", "--format=%P", got.NewHead); parents != child+" "+newParent {
		t.Fatalf("parents %s, want the child then the new parent", parents)
	}
	r.keepsEveryCommit(child, got.NewHead)
	if committer := r.git(r.origin, "log", "-1", "--format=%cn", got.NewHead); committer != "FireController" {
		t.Fatalf("committer = %s", committer)
	}

	// The lease refuses to overwrite commits pushed after the read.
	r.git(r.work, "fetch", "-q", r.origin, "child")
	r.git(r.work, "checkout", "-q", "-B", "child", "FETCH_HEAD")
	r.commit("later.txt", "agent pushed meanwhile\n")
	r.git(r.work, "push", "-q", r.origin, "child")
	stale := RestackRequest{Repository: "owner/repo", Branch: "child", Head: child, NewBase: newParent}
	if _, err := m.restackFrom(t.Context(), "token", r.origin, r.origin, stale); err == nil {
		t.Fatal("restack pushed over a newer head")
	}

	// A conflicting parent change: nothing pushed, files named.
	r.git(r.work, "fetch", "-q", r.origin, "child")
	r.git(r.work, "checkout", "-q", "-B", "child", "FETCH_HEAD")
	moved := r.commit("shared.txt", "child side\n")
	r.git(r.work, "push", "-q", r.origin, "child")
	r.git(r.work, "checkout", "-q", "parent")
	clash := r.commit("shared.txt", "parent side\n")
	r.git(r.work, "push", "-q", r.origin, "parent")
	got, err = m.restackFrom(t.Context(), "token", r.origin, r.origin, RestackRequest{Repository: "owner/repo", Branch: "child", Head: moved, NewBase: clash})
	if err != nil || got.Outcome != "conflict" || len(got.Conflicts) != 1 || got.Conflicts[0] != "shared.txt" {
		t.Fatalf("conflict: %+v %v", got, err)
	}
	if head := r.git(r.origin, "rev-parse", "refs/heads/child"); head != moved {
		t.Fatal("a conflict pushed")
	}

	// A head committed moments ago is left to its owner.
	got, err = m.restackFrom(t.Context(), "token", r.origin, r.origin, RestackRequest{Repository: "owner/repo", Branch: "child", Head: moved, NewBase: clash, QuietFor: time.Hour})
	if err != nil || got.Outcome != "busy" {
		t.Fatalf("busy: %+v %v", got, err)
	}
}

// A parent that was rewritten (rebased or amended) is merged in like any
// other; the child's commits all stay.
func TestRestackMergesARewrittenParent(t *testing.T) {
	r := newRestackRepo(t)
	r.commit("base.txt", "base\n")
	r.git(r.work, "checkout", "-q", "-b", "parent")
	r.commit("parent.txt", "one\n")
	r.git(r.work, "checkout", "-q", "-b", "child")
	child := r.commit("child.txt", "child\n")
	r.git(r.work, "checkout", "-q", "-B", "parent", "main")
	r.commit("parent.txt", "one\n")
	rewritten := r.commit("parent2.txt", "two\n")
	r.git(r.work, "push", "-q", "-f", r.origin, "main", "parent", "child")
	m, err := New(filepath.Join(t.TempDir(), "workspaces"), "git")
	if err != nil {
		t.Fatal(err)
	}
	got, err := m.restackFrom(t.Context(), "token", r.origin, r.origin, RestackRequest{Repository: "owner/repo", Branch: "child", Head: child, NewBase: rewritten})
	if err != nil || got.Outcome != "pushed" {
		t.Fatalf("restack: %+v %v", got, err)
	}
	if parent := r.git(r.origin, "rev-parse", got.NewHead+"^2"); parent != rewritten {
		t.Fatalf("merged %s, want the rewritten parent %s", parent, rewritten)
	}
	r.keepsEveryCommit(child, got.NewHead)
}

// A branch kept current by merges keeps them and the changes they carried
// (#163 lost three commits to a rebase on 12 Dec 2026, and #140's rebase
// replayed old commits into conflicts its merges had already resolved).
func TestRestackMergesTheParentIntoABranchKeptCurrentByMerges(t *testing.T) {
	r := newRestackRepo(t)
	r.commit("shared.txt", "base\n")
	r.git(r.work, "checkout", "-q", "-b", "parent")
	r.commit("parent.txt", "one\n")
	r.git(r.work, "checkout", "-q", "-b", "child")
	r.commit("shared.txt", "child side\n")
	r.git(r.work, "checkout", "-q", "parent")
	clash := r.commit("shared.txt", "parent side\n")
	r.git(r.work, "checkout", "-q", "child")
	// Same isolated identity as r.git: on a runner with no global git
	// identity a bare merge refuses before writing MERGE_MSG.
	merge := exec.Command("git", "-C", r.work, "merge", "-q", clash)
	merge.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1", "GIT_AUTHOR_NAME=Agent", "GIT_AUTHOR_EMAIL=agent@example.test", "GIT_COMMITTER_NAME=Agent", "GIT_COMMITTER_EMAIL=agent@example.test")
	if out, err := merge.CombinedOutput(); err == nil || !strings.Contains(string(out), "CONFLICT") {
		t.Fatalf("fixture merge should conflict: %v\n%s", err, out)
	}
	if err := os.WriteFile(filepath.Join(r.work, "shared.txt"), []byte("resolved\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	r.git(r.work, "add", "shared.txt")
	r.git(r.work, "commit", "-q", "--no-edit")
	aligned := r.git(r.work, "rev-parse", "HEAD")
	r.git(r.work, "checkout", "-q", "parent")
	moved := r.commit("parent2.txt", "two\n")
	r.git(r.work, "push", "-q", r.origin, "main", "parent", "child")

	m, err := New(filepath.Join(t.TempDir(), "workspaces"), "git")
	if err != nil {
		t.Fatal(err)
	}
	got, err := m.restackFrom(t.Context(), "token", r.origin, r.origin, RestackRequest{Repository: "owner/repo", Branch: "child", Head: aligned, NewBase: moved})
	if err != nil || got.Outcome != "pushed" {
		t.Fatalf("restack: %+v %v", got, err)
	}
	if parents := r.git(r.origin, "log", "-1", "--format=%P", got.NewHead); parents != aligned+" "+moved {
		t.Fatalf("parents %s, want the old head then the moved parent", parents)
	}
	r.keepsEveryCommit(aligned, got.NewHead)
	if content := r.git(r.origin, "show", got.NewHead+":shared.txt"); content != "resolved" {
		t.Fatalf("shared.txt = %q", content)
	}
}

// A linear branch whose commit-by-commit replay would conflict on a change
// the parent already carries merges cleanly.
func TestRestackMergesWhereAReplayWouldConflict(t *testing.T) {
	r := newRestackRepo(t)
	r.commit("shared.txt", "base\n")
	r.git(r.work, "checkout", "-q", "-b", "parent")
	r.commit("parent.txt", "one\n")
	r.git(r.work, "checkout", "-q", "-b", "child")
	r.commit("shared.txt", "first\n")
	child := r.commit("shared.txt", "final\n")
	r.git(r.work, "checkout", "-q", "parent")
	moved := r.commit("shared.txt", "final\n")
	r.git(r.work, "push", "-q", r.origin, "main", "parent", "child")

	m, err := New(filepath.Join(t.TempDir(), "workspaces"), "git")
	if err != nil {
		t.Fatal(err)
	}
	got, err := m.restackFrom(t.Context(), "token", r.origin, r.origin, RestackRequest{Repository: "owner/repo", Branch: "child", Head: child, NewBase: moved})
	if err != nil || got.Outcome != "pushed" {
		t.Fatalf("restack: %+v %v", got, err)
	}
	if parents := r.git(r.origin, "log", "-1", "--format=%P", got.NewHead); parents != child+" "+moved {
		t.Fatalf("parents %s, want a merge of the moved parent", parents)
	}
	r.keepsEveryCommit(child, got.NewHead)
}
