#!/usr/bin/env bash
set -euo pipefail

fail() {
  printf '%s\n' "$1" >&2
  exit 1
}

[[ "${GITHUB_EVENT_NAME:-}" == pull_request ]] || fail 'Expected a pull_request event.'
[[ -n "${GITHUB_EVENT_PATH:-}" && -n "${GITHUB_OUTPUT:-}" ]] || fail 'Missing GitHub event/output envelope.'
sha_pattern='^[0-9a-f]{40}$'
[[ "${GITHUB_SHA:-}" =~ $sha_pattern ]] || fail 'Missing or invalid GitHub merge SHA.'

# Use the runner's event payload rather than titles, check names, user text, or
# Action expressions interpolated into executable shell code.
event_tuple="$(jq -er '
  def sha:
    strings | select(test("^[0-9a-f]{40}$")) | select(. != ("0" * 40));
  def branch:
    strings | select(length > 0 and (test("[[:space:][:cntrl:]]") | not));
  def event_kind:
    if .action == "opened" or .action == "synchronize" or .action == "reopened" then
      "source"
    elif .action == "edited" then
      .pull_request.base.ref as $new
      | .changes.base.ref.from
      | branch
      | select(. != $new)
      | "retarget"
    else empty
    end;
  [(event_kind // empty), (.pull_request.base.sha | sha), (.pull_request.head.sha | sha)]
  | select(length == 3)
  | @tsv
' "$GITHUB_EVENT_PATH")" || fail 'No exact source-validation event tuple; metadata carries no validation proof.'
IFS=$'\t' read -r kind base head <<<"$event_tuple"
[[ "$kind" == source || "$kind" == retarget ]] || fail 'Invalid source-validation event.'
[[ "$base" =~ $sha_pattern && "$head" =~ $sha_pattern && "$base" != "$head" ]] || fail 'Invalid PR head/base tuple.'

actual="$(git rev-parse --verify HEAD)" || fail 'No checked-out source.'
[[ "$actual" == "$GITHUB_SHA" ]] || fail 'Checkout differs from the GitHub test merge SHA.'

# Raw commit headers retain parent object IDs in a depth-one checkout, where
# revision walking intentionally suppresses shallow parents.
commit="$(git --no-replace-objects cat-file commit "$actual")" || fail 'No test merge commit.'
parents=()
while IFS= read -r line && [[ -n "$line" ]]; do
  if [[ "$line" == parent\ * ]]; then
    parents+=("${line#parent }")
  fi
done <<<"$commit"
[[ "${#parents[@]}" == 2 && "${parents[0]}" == "$base" && "${parents[1]}" == "$head" ]] ||
  fail 'GitHub test merge does not match the event base and head; no validation proof was produced.'

printf 'kind=%s\nbase_sha=%s\nhead_sha=%s\nmerge_sha=%s\n' "$kind" "$base" "$head" "$actual" >>"$GITHUB_OUTPUT"
printf 'Verified test merge %s (base %s, head %s).\n' "$actual" "$base" "$head"
