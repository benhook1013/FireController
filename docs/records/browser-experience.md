# Delivery and Project Website: proof records

Executed proof, QA and validation records moved out of the [Delivery and Project Website](../browser-experience.md) contract. They describe what was checked at the time and are not part of the contract.

## Delivery overview polish proof

The joined hero and shared full review queue pass TypeScript and 393 browser tests. Actual packaged Chromium checks pass at desktop, 390px and 320px widths: the browser workload completed in 8.781 seconds and the retained-archive workload in 4.304 seconds under their unchanged budgets. They verify centered identity, joined panels, readable separate Hosted/CLI run counts, relative ages, the bottom-right queue jump, ordinary boards without pagination controls, retained merged entries and unchanged read authority. Focused continuation checks cover appending without duplicate cards, exhausted collections, duplicate clicks, retry and cancellation across refresh.

Archive continuation remains explicit and bounded to 20 records per request. The pinned-history workload makes its original twenty archive reads plus one first-page read for the current hero after the source snapshot changes; that extra read cannot walk the archive or replace pinned detail history. No external calls or unintended writes occurred, and owned processes stopped. These checks qualify the packaged browser; an installed update and human/physical-phone acceptance remain separate.
