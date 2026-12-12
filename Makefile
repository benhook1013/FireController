GO ?= go
GOFMT ?= gofmt
GO_TEST_PACKAGES ?= ./...
GO_TEST_RUN ?= .
GO_TEST_TIMEOUT ?= 20m
REVIEW_TRANSFER_BUDGET_TEST := TestReviewTransferMaximumBatchUsesOrdinaryWriteBudget
REVIEW_OBSERVATION_BUDGET_TEST := TestCurrentSummaryBulkObservationReplacementUsesOrdinaryWriteBudget
COORDINATION_IMPORT_BUDGET_TEST := TestPreparedMessagesMaximumMixedBatchUsesOrdinaryWriteBudget
COORDINATION_IMPORT_EXISTING_MIXED_TEST := TestPreparedMessagesMaximumMixedBatch
COORDINATION_IMPORT_EXISTING_SCALE_TEST := TestPreparedMessageImportExtendsTenThousandRetainedMessages
ROUND_OCCUPANCY_HISTORY_TEST := TestRoundOccupancyFilterRetainedHistory
ROUND_OCCUPANCY_PAGES_TEST := TestRoundOccupancyFilterPagesCompleteResults
PUBLICATION_SIZE_TEST := TestPublishEvidenceOversizedDetailRollsBackInitialProjection
HOSTED_POLLING_SCALE_TEST := TestHostedCompletionUnchangedPollingSurvivesJournalLimitAndRestart
ORDINARY_BUDGET_TESTS := $(REVIEW_OBSERVATION_BUDGET_TEST)|$(COORDINATION_IMPORT_BUDGET_TEST)|$(COORDINATION_IMPORT_EXISTING_MIXED_TEST)|$(COORDINATION_IMPORT_EXISTING_SCALE_TEST)|$(ROUND_OCCUPANCY_HISTORY_TEST)|$(ROUND_OCCUPANCY_PAGES_TEST)|$(PUBLICATION_SIZE_TEST)|$(HOSTED_POLLING_SCALE_TEST)
ACTIONLINT ?= $(GO) run github.com/rhysd/actionlint/cmd/actionlint@v1.7.12

.PHONY: check workflow-check ci-selection-check fmt-check test test-race test-budgets vet build docs-check browser-check browser-build smoke browser-smoke

check: workflow-check ci-selection-check browser-check fmt-check test docs-check

# actionlint v1.7.12 lacks GitHub concurrency.queue (upstream #657).
# CI selection validates workflow supersession and the absence of shared job lanes; every other lint error remains fatal.
workflow-check:
	$(ACTIONLINT) -ignore '^unexpected key "queue" for "concurrency" section[.] expected one of "cancel-in-progress", "group"$$' -shellcheck="" -pyflakes="" .github/workflows/ci.yml

ci-selection-check:
	python3 -m unittest discover -s tools/ci -p 'test_*.py'

fmt-check:
	@files="$$($(GOFMT) -l cmd internal tools)" || exit $$?; if [ -n "$$files" ]; then printf '%s\n' "$$files"; exit 1; fi

test: test-race
	$(MAKE) vet
	$(MAKE) test-budgets

test-race:
	$(GO) test -race -p=2 -timeout='$(GO_TEST_TIMEOUT)' -run '$(GO_TEST_RUN)' $(GO_TEST_PACKAGES) -skip '^($(ORDINARY_BUDGET_TESTS))$$'

test-budgets:
	@packages="$$( $(GO) list $(GO_TEST_PACKAGES) )" || exit $$?; \
	for package in $$packages; do \
		case "$$package" in \
			github.com/benhook1013/FireController/internal/coordimport) budget_tests='$(COORDINATION_IMPORT_BUDGET_TEST) $(COORDINATION_IMPORT_EXISTING_MIXED_TEST) $(COORDINATION_IMPORT_EXISTING_SCALE_TEST)' ;; \
			github.com/benhook1013/FireController/internal/reviews) budget_tests='$(REVIEW_TRANSFER_BUDGET_TEST) $(REVIEW_OBSERVATION_BUDGET_TEST)' ;; \
			github.com/benhook1013/FireController/internal/reviewexec) budget_tests='$(ROUND_OCCUPANCY_HISTORY_TEST) $(ROUND_OCCUPANCY_PAGES_TEST) $(PUBLICATION_SIZE_TEST)' ;; \
			github.com/benhook1013/FireController/internal/reviewruntime) budget_tests='$(HOSTED_POLLING_SCALE_TEST)' ;; \
			*) continue ;; \
		esac; \
		for budget_test in $$budget_tests; do \
			names="$$( $(GO) test -race=false -list "^$$budget_test$$" "$$package" )" || exit $$?; \
			printf '%s\n' "$$names" | grep -Fx -- "$$budget_test" >/dev/null || { printf 'Ordinary runtime budget test was not discovered: %s / %s\n' "$$package" "$$budget_test" >&2; exit 1; }; \
			$(GO) test -race=false -v -count=1 -timeout=20m -run "^$$budget_test$$" "$$package" || exit $$?; \
		done; \
	done

vet:
	$(GO) vet $(GO_TEST_PACKAGES)

build: browser-build
	CGO_ENABLED=0 $(GO) build -trimpath -o bin/fc ./cmd/fc
	CGO_ENABLED=0 $(GO) build -trimpath -o bin/fcd ./cmd/fcd
	CGO_ENABLED=0 $(GO) build -trimpath -o bin/fcmcp ./cmd/fcmcp

docs-check:
	npm run docs:check

browser-check:
	npm --prefix webapp run check

browser-build:
	npm --prefix webapp run build

# Requires the actual outputs from make build; no implicit rebuild.
smoke:
	$(GO) test -v -tags=packaged_smoke -run '^TestPackagedProjectManagementSmoke$$' -count=1 -timeout=60s ./tools/packagedsmoke
	$(GO) test -v -vet=all -tags=packaged_smoke -run '^TestPackagedSmoke$$' -count=1 -timeout=60s ./tools/packagedsmoke
	$(GO) test -tags=packaged_smoke -run '^TestPackagedUpgradeSmoke$$' -count=1 -timeout=60s ./tools/packagedsmoke

# Requires built fcd and the browser installed for webapp's pinned Playwright.
browser-smoke:
	@test "$$($(GO) env GOOS)" = linux || { printf '%s\n' 'browser-smoke requires Linux' >&2; exit 1; }
	$(GO) test -tags=packaged_smoke -run '^Test(PackagedBrowserSmoke|BrowserFailureDiagnosticsRetained)$$' -count=1 -timeout=60s ./tools/packagedsmoke
	$(GO) test -tags=packaged_smoke -run '^TestPackagedPublicBrowserSmoke$$' -count=1 -timeout=60s ./tools/packagedsmoke

# Requires built fcd and an explicit rclone binary; uses disposable loopback S3.
.PHONY: offsite-smoke
offsite-smoke:
	@test -n "$(RCLONE)" || { printf '%s\n' 'offsite-smoke requires RCLONE=/absolute/path/to/rclone' >&2; exit 1; }
	@test -x "$(CURDIR)/bin/fcd" || { printf '%s\n' 'offsite-smoke requires bin/fcd from make build' >&2; exit 1; }
	FC_TEST_RCLONE="$(RCLONE)" FC_TEST_FCD="$(CURDIR)/bin/fcd" $(GO) test -tags=offsite_integration -run '^TestOffsiteRealRcloneS3AndCryptRecovery$$' -count=1 -timeout=180s ./internal/offsite
