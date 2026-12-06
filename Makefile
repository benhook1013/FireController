GO ?= go
GOFMT ?= gofmt
GO_TEST_PACKAGES ?= ./...
GO_TEST_RUN ?= .
# Concurrent go test processes; 0 selects the CPU count, at most eight.
GO_TEST_JOBS ?= 0
GO_TEST_SHARDS ?= 1
GO_TEST_SHARD ?= 0
# Base for the race half of check-predeploy and for test-changed: packages changed since this ref.
RACE_BASE ?= origin/develop
# check-predeploy runs tests recorded at this many race seconds or more without race; CI races them.
PREDEPLOY_SLOW_SECONDS ?= 3
GO_TESTS := GO="$(GO)" python3 tools/ci/go-tests.py
RCLONE ?= rclone
REVIEW_TRANSFER_BUDGET_TEST := TestReviewTransferMaximumBatchUsesOrdinaryWriteBudget
REVIEW_OBSERVATION_BUDGET_TEST := TestCurrentSummaryBulkObservationReplacementUsesOrdinaryWriteBudget
ADOPTION_OBLIGATIONS_BUDGET_TEST := TestAdoptionObligationsMaximumBatchUsesOrdinaryWriteBudget
EXTERNAL_HOSTED_BUDGET_TEST := TestExternalHostedMaximumInventoryUsesOrdinaryWriteBudget
EXECUTION_QUEUE_BUDGET_TEST := TestExecutionQueueMaximumUsesOrdinaryWriteBudget
MCP_HISTORY_BUDGET_TEST := TestJobHistoryEncodedPagesAcrossCLIAndSDK
ORDINARY_BUDGET_TESTS := $(REVIEW_TRANSFER_BUDGET_TEST)|$(REVIEW_OBSERVATION_BUDGET_TEST)|$(ADOPTION_OBLIGATIONS_BUDGET_TEST)|$(EXTERNAL_HOSTED_BUDGET_TEST)|$(EXECUTION_QUEUE_BUDGET_TEST)|$(MCP_HISTORY_BUDGET_TEST)
COHORT_INTEGRATION_TESTS := TestLifecycleBatchedCohortDoesNotCreditLateWatch|TestLifecycleBatchedCohortStopsPartnerAfterProviderLimit|TestLifecycleCohortRealProviderPublication|TestLifecycleMetadataPairActualProviderPublication|TestLifecycleMetadataQualificationActualProvider|TestLifecycleRequiredCIBatchActualPublication|TestLifecycleSuiteQualificationLimitPreservesCooldownAndEvidence|TestLifecycleSuiteQualificationUsesActualCredentialAndReservation
ACTIONLINT ?= $(GO) run github.com/rhysd/actionlint/cmd/actionlint@v1.7.12

.PHONY: check check-steps check-predeploy check-predeploy-steps test-predeploy test-changed workflow-check ci-selection-check fmt-check test test-race test-budgets test-cohort-integration vet build docs-check browser-types browser-check browser-build smoke browser-smoke legacyimport migration-smoke source-converter-check offsite-smoke

# Heavy local gates queue behind one machine-wide lock; see tools/ci/README.md#machine-lock.
MACHINE_LOCK := python3 tools/ci/machine_lock.py run --

check:
	$(MACHINE_LOCK) $(MAKE) check-steps

check-steps: workflow-check ci-selection-check browser-check fmt-check test docs-check source-converter-check

# Lighter local gate before a deploy, run once on the integrated tree: race on the
# packages changed since RACE_BASE except their slow tests, every other test without
# race. Results are cached between local reruns. CI runs the full race suite fresh.
check-predeploy:
	$(MACHINE_LOCK) $(MAKE) check-predeploy-steps

check-predeploy-steps: workflow-check ci-selection-check browser-check fmt-check test-predeploy docs-check source-converter-check

# actionlint v1.7.12 lacks GitHub concurrency.queue (upstream #657).
# CI selection validates workflow supersession and every shared job lane; every other lint error remains fatal.
workflow-check:
	$(ACTIONLINT) -ignore '^unexpected key "queue" for "concurrency" section[.] expected one of "cancel-in-progress", "group"$$' -shellcheck="" -pyflakes="" .github/workflows/*.yml

ci-selection-check:
	python3 -m unittest discover -s tools/ci -p 'test_*.py'
	python3 -m unittest discover -s tools/deploy -p 'test_*.py'
	python3 -m unittest discover -s tools/release -p 'test_*.py'
	python3 -m unittest discover -s tools/heartbeat -p 'test_*.py'

fmt-check:
	@files="$$($(GOFMT) -l cmd internal tools)" || exit $$?; if [ -n "$$files" ]; then printf '%s\n' "$$files"; exit 1; fi

# Keep deadline gates after race work, including with a parallel outer make.
test: test-race
	$(MAKE) test-budgets
	$(MAKE) vet

# Duration-balanced slices on concurrent workers; see tools/ci/README.md.
test-race:
	$(GO_TESTS) run --race --jobs $(GO_TEST_JOBS) --shards $(GO_TEST_SHARDS) --shard $(GO_TEST_SHARD) --packages '$(GO_TEST_PACKAGES)' --run '$(GO_TEST_RUN)' --skip '$(ORDINARY_BUDGET_TESTS)' $(if $(GO_TEST_LOGS),--keep-logs '$(GO_TEST_LOGS)')

test-predeploy:
	$(GO_TESTS) run --no-race --cache --jobs $(GO_TEST_JOBS) --packages '$(GO_TEST_PACKAGES)' --retry-failed --predeploy-base '$(RACE_BASE)' --slow-seconds $(PREDEPLOY_SLOW_SECONDS) --skip '$(ORDINARY_BUDGET_TESTS)'
	$(GO_TESTS) run --race --cache --jobs $(GO_TEST_JOBS) --packages '$(GO_TEST_PACKAGES)' --retry-failed --predeploy-base '$(RACE_BASE)' --slow-seconds $(PREDEPLOY_SLOW_SECONDS) --skip '$(ORDINARY_BUDGET_TESTS)'
	$(MAKE) test-budgets
	$(MAKE) vet

# Quick check while developing: plain, cached tests of the packages changed since RACE_BASE.
test-changed:
	$(GO_TESTS) run --no-race --cache --jobs $(GO_TEST_JOBS) --packages '$(GO_TEST_PACKAGES)' --retry-failed --changed-since '$(RACE_BASE)' --skip '$(ORDINARY_BUDGET_TESTS)'

# Loopback-only tagged provider/publication fixtures are absent from ordinary race discovery.
test-cohort-integration:
	$(GO) test -v -race -tags=cohortintegration -count=1 -p=2 -timeout=5m -run '^($(COHORT_INTEGRATION_TESTS))$$' ./internal/reviewexec

test-budgets:
	@packages="$$( $(GO) list $(GO_TEST_PACKAGES) )" || exit $$?; \
	for package in $$packages; do \
		case "$$package" in \
			github.com/benhook1013/FireController/internal/reviews) budget_tests='$(REVIEW_TRANSFER_BUDGET_TEST) $(REVIEW_OBSERVATION_BUDGET_TEST)' ;; \
			github.com/benhook1013/FireController/internal/adoptionholds) budget_tests='$(ADOPTION_OBLIGATIONS_BUDGET_TEST)' ;; \
			github.com/benhook1013/FireController/internal/reviewexec) budget_tests='$(EXTERNAL_HOSTED_BUDGET_TEST) $(EXECUTION_QUEUE_BUDGET_TEST)' ;; \
			github.com/benhook1013/FireController/internal/mcpadapter) budget_tests='$(MCP_HISTORY_BUDGET_TEST)' ;; \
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

# Optional source-specific migration utility; not part of the service build.
legacyimport:
	CGO_ENABLED=0 $(GO) build -trimpath -o bin/legacyimport ./tools/legacyimport

# Requires make build and make legacyimport; never rebuild during the workload.
migration-smoke:
	$(GO) test -tags=packaged_smoke -run '^TestPackagedCoordinationImportSmoke$$' -count=1 -timeout=60s ./tools/packagedsmoke
	$(GO) test -tags=packaged_smoke -run '^TestPackagedOperationalAdoptionSmoke$$' -count=1 -timeout=60s ./tools/packagedsmoke

docs-check:
	npm run docs:check

# Regenerate webapp/src/generated/api-types.ts from the Go response structs.
# go test ./tools/browsertypes fails while the committed output is stale.
browser-types:
	$(GO) run ./tools/browsertypes

browser-check:
	$(GO) test -count=1 ./tools/browsertypes
	npm --prefix webapp run check

browser-build:
	npm --prefix webapp run build

# Explicit opt-in: actual packaged operator commands and rclone over loopback S3.
# The default fixture is disposable; FC_TEST_S3_ENDPOINT can select local MinIO.
offsite-smoke:
	@test -n "$(RCLONE)" || { printf '%s\n' 'offsite-smoke requires RCLONE=/absolute/path/to/rclone' >&2; exit 1; }
	@test -x "$(CURDIR)/bin/fcd" || { printf '%s\n' 'offsite-smoke requires bin/fcd from make build' >&2; exit 1; }
	FC_TEST_RCLONE="$(RCLONE)" FC_TEST_FCD="$(CURDIR)/bin/fcd" $(GO) test -tags=offsite_integration -run '^TestOffsiteRealRcloneS3AndCryptRecovery$$' -count=1 -timeout=180s ./internal/offsite

# Requires the actual outputs from make build; no implicit rebuild.
smoke:
	$(GO) test -v -tags=packaged_smoke -run '^TestPackagedResumeAccumulatedUsage$$' -count=1 -timeout=60s ./tools/packagedsmoke
	$(GO) test -v -tags=packaged_smoke -run '^TestPackagedUncertainUsageRecovery$$' -count=1 -timeout=60s ./tools/packagedsmoke
	$(GO) test -v -tags=packaged_smoke -run '^TestPackagedAgentEditsSmoke$$' -count=1 -timeout=60s ./tools/packagedsmoke
	$(GO) test -v -tags=packaged_smoke -run '^TestPackagedCombinedJobPatchRecovery$$' -count=1 -timeout=60s ./tools/packagedsmoke
	$(GO) test -v -tags=packaged_smoke -run '^TestPackagedTextAuthoringSmoke$$' -count=1 -timeout=60s ./tools/packagedsmoke
	$(GO) test -v -tags=packaged_smoke -run '^TestPackagedQualificationCoordination$$' -count=1 -timeout=60s ./tools/packagedsmoke
	$(GO) test -v -vet=all -tags=packaged_smoke -run '^TestPackagedSmoke$$' -count=1 -timeout=60s ./tools/packagedsmoke
	$(GO) test -tags=packaged_smoke -run '^TestPackagedUpgradeSmoke$$' -count=1 -timeout=60s ./tools/packagedsmoke
	$(GO) test -v -tags=packaged_smoke -run '^TestPackagedRemoteMCP$$' -count=1 -timeout=60s ./tools/packagedsmoke
	$(GO) test -tags=packaged_smoke -run '^TestPackagedPublicationSmoke$$' -count=1 -timeout=60s ./tools/packagedsmoke
	$(GO) test -tags=packaged_smoke -run '^TestPackagedMapImportSmoke$$' -count=1 -timeout=60s ./tools/packagedsmoke
	$(GO) test -tags=packaged_smoke -run '^TestPackagedTransferSmoke$$' -count=1 -timeout=60s ./tools/packagedsmoke
	$(GO) test -tags=packaged_smoke -run '^Test(PackagedHistoryCollectionSmoke|HistoryRateLimitDiagnosticIsExact)$$' -count=1 -timeout=60s ./tools/packagedsmoke
	$(GO) test -tags=packaged_smoke -run '^TestPackagedRoundControlsSmoke$$' -count=1 -timeout=60s ./tools/packagedsmoke
	$(GO) test -tags=packaged_smoke -run '^TestPackagedWorkflowAuditRepairs$$' -count=1 -timeout=60s ./tools/packagedsmoke
	$(GO) test -tags=packaged_smoke -run '^TestPackagedExecutionQueueEnrollmentSmoke$$' -count=1 -timeout=60s ./tools/packagedsmoke
	$(GO) test -tags=packaged_smoke -run '^TestPackagedRunSelectionSmoke$$' -count=1 -timeout=60s ./tools/packagedsmoke
	$(GO) test -tags=packaged_smoke -run '^TestPackaged(OperationReadsSmoke|CarriedAdoptionSmoke)$$' -count=1 -timeout=60s ./tools/packagedsmoke
	FC_SMOKE_BIN_DIR="$(CURDIR)/bin" $(GO) test -tags=packaged_smoke -run '^TestPackagedHostedSubmittedSourceRetention$$' -count=1 -timeout=60s ./internal/backup
	$(GO) test -tags=packaged_smoke -run '^TestPackagedExplicitOrderSmoke$$' -count=1 -timeout=60s ./tools/packagedsmoke
	$(GO) test -tags=packaged_smoke -run '^TestPackagedHeldAllowanceSmoke$$' -count=1 -timeout=60s ./tools/packagedsmoke

# Requires built fcd and the browser installed for webapp's pinned Playwright.
browser-smoke:
	@test "$$($(GO) env GOOS)" = linux || { printf '%s\n' 'browser-smoke requires Linux' >&2; exit 1; }
	$(GO) test -tags=packaged_smoke -run '^TestBrowser(.*DiagnosticsAllowlist|FailureDiagnosticsRetained)$$' -count=1 -timeout=10s ./tools/packagedsmoke
	$(GO) test -tags=packaged_smoke -run '^TestPackagedBrowserSmoke$$' -count=1 -timeout=60s ./tools/packagedsmoke
	$(GO) test -tags=packaged_smoke -run '^TestPackagedRefreshBrowserSmoke$$' -count=1 -timeout=60s ./tools/packagedsmoke
	$(GO) test -tags=packaged_smoke -run '^TestPackagedEditorialBrowserSmoke$$' -count=1 -timeout=60s ./tools/packagedsmoke
	$(GO) test -tags=packaged_smoke -run '^TestPackagedPublicBrowserSmoke$$' -count=1 -timeout=60s ./tools/packagedsmoke
	$(GO) test -tags=packaged_smoke -run '^TestPackagedReviewArchiveSmoke$$' -count=1 -timeout=60s ./tools/packagedsmoke
	$(GO) test -tags=packaged_smoke -run '^TestPackagedLargeQueueBrowserSmoke$$' -count=1 -timeout=60s ./tools/packagedsmoke
	$(GO) test -v -tags=packaged_smoke -run '^TestPackagedAccumulatedBrowserSmoke$$' -count=1 -timeout=60s ./tools/packagedsmoke
	$(GO) test -v -tags=packaged_smoke -run '^TestPackagedMultiProjectBrowserSmoke$$' -count=1 -timeout=60s ./tools/packagedsmoke
	$(GO) test -v -tags=packaged_smoke -run '^TestPackagedProjectSwitchBrowserSmoke$$' -count=1 -timeout=60s ./tools/packagedsmoke
	$(GO) test -v -tags=packaged_smoke -run '^TestPackagedSessionFailureBrowserSmoke$$' -count=1 -timeout=60s ./tools/packagedsmoke
	$(GO) test -v -tags=packaged_smoke -run '^Test(PackagedSubagentReportsSmoke|SubagentProxyCanceledDialCleanup)$$' -count=1 -timeout=60s ./tools/packagedsmoke

# Optional source adapters: no installed source root is discovered by tests.
source-converter-check:
	python3 -m unittest discover -s tools/legacyimport -p 'test_*.py'
