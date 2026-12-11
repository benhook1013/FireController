# Required CI Observations: proof records

Executed proof, QA and validation records moved out of the [Required CI Observations](../review-ci.md) contract. They describe what was checked at the time and are not part of the contract.

## Executed proof

The service preserves an explicit `ci_required_context_capacity` outcome when the collector exceeds 128 required contexts. It retains a compact unproven result and discards the oversized inventory; no passing CI credit is created. Real-engine and public HTTP regressions cover the 129-context refusal, a satisfied 128-context control, retained local reads and malformed or foreign collection guards. Focused normal/race tests and vet pass.

At clean runtime checkpoint `e70be2c901b6c60e4d4be00861c752b362af2fb3`, `make check build` passed: 121 browser tests, all Go race tests and vet, documentation checks, embedded assets and three binaries. An independent integration pass found and corrected a false pass where a successful commit status could hide a newer workflow missing its current check. Public-handler and official-SDK tests also caught the HTTP boolean-decoding gap before publication.

Six actual packaged CLI/daemon/MCP groups passed in 1.833 seconds with a controlled HTTPS GitHub fixture. The default CI refresh returned completed facts in 70.365 ms and 976 bytes; immediate return used an 87-byte receipt in 7.538 ms, and a same-key longer wait returned the original operation. Jobs and inbox reads stayed near five milliseconds while the provider was blocked. These are small local fixture measurements, not network or fleet latency guarantees.

The real GitHub adapter verified required context/App identity, the test-merge candidate, current workflow and numbered attempt/job identity. A newer pending run prevented older success credit. A partial rerun lacking the current job stayed unproven. A CI-provider refusal retained source facts with an unproven CI outcome. Actual official-SDK calls, local assessment, exact replay, completed-state restart and source-only defaults passed. Local reads and terminal replay left logical SQLite contents and provider counts unchanged; original native evidence and imported merged history were preserved.

All three binaries identified the exact clean checkpoint. Source/assets manifest SHA-256 `7ce02770ecea867051a44e71190b84b2e972af269d946247ffb510654537abf7` and binary hashes stayed unchanged; the tested `fcd` hash was `3d3df1bb6ccc697eac1730ae680a26bce8f29e01bc64c0d64ca7285bfefc1156`. The final run made 145 controlled provider GETs, zero provider POSTs, zero Git or review-process invocations and zero real external calls. Owned processes, listeners and runtime state were removed.

This proves the local executable path with controlled provider responses, not live account behavior, provider availability, browser/phone rendering, remote deployment, fleet throughput or cutover. CI-specific restart during an interrupted fetch was not repeated in this packaged run; focused real-SQLite recovery tests and the earlier source-refresh packaged proof cover that mechanism. No source finalization, merge readiness or provider review credit was inferred from CI success.
