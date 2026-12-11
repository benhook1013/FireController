package reviewprocess

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/benhook1013/FireController/internal/reviewworkspace"
)

type processFixture struct {
	manager         *reviewworkspace.Manager
	workspace       reviewworkspace.Workspace
	dir             string
	base, candidate string
}

func newProcessFixture(t *testing.T) processFixture {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fake executable scripts require a Unix shell")
	}
	root := t.TempDir()
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git unavailable")
	}
	source := filepath.Join(root, "source")
	if err = os.Mkdir(source, 0o700); err != nil {
		t.Fatal(err)
	}
	runGit := func(args ...string) string {
		t.Helper()
		cmd := exec.Command(git, args...)
		cmd.Dir = source
		cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_TERMINAL_PROMPT=0")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("temporary git setup failed: %v", err)
		}
		return strings.TrimSpace(string(out))
	}
	runGit("init", "--quiet")
	runGit("config", "user.name", "Test User")
	runGit("config", "user.email", "test@example.invalid")
	if err = os.WriteFile(filepath.Join(source, "source.txt"), []byte("base\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit("add", "source.txt")
	runGit("commit", "--quiet", "-m", "base")
	base := runGit("rev-parse", "HEAD")
	if err = os.WriteFile(filepath.Join(source, "source.txt"), []byte("candidate\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit("add", "source.txt")
	runGit("commit", "--quiet", "-m", "candidate")
	candidate := runGit("rev-parse", "HEAD")
	dataRoot := filepath.Join(root, "private-data")
	manager, err := reviewworkspace.New(dataRoot, git)
	if err != nil {
		t.Fatalf("workspace manager: %v", err)
	}
	cache, err := manager.CachePath(991)
	if err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(git, "clone", "--quiet", "--bare", source, cache).CombinedOutput(); err != nil {
		t.Fatalf("bare clone: %v %s", err, out)
	}
	if err := os.Chmod(cache, 0o700); err != nil {
		t.Fatal(err)
	}
	w, err := manager.Prepare(context.Background(), 991, "attempt_1", candidate, base)
	if err != nil {
		t.Fatalf("workspace prepare: %v", err)
	}
	w, err = manager.BindRepository(context.Background(), w, "owner/repo")
	if err != nil {
		t.Fatalf("bind canonical repository: %v", err)
	}
	return processFixture{manager: manager, workspace: w, dir: root, base: base, candidate: candidate}
}

func (f processFixture) executable(t *testing.T, script string) string {
	t.Helper()
	path := filepath.Join(f.dir, "fake-agent")
	if err := os.WriteFile(path, []byte("#!/bin/sh\nset -eu\n"+script+"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

func (f processFixture) runner(t *testing.T, script string) *Runner {
	t.Helper()
	t.Setenv("GITHUB_TOKEN", "ambient-secret-token")
	t.Setenv("GH_TOKEN", "ambient-gh-secret")
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(f.dir, "ambient-git-config"))
	privateHome := filepath.Join(f.dir, "private-home")
	if err := os.Mkdir(privateHome, 0o700); err != nil {
		t.Fatal(err)
	}
	r, err := New(f.manager, f.executable(t, script), map[string]string{"HOME": privateHome})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func (f processFixture) runnerExecutable(t *testing.T, executable string) *Runner {
	t.Helper()
	t.Setenv("GITHUB_TOKEN", "ambient-secret-token")
	privateHome := filepath.Join(f.dir, "private-home")
	if err := os.Mkdir(privateHome, 0o700); err != nil {
		t.Fatal(err)
	}
	r, err := New(f.manager, executable, map[string]string{"HOME": privateHome})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// shellPath quotes one literal path word for POSIX fixture scripts.
func shellPath(path string) string {
	return "'" + strings.ReplaceAll(path, "'", "'\"'\"'") + "'"
}

func usageJSON(repository, organization string, remaining, limit, full, rolling int64) string {
	return fmt.Sprintf(`{"type":"status","phase":"usage","status":"complete","organization":%q,"includedReviews":{"state":"available","repository":%q,"remaining":%d,"limit":%d,"fullCapacityInMs":%d,"rollingWindowMs":%d},"billingPeriod":{"state":"available","usageBillingStatus":"inactive"}}`, organization, repository, remaining, limit, full, rolling)
}

func TestUsageAndReviewUseExactCommandsAndClosedEnvironment(t *testing.T) {
	f := newProcessFixture(t)
	log := filepath.Join(f.dir, "invocations.log")
	envLog := filepath.Join(f.dir, "auth-env.log")
	script := fmt.Sprintf(`printf '%%s\n' "$PWD" "$@" >> %s
printf '%%s|%%s' "${GITHUB_TOKEN-unset}" "$HOME" >> %s
if [ "$1" = usage ]; then printf '%%s' %q; else printf 'raw review capture'; printf 'private diagnostic' >&2; exit 7; fi`, shellPath(log), shellPath(envLog), usageJSON("owner/repo", "owner", 4, 5, 12000, 3600000))
	r := f.runner(t, script)
	u, err := r.Usage(context.Background(), f.workspace, "owner/repo", "owner")
	if err != nil {
		t.Fatalf("usage: %v", err)
	}
	if u.Remaining != 4 || u.Limit != 5 || u.FullCapacityInMS != 12000 || u.RollingWindowMS != 3600000 {
		t.Fatalf("usage facts: %+v", u)
	}
	capture, err := r.Review(context.Background(), f.workspace)
	if err != nil {
		t.Fatalf("review: %v", err)
	}
	if !capture.Started || !capture.Exited || capture.ExitCode != 7 || string(capture.Stdout) != "raw review capture" || string(capture.Stderr) != "private diagnostic" {
		t.Fatalf("review capture: %+v", capture)
	}
	lines, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	want := f.workspace.Directory + "\nusage\n--agent\n" + f.workspace.Directory + "\nreview\n--agent\n--committed\n--base\n" + f.workspace.ComparisonRef + "\n"
	if string(lines) != want {
		t.Fatalf("unexpected argv/cwd log: %q", lines)
	}
	env, err := os.ReadFile(envLog)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(env), "unset|") != 2 || !strings.Contains(string(env), "unset|"+filepath.Join(f.dir, "private-home")) || strings.Contains(string(env), "ambient-secret-token") || strings.Contains(string(env), "ambient-gh-secret") {
		t.Fatalf("child environment leaked or omitted configured auth: %q", env)
	}
	if _, err := r.Review(context.Background(), f.workspace); !errorCode(err, "permit_required") {
		t.Fatalf("permit was reusable: %v", err)
	}
}

func TestUsageParserRejectsMissingAmbiguousAndUntrustedFacts(t *testing.T) {
	valid := usageJSON("owner/repo", "owner", 3, 5, 0, 86400000)
	if u, err := parseUsage([]byte(valid), "owner/repo", "owner"); err != nil || u.Remaining != 3 {
		t.Fatalf("valid usage: %+v %v", u, err)
	}
	bad := map[string]string{
		"wrong repository":      usageJSON("owner/other", "owner", 3, 5, 0, 1),
		"wrong organization":    usageJSON("owner/repo", "other", 3, 5, 0, 1),
		"remaining above limit": usageJSON("owner/repo", "owner", 6, 5, 0, 1),
		"negative limit":        usageJSON("owner/repo", "owner", 1, -1, 0, 1),
		"overflow":              strings.Replace(valid, `"remaining":3`, `"remaining":9223372036854775808`, 1),
		"null known field":      strings.Replace(valid, `"remaining":3`, `"remaining":null`, 1),
		"duplicate key":         strings.Replace(valid, `"remaining":3`, `"remaining":3,"remaining":3`, 1),
		"case alias":            strings.Replace(valid, `"phase":"usage"`, `"Phase":"usage","phase":"usage"`, 1),
		"incomplete object":     `{"type":"status","phase":"usage","status":"complete","organization":"owner","includedReviews":{"state":"available","repository":"owner/repo","remaining":1,"limit":2,"fullCapacityInMs":0},"billingPeriod":{"state":"available","usageBillingStatus":"inactive"}}`,
		"multiple events":       valid + valid,
		"array root":            "[" + valid + "]",
		"wrong state":           strings.Replace(valid, `"state":"available"`, `"state":"unknown"`, 1),
	}
	for name, input := range bad {
		t.Run(name, func(t *testing.T) {
			if _, err := parseUsage([]byte(input), "owner/repo", "owner"); !errorCode(err, "usage_unavailable") && !errorCode(err, "rate_limited") {
				t.Fatalf("accepted untrusted usage: %v", err)
			}
		})
	}
	future := strings.Replace(valid, `"type":"status"`, `"futureField":{"note":"ignored"},"type":"status"`, 1)
	future = strings.Replace(future, `"rollingWindowMs":86400000`, `"rollingWindowMs":86400000,"billingPeriod":"not authorization"`, 1)
	future = strings.Replace(future, `"usageBillingStatus":"inactive"`, `"usageBillingStatus":"inactive","scope":"user","user":"owner","futureField":true`, 1)
	if _, err := parseUsage([]byte(future), "owner/repo", "owner"); err != nil {
		t.Fatalf("unrelated future fields were not ignored: %v", err)
	}
	for name, input := range map[string]string{"owner colon": "bad:org/repo", "extra path": "owner/repo/name", "whitespace": " owner/repo"} {
		t.Run(name, func(t *testing.T) {
			if validRepository(input) {
				t.Fatalf("accepted repository selector %q", input)
			}
		})
	}
}

func TestUsageParserAcceptsPartialReportWithProvenBillingAndQuota(t *testing.T) {
	complete := usageJSON("owner/repo", "owner", 1, 3, 1000, 3600000)
	partial := strings.Replace(complete, `"status":"complete"`, `"status":"partial","reviewCredits":null`, 1)
	if usage, err := parseUsage([]byte(partial), "owner/repo", "owner"); err != nil || usage.Remaining != 1 {
		t.Fatalf("valid partial report: %+v %v", usage, err)
	}
	for _, input := range []string{
		strings.Replace(partial, `"remaining":1`, `"remaining":null`, 1),
		strings.Replace(partial, `"usageBillingStatus":"inactive"`, `"usageBillingStatus":"active"`, 1),
		strings.Replace(partial, `"repository":"owner/repo"`, `"repository":"owner/other"`, 1),
		strings.Replace(partial, `"status":"partial"`, `"status":"error"`, 1),
	} {
		if _, err := parseUsage([]byte(input), "owner/repo", "owner"); !errorCode(err, "usage_unavailable") {
			t.Fatalf("unsafe allowance accepted: %v", err)
		}
	}
}

func TestUsageParserBindsExplicitBillingScopeToOwner(t *testing.T) {
	legacy := usageJSON("owner/repo", "owner", 1, 3, 1000, 3600000)
	const inactive = `"usageBillingStatus":"inactive"`
	const matching = inactive + `,"scope":"user","user":"owner"`
	for _, status := range []string{"complete", "partial"} {
		t.Run(status, func(t *testing.T) {
			report := legacy
			if status == "partial" {
				report = strings.Replace(report, `"status":"complete"`, `"status":"partial","reviewCredits":{"state":"unavailable","reason":"lookup_failed"}`, 1)
			}
			for _, tc := range []struct {
				name, billing string
				valid         bool
			}{
				{"legacy no scope", inactive, true},
				{"matching user", matching, true},
				{"different user", inactive + `,"scope":"user","user":"other"`, false},
				{"missing user", inactive + `,"scope":"user"`, false},
				{"null user", inactive + `,"scope":"user","user":null`, false},
				{"unknown scope", inactive + `,"scope":"organization"`, false},
				{"null scope", inactive + `,"scope":null`, false},
				{"aliased scope", inactive + `,"Scope":"user","user":"owner"`, false},
				{"aliased user", matching + `,"User":"owner"`, false},
			} {
				t.Run(tc.name, func(t *testing.T) {
					input := strings.Replace(report, inactive, tc.billing, 1)
					u, err := parseUsage([]byte(input), "owner/repo", "owner")
					if tc.valid && (err != nil || u.Remaining != 1) {
						t.Fatalf("valid selected-owner billing: %+v %v", u, err)
					}
					if !tc.valid && !errorCode(err, "usage_unavailable") {
						t.Fatalf("expected unproven billing to be held: %+v %v", u, err)
					}
				})
			}
		})
	}
}

func TestUsageRetriesOnlyReportedProviderLookupFailure(t *testing.T) {
	const unavailable = `{"type":"status","phase":"usage","status":"unavailable","organization":"owner","includedReviews":{"state":"unavailable","reason":"lookup_failed","remaining":null},"billingPeriod":{"state":"unavailable","reason":"lookup_failed","usageBillingStatus":null}}`
	valid := usageJSON("owner/repo", "owner", 1, 3, 0, 3600000)
	partial := strings.Replace(unavailable, `"status":"unavailable"`, `"status":"partial"`, 1)
	matchingScope := strings.Replace(partial, `"usageBillingStatus":null`, `"usageBillingStatus":null,"scope":"user","user":"owner"`, 1)
	wrongScope := strings.Replace(matchingScope, `"user":"owner"`, `"user":"other"`, 1)
	for _, test := range []struct {
		name, first, second string
		code, calls         int
		stage               FailureStage
	}{
		{"recovered", unavailable, valid, 1, 2, ""},
		{"verified exhaustion after retry", unavailable, usageJSON("owner/repo", "owner", 0, 3, 1000, 3600000), 1, 2, "rate_limited"},
		{"persistent", unavailable, unavailable, 0, 2, FailureStageLookupFailed},
		{"matching personal billing scope", matchingScope, valid, 0, 2, ""},
		{"wrong billing scope", wrongScope, valid, 0, 1, FailureStageResponseUnproven},
		{"wrong repository", strings.Replace(partial, `"remaining":null`, `"remaining":null,"repository":"owner/other"`, 1), valid, 0, 1, FailureStageResponseUnproven},
		{"matching repository", strings.Replace(partial, `"remaining":null`, `"remaining":null,"repository":"owner/repo"`, 1), valid, 0, 2, ""},
		{"malformed supplied repository", strings.Replace(partial, `"remaining":null`, `"remaining":null,"repository":null`, 1), valid, 0, 1, FailureStageResponseUnproven},
		{"wrong organization", strings.ReplaceAll(unavailable, `"owner"`, `"other"`), valid, 0, 1, FailureStageResponseUnproven},
		{"other provider refusal", strings.ReplaceAll(unavailable, "lookup_failed", "forbidden"), valid, 0, 1, FailureStageResponseUnproven},
		{"valid payload with failed command", valid, valid, 1, 1, FailureStageCommandFailed},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newProcessFixture(t)
			log := filepath.Join(f.dir, "usage-invocations")
			r := f.runner(t, fmt.Sprintf(`if [ "$1" != usage ]; then printf 'review'; exit 0; fi
if [ -f %s ]; then printf '%%s\n' "$*" >> %s; printf '%%s' %q; exit 0; fi
printf '%%s\n' "$*" >> %s; printf '%%s' %q; exit %d`, shellPath(log), shellPath(log), test.second, shellPath(log), test.first, test.code))
			got, err := r.Usage(t.Context(), f.workspace, "owner/repo", "owner")
			if test.stage == "" {
				if err != nil || got.Remaining != 1 {
					t.Fatal("second probe did not prove allowance", got, err)
				}
				if capture, err := r.Review(t.Context(), f.workspace); err != nil || !capture.Started {
					t.Fatal("verified allowance did not grant a permit", err)
				}
			} else if test.stage == "rate_limited" {
				if !errorCode(err, "rate_limited") || got.Limit != 3 || got.Remaining != 0 {
					t.Fatal("second probe did not establish exhaustion", got, err)
				}
				if _, err = r.Review(t.Context(), f.workspace); !errorCode(err, "permit_required") {
					t.Fatal("verified exhaustion granted a permit", err)
				}
			} else {
				var failure *Error
				if !errors.As(err, &failure) || failure.FailureStage != test.stage || got != (Usage{}) {
					t.Fatal("wrong safe allowance failure", got, err)
				}
				if _, err = r.Review(t.Context(), f.workspace); !errorCode(err, "permit_required") {
					t.Fatal("failed lookup granted a permit", err)
				}
			}
			raw, err := os.ReadFile(log)
			if err != nil || string(raw) != strings.Repeat("usage --agent\n", test.calls) {
				t.Fatal("unexpected allowance calls", string(raw), err)
			}
		})
	}
}

func TestUsageDeadlineDuringLookupRetryWaitIsTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 600*time.Millisecond)
		defer cancel()
		calls := 0
		got, err := readUsageWithLookupRetry(t.Context(), ctx, func() (Usage, error) {
			calls++
			if ctx.Err() != nil {
				t.Fatal("lookup did not return before its deadline")
			}
			return Usage{}, &Error{Code: "usage_unavailable", FailureStage: FailureStageLookupFailed}
		})
		var failure *Error
		if !errors.As(err, &failure) || failure.FailureStage != FailureStageTimeout || got != (Usage{}) {
			t.Fatal("retry wait did not retain deadline classification", got, err)
		}
		if calls != 1 {
			t.Fatal("deadline during backoff should not start a second probe", calls)
		}
	})
}

func TestUsageParserRequiresAvailableInactiveBilling(t *testing.T) {
	valid := usageJSON("owner/repo", "owner", 1, 3, 0, 3600000)
	const safeBilling = `"billingPeriod":{"state":"available","usageBillingStatus":"inactive"}`
	bad := map[string]string{
		"missing":                  strings.Replace(valid, ","+safeBilling, "", 1),
		"null":                     strings.Replace(valid, safeBilling, `"billingPeriod":null`, 1),
		"string":                   strings.Replace(valid, safeBilling, `"billingPeriod":"inactive"`, 1),
		"array":                    strings.Replace(valid, safeBilling, `"billingPeriod":[]`, 1),
		"empty object":             strings.Replace(valid, safeBilling, `"billingPeriod":{}`, 1),
		"missing state":            strings.Replace(valid, safeBilling, `"billingPeriod":{"usageBillingStatus":"inactive"}`, 1),
		"missing status":           strings.Replace(valid, safeBilling, `"billingPeriod":{"state":"available"}`, 1),
		"null state":               strings.Replace(valid, safeBilling, `"billingPeriod":{"state":null,"usageBillingStatus":"inactive"}`, 1),
		"null status":              strings.Replace(valid, `"usageBillingStatus":"inactive"`, `"usageBillingStatus":null`, 1),
		"invalid state type":       strings.Replace(valid, safeBilling, `"billingPeriod":{"state":true,"usageBillingStatus":"inactive"}`, 1),
		"invalid status type":      strings.Replace(valid, `"usageBillingStatus":"inactive"`, `"usageBillingStatus":false`, 1),
		"unavailable":              strings.Replace(valid, safeBilling, `"billingPeriod":{"state":"unavailable","usageBillingStatus":"inactive"}`, 1),
		"unknown state":            strings.Replace(valid, safeBilling, `"billingPeriod":{"state":"unknown","usageBillingStatus":"inactive"}`, 1),
		"active":                   strings.Replace(valid, `"usageBillingStatus":"inactive"`, `"usageBillingStatus":"active"`, 1),
		"unknown status":           strings.Replace(valid, `"usageBillingStatus":"inactive"`, `"usageBillingStatus":"unknown"`, 1),
		"root alias only":          strings.Replace(valid, `"billingPeriod":`, `"BillingPeriod":`, 1),
		"root alias alongside":     strings.Replace(valid, safeBilling, safeBilling+`,"BillingPeriod":{}`, 1),
		"state alias only":         strings.Replace(valid, safeBilling, `"billingPeriod":{"State":"available","usageBillingStatus":"inactive"}`, 1),
		"state alias alongside":    strings.Replace(valid, safeBilling, `"billingPeriod":{"state":"available","State":"available","usageBillingStatus":"inactive"}`, 1),
		"status alias only":        strings.Replace(valid, `"usageBillingStatus":"inactive"`, `"UsageBillingStatus":"inactive"`, 1),
		"status alias alongside":   strings.Replace(valid, `"usageBillingStatus":"inactive"`, `"usageBillingStatus":"inactive","UsageBillingStatus":"inactive"`, 1),
		"duplicate billing object": strings.Replace(valid, safeBilling, safeBilling+","+safeBilling, 1),
		"duplicate status":         strings.Replace(valid, `"usageBillingStatus":"inactive"`, `"usageBillingStatus":"active","usageBillingStatus":"inactive"`, 1),
	}
	for name, input := range bad {
		t.Run(name, func(t *testing.T) {
			if _, err := parseUsage([]byte(input), "owner/repo", "owner"); !errorCode(err, "usage_unavailable") || outcomeUnknown(err) {
				t.Fatalf("unsafe billing facts were not refused before dispatch: %v", err)
			}
		})
	}
}

func TestUnsafeBillingRefreshClearsPermitWithoutReview(t *testing.T) {
	f := newProcessFixture(t)
	usageFile := filepath.Join(f.dir, "usage.json")
	count := filepath.Join(f.dir, "review.count")
	r := f.runner(t, fmt.Sprintf(`if [ "$1" = usage ]; then cat %s; else echo review >> %s; fi`, shellPath(usageFile), shellPath(count)))
	valid := usageJSON("owner/repo", "owner", 1, 3, 0, 3600000)
	for _, unsafe := range []string{
		strings.Replace(valid, `"usageBillingStatus":"inactive"`, `"usageBillingStatus":"active"`, 1),
		strings.Replace(valid, `,"billingPeriod":{"state":"available","usageBillingStatus":"inactive"}`, "", 1),
	} {
		if err := os.WriteFile(usageFile, []byte(valid), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := r.Usage(context.Background(), f.workspace, "owner/repo", "owner"); err != nil {
			t.Fatalf("safe usage: %v", err)
		}
		if err := os.WriteFile(usageFile, []byte(unsafe), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := r.Usage(context.Background(), f.workspace, "owner/repo", "owner"); !errorCode(err, "usage_unavailable") {
			t.Fatalf("unsafe billing refresh: %v", err)
		}
		if _, err := r.Review(context.Background(), f.workspace); !errorCode(err, "permit_required") {
			t.Fatalf("unsafe billing refresh left old permit: %v", err)
		}
		if _, err := os.Stat(count); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("unsafe billing refresh launched a review: %v", err)
		}
	}
	if err := os.WriteFile(usageFile, []byte(valid), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Usage(context.Background(), f.workspace, "owner/repo", "owner"); err != nil {
		t.Fatalf("restored safe usage: %v", err)
	}
	if _, err := r.Review(context.Background(), f.workspace); err != nil {
		t.Fatalf("restored safe permit: %v", err)
	}
	if data, err := os.ReadFile(count); err != nil || string(data) != "review\n" {
		t.Fatalf("safe recovery did not launch exactly one review: %q %v", data, err)
	}
}

func TestZeroIncludedUsageIsExplicitRateLimited(t *testing.T) {
	f := newProcessFixture(t)
	r := f.runner(t, fmt.Sprintf(`printf '%%s' %q`, usageJSON("owner/repo", "owner", 0, 5, 1250, 1)))
	if got, err := r.Usage(context.Background(), f.workspace, "owner/repo", "owner"); !errorCode(err, "rate_limited") || got.Remaining != 0 || got.Limit != 5 || got.FullCapacityInMS != 1250 || got.RollingWindowMS != 1 {
		t.Fatalf("zero allowance result: %v", err)
	}
	if _, err := r.Review(context.Background(), f.workspace); !errorCode(err, "permit_required") {
		t.Fatalf("zero allowance authorized review: %v", err)
	}
}

func TestUsageMustAuthorizeOneExactFreshWorkspaceReview(t *testing.T) {
	f := newProcessFixture(t)
	count := filepath.Join(f.dir, "review.count")
	script := fmt.Sprintf(`if [ "$1" = usage ]; then echo usage >> %s; printf '%%s' %q; else echo review >> %s; printf ok; fi`, shellPath(count), usageJSON("owner/repo", "owner", 1, 1, 1, 1), shellPath(count))
	r := f.runner(t, script)
	if _, err := r.Review(context.Background(), f.workspace); !errorCode(err, "permit_required") {
		t.Fatalf("review without usage ran: %v", err)
	}
	if _, err := os.Stat(count); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("review launched without permit: %v", err)
	}
	if _, err := r.Usage(context.Background(), f.workspace, "wrong/repo", "owner"); !errorCode(err, "usage_unavailable") {
		t.Fatalf("repository mismatch accepted: %v", err)
	}
	if _, err := os.Stat(count); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("repository mismatch dispatched CLI: %v", err)
	}
	if _, err := r.Usage(context.Background(), f.workspace, "owner/repo", "owner"); err != nil {
		t.Fatal(err)
	}
	changed := f.workspace
	changed.ComparisonRef = "refs/heads/main"
	if _, err := r.Review(context.Background(), changed); !errorCode(err, "source_changed") {
		t.Fatalf("changed workspace accepted: %v", err)
	}
	if _, err := r.Review(context.Background(), f.workspace); err != nil {
		t.Fatalf("workspace-bound permit was not retained for its exact workspace: %v", err)
	}
	if _, err := r.Usage(context.Background(), f.workspace, "owner/repo", "wrong-owner"); !errorCode(err, "usage_unavailable") {
		t.Fatalf("wrong org usage: %v", err)
	}
	if _, err := r.Review(context.Background(), f.workspace); !errorCode(err, "permit_required") {
		t.Fatalf("failed refresh left old permit: %v", err)
	}
	data, err := os.ReadFile(count)
	if err != nil || strings.Count(string(data), "review") != 1 {
		t.Fatalf("review launch count after exact-workspace permit: %q err=%v", data, err)
	}
}

func TestUsagePermitExpiresAndInvalidConstructorFieldsAreRejected(t *testing.T) {
	f := newProcessFixture(t)
	count := filepath.Join(f.dir, "review.count")
	r := f.runner(t, fmt.Sprintf(`if [ "$1" = usage ]; then printf '%%s' %q; else echo review >> %s; fi`, usageJSON("owner/repo", "owner", 1, 1, 1, 1), shellPath(count)))
	clock := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	r.now = func() time.Time { return clock }
	if _, err := r.Usage(context.Background(), f.workspace, "owner/repo", "owner"); err != nil {
		t.Fatal(err)
	}
	clock = clock.Add(permitLifetime + time.Nanosecond)
	if _, err := r.Review(context.Background(), f.workspace); !errorCode(err, "permit_required") {
		t.Fatalf("expired permit accepted: %v", err)
	}
	if _, err := os.Stat(count); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expired permit launched a process: %v", err)
	}
	if _, err := New(f.manager, f.executable(t, "exit 0"), map[string]string{"GH_TOKEN": "secret"}); !errorCode(err, "configuration_invalid") {
		t.Fatalf("unapproved auth variable accepted: %v", err)
	}
	if _, err := New(f.manager, f.executable(t, "exit 0"), map[string]string{"HOME": "relative/home"}); !errorCode(err, "configuration_invalid") {
		t.Fatalf("relative auth path accepted: %v", err)
	}
}

func TestReviewCannotRetireAnotherAttemptPreparingToStart(t *testing.T) {
	f := newProcessFixture(t)
	r := f.runner(t, "exit 0")
	key := keyFor(f.workspace)
	permit := &usagePermit{workspace: key, issued: r.now()}
	r.permits[key] = permit
	owner := r.claimReviewPermit(key)
	if owner != permit {
		t.Fatal("first attempt did not claim the permit")
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	if capture, err := r.Review(ctx, f.workspace); !errorCode(err, "permit_required") || capture.Started {
		t.Fatalf("competing attempt entered preparation: %+v %v", capture, err)
	}
	cancel()
	starts := 0
	verify := func(context.Context) error { return nil }
	launch := func() error { starts++; return nil }
	if err := r.startWithReviewPermit(t.Context(), key, owner, verify, launch); err != nil {
		t.Fatal("competing attempt revoked owner's admission", err)
	}
	if err := r.startWithReviewPermit(t.Context(), key, owner, verify, launch); !errorCode(err, "permit_required") || starts != 1 {
		t.Fatalf("claimed permit did not remain one-use: starts=%d err=%v", starts, err)
	}
}

func TestConcurrentReviewsConsumePermitExactlyOnce(t *testing.T) {
	f := newProcessFixture(t)
	count := filepath.Join(f.dir, "review.count")
	r := f.runner(t, fmt.Sprintf(`if [ "$1" = usage ]; then printf '%%s' %q; else echo started >> %s; sleep 0.2; printf complete; fi`, usageJSON("owner/repo", "owner", 1, 1, 1, 1), shellPath(count)))
	if _, err := r.Usage(context.Background(), f.workspace, "owner/repo", "owner"); err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	errs := make([]error, 2)
	var wg sync.WaitGroup
	for i := range errs {
		wg.Add(1)
		go func(i int) { defer wg.Done(); <-start; _, errs[i] = r.Review(context.Background(), f.workspace) }(i)
	}
	close(start)
	wg.Wait()
	success, denied := 0, 0
	for _, err := range errs {
		if err == nil {
			success++
		} else if errorCode(err, "permit_required") {
			denied++
		} else {
			t.Errorf("unexpected review result: %v", err)
		}
	}
	if success != 1 || denied != 1 {
		t.Fatalf("one-use permit results: success=%d denied=%d errors=%v", success, denied, errs)
	}
	data, err := os.ReadFile(count)
	if err != nil || strings.Count(string(data), "started") != 1 {
		t.Fatalf("review launches=%q err=%v", data, err)
	}
}

func TestReviewCancellationAndOutputBoundsAreUnknownAfterStart(t *testing.T) {
	f := newProcessFixture(t)
	started := filepath.Join(f.dir, "started")
	r := f.runner(t, fmt.Sprintf(`if [ "$1" = usage ]; then printf '%%s' %q; else touch %s; sleep 30; fi`, usageJSON("owner/repo", "owner", 1, 1, 1, 1), shellPath(started)))
	if _, err := r.Usage(context.Background(), f.workspace, "owner/repo", "owner"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	type reviewResult struct {
		capture Capture
		err     error
	}
	done := make(chan reviewResult, 1)
	go func() { capture, err := r.Review(ctx, f.workspace); done <- reviewResult{capture, err} }()
	deadline := time.After(3 * time.Second)
	for {
		if _, err := os.Stat(started); err == nil {
			break
		}
		select {
		case <-deadline:
			t.Fatal("review process did not start")
		case <-time.After(5 * time.Millisecond):
		}
	}
	cancel()
	select {
	case outcome := <-done:
		if !outcomeUnknown(outcome.err) || !outcome.capture.Started || !outcome.capture.Interrupted {
			t.Fatalf("canceled process not marked interrupted: started=%v interrupted=%v err=%v", outcome.capture.Started, outcome.capture.Interrupted, outcome.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("canceled process did not return within bound")
	}

	f2 := newProcessFixture(t)
	big := strings.Repeat("x", maxReviewOutput+1)
	r2 := f2.runner(t, fmt.Sprintf(`if [ "$1" = usage ]; then printf '%%s' %q; else printf '%%s' %q; fi`, usageJSON("owner/repo", "owner", 1, 1, 1, 1), big))
	if _, err := r2.Usage(context.Background(), f2.workspace, "owner/repo", "owner"); err != nil {
		t.Fatal(err)
	}
	capture, err := r2.Review(context.Background(), f2.workspace)
	if !outcomeUnknown(err) || !capture.Started || !capture.Interrupted || len(capture.Stdout) > maxReviewOutput {
		t.Fatalf("output-bound result capture=%d started=%v err=%v", len(capture.Stdout), capture.Started, err)
	}
	if strings.Contains(err.Error(), f2.dir) || strings.Contains(err.Error(), "x") {
		t.Fatalf("unsafe error text: %v", err)
	}
}

func TestReviewOutputOverflowCancelsChildThatIgnoresClosedPipe(t *testing.T) {
	f := newProcessFixture(t)
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 required for a child that deliberately ignores EPIPE")
	}
	marker := filepath.Join(f.dir, "started-once")
	status := usageJSON("owner/repo", "owner", 1, 1, 1, 1)
	script := fmt.Sprintf(`#!%s
import sys, time
if sys.argv[1] == "usage":
    print(%q)
    raise SystemExit(0)
with open(%q, "w", encoding="utf-8") as f:
    f.write("started")
try:
    sys.stdout.buffer.write(b"x" * %d)
    sys.stdout.flush()
except BrokenPipeError:
    time.sleep(30)
time.sleep(30)
`, python, status, marker, maxReviewOutput+1)
	executable := filepath.Join(f.dir, "fake-overflow-agent")
	if err := os.WriteFile(executable, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	r := f.runnerExecutable(t, executable)
	if _, err := r.Usage(context.Background(), f.workspace, "owner/repo", "owner"); err != nil {
		t.Fatalf("usage: %v", err)
	}
	started := time.Now()
	capture, err := r.Review(context.Background(), f.workspace)
	duration := time.Since(started)
	if !outcomeUnknown(err) || !capture.Started || len(capture.Stdout) > maxReviewOutput || duration > 3*time.Second {
		t.Fatalf("overflow did not promptly cancel: started=%v bytes=%d duration=%s err=%v", capture.Started, len(capture.Stdout), duration, err)
	}
	if data, readErr := os.ReadFile(marker); readErr != nil || string(data) != "started" {
		t.Fatalf("child launch marker=%q err=%v", data, readErr)
	}
	if strings.Contains(err.Error(), f.dir) || strings.Contains(err.Error(), strings.Repeat("x", 32)) {
		t.Fatalf("unsafe overflow error: %v", err)
	}
}

func TestReviewSourceChangeRetainsCaptureAndDescendantPipeIsBounded(t *testing.T) {
	f := newProcessFixture(t)
	r := f.runner(t, fmt.Sprintf(`if [ "$1" = usage ]; then printf '%%s' %q; else printf 'captured'; printf 'tamper\n' > source.txt; exit 9; fi`, usageJSON("owner/repo", "owner", 1, 1, 1, 1)))
	if _, err := r.Usage(context.Background(), f.workspace, "owner/repo", "owner"); err != nil {
		t.Fatal(err)
	}
	capture, err := r.Review(context.Background(), f.workspace)
	if !errorCode(err, "source_changed") || !outcomeUnknown(err) || !capture.Started || string(capture.Stdout) != "captured" {
		t.Fatalf("source mutation result capture=%+v err=%v", capture, err)
	}

	if _, err := exec.LookPath("ps"); err != nil {
		t.Log("inherited-pipe case skipped: process observation requires ps")
		return
	}

	f2 := newProcessFixture(t)
	pidFile := filepath.Join(f2.dir, "descendant.pid")
	r2 := f2.runner(t, fmt.Sprintf(`if [ "$1" = usage ]; then printf '%%s' %q; else sleep 30 & echo $! > %s; exit 0; fi`, usageJSON("owner/repo", "owner", 1, 1, 1, 1), shellPath(pidFile)))
	if _, err := r2.Usage(context.Background(), f2.workspace, "owner/repo", "owner"); err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	_, err = r2.Review(context.Background(), f2.workspace)
	if !outcomeUnknown(err) || time.Since(started) > 4*time.Second {
		t.Fatalf("inherited pipe was not bounded: duration=%s err=%v", time.Since(started), err)
	}
	assertOwnedDescendantExited(t, readOwnedDescendantPID(t, pidFile))
}

func TestReviewStderrLimitIsApplied(t *testing.T) {
	f := newProcessFixture(t)
	tooMuch := strings.Repeat("e", maxErrorOutput+1)
	r := f.runner(t, fmt.Sprintf(`if [ "$1" = usage ]; then printf '%%s' %q; else printf '%%s' %q >&2; fi`, usageJSON("owner/repo", "owner", 1, 1, 1, 1), tooMuch))
	if _, err := r.Usage(context.Background(), f.workspace, "owner/repo", "owner"); err != nil {
		t.Fatal(err)
	}
	capture, err := r.Review(context.Background(), f.workspace)
	if !outcomeUnknown(err) || !capture.Started || len(capture.Stderr) > maxErrorOutput {
		t.Fatalf("stderr bound result length=%d started=%v err=%v", len(capture.Stderr), capture.Started, err)
	}
}

func errorCode(err error, code string) bool {
	var typed *Error
	return errors.As(err, &typed) && typed.Code == code
}
func outcomeUnknown(err error) bool {
	var typed *Error
	return errors.As(err, &typed) && typed.OutcomeUnknown
}

func ownedDescendantRunning(pid int) (bool, error) {
	// A zombie has exited; only its system parent can reap it. Do not mistake
	// a defunct adopted worker for execution that survived cancellation.
	output, err := exec.Command("ps", "-o", "stat=", "-p", strconv.Itoa(pid)).Output()
	state := strings.TrimSpace(string(output))
	if err != nil {
		var exit *exec.ExitError
		// ps uses exit 1 without a diagnostic when the selected process is
		// absent. An executable failure or diagnostic is not exit evidence.
		if errors.As(err, &exit) && exit.ExitCode() == 1 && state == "" && len(exit.Stderr) == 0 {
			return false, nil
		}
		return false, fmt.Errorf("observe owned descendant %d: %w", pid, err)
	}
	if state == "" {
		return false, fmt.Errorf("observe owned descendant %d: missing process state", pid)
	}
	return !strings.HasPrefix(state, "Z"), nil
}

func readOwnedDescendantPID(t *testing.T, path string) int {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		raw, err := os.ReadFile(path)
		pid, parseErr := strconv.Atoi(strings.TrimSpace(string(raw)))
		if err == nil && parseErr == nil && pid > 1 && pid != os.Getpid() {
			t.Cleanup(func() {
				running, err := ownedDescendantRunning(pid)
				if err != nil {
					t.Error(err)
				} else if running {
					// Safety cleanup on failure only, never the success condition.
					if process, err := os.FindProcess(pid); err == nil {
						_ = process.Kill()
					}
					t.Errorf("owned descendant %d survived its test", pid)
				}
			})
			return pid
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("owned descendant did not record its PID")
	return 0
}

func assertOwnedDescendantExited(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		running, err := ownedDescendantRunning(pid)
		if err != nil {
			t.Fatal(err)
		}
		if !running {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("review descendant survived owned process-group cleanup")
}

func TestReviewOwnedProcessGroupStopsWorkersAcrossExitModes(t *testing.T) {
	if !processGroupsSupported {
		t.Skip("concrete provider execution requires Unix process groups")
	}
	if _, err := exec.LookPath("ps"); err != nil {
		t.Skip("ps required to observe descendant exit")
	}
	for _, mode := range []string{"cancel", "timeout", "overflow", "wrapper-exit"} {
		t.Run(mode, func(t *testing.T) {
			f := newProcessFixture(t)
			// This sibling remains in the test's group, outside the owned review
			// group. Review cancellation must leave it running.
			unrelated := exec.Command("sleep", "30")
			if err := unrelated.Start(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = unrelated.Process.Kill(); _ = unrelated.Wait() })
			pidFile := filepath.Join(f.dir, "owned-worker.pid")
			// This worker inherits the owned group, but closes all capture pipes.
			// The wrapper's ordinary exit must still terminate it.
			body := fmt.Sprintf(`sleep 30 </dev/null >/dev/null 2>&1 &
echo $! > %s
`, shellPath(pidFile))
			switch mode {
			case "wrapper-exit":
				body += "printf 'wrapper capture'; exit 0"
			case "overflow":
				body += `while :; do printf 'xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx'; done`
			default:
				body += "wait"
			}
			r := f.runner(t, fmt.Sprintf(`if [ "$1" = usage ]; then printf '%%s' %q; else
%s
fi`, usageJSON("owner/repo", "owner", 1, 1, 1, 1), body))
			if _, err := r.Usage(t.Context(), f.workspace, "owner/repo", "owner"); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			if mode == "timeout" {
				ctx, cancel = context.WithTimeout(t.Context(), 500*time.Millisecond)
			}
			defer cancel()
			type outcome struct {
				capture Capture
				err     error
			}
			done := make(chan outcome, 1)
			go func() { capture, err := r.Review(ctx, f.workspace); done <- outcome{capture, err} }()
			pid := readOwnedDescendantPID(t, pidFile)
			if mode == "cancel" {
				cancel()
			}
			var result outcome
			select {
			case result = <-done:
			case <-time.After(4 * time.Second):
				cancel()
				t.Fatal("owned review group did not stop within bound")
			}
			if !result.capture.Started {
				t.Fatal("fixture never started")
			}
			if mode == "wrapper-exit" {
				if string(result.capture.Stdout) != "wrapper capture" || result.capture.ExitCode != 0 {
					t.Fatal("ordinary wrapper capture changed", result.capture, result.err)
				}
				// The stopped worker may remain observable until its new
				// parent reaps it; that is not confirmed group absence.
				if result.capture.Exited {
					if result.err != nil {
						t.Fatal("confirmed group exit was not reported", result.err)
					}
				} else if !errorCode(result.err, "process_failed") || !outcomeUnknown(result.err) {
					t.Fatal("unconfirmed group exit was reported as complete", result.err)
				}
			} else if !outcomeUnknown(result.err) {
				t.Fatal("interrupted review was falsely completed", result.err)
			}
			if mode == "timeout" && !errors.Is(ctx.Err(), context.DeadlineExceeded) {
				t.Fatalf("descendant fixture did not reach the deadline: %v", ctx.Err())
			}
			assertOwnedDescendantExited(t, pid)
			running, err := ownedDescendantRunning(unrelated.Process.Pid)
			if err != nil {
				t.Fatal(err)
			}
			if !running {
				t.Fatal("review cleanup killed an unrelated sibling process")
			}
			if _, err := r.Review(t.Context(), f.workspace); !errorCode(err, "permit_required") {
				t.Fatal("interruption retained spend permit", err)
			}
		})
	}
}

func TestOwnedProcessConfigurationRejectsUnsupportedAndStartFailureIsSafe(t *testing.T) {
	if !processGroupsSupported {
		if _, err := New(&reviewworkspace.Manager{}, os.Args[0], nil); !errorCode(err, "configuration_invalid") {
			t.Fatal("unsupported host accepted provider execution", err)
		}
		return
	}
	command := exec.CommandContext(t.Context(), filepath.Join(t.TempDir(), "absent-executable"))
	cleanup, err := configureOwnedProcess(command)
	if err != nil {
		t.Fatal(err)
	}
	if err = command.Start(); err == nil {
		t.Fatal("missing executable started")
	}
	if _, err = cleanup(); !errors.Is(err, os.ErrProcessDone) {
		t.Fatal("start failure acquired a group", err)
	}
	if err = command.Cancel(); !errors.Is(err, os.ErrProcessDone) {
		t.Fatal("start failure cancellation targeted a process", err)
	}
	// No process has been allocated: the ownership checks must never signal
	// process group zero (the caller) on either cancellation or cleanup.
	invalid := exec.CommandContext(t.Context(), os.Args[0])
	invalid.Process = &os.Process{Pid: 0}
	cleanup, err = configureOwnedProcess(invalid)
	if !errorCode(err, "configuration_invalid") || cleanup != nil {
		t.Fatal("preexisting process accepted as a new owned group", err)
	}
}

func TestUsageFailureStagesPreserveSafeErrorsAndRevokePermit(t *testing.T) {
	for _, tc := range []struct {
		name, script string
		stage        FailureStage
	}{
		{"not-started", "", FailureStageCommandNotStarted},
		{"nonzero", "printf 'private provider token' >&2; exit 7", FailureStageCommandFailed},
		{"overflow", "head -c 65537 /dev/zero", FailureStageCommandFailed},
		{"timeout", "exec sleep 60", FailureStageTimeout},
		{"malformed-response", "printf 'private invalid provider output'", FailureStageResponseUnproven},
		{"caller-deadline", "exec sleep 60", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newProcessFixture(t)
			r := f.runner(t, fmt.Sprintf("printf '%%s' %q", usageJSON("owner/repo", "owner", 1, 3, 0, 3600000)))
			if _, err := r.Usage(t.Context(), f.workspace, "owner/repo", "owner"); err != nil {
				t.Fatal(err)
			}
			if tc.name == "timeout" {
				// Exercise the subprocess deadline without waiting for the production default.
				r.usageTimeout = 250 * time.Millisecond
			}
			if tc.name == "not-started" {
				if err := os.Remove(r.executable); err != nil {
					t.Fatal(err)
				}
			} else {
				f.executable(t, tc.script)
			}
			ctx := t.Context()
			cancel := func() {}
			if tc.name == "caller-deadline" {
				ctx, cancel = context.WithTimeout(ctx, 100*time.Millisecond)
			}
			defer cancel()
			started := time.Now()
			usage, err := r.Usage(ctx, f.workspace, "owner/repo", "owner")
			var failure *Error
			if !errors.As(err, &failure) || failure.Code != "usage_unavailable" || failure.FailureStage != tc.stage || failure.OutcomeUnknown || usage != (Usage{}) || err.Error() != "Included review allowance could not be verified." {
				t.Fatalf("unsafe or missing usage stage: code=%v stage=%v", errorCode(err, "usage_unavailable"), failure)
			}
			if tc.name == "timeout" && (time.Since(started) < r.usageTimeout || time.Since(started) > r.usageTimeout+5*time.Second) {
				t.Fatal("internal usage deadline changed")
			}
			if _, err := r.Review(t.Context(), f.workspace); !errorCode(err, "permit_required") {
				t.Fatal("failed usage retained permission", err)
			}
		})
	}
}

func TestUsagePrecommandContextKeepsUnclassifiedFailure(t *testing.T) {
	f := newProcessFixture(t)
	r := f.runner(t, "exit 99")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for _, current := range []context.Context{nil, ctx} {
		_, err := r.Usage(current, f.workspace, "owner/repo", "owner")
		var failure *Error
		if !errors.As(err, &failure) || failure.Code != "usage_unavailable" || failure.FailureStage != "" || failure.OutcomeUnknown {
			t.Fatal("context failure gained a command stage", err)
		}
	}
	for _, stage := range []FailureStage{FailureStageCommandNotStarted, FailureStageTimeout, FailureStageCommandFailed, FailureStageResponseUnproven, "private_path_or_token"} {
		if got := (&Error{Code: "usage_unavailable", FailureStage: stage}).Error(); got != "Included review allowance could not be verified." {
			t.Fatal("stage exposed error details")
		}
	}
}

func TestUsageGenerationDoesNotRestartAfterPermitConsumption(t *testing.T) {
	f := newProcessFixture(t)
	r := f.runner(t, fmt.Sprintf("if [ \"$1\" = usage ]; then printf '%%s' %q; else printf review; fi", usageJSON("owner/repo", "owner", 2, 3, 0, 3600000)))
	key := keyFor(f.workspace)
	if _, err := r.Usage(t.Context(), f.workspace, "owner/repo", "owner"); err != nil {
		t.Fatal(err)
	}
	first := r.usageGeneration[key].generation
	if _, err := r.Review(t.Context(), f.workspace); err != nil {
		t.Fatal(err)
	}
	if _, retained := r.usageGeneration[key]; retained {
		t.Fatal("consumed permit retained a generation entry")
	}
	if _, err := r.Usage(t.Context(), f.workspace, "owner/repo", "owner"); err != nil {
		t.Fatal(err)
	}
	if after := r.usageGeneration[key].generation; after <= first {
		t.Fatalf("generation reused after workspace entry cleanup: first %d, next %d", first, after)
	}
}

func TestZeroUsageVerifiesSourceBeforeExposingFacts(t *testing.T) {
	f := newProcessFixture(t)
	r := f.runner(t, fmt.Sprintf("printf 'tamper' > source.txt; printf '%%s' %q", usageJSON("owner/repo", "owner", 0, 3, 1234, 3600000)))
	got, err := r.Usage(context.Background(), f.workspace, "owner/repo", "owner")
	if !errorCode(err, "source_changed") || got != (Usage{}) {
		t.Fatal("changed workspace exposed trusted exhausted facts", got, err)
	}
	r.mu.Lock()
	permit := r.permits[keyFor(f.workspace)]
	r.mu.Unlock()
	if permit != nil {
		t.Fatal("zero observation issued permit")
	}
}

func TestUsageTimeoutOverrideIsBoundedAndHonorsCancellation(t *testing.T) {
	f := newProcessFixture(t)
	exe := f.executable(t, "exec sleep 60")
	for _, invalid := range []time.Duration{0, -time.Second, time.Millisecond, 61 * time.Second} {
		if _, err := New(f.manager, exe, nil, WithUsageTimeout(invalid)); !errorCode(err, "configuration_invalid") {
			t.Fatal("invalid timeout accepted", invalid, err)
		}
	}
	r, err := New(f.manager, exe, nil, WithUsageTimeout(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	_, err = r.Usage(t.Context(), f.workspace, "owner/repo", "owner")
	var failure *Error
	if !errors.As(err, &failure) || failure.FailureStage != FailureStageTimeout || time.Since(started) < time.Second || time.Since(started) > 3*time.Second {
		t.Fatal("override did not bound command", err, time.Since(started))
	}
	r, err = New(f.manager, exe, nil, WithUsageTimeout(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	started = time.Now()
	_, err = r.Usage(ctx, f.workspace, "owner/repo", "owner")
	if !errors.As(err, &failure) || failure.FailureStage != "" || time.Since(started) > 2*time.Second {
		t.Fatal("override ignored shorter caller", err, time.Since(started))
	}
	if _, err = r.Review(t.Context(), f.workspace); !errorCode(err, "permit_required") {
		t.Fatal("failed check granted permission", err)
	}
}

func TestUsageTimeoutDefaultAndOverrideAllowSuccessfulCheck(t *testing.T) {
	f := newProcessFixture(t)
	exe := f.executable(t, fmt.Sprintf("sleep 0.1\nprintf '%%s' %q", usageJSON("owner/repo", "owner", 1, 3, 0, 3600000)))
	defaultRunner, err := New(f.manager, exe, nil)
	if err != nil {
		t.Fatal(err)
	}
	if defaultRunner.usageTimeout != 15*time.Second {
		t.Fatal("production usage deadline changed", defaultRunner.usageTimeout)
	}
	const override = 2 * time.Second
	r, err := New(f.manager, exe, nil, WithUsageTimeout(override))
	if err != nil {
		t.Fatal(err)
	}
	if r.usageTimeout != override {
		t.Fatal("configured usage deadline was not retained", r.usageTimeout)
	}
	u, err := r.Usage(t.Context(), f.workspace, "owner/repo", "owner")
	if err != nil || u.Remaining != 1 {
		t.Fatal("valid check within the override was lost", u, err)
	}
}

func TestZeroUsageRejectsWorkspaceChangedByCommand(t *testing.T) {
	f := newProcessFixture(t)
	r := f.runner(t, fmt.Sprintf(`printf changed > source.txt; printf '%%s' %q`, usageJSON("owner/repo", "owner", 0, 5, 0, 1)))
	usage, err := r.Usage(context.Background(), f.workspace, "owner/repo", "owner")
	if !errorCode(err, "source_changed") || usage != (Usage{}) {
		t.Fatalf("changed workspace retained exhaustion: %+v %v", usage, err)
	}
	if capture, err := r.Review(context.Background(), f.workspace); !errorCode(err, "source_changed") || capture.Started {
		t.Fatalf("changed workspace authorized review: %v", err)
	}
}

func TestUsageRetryRefusesChangedWorkspaceBeforeSecondSpawn(t *testing.T) {
	const unavailable = `{"type":"status","phase":"usage","status":"unavailable","organization":"owner","includedReviews":{"state":"unavailable","reason":"lookup_failed","remaining":null},"billingPeriod":{"state":"unavailable","reason":"lookup_failed","usageBillingStatus":null}}`
	f := newProcessFixture(t)
	log := filepath.Join(f.dir, "usage-invocations")
	r := f.runner(t, fmt.Sprintf(`printf '%%s\n' "$*" >> %s
printf changed > source.txt
printf '%%s' %q
exit 1`, shellPath(log), unavailable))
	got, err := r.Usage(t.Context(), f.workspace, "owner/repo", "owner")
	if !errorCode(err, "source_changed") || got != (Usage{}) {
		t.Fatalf("changed workspace returned unsafe usage facts: %+v %v", got, err)
	}
	if raw, err := os.ReadFile(log); err != nil || string(raw) != "usage --agent\n" {
		t.Fatalf("usage retried after source changed: %q %v", raw, err)
	}
}

func TestPermitMissKeepsPendingUsageGeneration(t *testing.T) {
	f := newProcessFixture(t)
	started := filepath.Join(f.dir, "usage-started")
	release := filepath.Join(f.dir, "release-usage")
	unblock := func() { _ = os.WriteFile(release, nil, 0600) }
	t.Cleanup(unblock)
	r := f.runner(t, fmt.Sprintf(`if [ "$1" != usage ]; then printf review; exit 0; fi
touch %s
while [ ! -f %s ]; do sleep 0.01; done
printf '%%s' %q`, shellPath(started), shellPath(release), usageJSON("owner/repo", "owner", 1, 3, 0, 3600000)))
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	type result struct {
		u   Usage
		err error
	}
	done := make(chan result, 1)
	go func() {
		u, err := r.Usage(ctx, f.workspace, "owner/repo", "owner")
		done <- result{u, err}
	}()
	for {
		if _, err := os.Stat(started); err == nil {
			break
		}
		if ctx.Err() != nil {
			t.Fatal("usage subprocess did not start")
		}
		time.Sleep(time.Millisecond)
	}
	if capture, err := r.Review(ctx, f.workspace); !errorCode(err, "permit_required") || capture.Started {
		t.Fatalf("review before permit: %+v %v", capture, err)
	}
	unblock()
	select {
	case got := <-done:
		if got.err != nil || got.u.Remaining != 1 {
			t.Fatalf("permit miss invalidated pending usage: %+v %v", got.u, got.err)
		}
	case <-ctx.Done():
		t.Fatal("usage did not complete")
	}
	if capture, err := r.Review(ctx, f.workspace); err != nil || !capture.Started {
		t.Fatalf("completed usage did not grant review: %+v %v", capture, err)
	}
	if capture, err := r.Review(ctx, f.workspace); !errorCode(err, "permit_required") || capture.Started {
		t.Fatalf("review permit was reusable: %+v %v", capture, err)
	}
}

func TestUsageClassifiesInitialVerificationBeforeLaunch(t *testing.T) {
	for _, tc := range []struct {
		name, code string
	}{
		{"local Git unavailable", "usage_unavailable"},
		{"workspace contents changed", "source_changed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newProcessFixture(t)
			launched := filepath.Join(f.dir, "unexpected-usage-launch")
			r := f.runner(t, fmt.Sprintf(": > %s", shellPath(launched)))
			if tc.code == "usage_unavailable" {
				wrapper := filepath.Join(f.dir, "temporary-git")
				if err := os.WriteFile(wrapper, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
					t.Fatal(err)
				}
				var err error
				r.manager, err = reviewworkspace.New(filepath.Join(f.dir, "private-data"), wrapper)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.Remove(wrapper); err != nil {
					t.Fatal(err)
				}
			} else if err := os.WriteFile(filepath.Join(f.workspace.Directory, "source.txt"), []byte("local edit\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := r.Usage(t.Context(), f.workspace, "owner/repo", "owner"); !errorCode(err, tc.code) {
				t.Fatalf("initial verification: want %s, got %v", tc.code, err)
			}
			if _, err := os.Stat(launched); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("usage launched without initial verification", err)
			}
		})
	}
}

func TestFirstUsageVerifiesAfterHomePreparation(t *testing.T) {
	f := newIsolatedHomeFixture(t)
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	homes := filepath.Join(f.dir, "homes")
	marker := filepath.Join(f.dir, "verified-in-home-preparation")
	wrapper := filepath.Join(f.dir, "git-availability-wrapper")
	if err := os.WriteFile(wrapper, []byte(fmt.Sprintf(`#!/bin/sh
for home in %s/run-*; do
  if [ -d "$home" ]; then : > %s; exit 73; fi
done
exec %s "$@"
`, shellPath(homes), shellPath(marker), shellPath(git))), 0700); err != nil {
		t.Fatal(err)
	}
	launched := filepath.Join(f.dir, "unexpected-usage-launch")
	r, err := New(f.manager, f.executable(t, fmt.Sprintf(": > %s", shellPath(launched))),
		map[string]string{"HOME": filepath.Join(f.dir, "shared")}, WithIsolatedHomes(homes))
	if err != nil {
		t.Fatal(err)
	}
	r.manager, err = reviewworkspace.New(filepath.Join(f.dir, "private-data"), wrapper)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Usage(t.Context(), f.workspace, "owner/repo", "owner"); !errorCode(err, "usage_unavailable") {
		t.Fatal("local verification outage was not reported", err)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatal("first probe did not verify after home preparation", err)
	}
	if _, err := os.Stat(launched); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("usage launched after a local verification outage", err)
	}
}

func TestUsageRetryReportsLocalVerificationUnavailable(t *testing.T) {
	const unavailable = `{"type":"status","phase":"usage","status":"unavailable","organization":"owner","includedReviews":{"state":"unavailable","reason":"lookup_failed","remaining":null},"billingPeriod":{"state":"unavailable","reason":"lookup_failed","usageBillingStatus":null}}`
	f := newIsolatedHomeFixture(t)
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	invocations := filepath.Join(f.dir, "usage-invocations")
	gitWrapper := filepath.Join(f.dir, "git-wrapper")
	homes := filepath.Join(f.dir, "homes")
	guardObservedHome := filepath.Join(f.dir, "guard-observed-home")
	if err := os.WriteFile(gitWrapper, []byte(fmt.Sprintf(`#!/bin/sh
if [ -f %s ]; then
  for home in %s/run-*; do
    if [ -d "$home" ]; then : > %s; break; fi
  done
  exit 73
fi
exec %s "$@"
`, shellPath(invocations), shellPath(homes), shellPath(guardObservedHome), shellPath(git))), 0700); err != nil {
		t.Fatal(err)
	}
	r, err := New(f.manager, f.executable(t, fmt.Sprintf(`printf '%%s\n' "$*" >> %s
printf '%%s' %q
exit 1`, shellPath(invocations), unavailable)),
		map[string]string{"HOME": filepath.Join(f.dir, "shared")}, WithIsolatedHomes(homes))
	if err != nil {
		t.Fatal(err)
	}
	r.manager, err = reviewworkspace.New(filepath.Join(f.dir, "private-data"), gitWrapper)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.manager.Verify(t.Context(), f.workspace); err != nil {
		t.Fatalf("ordinary workspace failed before simulated local outage: %v", err)
	}
	got, err := r.Usage(t.Context(), f.workspace, "owner/repo", "owner")
	var failure *Error
	if !errors.As(err, &failure) || failure.Code != "usage_unavailable" || failure.FailureStage != "" || got != (Usage{}) {
		t.Fatalf("local verification outage incorrectly classified: %+v %v", got, err)
	}
	if raw, err := os.ReadFile(invocations); err != nil || string(raw) != "usage --agent\n" {
		t.Fatalf("provider command should not retry without verification: %q %v", raw, err)
	}
	if _, err := os.Stat(guardObservedHome); err != nil {
		t.Fatal("retry verification did not run after HOME preparation", err)
	}
	if err := os.Remove(invocations); err != nil {
		t.Fatal(err)
	}
	if err := r.manager.Verify(t.Context(), f.workspace); err != nil {
		t.Fatalf("workspace did not recover unchanged: %v", err)
	}
}

func TestUsageClassificationPreservesAllowanceAfterOwnedExit(t *testing.T) {
	capture := Capture{Started: true, Exited: true, ExitCode: 0, Stdout: []byte(usageJSON("owner/repo", "owner", 2, 4, 0, 1))}
	usage, err := classifyUsageRun(runResult{capture: capture}, "owner/repo", "owner")
	if err != nil || usage.Remaining != 2 {
		t.Fatal("proven exit did not preserve valid allowance", usage, err)
	}
}

func TestUsageClassificationUsesOwnedCommandOutcome(t *testing.T) {
	result := runResult{capture: Capture{Started: true, Exited: true, ExitCode: 7}}
	_, err := classifyUsageRun(result, "owner/repo", "owner")
	var failure *Error
	if !errors.As(err, &failure) || failure.FailureStage != FailureStageCommandFailed {
		t.Fatal("ordinary nonzero exit should remain a command failure", err)
	}
}

func TestVerifiedExhaustionFencesOnlyOlderMatchingAdmissions(t *testing.T) {
	key := func(dir, repo string) workspaceKey { return workspaceKey{directory: dir, repositoryCanonical: repo} }
	issued, pending := key("issued", "owner/repo"), key("pending", "owner/repo")
	newer, reading := key("newer", "owner/repo"), key("zero", "owner/repo")
	otherRepo, otherOrg := key("other-repo", "owner/other"), key("other-org", "owner/repo")
	r := &Runner{permits: map[workspaceKey]*usagePermit{issued: {workspace: issued}, newer: {workspace: newer}, otherRepo: {workspace: otherRepo}, otherOrg: {workspace: otherOrg}},
		usageGeneration: map[workspaceKey]usageQuery{
			issued: {generation: 1, launched: 1, organization: "owner"}, pending: {generation: 2, launched: 2, organization: "owner"},
			newer: {generation: 9, launched: 9, organization: "owner"}, reading: {generation: 5, launched: 5, organization: "owner"},
			otherRepo: {generation: 3, launched: 3, organization: "owner"}, otherOrg: {generation: 4, launched: 4, organization: "another"},
		}}
	r.fenceOlderQuotaPermits(reading, "owner", 5, 7)
	if r.usageGeneration[issued] != (usageQuery{}) || r.permits[issued] != nil {
		t.Fatal("exhaustion allowed an older matching admission")
	}
	if got := r.usageGeneration[pending]; got.generation != 2 || !got.positiveFenced || r.permits[pending] != nil {
		t.Fatal("exhaustion did not retain the pending read's identity while fencing its positive result", got)
	}
	if r.usageGeneration[reading].positiveFenced {
		t.Fatal("zero probe fenced itself")
	}
	r.usageGeneration[reading] = usageQuery{generation: 8, launched: 6, organization: "owner"}
	r.fenceOlderQuotaPermits(reading, "owner", 5, 7)
	if !r.usageGeneration[reading].positiveFenced {
		t.Fatal("same-workspace replacement launched before collection was not fenced")
	}
	r.usageGeneration[reading] = usageQuery{generation: 9, launched: 8, organization: "owner"}
	r.fenceOlderQuotaPermits(reading, "owner", 5, 7)
	if r.usageGeneration[reading].positiveFenced {
		t.Fatal("same-workspace replacement launched after collection was fenced")
	}
	for _, live := range []workspaceKey{newer, otherRepo, otherOrg} {
		if r.usageGeneration[live] == (usageQuery{}) || r.permits[live] == nil {
			t.Fatal("exhaustion disturbed an unrelated or newer admission")
		}
	}
}

func TestReviewPreStartVerificationOutageDoesNotReportSourceChanged(t *testing.T) {
	f := newProcessFixture(t)
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	localGit := filepath.Join(f.dir, "verification-git")
	if err := os.Symlink(git, localGit); err != nil {
		t.Fatal(err)
	}
	manager, err := reviewworkspace.New(filepath.Join(f.dir, "private-data"), localGit)
	if err != nil {
		t.Fatal(err)
	}
	if err := manager.Verify(t.Context(), f.workspace); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(localGit); err != nil {
		t.Fatal(err)
	}
	key := keyFor(f.workspace)
	now := time.Now()
	permit := &usagePermit{workspace: key, issued: now}
	r := &Runner{manager: manager, now: func() time.Time { return now }, permits: map[workspaceKey]*usagePermit{key: permit}}
	capture, err := r.ReviewWithStart(t.Context(), f.workspace, func(time.Time) {
		t.Fatal("command started without initial verification")
	})
	if capture.Started || !errorCode(err, "process_failed") || outcomeUnknown(err) {
		t.Fatalf("initial verification outage was not a known process failure: %+v %v", capture, err)
	}
	err = r.startWithReviewPermit(t.Context(), key, permit, func(ctx context.Context) error {
		return manager.Verify(ctx, f.workspace)
	}, func() error {
		t.Fatal("command started without verified source")
		return nil
	})
	if !errorCode(err, "process_failed") || outcomeUnknown(err) {
		t.Fatalf("pre-start verification outage was not a known process failure: %v", err)
	}
}

func TestFinalVerificationClassifiesOperationalOutage(t *testing.T) {
	for _, tc := range []struct {
		name, usageCode, reviewCode string
	}{
		{"local Git unavailable", "usage_unavailable", "process_failed"},
		{"workspace contents changed", "source_changed", "source_changed"},
	} {
		for _, review := range []bool{false, true} {
			stage := "usage"
			if review {
				stage = "review"
			}
			t.Run(stage+"/"+tc.name, func(t *testing.T) {
				f := newProcessFixture(t)
				git, err := exec.LookPath("git")
				if err != nil {
					t.Fatal(err)
				}
				localGit := filepath.Join(f.dir, "verification-git")
				if err := os.Symlink(git, localGit); err != nil {
					t.Fatal(err)
				}
				manager, err := reviewworkspace.New(filepath.Join(f.dir, "private-data"), localGit)
				if err != nil {
					t.Fatal(err)
				}
				f.manager = manager

				change := "rm -- " + shellPath(localGit)
				if tc.usageCode == "source_changed" {
					change = "echo changed > " + shellPath(filepath.Join(f.workspace.Directory, "source.txt"))
				}
				emitUsage := fmt.Sprintf("printf '%%s' %s", shellPath(usageJSON("owner/repo", "owner", 4, 5, 12000, 3600000)))
				body := change + "\n" + emitUsage
				if review {
					body = "if [ \"$1\" = usage ]; then " + emitUsage + "; else " + change +
						"; printf 'raw capture'; printf 'raw diagnostic' >&2; fi"
				}
				r := f.runner(t, body)
				usage, err := r.Usage(t.Context(), f.workspace, "owner/repo", "owner")
				if !review {
					if usage != (Usage{}) || !errorCode(err, tc.usageCode) || outcomeUnknown(err) {
						t.Fatalf("final usage verification returned %+v, %v; want no facts and %s", usage, err, tc.usageCode)
					}
					return
				}
				if err != nil || usage.Remaining != 4 {
					t.Fatalf("initial usage: %+v %v", usage, err)
				}
				capture, err := r.Review(t.Context(), f.workspace)
				if !errorCode(err, tc.reviewCode) || !outcomeUnknown(err) || !capture.Started || !capture.Exited ||
					string(capture.Stdout) != "raw capture" || string(capture.Stderr) != "raw diagnostic" {
					t.Fatalf("final review verification returned %+v, %v; want retained capture and uncertain %s", capture, err, tc.reviewCode)
				}
			})
		}
	}
}

func TestUsageProbeBecomesFenceableOnlyAtLaunch(t *testing.T) {
	key := workspaceKey{directory: "prepared", repositoryCanonical: "owner/repo"}
	newer := workspaceKey{directory: "newer", repositoryCanonical: key.repositoryCanonical}
	zero := workspaceKey{directory: "zero", repositoryCanonical: key.repositoryCanonical}
	r := &Runner{usageGeneration: map[workspaceKey]usageQuery{
		key:   {generation: 1, organization: "owner"},
		newer: {generation: 2, organization: "owner"},
	}}
	r.nextGeneration.Store(4)
	r.fenceOlderQuotaPermits(zero, "owner", 0, 4)
	if r.usageGeneration[key].positiveFenced {
		t.Fatal("unlaunched first probe was fenced")
	}
	verify := func(context.Context) error { return nil }
	launch := func() error {
		if !r.mu.TryLock() {
			t.Fatal("usage process creation held the runner-wide lock")
		}
		r.mu.Unlock()
		return nil
	}
	if err := r.startUsageProbe(t.Context(), key, 1, verify, launch); err != nil {
		t.Fatal(err)
	}
	collected := r.nextGeneration.Add(1)
	// Another probe can start while the captured observation is being
	// cleaned up and verified, before the fence is applied.
	if err := r.startUsageProbe(t.Context(), newer, 2, verify, launch); err != nil {
		t.Fatal(err)
	}
	r.fenceOlderQuotaPermits(zero, "owner", 0, collected)
	if q := r.usageGeneration[newer]; q.positiveFenced || q.launched <= collected {
		t.Fatalf("probe launched after output collection was fenced: %+v", q)
	}
	if !r.usageGeneration[key].positiveFenced {
		t.Fatal("probe launched before the zero was not fenced")
	}
	if err := r.startUsageProbe(t.Context(), key, 1, verify, launch); err != nil {
		t.Fatal(err)
	}
	if q := r.usageGeneration[key]; q.positiveFenced || q.launched != 8 || q.generation != 1 {
		t.Fatalf("retry did not get fresh launch order under the original token: %+v", q)
	}
	if err := r.startUsageProbe(t.Context(), key, 2, verify, func() error {
		t.Fatal("invalid token launched")
		return nil
	}); err == nil {
		t.Fatal("invalid token passed")
	}
}

func TestFreshExhaustionWithdrawsOlderSameQuotaWorkspacePermit(t *testing.T) {
	f := newProcessFixture(t)
	other, err := f.manager.Prepare(t.Context(), 991, "attempt_2", f.candidate, f.base)
	if err != nil {
		t.Fatal(err)
	}
	other, err = f.manager.BindRepository(t.Context(), other, "owner/repo")
	if err != nil {
		t.Fatal(err)
	}
	// Only the harmless, synthetic usage command is invoked. The test
	// inspects local admission state rather than launching review work.
	r := f.runner(t, fmt.Sprintf(`[ "$1" = usage ] || exit 99
if [ "$PWD" = %s ]; then printf '%%s' %q; else printf '%%s' %q; fi`,
		shellPath(other.Directory), usageJSON("owner/repo", "owner", 0, 4, 5, 10), usageJSON("owner/repo", "owner", 1, 4, 0, 10)))
	if allowance, err := r.Usage(t.Context(), f.workspace, "owner/repo", "owner"); err != nil || allowance.Remaining != 1 {
		t.Fatal("positive local observation missing", allowance, err)
	}
	key := keyFor(f.workspace)
	if r.permits[key] == nil {
		t.Fatal("fresh positive observation did not authorize the pinned workspace")
	}
	if allowance, err := r.Usage(t.Context(), other, "owner/repo", "owner"); !errorCode(err, "rate_limited") || allowance.Remaining != 0 {
		t.Fatal("verified exhaustion not recorded", allowance, err)
	}
	if r.permits[key] != nil || r.usageGeneration[key] != (usageQuery{}) {
		t.Fatal("older admission remained after same-quota exhaustion")
	}
}

func TestVerifiedActiveBillingWithdrawsAnOlderMatchingPermit(t *testing.T) {
	f := newProcessFixture(t)
	other, err := f.manager.Prepare(t.Context(), 991, "attempt_2", f.candidate, f.base)
	if err != nil {
		t.Fatal(err)
	}
	other, err = f.manager.BindRepository(t.Context(), other, "owner/repo")
	if err != nil {
		t.Fatal(err)
	}
	inactive := usageJSON("owner/repo", "owner", 1, 4, 0, 10)
	active := strings.Replace(inactive, `"usageBillingStatus":"inactive"`, `"usageBillingStatus":"active"`, 1)
	r := f.runner(t, fmt.Sprintf(`[ "$1" = usage ] || exit 99
if [ "$PWD" = %s ]; then printf '%%s' %q; else printf '%%s' %q; fi`, shellPath(other.Directory), active, inactive))
	if _, err := r.Usage(t.Context(), f.workspace, "owner/repo", "owner"); err != nil {
		t.Fatal(err)
	}
	key := keyFor(f.workspace)
	old := r.permits[key]
	unrelated := workspaceKey{directory: "separate", repositoryCanonical: "owner/another"}
	r.permits[unrelated] = &usagePermit{workspace: unrelated, issued: r.now()}
	r.usageGeneration[unrelated] = usageQuery{launched: 1, organization: "owner"}
	if _, err := r.Usage(t.Context(), other, "owner/repo", "owner"); !errorCode(err, "usage_unavailable") {
		t.Fatal("active billing was not refused", err)
	}
	if old == nil || r.permits[key] != nil || r.permits[unrelated] == nil {
		t.Fatal("billing observation changed the wrong permits")
	}
	select {
	case <-old.withdrawn:
	default:
		t.Fatal("old permit waiters were not released")
	}
	if _, err := r.Usage(t.Context(), f.workspace, "owner/repo", "owner"); err != nil || r.permits[key] == nil {
		t.Fatal("verified inactive allowance did not recover", err)
	}
}

func TestReviewProcessExitOneRequiresCompleteOutputCollection(t *testing.T) {
	sleep, err := exec.LookPath("sleep")
	if err != nil {
		t.Skip("missing process timing fixture")
	}
	for _, keepPipe := range []bool{false, true} {
		t.Run(fmt.Sprintf("descendant=%v", keepPipe), func(t *testing.T) {
			f := newProcessFixture(t)
			body := "printf 'benign fixture output'; "
			if keepPipe {
				body += shellPath(sleep) + " 4 & "
			}
			r := f.runner(t, body+"exit 1")
			ctx, cancel := context.WithTimeout(t.Context(), 7*time.Second)
			defer cancel()
			got := r.run(ctx, f.workspace.Directory, []string{"usage"}, maxUsageOutput, maxErrorOutput)
			if !got.capture.Started || got.capture.ExitCode != 1 || string(got.capture.Stdout) != "benign fixture output" {
				t.Fatalf("provider fixture: started=%v status=%d", got.capture.Started, got.capture.ExitCode)
			}
			if (got.err != nil) != keepPipe {
				t.Fatalf("incomplete output was classified like EOF: held=%v err=%v", keepPipe, got.err)
			}
		})
	}
}
