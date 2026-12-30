## Go parameters
GOCMD=go
PYTHON_AGENT ?= python3.12
GOBUILD=$(GOCMD) build
GOCLEAN=$(GOCMD) clean
GOTEST=$(GOCMD) test
GOGET=$(GOCMD) get
GOMOD=$(GOCMD) mod
GOLANGCI_LINT_VERSION := v2.14.0
# Explicit-version go run ignores the main module toolchain directive. Reuse
# the module-selected toolchain instead of downloading a newer one for lint.
GOLANGCI_LINT = GOTOOLCHAIN=$(shell $(GOCMD) env GOVERSION) $(GOCMD) run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_LINT_VERSION)
BIN_DIR=bin

# ADR 0019: the VP8 decoder (pkg/vp8decode) supports only its pure-Go build.
# GOFLAGS reaches every go command here and the builds that tests start. An
# explicit -tags flag replaces it, so such a command must also list noasm.
export GOFLAGS += -tags=noasm

# Build-time variables
VERSION ?= $(shell git describe --tags --always --dirty)
COMMIT ?= $(shell git rev-parse --short HEAD)
BUILD_TIME ?= $(shell date -u '+%Y-%m-%d_%H:%M:%S')

# Linker flags (populate pkg/buildinfo)
LDFLAGS=-ldflags "-X github.com/relaishq/relais/pkg/buildinfo.Version=$(VERSION) -X github.com/relaishq/relais/pkg/buildinfo.Commit=$(COMMIT) -X github.com/relaishq/relais/pkg/buildinfo.Date=$(BUILD_TIME)"

.PHONY: check check-quality check-rules test-external-module test-ci-scripts test-python-agent test-demo-page test-inventories test-affected test-unit-local test-vp8decode all build clean test coverage deps lint lint-install vet fmt bench profile test-streams test-stream-groups test-cluster test-unit test-harness test-harness-short test-harness-timing test-harness-smoke test-video-process test-carrier-gate test-chrome-carrier test-full demo demo-cluster demo-agent crash-run release-pair release-pair-source help

all: test build

build: ensure_bin_dir ## Build relay, worker, control, signal, crash-run and demo/example binaries
	$(GOBUILD) -o $(BIN_DIR)/relais-relay $(LDFLAGS) ./cmd/relais-relay
	$(GOBUILD) -o $(BIN_DIR)/relais-worker $(LDFLAGS) ./cmd/relais-worker
	$(GOBUILD) -o $(BIN_DIR)/relais-control $(LDFLAGS) ./cmd/relais-control
	$(GOBUILD) -o $(BIN_DIR)/relais-signal $(LDFLAGS) ./cmd/relais-signal
	$(GOBUILD) -o $(BIN_DIR)/relais-gates $(LDFLAGS) ./cmd/relais-gates
	$(GOBUILD) -o $(BIN_DIR)/crash-run $(LDFLAGS) ./cmd/crash-run
	$(GOBUILD) -o $(BIN_DIR)/relais-load $(LDFLAGS) ./cmd/relais-load
	$(GOBUILD) -o $(BIN_DIR)/relais-demo $(LDFLAGS) ./cmd/relais-demo

	$(GOBUILD) -o $(BIN_DIR)/delayed-loopback $(LDFLAGS) ./examples/delayed-loopback
	$(GOBUILD) -o $(BIN_DIR)/voice-agent $(LDFLAGS) ./examples/voice-agent
	$(GOBUILD) -o $(BIN_DIR)/model-bridge $(LDFLAGS) ./examples/model-bridge

DEMO_CLUSTER_FLAGS ?=
demo-cluster: build ## Run three separate workers and the browser move/drain/kill page on loopback; starts its own Redis (never 6379)
	./$(BIN_DIR)/relais-demo $(DEMO_CLUSTER_FLAGS)

demo-agent: build ## Run the scripted tone agent through moves and crashes; owns throwaway Redis
	./$(BIN_DIR)/relais-demo -agent=demo $(DEMO_CLUSTER_FLAGS)

CRASH_FLAGS ?=
crash-run: build ## Compare ten real-process SIGKILL calls per cache/PLI mode on throwaway Redis; requires ffmpeg
	./$(BIN_DIR)/crash-run $(CRASH_FLAGS)

PAIR_A ?=
PAIR_B ?=
PAIR_FLAGS ?=
release-pair: ensure_bin_dir ## Upgrade release archive PAIR_A to PAIR_B and roll back with live calls, gated by each target's relais-compat; owns throwaway Redis
	$(GOBUILD) -o $(BIN_DIR)/crash-run $(LDFLAGS) ./cmd/crash-run
	./$(BIN_DIR)/crash-run -release-pair -pair-a "$(PAIR_A)" -pair-b "$(PAIR_B)" $(PAIR_FLAGS)

PAIR_A_VERSION ?=
PAIR_A_SOURCE ?=
PAIR_B_VERSION ?=
PAIR_B_SOURCE ?=
PAIR_ARCHIVES = $(BIN_DIR)/release-pair-archives
release-pair-source: ensure_bin_dir ## Build A and B with build-archives.sh from refs or clean checkouts (PAIR_*_SOURCE, stamped PAIR_*_VERSION), then run every pair drill
	rm -rf $(PAIR_ARCHIVES)
	./scripts/release/pair-archives.sh build "$(PAIR_A_VERSION)" "$(PAIR_A_SOURCE)" $(PAIR_ARCHIVES)/a
	./scripts/release/pair-archives.sh build "$(PAIR_B_VERSION)" "$(PAIR_B_SOURCE)" $(PAIR_ARCHIVES)/b
	./scripts/release/pair-drill.sh $(PAIR_ARCHIVES)/a $(PAIR_ARCHIVES)/b $(PAIR_FLAGS)

ensure_bin_dir: ## Create bin directory if it doesn't exist
	mkdir -p $(BIN_DIR)

clean: ## Remove build artifacts
	$(GOCLEAN)
	rm -rf $(BIN_DIR)

test: ## Run all tests (Redis integration requires RELAIS_TEST_REDIS_ADDR)
	$(GOTEST) -v ./...

coverage: ## Run tests with coverage
	$(GOTEST) -coverprofile=coverage.out ./...
	$(GOCMD) tool cover -html=coverage.out

deps: ## Download dependencies
	$(GOMOD) download

# Keep these targets in the same order as the PR quality job.
check: ## Run PR quality and race unit gates with a disposable Redis
	$(MAKE) check-quality
	$(MAKE) test-unit-local

check-quality: ## Run every PR quality gate in CI order
	$(MAKE) deps
	$(MAKE) vet
	$(MAKE) lint
	$(MAKE) test-external-module
	$(MAKE) build
	$(MAKE) test-ci-scripts
	$(MAKE) test-python-agent
	$(MAKE) test-demo-page
	$(MAKE) test-inventories
	$(MAKE) test-operator
	$(MAKE) check-rules

check-rules: ## Enforce behaviour names, Redis safety, runner labels, doc paths and lint version
	python3 scripts/ci/check_rules.py

test-external-module: ## Build the supported external-module API without CGO
	$(GOTEST) -count=1 -run '^TestExternalModuleBuild$$' ./pkg/workerapp

test-ci-scripts: ## Test CI evidence and rule scripts
	python3 -m unittest discover -s scripts/ci

test-python-agent: ## Test the pinned Python agent in a throwaway Python 3.12 venv
	PYTHON_AGENT="$(PYTHON_AGENT)" python3 scripts/dev/test-python-agent.py

test-demo-page: ## Test demo page verdict logic
	node --test cmd/relais-demo/*.test.cjs

test-inventories: ## Check cross-package inventories (error classes in signaling and docs); no Redis
	$(GOTEST) -count=1 -run '^TestControlErrorPolicyCompleteness$$' ./cmd/relais-signal

test-unit-local: ## Run race units with an owned Redis and CI test requirements
	python3 scripts/dev/with-redis.py $(MAKE) test-unit

lint-install: ## Install golangci-lint (the version CI uses)
	$(GOCMD) install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_LINT_VERSION)

lint: ## Run the pinned linter without installing a binary
	$(GOLANGCI_LINT) run ./...

vet: ## Run go vet
	$(GOCMD) vet ./...

fmt: ## Apply configured formatters, including import grouping
	$(GOLANGCI_LINT) fmt ./...

bench: ## Run benchmarks
	$(GOTEST) -bench=. ./test/benchmark/...

profile: ## Run benchmarks with profiling
	$(GOTEST) -bench=. -cpuprofile=cpu.prof -memprofile=mem.prof ./test/benchmark/...

test-stream-groups: ## Run Redis Streams consumer group tests only
	$(GOTEST) -v -count=1 -run '^(Test(Stream|Track)StreamGroup_.*|TestStreamGroup_.*)$$' ./pkg/storage

test-streams: ## Run Redis Streams tests (non-cluster) in storage
	$(GOTEST) -v -count=1 -run '^(TestStreams.*|Test(Stream|Track)Stream(Group)?_.*)$$' ./pkg/storage

STORE_PROFILE ?= redis-reference
.PHONY: qualify-store
qualify-store: ## Qualify the reference store on a dedicated durable Redis primary
	@python3 scripts/dev/store-profile/qualify.py "$(STORE_PROFILE)"

.PHONY: measure-store-load
measure-store-load: build ## Measure matched calls on an operator-owned local redis-reference primary
	@dir=$$(mktemp -d "$(BIN_DIR)/store-load-XXXXXX") || exit 1; \
	"$(BIN_DIR)/relais-load" -bin="$(BIN_DIR)" -store-load="$(RELAIS_TEST_REDIS_ADDR)" \
	  -callers=2 -processes=2 -duration=30s -output="$$dir/raw.json"; run_status=$$?; \
	python3 scripts/ci/store_load_report.py "$$dir/raw.json" && exit "$$run_status"

test-cluster: ## Run opt-in Redis Cluster tests (RELAIS_TEST_REDIS_CLUSTER=1; build process binaries first)
	$(GOTEST) -race -p 1 -v -count=1 -timeout 10m -run '^Test(Cluster|RedisCluster|Redis.*Slot|SlotCRC16)' ./pkg/storage ./pkg/sessionstore ./pkg/framecache ./internal/processrun ./internal/redistestcluster ./cmd/crash-run ./cmd/relais-control

# Cover all packages except the call harness, which has a separate CI job.
UNIT_PKGS=$(shell $(GOCMD) list ./pkg/... ./internal/... ./cmd/... ./examples/... ./test/... | awk '$$0 != "github.com/relaishq/relais/pkg/callharness"')
JUDGE_FLAGS ?=

# Tests rebuild these commits' sources with GOPROXY=off (release A judge, its
# slice-6 peer, the legacy measurement characterization). Their go.sum can name
# module versions the current go.mod no longer uses, so download them first.
PINNED_SOURCE_COMMITS=9243cf5736d81d139da5e4bd4bc828df3fb79c50 24daff7755299b864bdf8082a9e182749394f5d4 51759133a89f18ebce7a5333fdda0c20bbaaff7f

.PHONY: pinned-modules
pinned-modules: ## Download the Go modules of pinned source commits that tests build offline
	@mkdir -p bin/pinned-modules
	@set -e; for pin in $(PINNED_SOURCE_COMMITS); do \
		git show "$$pin:go.mod" > "bin/pinned-modules/$$pin.mod"; \
		git show "$$pin:go.sum" > "bin/pinned-modules/$$pin.sum"; \
		$(GOCMD) mod download -modfile="bin/pinned-modules/$$pin.mod"; \
	done

test-unit: pinned-modules ## Run all non-harness tests with the race detector; set RELAIS_TEST_REDIS_ADDR for Redis suites
	# The slowest packages took 1086 s (cmd/relais-signal) and 708 s (controlplane)
	# on a CI runner for PR #926. Keep headroom for slow runners.
	$(GOTEST) -race -v -count=1 -timeout 30m $(filter-out github.com/relaishq/relais/internal/operatorevidence/judge-src,$(UNIT_PKGS))
	$(MAKE) test-unit-judge

# Before handover: race-test changed packages, packages whose tests read a changed file,
# and every package that imports them; the call harness and the evidence judge run through
# their own targets (test-harness-short, test-unit-judge with -short as on PRs).
# Set RELAIS_TEST_REDIS_ADDR for Redis suites.
BASE ?= origin/main
test-affected: ## Race-test packages a change can break (BASE=origin/main)
	@set -e; pkgs="$$(python3 scripts/ci/affected_packages.py "$(BASE)")"; \
	harness=github.com/relaishq/relais/pkg/callharness; judge=github.com/relaishq/relais/internal/operatorevidence/judge-src; \
	rest="$$(printf '%s\n' $$pkgs | grep -vx -e "$$harness" -e "$$judge" || true)"; \
	if [ -z "$$pkgs" ]; then echo "no affected Go packages"; fi; \
	if [ -n "$$rest" ]; then echo "$$rest"; $(MAKE) pinned-modules; $(GOTEST) -race -count=1 -timeout 30m $$rest; fi; \
	if printf '%s\n' $$pkgs | grep -qx "$$harness"; then $(MAKE) test-harness-short; fi; \
	if printf '%s\n' $$pkgs | grep -qx "$$judge"; then $(MAKE) test-unit-judge JUDGE_FLAGS=-short; fi

VP8_VECTORS_DIR = $(BIN_DIR)/vp8-vectors
VP8_VECTORS_URL = https://storage.googleapis.com/downloads.webmproject.org/test_data/libvpx
test-vp8decode: ensure_bin_dir ## VP8 decoder gate (ADR 0019): libvpx vp80-00-comprehensive vectors (downloaded, SHA-256 pinned), upstream fuzz seeds, 30 s wrapper fuzz
	mkdir -p $(VP8_VECTORS_DIR)
	@set -e; for name in $$(awk '!/^#/ {print $$2}' pkg/vp8decode/testdata/vp80-00-comprehensive.sha256); do \
		curl -sSfL --retry 3 --retry-all-errors -o "$(VP8_VECTORS_DIR)/$$name" "$(VP8_VECTORS_URL)/$$name"; \
	done
	RELAIS_VP8_VECTORS="$(CURDIR)/$(VP8_VECTORS_DIR)" $(GOTEST) -count=1 -v -run '^TestConformanceVectors$$' ./pkg/vp8decode
	# FuzzKernels compares the assembly kernels with Go; under noasm it only checks that its seeds run.
	$(GOTEST) -count=1 -run '^Fuzz(DecodeFrame|DecodeSequence|Kernels)$$' github.com/gen2brain/vpx/vp8
	# The default 60 s minimization of each new input would use the whole fuzz time.
	$(GOTEST) -run '^$$' -fuzz '^FuzzDecoder$$' -fuzztime 30s -fuzzminimizetime 1s ./pkg/vp8decode

.PHONY: test-unit-judge
test-unit-judge: pinned-modules ## Run evidence judge race tests alone; JUDGE_FLAGS=-short samples exhaustive sweeps for PRs
	# Keep cached-verdict waiters and file reads from occupying every test slot on small runners.
	# The full sweep takes 14-20 min on a 4-CPU main runner (b5fac95: 1172 s); allow headroom.
	$(GOTEST) -race -parallel=8 -v -count=1 -timeout 30m $(JUDGE_FLAGS) ./internal/operatorevidence/judge-src

# test-unit already covers every package outside the call harness under -race.
HARNESS_PKGS=./pkg/callharness/...
HARNESS_FLAGS ?=

test-harness: ## Run the call harness (audio+video echo calls, direct and through the relay) with the race detector; HARNESS_FLAGS=-short for 5 s calls; full VP8 decode needs ffmpeg on PATH
	# The full race suite took 2659 s on a 4-CPU main runner (f7990a9) and timed out at 45 min on 722a090; keep ~2x headroom.
	$(GOTEST) -race -v -count=1 -timeout 90m $(HARNESS_FLAGS) $(HARNESS_PKGS)

# Disable Redis explicitly, including deeply nested uncertainty subtests,
# even if the invoking shell has Redis configured and required.
# PR runs took 872-900 s of the former 15-minute timeout (sequential tests,
# no single slow test); keep ~2x headroom.
test-harness-short: ## Run the PR call harness with -race and -short (5 s baseline calls), memory only; requires ffmpeg
	RELAIS_TEST_REDIS_ADDR= RELAIS_TEST_REDIS_REQUIRE=0 $(GOTEST) -race -short -v -count=1 -timeout 30m ./pkg/callharness/

test-harness-smoke: ## Enforce PR timing thresholds without -race: 20 moves, 20 kills, planned wrap, relay changes and the video agent gate with its controls, memory only; requires ffmpeg
	RELAIS_TEST_REDIS_ADDR= RELAIS_TEST_REDIS_REQUIRE=0 $(GOTEST) -v -count=1 -timeout 15m -run '^TestRelay(PlannedHandover|HardKillTakeover|PlannedWrap|RestartTimeline)$$|^TestPlannedRelayChangeLive$$|^TestVideo(AgentGate|AgentGateControls|GateKeyframeSourceVerdicts)$$' ./pkg/callharness/

test-harness-timing: ## Run the relay move, drain and takeover timing tests without the race detector, which enforce issues #6/#7/#8's gap targets, plus relay changes, the 20-call #127 reorder stress and the video agent gate (ADR 0019) on both stores (needs ffmpeg on PATH)
	$(GOTEST) -v -count=1 -timeout 45m -run '^TestAcceptance|^TestRelay(PlannedHandover|DrainTenCalls|HardKillTakeover|StaleSnapshotTakeover|MidKeyframeTakeover|FirstKeyframeTakeover|FrameCacheModes|FrameCacheMidKeyframe|FrameCacheWithoutSource|FrameCacheLargeGroup|PlannedWrap|TakeoverWrap)$$|^TestPlannedDrainReorderedPrivateInput$$|^Test(PlannedRelayChangeLive|RelayDrainLive|RelayRestartTimeline|UnplannedRelayLossEightCalls|CallerStallChangesLiveRelay|WrongRelayLossKeepsLiveCall)$$|^TestVideo(AgentGate|AgentGateControls|GateKeyframeSourceVerdicts)$$' ./pkg/callharness/

test-video-process: ## Run the video agent gate (ADR 0019) on separate relay, control and worker processes with real SIGKILLs, and its duplicate-window negative control; needs RELAIS_TEST_REDIS_REQUIRE=1 and a dedicated Redis (RELAIS_TEST_REDIS_ADDR, or redis-server to start one)
	$(GOTEST) -v -count=1 -timeout 10m -run '^TestVideoAgentProcess(Gate|DuplicateControl)$$' ./pkg/callharness/

test-carrier-gate: ## Run ten calls that each start and stop the media host from a cold carrier, and the faults of the change to it (#697), with real processes on a throwaway Redis; about 10 minutes
	python3 scripts/dev/with-redis.py env RELAIS_TEST_REDIS_REQUIRE=1 RELAIS_TEST_CARRIER_GATE=1 $(GOTEST) -race -v -count=1 -parallel 2 -timeout 30m -run '^TestCarrierGate' ./cmd/relais-signal/

test-chrome-carrier: ## Opt-in: a real browser makes two calls that each start and stop the media host from a cold carrier (#697); skips unless RELAIS_CHROME names a binary
	@if [ -z "$$RELAIS_CHROME" ]; then echo "NOT-RUN: set RELAIS_CHROME to an explicit Chrome binary"; else \
		python3 scripts/dev/with-redis.py env RELAIS_TEST_REDIS_REQUIRE=1 $(GOTEST) -race -v -count=1 -timeout 10m -run '^TestChromeCarrierCycles$$' ./cmd/relais-signal/; fi

test-full: ## Run race units and the full in-process race/timing matrix; requires dedicated Redis and ffmpeg
	$(MAKE) test-unit
	$(MAKE) test-harness
	$(MAKE) test-harness-timing

DEMO_FLAGS ?=

demo: ## Run media workers A and B on one UDP socket plus the browser echo page on http://localhost:9101 (?source=test for the test pattern; "Move call" hands the call over); DEMO_FLAGS="-media-ip=IP -media-port=N -http=ADDR -relay" (-relay: one worker behind a relay on the media address instead; no moves)
	$(GOCMD) run ./cmd/echo-demo $(DEMO_FLAGS)

help: ## Display this help screen
	@grep -h -E '^[a-zA-Z_-]+:.*?## .*$$' $(MAKEFILE_LIST) | awk 'BEGIN {FS = ":.*?## "}; {printf "\033[36m%-30s\033[0m %s\n", $$1, $$2}'

DIST_VERSION ?= 0.0.0-dev+$(COMMIT)
DIST_DIR ?= dist
.PHONY: dist
dist: ## Build release archives for Linux and macOS on amd64 and arm64
	./scripts/release/build-archives.sh "$(DIST_VERSION)" "$(DIST_DIR)"

.PHONY: test-operator
test-operator: ## Replay operator core projections and kill its owned Go mutants
	$(GOTEST) -count=1 ./pkg/operator ./internal/operatortransport ./internal/operatorgates/... ./internal/operatorcaller ./internal/operatorevidence/... ./internal/operatorrehearsal ./cmd/relais-gates ./scripts/ci/gate-mutation
	$(GOCMD) run ./scripts/ci/gate-mutation

.PHONY: test-operator-rehearsal-container
test-operator-rehearsal-container: ## Runner only: boot actual template units and negative controls; requires pinned RELAIS_REHEARSAL_{ARCHIVE,VERSION,ARCH,SHA256}
	test -n "$(RELAIS_REHEARSAL_ARCHIVE)" && test -n "$(RELAIS_REHEARSAL_VERSION)" && test -n "$(RELAIS_REHEARSAL_ARCH)" && test -n "$(RELAIS_REHEARSAL_SHA256)"
	RELAIS_REHEARSAL_CONTAINERS=1 $(GOTEST) -v -count=1 -timeout 30m -run '^TestContainerTemplateBoot$$' ./internal/operatorrehearsal

.PHONY: operator-rehearsal-build operator-rehearsal operator-rehearsal-run operator-rehearsal-reproducible
OPERATOR_REHEARSAL_FLAGS ?=
OPERATOR_REHEARSAL_RUNNER ?=
OPERATOR_REHEARSAL_REBUILD_DIR ?= $(BIN_DIR)/rebuild
OPERATOR_REHEARSAL_RUN = $(OPERATOR_REHEARSAL_RUNNER) ./$(BIN_DIR)/relais-gates rehearse -commit "$(shell git rev-parse HEAD)" -go "$(shell $(GOCMD) env GOROOT)/bin/go" $(OPERATOR_REHEARSAL_FLAGS)
# Stamp the commit time, not the wall clock, so every build of one commit is byte-identical.
# -buildvcs=false: Go stamps VCS data only when .git is a directory, so a linked worktree and a
# clone of one commit would differ; ldflags already carry the version and commit.
operator-rehearsal-build: BUILD_TIME = $(shell TZ=UTC0 git log -1 --format=%cd --date=format-local:%Y-%m-%d_%H:%M:%S)
operator-rehearsal-build: ensure_bin_dir ## Build the gate/bridge, head caller and host-loss components before rehearsal media
	CGO_ENABLED=0 $(GOBUILD) -trimpath -buildvcs=false -o $(BIN_DIR)/relais-gates $(LDFLAGS) ./cmd/relais-gates
	CGO_ENABLED=0 $(GOBUILD) -trimpath -buildvcs=false -o $(BIN_DIR)/relais-load $(LDFLAGS) ./cmd/relais-load
	CGO_ENABLED=0 $(GOBUILD) -trimpath -buildvcs=false -o $(BIN_DIR)/ $(LDFLAGS) ./cmd/crash-run ./cmd/relais-relay ./cmd/relais-worker ./cmd/relais-control

operator-rehearsal-reproducible: operator-rehearsal-build ## Build the rehearsal binaries, rebuild them 1 s later elsewhere and require identical bytes
	sleep 1
	$(MAKE) --no-print-directory operator-rehearsal-build BIN_DIR=$(OPERATOR_REHEARSAL_REBUILD_DIR)
	cmp $(BIN_DIR)/relais-gates $(OPERATOR_REHEARSAL_REBUILD_DIR)/relais-gates
	cmp $(BIN_DIR)/relais-load $(OPERATOR_REHEARSAL_REBUILD_DIR)/relais-load
	cmp $(BIN_DIR)/crash-run $(OPERATOR_REHEARSAL_REBUILD_DIR)/crash-run
	cmp $(BIN_DIR)/relais-relay $(OPERATOR_REHEARSAL_REBUILD_DIR)/relais-relay
	cmp $(BIN_DIR)/relais-worker $(OPERATOR_REHEARSAL_REBUILD_DIR)/relais-worker
	cmp $(BIN_DIR)/relais-control $(OPERATOR_REHEARSAL_REBUILD_DIR)/relais-control

operator-rehearsal: operator-rehearsal-build ## Run the four-gate comparison and netns host-loss drill; needs Linux root and four allowed CPUs
	$(OPERATOR_REHEARSAL_RUN)

operator-rehearsal-run: ## Run operator-rehearsal with the already built binaries; never rebuilds
	$(OPERATOR_REHEARSAL_RUN)

.PHONY: test-chrome-relay-change
test-chrome-relay-change: ## Opt-in Chrome relay gate; skips unless RELAIS_CHROME names a binary
	@if [ -z "$$RELAIS_CHROME" ]; then echo "NOT-RUN: set RELAIS_CHROME to an explicit Chrome binary"; else \
		$(GOBUILD) -o $(BIN_DIR)/relais-relay ./cmd/relais-relay && \
		$(GOTEST) -v -count=1 -timeout 5m -run '^TestChromeRelayChange$$' ./cmd/crash-run; fi
