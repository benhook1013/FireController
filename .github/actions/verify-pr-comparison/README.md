# PR comparison evidence

This read-only action verifies that a checkout is the GitHub test merge for the
triggering pull request. It works in a depth-one checkout and makes no API
requests. It fails for metadata-only events, an unavailable merge commit, or
any mismatch between the event head/base and the commit's ordered parents.

Use it on substantive `pull_request` runs, after checking out the event's
`github.sha` in the repository under test. Invoke it in a prerequisite that
every substantive validation job and the repository's existing required check
must honor. Do not treat a step's absence, failure, or skip as proof.

The separately reusable `.github/workflows/pr-event-proof.yml` requires no
token permissions. The caller pins its published revision by immutable SHA.
It classifies the original provider event as `source`, `retarget`, or
`metadata-only`. Its metadata attestation is **not** a required CI check or a
carry-forward result. An observer should trust it only when provider evidence
binds the exact successful marker to the pinned workflow invocation, not from
a run or job title supplied by a caller. If provenance is unavailable, the
observer must not disregard a possibly substantive run.

## Integration hold: keep the existing merge check unchanged

A title or description edit and a base change arrive as variants of the same
`edited` event. Adding that event to the existing required workflow creates
runs even for metadata changes; job-level skip is not a safe substitute for a
required gate, because GitHub can count a skipped job as successful. Giving
the metadata jobs separate concurrency protects the actual run from
cancellation but does not protect the merge rule from stale evidence.

A read-only metadata job cannot safely copy an earlier green result: rerunning
that earlier source run starts a newer attempt in the same run, not a newer
workflow run. The copied check could remain green while the source rerun is
pending or fails. More validation immediately before copying green does not
close that later window. Controller observation is read-only and cannot make
GitHub fail closed.

Examined FireMUD's existing exact-attempt gate uses repository-scoped
`statuses: write` for a supplementary dependency status and has a separate
resolver. That is a candidate architecture, not a proof that an unchanged
copy is safe. Any later adoption needs explicit approval for that workflow-only
permission and needs to verify that the exact pending status reaches the
required context before GitHub can accept metadata green. The resolver must
reconcile matching source-attempt starts and terminal outcomes, including an
older source run's later rerun, without changing its authority to the
metadata run. For fork or read-only tokens, do not relax privileges or copy
green; require a separately verified fail-closed path. Preserve the current
check name and required-check configuration. Demonstrate these cases on an
authorized test repository before wiring this to an active merge gate.

Until then this repository's existing CI trigger, `validate` check, release
publication, and scheduling are unchanged. The proof workflow is callable
only and does not start when PR metadata is edited.
