# GitHub review merge gate

FireController can publish the GitHub commit status **FireController review gate** for an enrolled repository. Enable it with `fcd --merge-gate-config /absolute/private/path.json`. Publication runs alongside the native review workers and waits while restored provider access is fenced. It does not merge PRs, request reviews, retry Actions, edit branch protection, or require a GitHub merge queue.

## What the signal proves

- The PR has finalized, exact-comparison CodeRabbit evidence for each configured required channel. Required rounds, pending obligations, and unresolved or incomplete GitHub thread inventories hold it.
- The gate judges the front of each queue: every queued PR whose base is the configured default branch, each on its own exact comparison. Stacks land one PR at a time, so PRs behind the front never hold it; the next PR is judged once it is retargeted to the default branch. PRs that target another branch get no status. Unqueued PRs, drafts, unavailable source and conflicts hold.
- The front PR's configured native CI is collected. Native CI may come from its verified test merge or use the existing exact head fallback when that merge has no other results. Passing status is only posted to the verified synthetic test-merge commit; the gate posts nothing on PR heads. GitHub requires the test-merge status when one exists; otherwise the head's required context shows as expected and blocks (checked in a sandbox with a ruleset, 12 Dec 2026). Red head statuses left by earlier builds are retired once to pending.
- The journal records the exact approvals before publication. A later pass revokes moved, retargeted, dequeued or newly blocked comparisons and requalifies journaled approvals after startup; an approval whose basis is unchanged stays published until that first pass re-proves or revokes it. A fresh status supersedes the older status on the same SHA/context. Controller data-directory ownership and one daemon per repository are required.
- Publication is asynchronous. GitHub can retain a previous green status between changes and successful reconciliation or while the provider or daemon is unavailable. GitHub evaluates SHA contexts independently of FireController policy revisions. Same-SHA claims and local policy changes can arrive between a proof and a merge. Detected ambiguities hold.

A pass uses one bounded open-PR page for each inventory, limits the proof phase to 90 seconds per project, and waits three minutes between cycles. Every 30 seconds between cycles, while any approval is published, a sweep rereads only the open-PR inventory and revokes approvals whose comparison changed, such as a force-pushed front PR. Incomplete passes hold new approvals. The worker uses the configured native source reader and its quota controls. Manual `ci-assess` and `ci-wait` continue reporting their own branch-rule observations, which can include this gate once required.

## Configuration

Install a dedicated GitHub App on the selected repositories with **Commit statuses: Read and write**. The App publishes status. Source, executable review and GitHub Actions observation use the private native review catalog already configured for the project. Use owner-private regular files with absolute paths for the JSON config and PEM key. Give the App a unique identity and use one installation per configured daemon. Values below are examples.

```json
{
  "app_id": 12345,
  "installation_id": 67890,
  "private_key_file": "/var/lib/firecontroller/operator/merge-gate.pem",
  "projects": [
    {
      "project_id": "project_0123456789abcdef0123456789abcdef",
      "repository": "owner/repository",
      "repository_id": 24680,
      "default_branch": "main",
      "native_checks": [
        { "context": "Test", "app_id": 15368 }
      ]
    }
  ]
}
```

Use the actual GitHub repository ID and canonical name, FireController project ID, default branch, and exact required native CI contexts. Use their expected GitHub App IDs. An explicit zero permits an unrestricted source. Keep the list nonempty and omit FireController's own status. Review changes to this list alongside the CI workflow.

On the reference Kubernetes host, stage both files owner-private for the controller user (UID 65532) in `operator-hosted-v1/` as `merge-gate.json` and `merge-gate.pem`. The JSON names the key at its pod path, `/operator/merge-gate.pem`. Turn the gate on with `python3 tools/deploy/deploy.py --merge-gate-mode enable`, which adds `--merge-gate-config /operator/merge-gate.json`. Later plain deploys keep it as it is and refuse when it is on and a staged file is missing. `--merge-gate-mode disable` removes the flag. Publishing the status changes nothing on GitHub until a branch rule requires it, so an enabled gate without a rule is report-only.

## Rollout and rollback

1. Qualify an isolated repository and an equivalent GitHub rule first. Confirm the App source, that a PR with no gate status is blocked, exact synthetic SHA precedence in GitHub's merge box, and failure → success → failure on the same comparison. Test force push, base advance, retargeting the next PR to the default branch, same head on two PRs, unresolved findings, queue removal and daemon restart. Keep the status advisory until qualification passes.
2. Deploy the daemon with private configuration and observe a controlled pass. Pin the expected App source for the new required status on the project's default branch and apply rules without unwanted bypass. Preserve human review, thread resolution and other protection. Keep the native CI contexts required alongside the gate. Each merge moves the next PR to the front, which needs fresh proof. Treat develop rollout as a separate decision.
3. Retain the existing branch protections while investigating an unavailable controller. When retiring the feature, verify replacement rules and settle published approvals before removing daemon configuration, the journal or the App installation. A restored datastore does not reconcile previously published GitHub status state.

[GitHub commit statuses](https://docs.github.com/en/rest/commits/statuses) · [Required status checks and test-merge precedence](https://docs.github.com/en/pull-requests/how-tos/merge-and-close-pull-requests/troubleshooting-required-status-checks) · [Required status check rules](https://docs.github.com/en/repositories/configuring-branches-and-merges-in-your-repository/managing-rulesets/available-rules-for-rulesets)
