# CI selection

`development-checks.py` compares a candidate against the exact source of a successful CI run. A push uses the latest successful push run on the same branch. A pull request uses its base commit when a push run already succeeded for exactly that commit. Added or modified Markdown at the root or under `docs/` and the PR and issue templates can qualify as documentation-only. Markdown that code embeds or reads (`CODE_READ_DOCS`), anything under `skills/`, and deletions select substantive checks. On `develop` pushes only, website source and assets and the browser-experience document can also reuse backend qualification. Missing, malformed or unavailable source comparisons select full checks. See [build publication](../../docs/releases.md) for which other checks these selections retain.

## Go race scope

Every `develop` push and every PR into `main` runs all twelve race shards, including documentation or website changes. The required `validate` check on a main-bound PR requires that full run for the tested merge. A same-repository PR into another branch can scope race on its first attempt when the exact base passed all twelve race shards in a successful `develop` or `main` push run. The selector verifies the merge parents against the event and compares the merge tree with that base. It selects packages owning changed sources or embeds and their transitive reverse importers, including imports made by tests, across both Linux race package graphs. It sizes the matrix from the existing timing records and uses the same race test planner as a full run. A missing comparison, rerun, unqualified base, module or build input change, unmapped path, or failed or empty selection uses all twelve shards. Qualified documentation-only runs outside the mandatory full-race cases skip race. Other substantive check families still run according to the existing qualification policy. The full `develop` run catches races in unrelated packages excluded from a scoped PR run.

`go-tests.py` plans and runs the Go suite for CI and local checks. Most tests do not call `t.Parallel`, so one `go test` process keeps about one core busy. The tool reads `go list` and the recorded durations in `go-test-durations.json`, splits any package that would take more than half a slot into its recorded top-level tests, and packs packages and tests longest-first into the requested shards and then into concurrent worker slots. Each split package also gets one remainder call that skips every recorded name, so new or unrecorded tests always run; remainder calls run first in their worker because their length is unknown. Unrecorded packages run whole with an estimated duration. The plan is deterministic, so every CI shard computes the same partition. The exact names in `ORDINARY_BUDGET_TESTS` are always skipped; `make test-budgets` runs them alone. `python3 tools/ci/go-tests.py plan` prints a shard's calls. After a broad change in test durations, refresh the record from CI: each race shard uploads its timing events as a `go-test-durations-SHARD-COMMIT` artifact, so download all twelve from one successful run into one directory and run `python3 tools/ci/go-tests.py record DIR`, then commit the result. `run --record` records a local run instead, but local timings under several processes differ from the one-process CI shards. A stale record only unbalances shards; it never drops a test.

`make test-race` runs the race suite this way on every core (`GO_TEST_JOBS`, default the CPU count up to eight). `make check-predeploy` is the lighter gate before a development deploy, run once on the integrated tree rather than in every worktree: race on packages changed since `RACE_BASE` (default `origin/develop`, including uncommitted work) except their tests recorded at `PREDEPLOY_SLOW_SECONDS` (default 3) race seconds or more, every other test without race instrumentation, the runtime budgets and vet, with the same source, browser and documentation checks as `make check`. Each test runs exactly once across the two halves. Both halves use the Go test cache, so a rerun after a fix repeats only the packages it affects; failed tests are never cached. A changed `go.mod` or `go.sum` selects every package for race. While developing, `make test-changed` runs the plain, cached tests of the changed packages only. Both local targets pass `--retry-failed`: each failed test runs once more on its own, and one that then passes is reported as flaky (with its first failure output) instead of failing the check. A call with more than five failing tests, or a failure no test names (build error, panic), is not retried. CI race tests run fresh and never retry. Local runs (not CI, and not with `--disk-temp`) give test temp files a per-run directory under `/dev/shm` while at least 1.5 GB of tmpfs stays free and the run holds under 1 GB there; later calls fall back to the disk temp directory. `go test` hands a set `GOTMPDIR` to tests as their `TMPDIR`, so the runner clears it for these calls; the go command's short-lived link directory then counts toward the run's cap. SQLite test stores fsync on every commit, which is slow on the WSL disk when other work is writing. The directory is removed after the run, a killed run's directory is removed by the next run, and this user's `Test*`/`go-build*` temp leftovers older than a day are cleared at the start.

`make ci-selection-check` verifies the full matrix, concurrency groups and required validation dependencies. `test_go_tests.py` checks reverse-dependency selection and that every recorded and new test runs exactly once in the selected packages. Full test, runtime-budget and build ownership is described in [development](../../docs/development.md#build-and-checks).

The [CI scheduling contract](scheduling.md) owns this workflow's job inventory, per-PR and per-branch supersession and publication lock.

`make test-cohort-integration` runs the explicit `cohortintegration`-tagged lifecycle provider/publication fixtures with the race detector. The existing packaged-qualification job runs it without adding a job. These loopback-only fixtures are deliberately excluded from production builds and ordinary test discovery; the CI contract test requires every tagged top-level test to appear in the anchored selection. They cover actual publication, CI batching, metadata pairing, qualification, late watchers and provider-limit handling without external credentials or provider calls.

## Rerun CI on base change

A pull request's CI runs on `opened`, `synchronize` and `reopened`, so changing only its base branch leaves the required checks testing the old base. The controller reports such results as stale (CI from another base), report-only. [`rerun-ci-on-base-change.yml`](../../.github/workflows/rerun-ci-on-base-change.yml) is a reusable workflow that reruns the pull request's latest CI run after a base change: it waits until GitHub has rebuilt `refs/pull/N/merge` on the new base (up to 3 minutes), cancels a run still in progress, and reruns it, so the same required check names update on the PR head. It does nothing when the PR moved again, conflicts with the new base (the next push runs CI), or has no CI run yet. FireController calls it from [`base-change.yml`](../../.github/workflows/base-change.yml).

Another repository adopts it with a caller workflow and one change to its CI:

```yaml
name: Base change
on:
  pull_request:
    types: [edited]
permissions: {}
jobs:
  rerun-ci:
    if: github.event.changes.base != null
    uses: FireController-FireDevOps/FireController/.github/workflows/rerun-ci-on-base-change.yml@develop
    permissions:
      actions: write
      contents: read
      pull-requests: read
    with:
      workflow: ci.yml # the CI workflow file whose run is rerun
```

- The job-level `if` skips title and body edits before a runner starts, so they cost nothing and never create or replace a required check.
- A rerun reuses the original event, whose `GITHUB_SHA` is the old merge commit. The CI must check out the live merge on reruns, for example with `ref: ${{ github.event_name == 'pull_request' && github.run_attempt != '1' && format('refs/pull/{0}/merge', github.event.pull_request.number) || '' }}` on every `actions/checkout`, and must not trust `github.event.pull_request.base.sha` on a rerun (FireController selects full checks then).
- Pull requests from forks get a read-only token, so the rerun call fails for them; push to the fork instead.

Cost: one full CI run per base change (about 13 minutes of `check` wall time on FireController, the same as a push) plus a job of under a minute that mostly waits for the merge ref; title and body edits cost nothing.

## Machine lock

Several agents often share one development machine. Two race suites, or a race suite and a deploy image build, starve each other, and deadline-bound tests then fail for load reasons unrelated to the change. `make check`, `make check-predeploy`, every `go-tests.py run` and `tools/deploy/deploy.py` therefore take one user-wide exclusive lock, `${XDG_CACHE_HOME:-~/.cache}/firecontroller/heavy-work.lock`, and wait for it however long it takes. While waiting they print the holder's PID, start time, directory and command once a minute; `python3 tools/ci/machine_lock.py status` shows it on demand. Steps started under a holder (for example `go-tests.py` inside `make check-predeploy`) reuse its lock. The kernel releases the lock when the holder exits, so a crashed run never leaves it stuck. CI (`CI=true`) never takes it; `FIRECONTROLLER_MACHINE_LOCK=off` disables it for one command and `FIRECONTROLLER_MACHINE_LOCK_PATH` points it elsewhere. Focused `go test` runs are not locked.
