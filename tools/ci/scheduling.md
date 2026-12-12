# Shared CI scheduling

CI keeps the latest workflow arrival for each pull request and each push branch. GitHub groups runs by event and full ref. A new pull-request run replaces queued or running CI for that PR. A push to `main` replaces earlier push CI for `main`; `develop` has its own group. The `develop` push and PR #45 can both run because they validate different events. GitHub chooses by concurrency admission order. When recovering CI, trigger a fresh run for the current comparison. Rerunning a historical event can displace newer CI in the same group.

## Concurrency

Jobs share no repository-wide lanes. Runs for different PRs and push branches can run concurrently, and a job is eligible to start once its prerequisites finish and its own condition lets it run, subject to GitHub's hosted runner limits (account-wide, with a separate macOS limit). [GitHub concurrency guidance](https://docs.github.com/en/actions/how-tos/write-workflows/choose-when-workflows-run/control-workflow-concurrency)

From 7 November to 12 December 2026 every job held one of twenty fixed lanes (`firecontroller-ci-slot-0` to `-19`), capping this repository at twenty concurrent jobs. Fixed assignment made a job wait for the same lane in another run while runners sat free, and the stack PRs and `main` queued behind each other's lanes. Ben removed the cap on `develop` (fecf7ef1f) and this workflow follows.

A full run of this main workflow has eighteen jobs: the selector, twelve Go race shards, source and browser checks, packaged qualification, Windows and macOS smoke, and the final gate. The [Go planner](README.md) owns race coverage and timing refresh. The required `validate` check retains its name, exact event revision and success criteria.

## Local verification

`make ci-selection-check` checks the actual job inventory, the workflow supersession group, the absence of shared lanes and the validation gate, and models same-ref replacement. It does not measure GitHub dispatch, runner availability or cancellation timing.
