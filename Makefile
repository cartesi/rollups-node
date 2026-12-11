# (c) Cartesi and individual authors (see AUTHORS)
# SPDX-License-Identifier: Apache-2.0 (see LICENSE)
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
# http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.
#

TARGET_OS?=$(shell uname)
export TARGET_OS

ROLLUPS_NODE_VERSION := 2.0.0-beta.1
ROLLUPS_CONTRACTS_VERSION := 3.0.0-beta.1
ROLLUPS_CONTRACTS_URL:=https://github.com/cartesi/rollups-contracts/releases/download/
ROLLUPS_CONTRACTS_ARTIFACT:=cartesi-rollups-contracts-$(ROLLUPS_CONTRACTS_VERSION)-artifacts.tar.gz
ROLLUPS_CONTRACTS_SHA256:=fef35c40f30805301c1e5ca238e7c54f2ca585b539c692d88c640b3aee6f639d
ROLLUPS_PRT_CONTRACTS_VERSION := 3.0.0-beta.1
ROLLUPS_PRT_CONTRACTS_URL:=https://github.com/cartesi/dave/releases/download/
ROLLUPS_PRT_CONTRACTS_ARTIFACT:=cartesi-rollups-prt-$(ROLLUPS_PRT_CONTRACTS_VERSION)-contract-artifacts.tar.gz
ROLLUPS_PRT_CONTRACTS_SHA256:=efcb9dacb5785455d0f17e3fb8be14406edec0c141b67b70ee8b4b3a5c49a10c

IMAGE_TAG ?= devel

BUILD_TYPE ?= release

ifeq ($(TARGET_OS),Darwin)
PREFIX ?= /opt/cartesi

ifeq ($(MACOSX_DEPLOYMENT_TARGET),)
	export MACOSX_DEPLOYMENT_TARGET := $(shell sw_vers -productVersion | sed -E "s/([[:digit:]]+)\.([[:digit:]]+)\..+/\1.\2.0/")
endif
else
PREFIX ?= /usr
endif

BIN_RUNTIME_PATH= $(PREFIX)/bin
DOC_RUNTIME_PATH= $(PREFIX)/share/doc/cartesi-rollups-node

BIN_INSTALL_PATH= $(abspath $(DESTDIR)$(BIN_RUNTIME_PATH))
DOC_INSTALL_PATH= $(abspath $(DESTDIR)$(DOC_RUNTIME_PATH))

DEB_ARCH?= $(shell dpkg --print-architecture 2>/dev/null || echo amd64)
DEB_FILENAME= cartesi-rollups-node-v$(ROLLUPS_NODE_VERSION)_$(DEB_ARCH).deb
DEB_PACKAGER_IMG ?= cartesi/rollups-node:debian-packager

# Docker image platform
BUILD_PLATFORM ?=

ifneq ($(BUILD_PLATFORM),)
DOCKER_PLATFORM=--platform $(BUILD_PLATFORM)
endif

# Go artifacts
GO_ARTIFACTS := $(addprefix cartesi-rollups-,node cli evm-reader advancer validator claimer jsonrpc-api prt machine-tool)

# These artifacts embed the machine runtime and therefore require libcartesi.
# Keep this list explicit: every other artifact is built with CGO_ENABLED=0, so
# the normal build fails if a C dependency leaks into a pure service or tool.
MACHINE_GO_ARTIFACTS := cartesi-rollups-node cartesi-rollups-advancer cartesi-rollups-machine-tool cartesi-rollups-prt
PURE_GO_ARTIFACTS := $(filter-out $(MACHINE_GO_ARTIFACTS),$(GO_ARTIFACTS))

# fixme(vfusco): path on all oses
CGO_CFLAGS:= -I$(PREFIX)/include
CGO_LDFLAGS:= -L$(PREFIX)/lib
export CGO_CFLAGS
export CGO_LDFLAGS

CARTESI_TEST_MACHINE_IMAGES_PATH:= $(PREFIX)/share/cartesi-machine/images/
export CARTESI_TEST_MACHINE_IMAGES_PATH

GO_VERSION_LDFLAGS := -s -w -X 'github.com/cartesi/rollups-node/internal/version.BuildVersion=$(ROLLUPS_NODE_VERSION)'
PURE_GO_BUILD_PARAMS := -ldflags "$(GO_VERSION_LDFLAGS)"
MACHINE_GO_BUILD_PARAMS := -ldflags "$(GO_VERSION_LDFLAGS) -r $(PREFIX)/lib"
ifeq ($(BUILD_TYPE),debug)
	PURE_GO_BUILD_PARAMS += -gcflags "all=-N -l"
	MACHINE_GO_BUILD_PARAMS += -gcflags "all=-N -l"
endif

# Tests and Go development tools cover machine packages, so retain the
# machine-capable parameters for those existing recipes.
GO_BUILD_PARAMS = $(MACHINE_GO_BUILD_PARAMS)

GO_TEST_PACKAGES ?= ./...
GO_TEST_FLAGS ?=

# Short selector for make env and integration runs. An explicit selector takes
# precedence over the node setting inherited from make env.
DEFAULT_BLOCK ?= $(if $(CARTESI_BLOCKCHAIN_DEFAULT_BLOCK),$(CARTESI_BLOCKCHAIN_DEFAULT_BLOCK),latest)

ifneq ($(filter env integration-test integration-test-local integration-test-with-compose \
	_compose-topology-% _compose-cell-% _local-topology-%,$(MAKECMDGOALS)),)
override CARTESI_BLOCKCHAIN_DEFAULT_BLOCK := $(DEFAULT_BLOCK)
export CARTESI_BLOCKCHAIN_DEFAULT_BLOCK
$(if $(filter latest safe finalized,$(DEFAULT_BLOCK)),,$(error DEFAULT_BLOCK must be latest, safe or finalized))
$(if $(filter-out 1,$(words $(DEFAULT_BLOCK))),$(error DEFAULT_BLOCK must select one block policy))
endif

VERBOSE ?=
ifeq ($(VERBOSE),true)
	PURE_GO_BUILD_PARAMS += -v
	MACHINE_GO_BUILD_PARAMS += -v
	GO_TEST_FLAGS += -v
endif

TEST_PATTERN ?=
ifneq ($(TEST_PATTERN),)
	# Single-quote the pattern: a shard union like ^Test(A|B)$ contains shell
	# metacharacters that would otherwise break the recipe's `go test` line.
	# $(value ...) keeps the raw text so the trailing `$` anchor is not eaten by
	# make's re-expansion when TEST_PATTERN arrives via a sub-make.
	GO_TEST_FLAGS += -run '$(value TEST_PATTERN)'
endif

TEST_PACKAGES ?=
ifneq ($(TEST_PACKAGES),)
	GO_TEST_PACKAGES := $(addprefix ./, $(addsuffix /..., $(subst :, ,$(TEST_PACKAGES))))
endif

COVERAGE_DIR := coverage
COVER ?=
ifeq ($(COVER),true)
	GO_TEST_FLAGS += -coverprofile=$(COVERAGE_DIR)/coverage.out -covermode=atomic -coverpkg=./...
	COVER_DEPS := $(COVERAGE_DIR)
	COVER_REPORT := coverage-report
endif

# The pure Go artifacts are built without cgo, which changes what they link:
# go-ethereum, for one, uses a pure Go secp256k1 instead of libsecp256k1. The
# unit tests of the packages they link also run that way, without coverage.
PURE_GO_TEST_PACKAGES = $(filter $(shell go list $(GO_TEST_PACKAGES)), \
	$(shell CGO_ENABLED=0 go list -deps $(addprefix ./cmd/,$(PURE_GO_ARTIFACTS))))
PURE_GO_TEST_FLAGS = $(filter-out -coverprofile=% -covermode=% -coverpkg=%,$(GO_TEST_FLAGS))


ROLLUPS_CONTRACTS_ABI_BASEDIR:= rollups-contracts/
ROLLUPS_PRT_CONTRACTS_ABI_BASEDIR:= rollups-prt-contracts/
ROLLUPS_CONTRACTS_ABI_STAMP:= $(ROLLUPS_CONTRACTS_ABI_BASEDIR).$(ROLLUPS_CONTRACTS_VERSION)-$(ROLLUPS_CONTRACTS_SHA256).stamp
ROLLUPS_PRT_CONTRACTS_ABI_STAMP:= $(ROLLUPS_PRT_CONTRACTS_ABI_BASEDIR).$(ROLLUPS_PRT_CONTRACTS_VERSION)-$(ROLLUPS_PRT_CONTRACTS_SHA256).stamp

all: build

# =============================================================================
# Build
# =============================================================================
build: build-go ## Build all artifacts

build-go: $(GO_ARTIFACTS) ## Build Go artifacts (node, cli, evm-reader)

env:
	@echo export CGO_CFLAGS=\"$(CGO_CFLAGS)\"
	@echo export CGO_LDFLAGS=\"$(CGO_LDFLAGS)\"
	@echo export CARTESI_LOG_LEVEL="info"
	@echo export CARTESI_BLOCKCHAIN_DEFAULT_BLOCK="$(DEFAULT_BLOCK)"
	@echo export CARTESI_BLOCKCHAIN_HTTP_ENDPOINT="http://localhost:8545"
	@echo export CARTESI_BLOCKCHAIN_ID="31337"
	@echo export CARTESI_EVM_READER_POLLING_INTERVAL="1"
	@echo export CARTESI_CONTRACTS_INPUT_BOX_ADDRESS="0xEbE915623f5887426C23C89fbD1de5c497e0e08E"
	@echo export CARTESI_CONTRACTS_AUTHORITY_FACTORY_ADDRESS="0xAd208ee3574eB121C5535D848ba106a6EB5700D2"
	@echo export CARTESI_CONTRACTS_QUORUM_FACTORY_ADDRESS="0x97602f62e3F69C37538c3c4Ce168911dacF5b352"
	@echo export CARTESI_CONTRACTS_APPLICATION_FACTORY_ADDRESS="0x04BEA8345Ac754a66068b4ACde66cbC0B114A873"
	@echo export CARTESI_CONTRACTS_SELF_HOSTED_APPLICATION_FACTORY_ADDRESS="0x2f94A7f9e15f528BFb4e31AF8d2602d4B648D107"
	@echo export CARTESI_CONTRACTS_DAVE_APP_FACTORY_ADDRESS="0xf3E815d248480D47980aFA45508aF617Ffb2d5d6"
	@echo export CARTESI_DEVNET_ERC20_PORTAL_ADDRESS="0x42a32B3bB9d7BB2C804d5a4341a202Cf7d385F35"
	@echo export CARTESI_DEVNET_TEST_USDC_ADDRESS="0xdCA18148a57e1A3891114a418aF219e7cB6e321e"
	@echo export CARTESI_DEVNET_WITHDRAWAL_OUTPUT_BUILDER_ADDRESS="0xF223DEd6072F29C7C0FfAAfdBbE6aE8813a2134d"
	@echo export CARTESI_AUTH_MNEMONIC=\"test test test test test test test test test test test junk\"
	@echo export CARTESI_AUTH_MNEMONIC_ACCOUNT_INDEX="0"
	@echo export CARTESI_PRT_AUTH_MNEMONIC=\"test test test test test test test test test test test junk\"
	@echo export CARTESI_PRT_AUTH_MNEMONIC_ACCOUNT_INDEX="6"
	@echo export CARTESI_DATABASE_CONNECTION="postgres://postgres:password@localhost:5432/rollupsdb?sslmode=disable"
	@echo export CARTESI_SNAPSHOTS_DIR="snapshots"
	@echo export CARTESI_TEST_DATABASE_CONNECTION="postgres://test_user:password@localhost:5432/test_rollupsdb?sslmode=disable"
	@echo export CARTESI_TEST_MACHINE_IMAGES_PATH=\"$(CARTESI_TEST_MACHINE_IMAGES_PATH)\"
	@echo export PATH=\"$(CURDIR):$$PATH\"
	@$(if $(MACOSX_DEPLOYMENT_TARGET),echo export MACOSX_DEPLOYMENT_TARGET=\"$(MACOSX_DEPLOYMENT_TARGET)\")

# =============================================================================
# Artifacts
# =============================================================================
$(PURE_GO_ARTIFACTS):
	@echo "Building pure Go artifact $@"
	CGO_ENABLED=0 go build $(PURE_GO_BUILD_PARAMS) ./cmd/$@

$(MACHINE_GO_ARTIFACTS):
	@echo "Building Go artifact $@"
	CGO_ENABLED=1 go build $(MACHINE_GO_BUILD_PARAMS) ./cmd/$@

tidy-go:
	@go mod tidy

generate: generate-contracts generate-config generate-inspect ## Generate all code files committed to the repo

generate-contracts: contracts ## Generate contract ABI bindings
	@echo "Generating contract bindings"
	@go generate ./pkg/contracts/...

generate-config: ## Generate config code from Config.toml
	@echo "Generating config code"
	@go generate ./internal/config/...

generate-inspect: ## Generate inspect API client
	@echo "Generating inspect client"
	@go generate ./pkg/inspectclient/...

check-generate: generate ## Check whether the generated files are in sync
	@echo "Checking differences on the repository..."
	@if git diff --exit-code; then \
		echo "No differences found."; \
	else \
		echo "ERROR: Differences found in the resulting files."; \
		exit 1; \
	fi

contracts: $(ROLLUPS_CONTRACTS_ABI_STAMP) $(ROLLUPS_PRT_CONTRACTS_ABI_STAMP) ## Export the contract artifacts

$(ROLLUPS_CONTRACTS_ABI_STAMP):
	@echo "Downloading rollups-contracts artifacts"
	@rm -rf $(ROLLUPS_CONTRACTS_ABI_BASEDIR)
	@mkdir -p $(ROLLUPS_CONTRACTS_ABI_BASEDIR)
	@curl -sSL $(ROLLUPS_CONTRACTS_URL)/v$(ROLLUPS_CONTRACTS_VERSION)/$(ROLLUPS_CONTRACTS_ARTIFACT) -o $(ROLLUPS_CONTRACTS_ARTIFACT)
	@echo "$(ROLLUPS_CONTRACTS_SHA256)  $(ROLLUPS_CONTRACTS_ARTIFACT)" | shasum -a 256 --check > /dev/null
	@tar -zxf $(ROLLUPS_CONTRACTS_ARTIFACT) -C $(ROLLUPS_CONTRACTS_ABI_BASEDIR)
	@touch $@
	@rm -f $(ROLLUPS_CONTRACTS_ARTIFACT)

$(ROLLUPS_PRT_CONTRACTS_ABI_STAMP):
	@echo "Downloading rollups-prt-contracts artifacts"
	@rm -rf $(ROLLUPS_PRT_CONTRACTS_ABI_BASEDIR)
	@mkdir -p $(ROLLUPS_PRT_CONTRACTS_ABI_BASEDIR)
	@curl -sSL $(ROLLUPS_PRT_CONTRACTS_URL)/v$(ROLLUPS_PRT_CONTRACTS_VERSION)/$(ROLLUPS_PRT_CONTRACTS_ARTIFACT) -o $(ROLLUPS_PRT_CONTRACTS_ARTIFACT)
	@echo "$(ROLLUPS_PRT_CONTRACTS_SHA256)  $(ROLLUPS_PRT_CONTRACTS_ARTIFACT)" | shasum -a 256 --check > /dev/null
	@tar -zxf $(ROLLUPS_PRT_CONTRACTS_ARTIFACT) -C $(ROLLUPS_PRT_CONTRACTS_ABI_BASEDIR)
	@touch $@
	@rm $(ROLLUPS_PRT_CONTRACTS_ARTIFACT)

migrate: ## Run migration on development database
	@echo "Running PostgreSQL migration"
	@go run $(GO_BUILD_PARAMS) dev/migrate/main.go

generate-db: ## Generate repository/db with Jet
	@echo "Generating internal/repository/postgres/db with jet"
	@rm -rf internal/repository/postgres/db
	@go run github.com/go-jet/jet/v2/cmd/jet -dsn=$$CARTESI_DATABASE_CONNECTION -schema=public -path=./internal/repository/postgres/db
	@rm -rf internal/repository/postgres/db/rollupsdb/public/model
	@chmod -R g+rwX internal/repository/postgres/db

# =============================================================================
# Clean
# =============================================================================

clean: clean-go clean-contracts clean-docs clean-devnet-files clean-dapps clean-test-dependencies clean-test-logs clean-debian-packages ## Clean all artifacts

clean-go: ## Clean Go artifacts
	@echo "Cleaning Go artifacts"
	@go clean -i -r -cache
	@rm -f $(GO_ARTIFACTS)
	@rm -rf $(COVERAGE_DIR)

clean-contracts: ## Clean contract artifacts
	@echo "Cleaning contract artifacts"
	@rm -rf $(ROLLUPS_CONTRACTS_ABI_BASEDIR) $(ROLLUPS_PRT_CONTRACTS_ABI_BASEDIR)
	@rm -f $(ROLLUPS_CONTRACTS_ARTIFACT) $(ROLLUPS_PRT_CONTRACTS_ARTIFACT)

clean-docs: ## Clean the documentation
	@echo "Cleaning the documentation"
	@rm -rf docs/cli docs/node docs/evm-reader docs/advancer docs/validator docs/config.md

clean-devnet-files: ## Clean the devnet files
	@echo "Cleaning devnet files"
	@rm -f deployment.json anvil_state.json

clean-debian-packages:
	@echo "Cleaning debian package"
	@rm -f cartesi-rollups-node-v*.deb

clean-dapps: ## Clean the dapps
	@echo "Cleaning dapps"
	@rm -rf applications snapshots

clean-test-dependencies: ## Clean the test dependencies
	@echo "Cleaning test dependencies"
	@rm -rf $(DOWNLOADS_DIR)

clean-test-logs: ## Clean integration test log files
	@echo "Cleaning integration test logs"
	@rm -f integration-logs.txt integration-logs-*.txt

# Reaps the deterministically-named local shard projects (and the default
# single-project name). A SIGKILL/OOM during a local sharded run skips the
# cleanup trap and leaks each project's anonymous Postgres volume; this is the
# manual recovery. CI uses ephemeral runners and does not need it.
clean-integration-compose: ## Tear down leftover integration shard×topology compose projects and volumes
	@echo "Cleaning integration compose projects"
	@cleanup_project() { \
		project="$$1"; \
		docker rm -f "$$project-integration-test-run" >/dev/null 2>&1 || true; \
		ids="$$(docker ps -aq --filter "label=com.docker.compose.project=$$project" --filter "label=com.docker.compose.service=integration-test" 2>/dev/null || true)"; \
		if [ -n "$$ids" ]; then docker rm -f $$ids >/dev/null 2>&1 || true; fi; \
		docker compose -p "$$project" -f test/compose/compose.integration.yaml down -v --remove-orphans 2>/dev/null || true; \
	}; \
	for t in $(INTEGRATION_TOPOLOGIES) ; do \
		cleanup_project rollups-node-integration-all-$$t ; \
		for s in $(INTEGRATION_SHARDS) $(INTEGRATION_FINALIZED_PROFILES) ; do \
			cleanup_project rollups-node-integration-$$s-$$t ; \
		done ; \
	done; \
	cleanup_project rollups-node-integration

# =============================================================================
# Tests
# =============================================================================
test: unit-test ## Execute all tests

$(COVERAGE_DIR):
	@mkdir -p $@

coverage-report:
	@go tool cover -func=$(COVERAGE_DIR)/coverage.out
	@go tool cover -html=$(COVERAGE_DIR)/coverage.out -o $(COVERAGE_DIR)/coverage.html
	@echo "Coverage report: $(COVERAGE_DIR)/coverage.html"

unit-test: $(COVER_DEPS) ## Execute go unit tests
	@echo "Running go unit tests"
	@go clean -testcache
	@go test -p 1 $(GO_BUILD_PARAMS) $(GO_TEST_FLAGS) $(GO_TEST_PACKAGES)
	@echo "Running go unit tests of the pure Go artifacts without cgo"
	@packages="$(PURE_GO_TEST_PACKAGES)"; [ -z "$$packages" ] || \
		CGO_ENABLED=0 go test -p 1 $(PURE_GO_BUILD_PARAMS) $(PURE_GO_TEST_FLAGS) $$packages
	@$(if $(COVER_REPORT),$(MAKE) $(COVER_REPORT))

# Each ending resets the schema of the test database and writes 2^24 input rows
# and 2^24 + 1 state hash rows: about 9 GB of tables and 23 GB of WAL. One
# ending takes 4 to 13 minutes on one arm64 macOS host; the time changes with
# the load of the host.
# FINAL_BUNDLE_ENDINGS is a list of endings separated by |. The recipe refuses
# any other token, also an empty one: it selects no subtest, and go test passes
# with no test.
FINAL_BUNDLE_ENDINGS ?= OVERFLOW|ACCEPTED|REJECTED
final-bundle-test: ## Run the full-scale final bundle proof test on an isolated PostgreSQL/Anvil (FINAL_BUNDLE_ENDINGS=)
	@endings='$(FINAL_BUNDLE_ENDINGS)'; rest="$$endings|"; \
	while [ -n "$$rest" ]; do \
		ending="$${rest%%|*}"; rest="$${rest#*|}"; \
		case "$$ending" in \
		OVERFLOW|ACCEPTED|REJECTED) ;; \
		*) echo "FINAL_BUNDLE_ENDINGS='$$endings' is not valid: give one or more of OVERFLOW, ACCEPTED and REJECTED," \
			'separated by |.' >&2; exit 1;; \
		esac; \
	done
	@test -n "$$CARTESI_TEST_DATABASE_CONNECTION" || \
		(echo 'Set CARTESI_TEST_DATABASE_CONNECTION to an isolated test database with at least 15 GB free.' >&2; exit 1)
	@CARTESI_FINAL_BUNDLE_TEST=1 go test $(GO_BUILD_PARAMS) -tags=endtoendtests ./internal/manager \
		-run '^TestFinalBundleFullScale$$/^($(FINAL_BUNDLE_ENDINGS))$$' -count=1 -timeout 60m -v

# Runs the full release-table dense child replay test (~80 min on arm64) on an
# isolated PostgreSQL and Anvil without raising the 55-minute global shard limit.
# Run explicitly against a prepared database/devnet (make start && eval $$(make env),
# or isolated endpoints with CARTESI_TEST_NODE_BASE_PORT).
prt-store-active-test: build cartesi-rollups-machine-tool ## Run the release-table dense child replay test (NODE_TOPOLOGY=standalone|multiprocess)
	@test -n "$$CARTESI_DATABASE_CONNECTION" || \
		(echo 'Set CARTESI_DATABASE_CONNECTION and CARTESI_BLOCKCHAIN_HTTP_ENDPOINT to an isolated test database and devnet.' >&2; exit 1)
	@test -n "$$CARTESI_BLOCKCHAIN_HTTP_ENDPOINT" || \
		(echo 'Set CARTESI_BLOCKCHAIN_HTTP_ENDPOINT to an isolated devnet.' >&2; exit 1)
	@case "$(NODE_TOPOLOGY)" in standalone|multiprocess) ;; *) \
		echo "NODE_TOPOLOGY must be standalone or multiprocess (got '$(NODE_TOPOLOGY)')." >&2; exit 1 ;; esac
	@PATH="$(CURDIR):$$PATH" cartesi-rollups-cli db init
	@PATH="$(CURDIR):$$PATH" NODE_TOPOLOGY='$(NODE_TOPOLOGY)' \
		go test -count=1 -timeout 210m $(GO_BUILD_PARAMS) $(GO_TEST_FLAGS) -tags=endtoendtests \
		-run '$(INTEGRATION_SHARD_prt-store-active)' ./test/integration/... -v

GOTESTSUM_FORMAT ?= testdox
ifeq ($(VERBOSE),true)
	GOTESTSUM_FORMAT = standard-verbose
endif
COMPOSE_TOPOLOGY_GOTESTSUM_FORMAT = $(GOTESTSUM_FORMAT)
ifeq ($(strip $(SHARD)),)
ifeq ($(origin GOTESTSUM_FORMAT),file)
	COMPOSE_TOPOLOGY_GOTESTSUM_FORMAT = standard-verbose
endif
endif

integration-test: ## Execute e2e tests
	@echo "Running end-to-end tests"
	@if command -v gotestsum >/dev/null 2>&1; then \
		gotestsum --format $(GOTESTSUM_FORMAT) -- -count=1 -timeout 55m $(GO_BUILD_PARAMS) $(GO_TEST_FLAGS) -tags=endtoendtests ./test/integration/...; \
	else \
		go test -count=1 -timeout 55m $(GO_BUILD_PARAMS) $(GO_TEST_FLAGS) -tags=endtoendtests ./test/integration/...; \
	fi

delivery-test: ## Run delivery fixtures with private PostgreSQL and Anvil --slots-in-an-epoch 1
	@test -n "$$CARTESI_CLAIMER_CAPACITY_ADMIN_CONNECTION" || \
		(echo 'Set CARTESI_CLAIMER_CAPACITY_ADMIN_CONNECTION to the isolated test database admin URL.' >&2; exit 1)
	@test -n "$$CARTESI_PRT_ANVIL_ENDPOINT" || \
		(echo 'Set CARTESI_PRT_ANVIL_ENDPOINT to a separate automining devnet with --prune-history 4096.' >&2; exit 1)
	@test -x "$${CARTESI_PRT_RESTART_BINARY:-$(CURDIR)/cartesi-rollups-prt}" || \
		(echo 'Build cartesi-rollups-prt or set CARTESI_PRT_RESTART_BINARY to its executable.' >&2; exit 1)
	@CARTESI_TXSENDER_ANVIL_TEST=1 go test $(GO_BUILD_PARAMS) -tags=endtoendtests ./internal/txsender \
		-run '^TestProviderAnvilProtectedPublicationAndLatestConsumption$$' -count=1 -v
	@CARTESI_CLAIMER_ANVIL_TEST=1 go test $(GO_BUILD_PARAMS) -tags=endtoendtests ./internal/claimer \
		-run '^TestAnvil(QuorumDecidingVoteGas|AuthorityAcceptanceRecoversFromOperationalFaults)$$' -count=1 -v
	@CARTESI_PRT_ANVIL_TEST=1 CARTESI_BLOCKCHAIN_HTTP_ENDPOINT="$$CARTESI_PRT_ANVIL_ENDPOINT" \
		CARTESI_PRT_RESTART_BINARY="$${CARTESI_PRT_RESTART_BINARY:-$(CURDIR)/cartesi-rollups-prt}" \
		CARTESI_PRT_CAPACITY_ADMIN_CONNECTION="$${CARTESI_PRT_CAPACITY_ADMIN_CONNECTION:-$$CARTESI_CLAIMER_CAPACITY_ADMIN_CONNECTION}" \
		go test $(GO_BUILD_PARAMS) -tags=endtoendtests ./internal/prt \
		-run '^Test(ChildCollectionRetriesAfterRPCTimeout|ChildIncrementalCollection.*|Anvil(JoinGasAfterPeerJoin|IncludedJoinReplansFromChain|PRT(Defends.*|TimeoutSurvivesColdReplayRestart|UrgentJoinResumesPendingStage)))$$' -count=1 -v
	@go test $(GO_BUILD_PARAMS) -tags=endtoendtests ./pkg/machine \
		-run '^TestDisputeProxyMatchesRealEmulator$$' -count=1 -v

echo-dapp: applications/echo-dapp ## Echo dapp

report-echo-dapp: applications/report-echo-dapp ## Echo dapp with reports only

reject-dapp: applications/reject-dapp ## Reject dapp

exception-dapp: applications/exception-dapp ## Exception dapp

applications/echo-dapp: ## Create echo-dapp test application
	@echo "Creating echo-dapp test application"
	@mkdir -p applications
	@cartesi-machine --ram-length=128Mi --store=applications/echo-dapp --final-hash --assert-rolling-template -- ioctl-echo-loop --vouchers=1 --delegate-call-vouchers=1 --notices=1 --reports=1 --verbose=1 || { rm -rf "$@"; exit 1; }

applications/report-echo-dapp: ## Create the echo test application with reports only
	@echo "Creating report-echo-dapp test application"
	@mkdir -p applications
	@cartesi-machine --ram-length=128Mi --store=applications/report-echo-dapp --final-hash --assert-rolling-template -- ioctl-echo-loop --vouchers=0 --delegate-call-vouchers=0 --notices=0 --reports=1 --verbose=1 || { rm -rf "$@"; exit 1; }

applications/reject-dapp: ## Create reject-dapp test application
	@echo "Creating reject-dapp test application"
	@mkdir -p applications
	@cartesi-machine --ram-length=128Mi --store=applications/reject-dapp --final-hash --assert-rolling-template -- "rollup accept && echo '{\"payload\": \"0x726561736f6e20666f722072656a656374696e67\" }' | rollup report && rollup reject" || { rm -rf "$@"; exit 1; }

applications/exception-dapp: ## Create exception-dapp test application
	@echo "Creating exception-dapp test application"
	@mkdir -p applications
	@cartesi-machine --ram-length=128Mi --store=applications/exception-dapp --final-hash --assert-rolling-template -- "rollup accept && echo '{\"payload\": \"0x7468697320697320612064756d6d7920657863657074696f6e2074657874\"}' | rollup exception" || { rm -rf "$@"; exit 1; }

reject-loop-dapp: applications/reject-loop-dapp ## Reject loop dapp

exception-loop-dapp: applications/exception-loop-dapp ## Exception loop dapp

halt-loop-dapp: applications/halt-loop-dapp ## Halt loop dapp

mcycle-overflow-dapp: applications/mcycle-overflow-dapp ## MCYCLE overflow dapp

rejected-template-dapps: applications/rejected-templates/1 applications/rejected-templates/2 ## Rejected template images

unexpected-yield-dapp: applications/unexpected-yield-dapp ## Unexpected-yield dapp

advance-loop-dapp: applications/advance-loop-dapp ## Looping dapp to test advance limits

invalid-outputs-root-dapps: ## Invalid outputs-root test dapps
invalid-outputs-root-dapps: applications/invalid-outputs-root-dapp applications/invalid-outputs-root-length-dapp \
	applications/invalid-template-outputs-root-dapp applications/invalid-outputs-root-recovery-dapp

oversized-automatic-yields-dapps: applications/oversized-automatic-yields-match-dapp \
	applications/oversized-automatic-yields-mismatch-dapp ## Oversized automatic yield test dapps

erc20-withdrawal-dapp: applications/erc20-withdrawal-dapp ## ERC-20 withdrawal test dapp

erc20-withdrawal-nvram-dapp: applications/erc20-withdrawal-nvram-dapp ## ERC-20 withdrawal test dapp with NVRAM accounts

applications/reject-loop-dapp: ## Create reject-loop-dapp test application
	@echo "Creating reject-loop-dapp test application"
	@mkdir -p applications
	@cartesi-machine --ram-length=128Mi --store=applications/reject-loop-dapp --final-hash --assert-rolling-template -- ioctl-echo-loop --vouchers=1 --notices=1 --reports=1 --reject=1 --verbose=1 || { rm -rf "$@"; exit 1; }

applications/exception-loop-dapp: ## Create exception-loop-dapp test application
	@echo "Creating exception-loop-dapp test application"
	@mkdir -p applications
	@cartesi-machine --ram-length=128Mi --store=applications/exception-loop-dapp --final-hash --assert-rolling-template -- ioctl-echo-loop --vouchers=1 --notices=1 --reports=1 --exception=1 --verbose=1 || { rm -rf "$@"; exit 1; }

applications/halt-loop-dapp: ## Create halt-loop-dapp test application
	@echo "Creating halt-loop-dapp test application"
	@mkdir -p applications
	@cartesi-machine --ram-length=128Mi --store=applications/halt-loop-dapp --final-hash --assert-rolling-template -- "rollup accept && rollup accept" || { rm -rf "$@"; exit 1; }

applications/mcycle-overflow-dapp: applications/echo-dapp ## Create MCYCLE overflow test application
	@echo "Creating mcycle-overflow-dapp test application"
	@go run $(GO_BUILD_PARAMS) ./test/tooling/terminalmachine mcycle-overflow --source=$< --output=$@

applications/rejected-templates/%:
	@go run $(GO_BUILD_PARAMS) ./test/tooling/terminalmachine rejected-template --marker=$* --output=$@

applications/unexpected-yield-dapp: ## Create unexpected-yield test application
	@echo "Creating unexpected-yield-dapp test application"
	@go run $(GO_BUILD_PARAMS) ./test/tooling/terminalmachine unexpected-yield --output=$@

applications/advance-loop-dapp: ## Create a guest that loops after receiving an input
	@go run $(GO_BUILD_PARAMS) ./test/tooling/terminalmachine advance-loop --output=$@

applications/invalid-outputs-root-dapp: ## Create an accepted guest with a wrong outputs root
	@go run $(GO_BUILD_PARAMS) ./test/tooling/terminalmachine invalid-outputs-root --kind=value --output=$@

applications/invalid-outputs-root-length-dapp: ## Create an accepted guest with a malformed outputs-root length
	@go run $(GO_BUILD_PARAMS) ./test/tooling/terminalmachine invalid-outputs-root --kind=length --output=$@

applications/invalid-template-outputs-root-dapp: ## Create a template with a zero outputs root
	@go run $(GO_BUILD_PARAMS) ./test/tooling/terminalmachine invalid-outputs-root --kind=template --output=$@

applications/invalid-outputs-root-recovery-dapp: ## Create an invalid then corrected outputs-root guest
	@go run $(GO_BUILD_PARAMS) ./test/tooling/terminalmachine invalid-outputs-root --kind=recovery --output=$@

applications/oversized-automatic-yields-%-dapp:
	@go run $(GO_BUILD_PARAMS) ./test/tooling/terminalmachine oversized-automatic-yields --root=$* --output=$@

applications/erc20-withdrawal-dapp: test/dapps/erc20-withdrawal/install.sh ## Create ERC-20 withdrawal test application
	@echo "Creating ERC-20 withdrawal test application"
	@mkdir -p applications
	@PORTAL=$${CARTESI_DEVNET_ERC20_PORTAL_ADDRESS:-0x42a32B3bB9d7BB2C804d5a4341a202Cf7d385F35}; \
	TOKEN=$${CARTESI_DEVNET_TEST_USDC_ADDRESS:-0xdCA18148a57e1A3891114a418aF219e7cB6e321e}; \
	cartesi-machine --ram-length=128Mi \
		--flash-drive=label:accounts,length:4Mi,mke2fs:false,mount:false,user:dapp \
		--env=TRUSTED_ERC20_PORTAL=$$PORTAL \
		--env=TRUSTED_ERC20_TOKEN=$$TOKEN \
		--append-init-file=test/dapps/erc20-withdrawal/install.sh \
		--store=applications/erc20-withdrawal-dapp --final-hash --assert-rolling-template -- /usr/local/bin/erc20-withdrawal-dapp || { rm -rf "$@"; exit 1; }

applications/erc20-withdrawal-nvram-dapp: test/dapps/erc20-withdrawal/install.sh ## Create ERC-20 withdrawal NVRAM test application
	@echo "Creating ERC-20 withdrawal NVRAM test application"
	@mkdir -p applications
	@PORTAL=$${CARTESI_DEVNET_ERC20_PORTAL_ADDRESS:-0x42a32B3bB9d7BB2C804d5a4341a202Cf7d385F35}; \
	TOKEN=$${CARTESI_DEVNET_TEST_USDC_ADDRESS:-0xdCA18148a57e1A3891114a418aF219e7cB6e321e}; \
	cartesi-machine --ram-length=128Mi \
		--nvram=label:accounts,length:4Mi,user:dapp \
		--env=ACCOUNTS_DRIVE_KIND=nvram \
		--env=TRUSTED_ERC20_PORTAL=$$PORTAL \
		--env=TRUSTED_ERC20_TOKEN=$$TOKEN \
		--append-init-file=test/dapps/erc20-withdrawal/install.sh \
		--store=applications/erc20-withdrawal-nvram-dapp --final-hash --assert-rolling-template -- /usr/local/bin/erc20-withdrawal-dapp || { rm -rf "$@"; exit 1; }

deploy-echo-dapp: applications/echo-dapp ## Deploy echo-dapp test application
	@echo "Deploying echo-dapp test application"
	@bash scripts/dev-cli deploy application echo-dapp applications/echo-dapp/

deploy-reject-dapp: applications/reject-dapp ## Deploy reject-dapp test application
	@echo "Deploying reject-dapp test application"
	@bash scripts/dev-cli deploy application reject-dapp applications/reject-dapp/

deploy-exception-dapp: applications/exception-dapp ## Deploy exception-dapp test application
	@echo "Deploying exception-dapp test application"
	@bash scripts/dev-cli deploy application exception-dapp applications/exception-dapp/

deploy-prt-echo-dapp: applications/echo-dapp ## Deploy echo-dapp test application
	@echo "Deploying echo-dapp test application"
	@bash scripts/dev-cli deploy application prt-echo-dapp applications/echo-dapp/ --prt

deploy-erc20-withdrawal-dapp: applications/erc20-withdrawal-dapp ## Deploy ERC-20 withdrawal test application
	@set -e; \
	APP=$${APP:-erc20-withdrawal-dapp}; \
	GUARDIAN=$${GUARDIAN:-0x70997970C51812dc3A010C7d01b50e0d17dc79C8}; \
	BUILDER=$${CARTESI_DEVNET_WITHDRAWAL_OUTPUT_BUILDER_ADDRESS:-0xF223DEd6072F29C7C0FfAAfdBbE6aE8813a2134d}; \
	DRIVE_START_INDEX=$$(bash scripts/accounts-drive-start-index \
		applications/erc20-withdrawal-dapp/config.json "$${ACCOUNTS_DRIVE_START_INDEX:-}"); \
	WITHDRAWAL_CONFIG=$$(jq -cn \
		--arg guardian "$$GUARDIAN" \
		--arg builder "$$BUILDER" \
		--argjson drive "$$DRIVE_START_INDEX" \
		'{guardian:$$guardian,log2_leaves_per_account:0,log2_max_num_of_accounts:17,accounts_drive_start_index:$$drive,withdrawal_output_builder:$$builder}'); \
	echo "Deploying $$APP with accounts-drive start index $$DRIVE_START_INDEX"; \
	bash scripts/dev-cli deploy application "$$APP" applications/erc20-withdrawal-dapp \
		--salt "$$(openssl rand -hex 32)" \
		--withdrawal-config "$$WITHDRAWAL_CONFIG" \
		--enable=false; \
	bash scripts/dev-cli app execution-parameters set "$$APP" snapshot_gap_inputs 0; \
	bash scripts/dev-cli app status "$$APP" enabled --yes

fund-wallet: ## Fund the default Anvil wallet with ETH and TestUsdc
	@set -e; \
	RPC_URL=$${CARTESI_BLOCKCHAIN_HTTP_ENDPOINT:-http://localhost:8545}; \
	TOKEN=$${CARTESI_DEVNET_TEST_USDC_ADDRESS:-0xdCA18148a57e1A3891114a418aF219e7cB6e321e}; \
	WALLET=$${WALLET:-$$(cast rpc --rpc-url "$$RPC_URL" eth_accounts | jq -r '.[0]')}; \
	ETH_WEI=$${ETH_WEI:-0x8ac7230489e80000}; \
	TOKEN_AMOUNT=$${TOKEN_AMOUNT:-1000000}; \
	echo "Funding $$WALLET with $$ETH_WEI wei"; \
	cast rpc --rpc-url "$$RPC_URL" anvil_setBalance "$$WALLET" "$$ETH_WEI" >/dev/null; \
	echo "Minting $$TOKEN_AMOUNT TestUsdc units to $$WALLET"; \
	cast send --rpc-url "$$RPC_URL" --from "$$WALLET" --unlocked "$$TOKEN" "mint(uint256)" "$$TOKEN_AMOUNT" >/dev/null

withdraw-wallet: cartesi-rollups-cli ## Send a test withdrawal request from the current signer
	@set -e; \
	APP=$${APP:-erc20-withdrawal-dapp}; \
	AMOUNT=$${AMOUNT:-25}; \
	PAYLOAD=$$(printf '0x01%016x' "$$AMOUNT"); \
	echo "Sending withdrawal request to $$APP: amount=$$AMOUNT payload=$$PAYLOAD"; \
	bash scripts/dev-cli send "$$APP" "$$PAYLOAD" --hex --yes --json

# Temporary test dependencies target while we are not using distribution packages
DOWNLOADS_DIR = test/downloads
CARTESI_TEST_MACHINE_IMAGES = $(DOWNLOADS_DIR)/linux.bin $(DOWNLOADS_DIR)/rootfs.ext2 $(DOWNLOADS_DIR)/computation-hash-corpus.tar.gz
$(CARTESI_TEST_MACHINE_IMAGES):
	@mkdir -p $(DOWNLOADS_DIR)
	@wget -nc -i test/dependencies -P $(DOWNLOADS_DIR)
	@shasum -ca 256 test/dependencies.sha256
	@cd $(DOWNLOADS_DIR) && ln -sf rootfs-tools.ext2 rootfs.ext2
	@cd $(DOWNLOADS_DIR) && ln -sf linux-6.18.56-ctsi-1.bin linux.bin

download-test-dependencies: | $(CARTESI_TEST_MACHINE_IMAGES)

dependencies.sha256:
	@shasum -a 256 $(DOWNLOADS_DIR)/rootfs-tools* $(DOWNLOADS_DIR)/linux-*.bin $(DOWNLOADS_DIR)/computation-hash-corpus.tar.gz > $@

# =============================================================================
# Static Analysis
# =============================================================================
lint-endpoints: ## Check endpoint access restrictions and their fixtures
	@golangci-lint run --enable-only forbidigo ./...
	@bash dev/test-endpoint-lint.sh

lint: lint-endpoints ## Run the linter
	@echo "Running the linter"
	@golangci-lint run ./...

fmt: ## Run go fmt
	@echo "Running go fmt"
	@go fmt ./...

fmt-check: ## Check go formatting (non-destructive)
	@echo "Checking go formatting"
	@test -z "$$(gofmt -l .)" || (echo "Unformatted files:" && gofmt -l . && exit 1)

vet: ## Run go vet
	@echo "Running go vet"
	@go vet ./...

escape: ## Run go escape analysis
	@echo "Running go escape analysis"
	go build -gcflags="-m -m" ./...

# =============================================================================
# Docs
# =============================================================================

docs: generate-cli-docs generate-config-docs ## Generate all documentation

generate-cli-docs: ## Generate CLI documentation
	@echo "Generating CLI documentation"
	@go run $(GO_BUILD_PARAMS) dev/gen-docs/main.go

generate-config-docs: ## Generate config documentation from Config.toml
	@echo "Generating config documentation"
	@cd internal/config/generate && go run . -mode=docs

# =============================================================================
# Docker
# =============================================================================
devnet: clean-contracts ## Build docker devnet image
	@docker build $(DOCKER_PLATFORM) -t cartesi/rollups-node-devnet:$(IMAGE_TAG) -f test/devnet/Dockerfile .

image: ## Build the docker images using bake
	@docker build $(DOCKER_PLATFORM) -t cartesi/rollups-node:$(IMAGE_TAG) .

tester-image: ## Build the docker images using bake
	@docker build $(DOCKER_PLATFORM) --target=tester -t cartesi/rollups-node:tester .

debian-packager: ## Build debian packager image
	@echo "Building debian packager image $(DEB_PACKAGER_IMG) $(BUILD_PLATFORM)"
	@docker build $(DOCKER_PLATFORM) --target debian-packager -t $(DEB_PACKAGER_IMG) .

run-with-compose: ## Run the node with the anvil devnet
	@docker compose up

start-devnet: ## Run the anvil devnet docker container
	@echo "Starting devnet"
	@docker run --rm --name devnet -p 8545:8545 -d cartesi/rollups-node-devnet:$(IMAGE_TAG)
	@$(MAKE) copy-devnet-files

copy-devnet-files deployment.json: ## Copy the devnet files to the host (it must be running)
	@echo "Copying devnet files"
	@docker cp devnet:/usr/share/devnet/deployment.json deployment.json
	@docker cp devnet:/usr/share/devnet/anvil_state.json anvil_state.json

start-postgres: ## Run the PostgreSQL 16 docker container
	@echo "Starting portgres"
	@docker run --rm --name postgres -p 5432:5432 -d -e POSTGRES_PASSWORD=password -e POSTGRES_DB=rollupsdb -v $(CURDIR)/test/postgres/init-test-db.sh:/docker-entrypoint-initdb.d/init-test-db.sh postgres:18-alpine
	@$(MAKE) migrate

start-awslocalstack: ## Run the AWS LocalStack docker container
	@echo "Starting AWS localstack"
	@docker run --rm --name awslocalstack -p 127.0.0.1:4566:4566 -d -e SERVICES=kms localstack/localstack:4.14.0

env-awslocalstack:
	@echo export AWS_ACCESS_KEY_ID=test
	@echo export AWS_SECRET_ACCESS_KEY=test
	@echo export AWS_REGION=us-east-1
	@echo export AWS_ENDPOINT_URL_KMS=http://localhost:4566
	@echo export LOCALSTACK_KMS_ENDPOINT=http://localhost:4566
	@echo export LOCALSTACK_KMS_REQUIRED=true

start: start-postgres start-devnet ## Start the anvil devnet and PostgreSQL 16 docker containers

stop-devnet: ## Stop the anvil devnet docker container
	@docker stop devnet || true

stop-postgres: ## Stop the PostgreSQL 16 docker container
	@docker stop postgres || true

stop-awslocalstack: ## Stop the AWS LocalStack docker container
	@docker stop awslocalstack || true

stop: stop-devnet stop-postgres ## Stop the anvil devnet and PostgreSQL 16 docker containers

restart-devnet: ## Restart the anvil devnet docker container
	@$(MAKE) stop-devnet
	@$(MAKE) start-devnet

restart-postgres: ## Restart the PostgreSQL 16 docker container and migrate it
	@$(MAKE) stop-postgres
	@$(MAKE) start-postgres

restart: ## Restart all running docker containers
	@$(MAKE) stop-devnet
	@$(MAKE) stop-postgres
	@$(MAKE) start-devnet
	@$(MAKE) start-postgres

shutdown-compose: ## Remove the containers and volumes from previous compose run
	@docker compose down -v

unit-test-with-compose: $(CARTESI_TEST_MACHINE_IMAGES) ## Run unit tests using docker compose with auto-shutdown
	@trap 'docker compose -f test/compose/compose.test.yaml down -v || true' EXIT && \
		docker compose -f test/compose/compose.test.yaml run --rm --remove-orphans unit-test

lint-with-docker: ## Run linting inside Docker (no host Go needed)
	@docker run --rm cartesi/rollups-node:tester sh -c 'make lint && make vet && make fmt-check'

lint-endpoints-with-docker: ## Check endpoint access restrictions in the tester image
	@docker run --rm cartesi/rollups-node:tester make lint-endpoints

check-license: ## Verify license headers on Go source files
	@scripts/check-license-header.sh

# =============================================================================
# Integration test sharding
# =============================================================================
# Each shard runs as an isolated Docker Compose project (own Anvil, Postgres,
# and test-managed node); tests within a shard stay sequential. The anchors
# (^...$$) are load-bearing: go test -run matches unanchored, and several test
# names are prefixes of others (Foreclose / ForecloseReplay / ForeclosePrt).
# Every top-level test must match exactly one ordinary shard; this is enforced by
# `make integration-test-shard-check`.
#
# Shards are grouped by semantic family, not balanced by runtime: `withdrawal`
# covers withdrawals and deposit refunds; `restart` and `replay` are the heaviest. Each shard
# gets its own CI runner and the full per-job `go test -timeout 55m`
# (run-integration-tests.sh) budget; `restart` (multi-suite, ~25-min setup
# contexts) is the first to watch if a shard ever approaches that ceiling.
# `prt-active-disputes` holds only TestPrtActiveDisputes. If this test and the
# `prt` tests run in one cell, their Anvil and run files use most of the free
# disk of a CI runner.
# Discovery (integration-test-shard-check) parses Go-selected test files with
# a plain Go toolchain; native fixture dependencies are not built on the
# CI setup runner.
INTEGRATION_SHARDS := basic quorum prt prt-dynamic-table prt-active-disputes prt-store-first-join prt-store-write prt-store-defend prt-store-reuse prt-store-active-small prt-collection prt-collection-faults prt-collection-restart replay restart withdrawal awskms sentry sentry-inventory
# Manual shards stay outside the default CI matrix and run via their dedicated targets.
INTEGRATION_MANUAL_SHARDS := prt-store-active

INTEGRATION_SHARD_basic      := ^Test(EchoAuthority|RejectException|TerminalMachineStates|MultiApp|EchoAuthorityStaging|IntegrationCLI|IntegrationLogScanner|TransactionFeeReplacement|NodeTelemetryAddresses|MultiNodePreflightConfiguredAddress|ApplicationNameAddressPrefix|PollUntilReportsItsDeadline)$$
INTEGRATION_SHARD_quorum     := ^Test(EchoQuorum|SameBlockInputs|StaleInputScanAfterReregistration|EvmReaderReportsOldLatestBlock|EvmReaderReportsOldSafeBlock|InputScanStartsAtApplicationDeployment|InputsBeforeReportedDeployment)$$
INTEGRATION_SHARD_prt        := ^Test(EchoPrt|RejectExceptionPrt|ForeclosePrt|PrtDisputeReplayIgnoresReducedAdvanceLimits|PrtDisputeWaitsForHeldBundleReply|PrtPassiveDisputeObserver|PrtExactSubmission|PrtRecoveryFixtureConfig|ReaderConfigClearsSignerAndCanRestoreExactSubmittingRecord|RecoveryFixturePreservesFinalizedProfileAndParentLimits|SparseDisputeCommitment(MatchesDenseTrees|CanonicalGeometry|RejectsOutOfRangeRequests)|PassiveObserver(CleanupPreservesRestoreOrder|Config(PreservesOriginalAndUnrelatedFields|RejectsMissingFieldsAndInvalidJSON))|PrtCommitmentMatchesMachineCLI)$$
INTEGRATION_SHARD_prt-dynamic-table := ^TestPrtDynamicTable[A-Za-z0-9_]+$$
INTEGRATION_SHARD_prt-active-disputes := ^TestPrtActiveDisputes$$
INTEGRATION_SHARD_prt-store-first-join := ^Test(PrtChildCollectionFirstJoin(FillsMissingChunksAfterRestart|ReportsWrongChunkAfterRestart)|PrtDisputeStoreWrongJoinSiblingsBeforeJoin)$$
INTEGRATION_SHARD_prt-store-write := ^Test(PrtDisputeStoreIgnoresWrongJoinSiblingsAfterJoin|PrtChildCollectionSweepsTerminalEpoch|PrtSweepFailureDoesNotStopDefense)$$
INTEGRATION_SHARD_prt-store-defend := ^Test(PrtChildCollection(RereadsLiveTree|RecoversFromCorruptChunk)|PrtLeafWitness(RetriesAfterFundingWithoutReplay|DiscardedOnMatchEvent)|PrtDisputeStoreWithholdsUnreproducedArtifact)$$
INTEGRATION_SHARD_prt-store-reuse := ^TestPrtDisputeStore(OperatorRemovesWrongEntry|ReadsColdPredecessors)$$
INTEGRATION_SHARD_prt-store-active-small := ^TestPrtDisputeStoreCountsColdReplaySmallTable$$
INTEGRATION_SHARD_prt-store-active := ^TestPrtDisputeStoreCountsColdReplay$$
INTEGRATION_SHARD_prt-collection := ^TestPrtChildCollectionRestartsFromStoredTree$$
INTEGRATION_SHARD_prt-collection-faults := ^TestPrtChildCollection(WithholdsOnlyTreeMovesOnMismatch|RetriesUnreproducibleFinalState)$$
INTEGRATION_SHARD_prt-collection-restart := ^TestPrtChildCollection(ResumesPartialReplay|RestartsAfterFailedSplice)$$
INTEGRATION_SHARD_replay     := ^Test(Foreclose|ForecloseReplay|DivergentClaim|IndependentClaimWatch|IndependentClaimObserverCorrectClaims|MachineToolReplayRejectedInput)$$
INTEGRATION_SHARD_restart    := ^Test(Restart|SnapshotCadence|NodeSubprocess|ManagedNodeDeadlineStopsChildrenBeforeProcessExit|PrtJoinsRootAfterFailedClear|PrtLongInputWindowWarning|PrtDefenseAfterConsensusAddressMismatch)$$
INTEGRATION_SHARD_withdrawal := ^Test(WithdrawalLifecycle|RefundLifecycle|AccountsDriveStartIndex_MemoryRanges_ReturnsStartIndex)$$
INTEGRATION_SHARD_awskms     := ^TestLocalStackAWSIntegration$$
INTEGRATION_SHARD_sentry     := ^TestSentry$$
INTEGRATION_SHARD_sentry-inventory := ^TestSentryInventoryExceedsOnePage$$

# These explicit profiles exercise finality-sensitive paths with a longer lag.
# The shard check validates their named tests separately from ordinary coverage.
INTEGRATION_FINALIZED_PROFILES := delivery-finalized sentry-finalized
INTEGRATION_PROFILE_TESTS_delivery-finalized := EchoAuthorityStaging EchoPrt DivergentClaim InputScanStartsAtApplicationDeployment
INTEGRATION_PROFILE_TESTS_sentry-finalized := Sentry
INTEGRATION_SHARD_delivery-finalized = ^Test($(subst $(space),|,$(INTEGRATION_PROFILE_TESTS_delivery-finalized)))$$
INTEGRATION_SHARD_sentry-finalized = $(INTEGRATION_SHARD_sentry)

# -----------------------------------------------------------------------------
# Node topology axis — orthogonal to shards.
# -----------------------------------------------------------------------------
# A shard selects WHICH tests run; a topology selects HOW the node is deployed.
# CI runs the (shard, topology) cells in parallel. Both topologies are
# test-managed (TestMain starts and can restart them), so both run every shard.
#   standalone   — the all-in-one cartesi-rollups-node process.
#   multiprocess — one OS process per service (evm-reader, advancer, validator,
#                  claimer, prt, jsonrpc-api) sharing Postgres, started as
#                  subprocesses by TestMain (on the host, or inside the test
#                  container under compose). See test/integration/multinode_helpers_test.go.
#
# Applicability is per-topology data (INTEGRATION_SHARDS_<topology>). multiprocess
# runs the SAME shards as standalone — the node-lifecycle tests stop/start the
# whole service set via the topology-aware harness. Killing a single service
# (partial failure) is separate future fault-injection work.
INTEGRATION_TOPOLOGIES := standalone multiprocess
NODE_TOPOLOGY ?= standalone

INTEGRATION_SHARDS_standalone   := $(INTEGRATION_SHARDS)
INTEGRATION_SHARDS_multiprocess := $(filter-out awskms,$(INTEGRATION_SHARDS))

# The CI matrix is the set of (shard, topology) cells, encoded "shard:topology".
INTEGRATION_CELLS := $(foreach t,$(INTEGRATION_TOPOLOGIES),$(foreach s,$(INTEGRATION_SHARDS_$(t)),$(s):$(t)))
INTEGRATION_FINALIZED_CELLS := $(foreach p,$(INTEGRATION_FINALIZED_PROFILES),$(foreach t,$(INTEGRATION_TOPOLOGIES),$(p):$(t)))

COMPOSE_PROJECT ?= rollups-node-integration
INTEGRATION_LOGS ?= integration-logs.txt
INTEGRATION_TEST_JOBS ?= 3
CLEAN_STALE_LOCAL_NODE ?= false

# String helpers for building run patterns / matrices.
comma := ,
empty :=
space := $(empty) $(empty)

# --- Selection driven by NODE_TOPOLOGY and SHARD ----------------------------
# Selected topologies: NODE_TOPOLOGY (default standalone), a space-separated
# list, or the sugar value `all`.
TOPOLOGIES_SELECTED = $(if $(filter all,$(NODE_TOPOLOGY)),$(INTEGRATION_TOPOLOGIES),$(NODE_TOPOLOGY))
# Profiles overlap ordinary shards and require explicit selection.
# Manual shards run only through their own target.
shards_for = $(filter $(if $(strip $(SHARD)),$(SHARD),$(INTEGRATION_SHARDS_$(1))),$(INTEGRATION_SHARDS_$(1)) $(INTEGRATION_FINALIZED_PROFILES))
# run_pattern(topology): the selected shards' -run regexes as one alternation.
run_pattern = $(subst $(space),|,$(strip $(foreach s,$(call shards_for,$(1)),$(INTEGRATION_SHARD_$(s)))))
# compose_profiles(topology): activate optional infrastructure required by the
# selected shards for this topology.
compose_profiles = $(if $(filter awskms,$(call shards_for,$(1))),awskms,)
# Selected (shard:topology) cells, for PARALLEL fan-out.
SELECTED_CELLS = $(foreach t,$(TOPOLOGIES_SELECTED),$(foreach s,$(call shards_for,$(t)),$(s):$(t)))
# Label for project/log names: the SHARD filter joined by '-', or "all".
SUITE_LABEL = $(if $(strip $(SHARD)),$(subst $(space),-,$(strip $(SHARD))),all)

# Validate NODE_TOPOLOGY / SHARD at parse time for integration entry points so a
# bad invocation fails before any prerequisite work (downloading images, etc).
ifneq ($(filter integration-test-with-compose integration-test-local,$(MAKECMDGOALS)),)
$(if $(strip $(TOPOLOGIES_SELECTED)),,$(error NODE_TOPOLOGY must select at least one topology. Known topologies: $(INTEGRATION_TOPOLOGIES)))
$(foreach t,$(TOPOLOGIES_SELECTED),$(if $(filter $(t),$(INTEGRATION_TOPOLOGIES)),,$(error unknown topology '$(t)'. Known topologies: $(INTEGRATION_TOPOLOGIES))))
$(foreach s,$(SHARD),$(if $(filter $(s),$(INTEGRATION_MANUAL_SHARDS)),$(error shard '$(s)' runs longer than the 55-minute integration limit; use 'make $(s)-test')))
$(foreach s,$(SHARD),$(if $(filter $(s),$(INTEGRATION_SHARDS) $(INTEGRATION_FINALIZED_PROFILES)),,$(error unknown shard '$(s)'. Known shards: $(INTEGRATION_SHARDS) $(INTEGRATION_FINALIZED_PROFILES))))
endif

# PARALLEL is compose-only: the cells of integration-test-local share the
# database and the devnet of `make start`. Another host run at the same time
# needs its own database, devnet and CARTESI_TEST_NODE_BASE_PORT. Fail at parse
# time, before the (slow) build prerequisites of integration-test-local.
ifneq ($(filter integration-test-local,$(MAKECMDGOALS)),)
ifeq ($(PARALLEL),true)
$(error PARALLEL is not supported for integration-test-local (its cells share the database and the devnet of 'make start'). Use 'integration-test-with-compose PARALLEL=true')
endif
endif

# =============================================================================
# Two entry points. Both honor:
#   NODE_TOPOLOGY  one topology (default standalone), a list, or `all`
#   SHARD          restrict to a subset of shards (default: all applicable)
#   PARALLEL       =true runs cells concurrently (compose only)
#   DEFAULT_BLOCK  latest (default), safe or finalized; local uses the running
#                  chain, while Compose uses a 64-block lag with finalized.
# A requested-but-inapplicable (shard, topology) is skipped with a message.
# =============================================================================

integration-test-with-compose: $(CARTESI_TEST_MACHINE_IMAGES) ## Run integration tests via docker compose (NODE_TOPOLOGY=, SHARD=, DEFAULT_BLOCK=, PARALLEL=true)
ifeq ($(PARALLEL),true)
ifeq ($(strip $(SELECTED_CELLS)),)
	@echo "skip: no applicable integration cells selected"
else
	@$(MAKE) -k -j $(INTEGRATION_TEST_JOBS) $(addprefix _compose-cell-,$(SELECTED_CELLS))
endif
else
	@set -e; for t in $(TOPOLOGIES_SELECTED); do $(MAKE) _compose-topology-$$t; done
endif

# One topology: the union of selected shards in one compose project, sequential.
_compose-topology-%:
	@pattern='$(call run_pattern,$*)'; \
		if [ -z "$$pattern" ]; then echo "skip: no applicable shards for topology '$*' (SHARD filter excludes all)"; exit 0; fi; \
		COMPOSE_PROJECT='$(if $(filter rollups-node-integration,$(COMPOSE_PROJECT)),rollups-node-integration-$(SUITE_LABEL)-$*,$(COMPOSE_PROJECT))' \
		INTEGRATION_LOGS='integration-logs-$(SUITE_LABEL)-$*.txt' \
		TEST_PATTERN="$$pattern" SHARD_NAME='$(SUITE_LABEL)' NODE_TOPOLOGY='$*' \
		COMPOSE_PROFILES='$(call compose_profiles,$*)' \
		GOTESTSUM_FORMAT='$(COMPOSE_TOPOLOGY_GOTESTSUM_FORMAT)' \
		scripts/compose-integration-run.sh

# One (shard:topology) cell in its own project — PARALLEL fan-out target.
_compose-cell-%:
	@COMPOSE_PROJECT='$(COMPOSE_PROJECT)-$(firstword $(subst :, ,$*))-$(lastword $(subst :, ,$*))' \
		INTEGRATION_LOGS='integration-logs-$(firstword $(subst :, ,$*))-$(lastword $(subst :, ,$*)).txt' \
		TEST_PATTERN='$(INTEGRATION_SHARD_$(firstword $(subst :, ,$*)))' \
		SHARD_NAME='$(firstword $(subst :, ,$*))' \
		NODE_TOPOLOGY='$(lastword $(subst :, ,$*))' \
		COMPOSE_PROFILES='$(if $(filter awskms,$(firstword $(subst :, ,$*))),awskms,)' \
		GOTESTSUM_FORMAT='$(GOTESTSUM_FORMAT)' \
		scripts/compose-integration-run.sh

integration-test-shard-check: ## Verify every integration test belongs to exactly one shard
	@scripts/check-integration-shards.sh \
		$(foreach s,$(INTEGRATION_SHARDS),'$(s)=$(INTEGRATION_SHARD_$(s))') \
		$(foreach s,$(INTEGRATION_MANUAL_SHARDS),'--manual=$(s)=$(INTEGRATION_SHARD_$(s))') \
		$(foreach p,$(INTEGRATION_FINALIZED_PROFILES),'--profile=$(p)=$(INTEGRATION_SHARD_$(p))') \
		$(foreach p,$(INTEGRATION_FINALIZED_PROFILES),$(foreach t,$(INTEGRATION_PROFILE_TESTS_$(p)),'--profile-test=$(p)=Test$(t)'))

list-integration-shards: ## Print integration shard names as a JSON array
	@echo '[$(subst $(space),$(comma),$(patsubst %,"%",$(INTEGRATION_SHARDS)))]'

list-integration-cells: ## Print ordinary and finalized shard×topology cells for the CI matrix
	@printf '['; sep=''; \
		for cell in $(INTEGRATION_CELLS); do \
			printf '%s{"shard":"%s","topology":"%s","default_block":"latest"}' "$$sep" "$${cell%%:*}" "$${cell##*:}"; \
			sep=','; \
		done; \
		for cell in $(INTEGRATION_FINALIZED_CELLS); do \
			printf '%s{"shard":"%s","topology":"%s","default_block":"finalized"}' "$$sep" "$${cell%%:*}" "$${cell##*:}"; \
			sep=','; \
		done; \
		printf ']\n'

test-with-compose: ## Run all tests using docker compose with auto-shutdown
	@$(MAKE) unit-test-with-compose
	@$(MAKE) integration-test-with-compose

integration-test-local: build cartesi-rollups-machine-tool echo-dapp report-echo-dapp reject-loop-dapp exception-loop-dapp halt-loop-dapp mcycle-overflow-dapp unexpected-yield-dapp advance-loop-dapp invalid-outputs-root-dapps oversized-automatic-yields-dapps erc20-withdrawal-dapp erc20-withdrawal-nvram-dapp rejected-template-dapps ## Run integration tests on the host (NODE_TOPOLOGY=, SHARD=, DEFAULT_BLOCK=; requires: make start && eval $$(make env); CLEAN_STALE_LOCAL_NODE=true to stop test-port listeners)
	@set -e; first=1; for t in $(TOPOLOGIES_SELECTED); do \
		if [ "$$first" = 1 ]; then first=0; else echo "=== resetting dev DB + devnet between topologies ==="; $(MAKE) restart; fi; \
		$(MAKE) _local-topology-$$t; \
	done

# One topology on the host: in-process node (standalone) or service subprocesses
# (multiprocess, via TestMain reading NODE_TOPOLOGY).
_local-topology-%:
	@pattern='$(call run_pattern,$*)'; \
		if [ -z "$$pattern" ]; then echo "skip: no applicable shards for topology '$*' (SHARD filter excludes all)"; exit 0; fi; \
		if [ -n "$(filter awskms,$(SHARD))" ]; then \
			if [ -z "$$LOCALSTACK_KMS_ENDPOINT" ]; then \
				echo "ERROR: LOCALSTACK_KMS_ENDPOINT is required when SHARD includes awskms." >&2; \
				echo "Run 'make start-awslocalstack', then eval \"\$$(make env-awslocalstack)\"." >&2; \
				exit 1; \
			fi; \
			export LOCALSTACK_KMS_REQUIRED=true; \
		fi; \
		cartesi-rollups-cli db init; \
		test_ports="$$(go run ./test/tooling/nodeports/listports)" || exit 1; \
		busy_pids="$$(for p in $$test_ports; do lsof -tiTCP:$$p -sTCP:LISTEN 2>/dev/null || true; done | sort -u | tr '\n' ' ')"; \
		if [ -n "$$busy_pids" ]; then \
			if [ "$(CLEAN_STALE_LOCAL_NODE)" = "true" ]; then \
				echo "Stopping process(es) listening on integration test ports: $$busy_pids"; \
				kill $$busy_pids 2>/dev/null || true; \
				sleep 2; \
			else \
				echo "ERROR: integration test ports are already in use by PID(s): $$busy_pids" >&2; \
				echo "Stop those processes, or rerun with CLEAN_STALE_LOCAL_NODE=true to stop test-port listeners." >&2; \
				exit 1; \
			fi; \
		fi; \
		export CARTESI_TEST_DAPP_PATH=$(CURDIR)/applications/echo-dapp; \
		export CARTESI_TEST_REPORT_ECHO_DAPP_PATH=$(CURDIR)/applications/report-echo-dapp; \
		export CARTESI_TEST_REJECT_DAPP_PATH=$(CURDIR)/applications/reject-loop-dapp; \
		export CARTESI_TEST_EXCEPTION_DAPP_PATH=$(CURDIR)/applications/exception-loop-dapp; \
		export CARTESI_TEST_HALT_DAPP_PATH=$(CURDIR)/applications/halt-loop-dapp; \
		export CARTESI_TEST_MCYCLE_OVERFLOW_DAPP_PATH=$(CURDIR)/applications/mcycle-overflow-dapp; \
		export CARTESI_TEST_REJECTED_TEMPLATES_PATH=$(CURDIR)/applications/rejected-templates; \
		export CARTESI_TEST_UNEXPECTED_YIELD_DAPP_PATH=$(CURDIR)/applications/unexpected-yield-dapp; \
		export CARTESI_TEST_ADVANCE_LOOP_DAPP_PATH=$(CURDIR)/applications/advance-loop-dapp; \
		export CARTESI_TEST_INVALID_OUTPUTS_ROOT_DAPP_PATH=$(CURDIR)/applications/invalid-outputs-root-dapp; \
		export CARTESI_TEST_INVALID_OUTPUTS_ROOT_LENGTH_DAPP_PATH=$(CURDIR)/applications/invalid-outputs-root-length-dapp; \
		export CARTESI_TEST_INVALID_TEMPLATE_OUTPUTS_ROOT_DAPP_PATH=$(CURDIR)/applications/invalid-template-outputs-root-dapp; \
		export CARTESI_TEST_INVALID_OUTPUTS_ROOT_RECOVERY_DAPP_PATH=$(CURDIR)/applications/invalid-outputs-root-recovery-dapp; \
		export CARTESI_TEST_OVERSIZED_AUTOMATIC_YIELDS_MATCH_DAPP_PATH=$(CURDIR)/applications/oversized-automatic-yields-match-dapp; \
		export CARTESI_TEST_OVERSIZED_AUTOMATIC_YIELDS_MISMATCH_DAPP_PATH=$(CURDIR)/applications/oversized-automatic-yields-mismatch-dapp; \
		export CARTESI_TEST_ERC20_WITHDRAWAL_DAPP_PATH=$(CURDIR)/applications/erc20-withdrawal-dapp; \
		export CARTESI_TEST_ERC20_WITHDRAWAL_NVRAM_DAPP_PATH=$(CURDIR)/applications/erc20-withdrawal-nvram-dapp; \
		NODE_TOPOLOGY='$*' TEST_PATTERN="$$pattern" $(MAKE) integration-test

deploy-load-test-apps: applications/echo-dapp ## Deploy 3 echo-dapp instances for load testing
	@echo "Deploying load-test apps (3 echo-dapps with different salts)..."
	@bash scripts/dev-cli deploy application load-test-flood applications/echo-dapp/ \
		--salt=0000000000000000000000000000000000000000000000000000000000000A01
	@bash scripts/dev-cli deploy application load-test-trickle-1 applications/echo-dapp/ \
		--salt=0000000000000000000000000000000000000000000000000000000000000A02
	@bash scripts/dev-cli deploy application load-test-trickle-2 applications/echo-dapp/ \
		--salt=0000000000000000000000000000000000000000000000000000000000000A03
	@echo "Done. 3 apps deployed: load-test-flood, load-test-trickle-1, load-test-trickle-2"

load-test: deploy-load-test-apps ## Deploy 3 apps and run advancer starvation load test
	@echo "NOTE: Start the node (separate terminal) with: CARTESI_ADVANCER_INPUT_BATCH_SIZE=10 cartesi-rollups-node"
	@scripts/load-test.sh

ci-test: ## Run the CI test pipeline locally (unit + integration across all topologies)
#	@$(MAKE) lint-with-docker
	@$(MAKE) integration-test-shard-check
	@$(MAKE) unit-test-with-compose
	@$(MAKE) integration-test-with-compose NODE_TOPOLOGY=all

clean-test-compose-resources: ## Clean up compose resources after some unexpected test failure
	@echo "Cleaning up Docker Compose resources..."
	@docker compose -f test/compose/compose.test.yaml down -v || true

help: ## Show help for each of the Makefile recipes
	@grep "##" $(MAKEFILE_LIST) | grep -v grep | sed -e 's/:.*##\(.*\)/:\n\t\1\n/'

version: ## Show the current version
	@echo $(ROLLUPS_NODE_VERSION)

# Phony, because the notices depend on more than files make can see: go.sum,
# the imported packages, and licence URLs that go-licenses resolves online.
THIRD_PARTY_LICENSES.md: ## Update the THIRD_PARTY_LICENSES.md file
	dev/licenses-generate.sh > $@.tmp || { rm -f $@.tmp; exit 1; }
	mv $@.tmp $@

# =============================================================================
# Install
# =============================================================================
install: $(GO_ARTIFACTS) ## Install all Go artifacts
	@echo "Installing Go artifacts to $(BIN_INSTALL_PATH)"
	@mkdir -m 0755 -p $(BIN_INSTALL_PATH)
	@for artifact in $(GO_ARTIFACTS); do \
		install -m0755 $$artifact $(BIN_INSTALL_PATH)/; \
	done

copy-debian-package: ## Copy debian package from debian packager image
	@echo "Copying debian package from image $(DEB_PACKAGER_IMG) $(BUILD_PLATFORM)"
	@docker create --name debian-packager $(DOCKER_PLATFORM) $(DEB_PACKAGER_IMG)
	@docker cp debian-packager:/build/cartesi/go/rollups-node/$(DEB_FILENAME) .
	@docker rm debian-packager > /dev/null

build-debian-package: install
	mkdir -p $(DESTDIR)/DEBIAN $(DOC_INSTALL_PATH)
	install -m0644 LICENSE $(DOC_INSTALL_PATH)/copyright
	install -m0644 THIRD_PARTY_LICENSES.md $(DOC_INSTALL_PATH)/
	install -m0644 licenses/LGPL-3.0.txt $(DOC_INSTALL_PATH)/
	install -m0644 licenses/GPL-3.0.txt $(DOC_INSTALL_PATH)/
	{ \
		echo ""; \
		echo "The binaries in this package statically link third party components."; \
		echo "They are listed with their licences in THIRD_PARTY_LICENSES.md, in this"; \
		echo "directory. Some are covered by the GNU LGPL-3.0, whose text is in"; \
		echo "LGPL-3.0.txt, alongside the GPL-3.0.txt it builds on."; \
	} >> $(DOC_INSTALL_PATH)/copyright
	sed 's|ARG_VERSION|$(ROLLUPS_NODE_VERSION)|g;s|ARG_ARCH|$(DEB_ARCH)|g' control.template > $(DESTDIR)/DEBIAN/control
	dpkg-deb -Zxz --root-owner-group --build $(DESTDIR) $(DEB_FILENAME)

.PHONY: \
	build build-go $(GO_ARTIFACTS) cartesi-rollups-machine-tool \
	clean clean-go clean-contracts clean-docs clean-devnet-files clean-dapps clean-test-dependencies clean-test-logs clean-integration-compose clean-debian-packages \
	test unit-test unit-test-with-compose integration-test integration-test-with-compose integration-test-local test-with-compose ci-test coverage-report \
	final-bundle-test prt-store-active-test \
	integration-test-shard-check list-integration-shards list-integration-cells \
	generate generate-contracts generate-config generate-inspect check-generate generate-db THIRD_PARTY_LICENSES.md \
	docs generate-cli-docs generate-config-docs \
	lint lint-endpoints lint-endpoints-with-docker fmt fmt-check vet escape check-license \
	devnet image tester-image debian-packager run-with-compose shutdown-compose \
	start start-devnet start-postgres stop stop-devnet stop-postgres restart restart-devnet restart-postgres \
	install copy-debian-package build-debian-package \
	mcycle-overflow-dapp unexpected-yield-dapp advance-loop-dapp invalid-outputs-root-dapps oversized-automatic-yields-dapps \
	erc20-withdrawal-dapp erc20-withdrawal-nvram-dapp \
	deploy-erc20-withdrawal-dapp fund-wallet withdraw-wallet \
	env help version
