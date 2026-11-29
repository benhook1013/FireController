# Browser Coordination Views: proof records

Executed proof, QA and validation records moved out of the [Browser Coordination Views](../browser-coordination.md) contract. They describe what was checked at the time and are not part of the contract.

## Focused proof

The complete browser check passes 222 tests, including eight new API tests and six component tests. They cover exact scoped GETs, default and guarded filters, paging/response bounds, malformed or foreign records, individual timestamps after clock changes, cancellation, literal note/reason text, current versus historical attribution, truncation and scope links. Presentation model/domain race tests also pass with the new project-configurable Notes heading. These are simulated HTTP and static-render checks, not executed React lifecycle or human visual acceptance.

## Packaged browser proof

At clean `9f7a9242b21151caacfdcc469d85e1b939b5b4fb`, the actual embedded browser passed the desktop/390-pixel matrix in 11.757 seconds. It exercised worker current state and deliberately opened histories, project pending notes with manual 20+2 paging, AND filters and assigned-job expansion, worker/job deep links, literal current bodies and dismissal reasons, compact history and selected immutable revisions, explicit refresh after controlled changes, reload and delayed responses across project switching. All eight screenshots were inspected. Requests numbered 136 overall and 108 to the API; browser writes were four session creations and four disconnections. Three controlled fixture mutations were counted separately. Domain and message state remained unchanged beyond those writes; there were zero provider/Git/external requests. Source/binary and earlier artifacts stayed unchanged, and owned processes, listeners and fixture state were cleaned.

The run followed two reproduced product defects: direct coordination URLs were absent from the embedded server's route allowlist, and Refresh reused a pending initial response instead of obtaining post-click state. Route tests failed before the allowlist correction and pass with the race detector afterward. Actual Chromium reproduced the Refresh failure, then proved cancellation and a fresh second read before the old response was released after switching to the existing refresh helper. Three separate harness failures involved missing required seed fields and incorrect exact selectors; those attempts were preserved and corrected without changing assertions or time bounds.

This is local packaged behavior, not installed hosting, human GUI acceptance, general accessibility, physical-phone or fleet proof. At `765ccdf384b9f08c8f3d8136b4807cf80b73c172`, a follow-up applying the existing panel spacing passed the same actual matrix in 12.284 seconds with unchanged request counts and limits. All eight screenshots were inspected again, including the corrected card padding and text bounds; source, supplied binary and prior proof artifacts remained unchanged and owned cleanup completed.

The combined checkpoint `265af4a5bc48f354516ee73bc578e586f4d2fcde` passed full `make check build`, including all 222 browser tests, Go race tests, vet, documentation checks, generated assets and three binaries. The resulting bytes exactly matched the inputs that passed the canonical packaged and Chromium lifecycle smoke targets. The separate full browser matrix above establishes coordination behavior; the narrow lifecycle smoke does not replace it.

## Contextual pending-note proof

The integrated GUI batch passes TypeScript and 340 browser tests. All four affected Go packages pass their full race suites; focused backup checks preserve note state and immutable history. Two earlier context fixtures that created phase-only notes were corrected without changing the new admission rule: the domain fixture now seeds its deliberately retained historical row and matching revision, while the client fixture attaches its unrelated note to the other existing worker.

Actual packaged Chromium passed in 7.157 seconds under the unchanged 45-second budget. It exercises default Open jobs and independent worker filtering, Inbox-only worker selection, one genuine hero connection indicator, pending notes above the job brief and worker inbox, explicit consumed/dismissed transitions through controlled fixture writes, automatic pending-panel refresh, retained detail/reason/history, and unchanged browser write authority. Nine 1440-, 390- and 320-pixel captures show no horizontal overflow. These are synthetic packaged checks, not installed-service or physical-phone acceptance.
