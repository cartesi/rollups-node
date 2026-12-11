# (c) Cartesi and individual authors (see AUTHORS)
# SPDX-License-Identifier: Apache-2.0 (see LICENSE)

# syntax=docker.io/docker/dockerfile:1

ARG EMULATOR_VERSION=0.23.0

# Build directories.
ARG GO_BUILD_PATH=/build/cartesi/go

FROM debian:trixie-20250811 AS common-env

USER root

# Re-declare ARGs so they can be used in the RUN block
ARG EMULATOR_VERSION
ARG GO_BUILD_PATH

# Install ca-certificates and curl (setup).
RUN <<EOF
    set -e
    apt-get update
    # binutils-gold provides the gold linker, required for the linux/arm64
    # build: without it the CGo link step fails on Apple-silicon (arm64) hosts.
    apt-get install -y --no-install-recommends \
        ca-certificates curl wget build-essential binutils binutils-gold pkg-config libssl-dev
    groupadd --system --gid 102 cartesi
    useradd --system --uid 102 --gid cartesi --shell /usr/sbin/nologin --no-create-home cartesi
    ARCH=$(dpkg --print-architecture)
    wget -O /tmp/cartesi-machine-emulator.deb "https://github.com/cartesi/machine-emulator/releases/download/v${EMULATOR_VERSION}/machine-emulator_${ARCH}.deb"
    case "$ARCH" in
        amd64) echo "6d63f3094228694e2cf01d60e0a96e2f9d1fb8b4f152548f89a8a5646d4b75ca  /tmp/cartesi-machine-emulator.deb" | sha256sum --check ;;
        arm64) echo "134fe1b96896e27ed93b74251e6bb0942e19e2b54b9681da13ad696fc5f004b6  /tmp/cartesi-machine-emulator.deb" | sha256sum --check ;;
        *) echo "unsupported architecture: $ARCH"; exit 1 ;;
    esac
    apt-get install -y --no-install-recommends /tmp/cartesi-machine-emulator.deb
    mkdir -p /opt/go ${GO_BUILD_PATH}/rollups-node
    chown -R cartesi:cartesi /opt/go ${GO_BUILD_PATH}
EOF

USER cartesi

# =============================================================================
# STAGE: go-installer
#
# This stage installs Go in the /opt directory.
# =============================================================================

FROM common-env AS go-installer
# Download and verify Go based on the target architecture
RUN <<EOF
    set -e
    ARCH=$(dpkg --print-architecture)
    wget -O /tmp/go.tar.gz "https://go.dev/dl/go1.27.3.linux-${ARCH}.tar.gz"
    case "$ARCH" in
        amd64) echo "65efbc80fdc1fa2cd2631cad5b481777a68e8725f34e89f50fc6ac714e379b40  /tmp/go.tar.gz" | sha256sum --check ;;
        arm64) echo "a06e99309dbcbdca1a8ccd2282c3ee146e55930886e26b4f1193269587165f49  /tmp/go.tar.gz" | sha256sum --check ;;
        *) echo "unsupported architecture: $ARCH"; exit 1 ;;
    esac
    tar -C /opt -xzf /tmp/go.tar.gz
    rm /tmp/go.tar.gz
EOF

# Set up Go environment variables
ENV PATH="/opt/go/bin:$PATH"

# =============================================================================
# STAGE: go-prepare
#
# This stage prepares the Go build environment. It downloads the external
# =============================================================================

FROM go-installer AS go-prepare

ARG GO_BUILD_PATH
WORKDIR ${GO_BUILD_PATH}

ENV GOCACHE=${GO_BUILD_PATH}/.cache
ENV GOENV=${GO_BUILD_PATH}/.config/go/env
ENV GOPATH=${GO_BUILD_PATH}/.go

# Download external dependencies.
COPY --chown=cartesi:cartesi go.mod ${GO_BUILD_PATH}/rollups-node/
COPY --chown=cartesi:cartesi go.sum ${GO_BUILD_PATH}/rollups-node/
RUN cd ${GO_BUILD_PATH}/rollups-node && go mod download

# =============================================================================
# STAGE: go-builder
#
# This stage builds the node Go binaries. First it downloads the external
# dependencies and then it builds the binaries.
# =============================================================================

FROM go-prepare AS go-builder

ARG GO_BUILD_PATH

# Build application.
COPY --chown=cartesi:cartesi . ${GO_BUILD_PATH}/rollups-node/

WORKDIR ${GO_BUILD_PATH}/rollups-node

RUN make build-go

# =============================================================================
# STAGE: tester
#
# This stage extends go-builder with tools and directories needed for testing
# and linting. It is NOT part of the production image build chain.
# =============================================================================

FROM go-builder AS tester

# Install golangci-lint for linting inside Docker.
ARG GOLANGCI_LINT_VERSION=2.15.0
RUN GOTOOLCHAIN=local go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v${GOLANGCI_LINT_VERSION}

# Install gotestsum for test output formatting and summaries.
ARG GOTESTSUM_VERSION=1.13.0
RUN go install gotest.tools/gotestsum@v${GOTESTSUM_VERSION}
ENV PATH="${GOPATH}/bin:${PATH}"
ENV GOLANGCI_LINT_CACHE=${GOCACHE}/golangci-lint

# Install helper-test dependencies and create directories owned by cartesi.
# When a named volume is first mounted here, Docker copies this ownership.
USER root
RUN apt-get update && apt-get install -y --no-install-recommends jq postgresql-client
RUN mkdir -p /dapps && chown cartesi:cartesi /dapps
RUN mkdir -p /var/lib/cartesi-rollups-node/logs && chown cartesi:cartesi /var/lib/cartesi-rollups-node/logs
USER cartesi

# =============================================================================
# STAGE: debian-packager
#
# This stage packages the node binaries into a Debian package.
# =============================================================================

FROM go-builder AS debian-packager

RUN make build-debian-package DESTDIR=$PWD/_install

# =============================================================================
# STAGE: rollups-node
#
# This stage prepares the final Docker image that will be used in the production
# environment. It installs in /usr/bin all the binaries necessary to run the
# node.
#
# (This stage copies the binaries from previous stages.)
# =============================================================================

FROM debian:trixie-20250811 AS rollups-node

ARG NODE_RUNTIME_DIR=/var/lib/cartesi-rollups-node
ARG GO_BUILD_PATH

USER root

COPY --from=common-env \
    /tmp/cartesi-machine-emulator.deb \
    cartesi-machine-emulator.deb
COPY --from=debian-packager \
    ${GO_BUILD_PATH}/rollups-node/cartesi-rollups-node-v*.deb \
    cartesi-rollups-node.deb

# Download system dependencies required at runtime.
ARG DEBIAN_FRONTEND=noninteractive
RUN <<EOF
    set -e
    groupadd --system --gid 102 cartesi
    useradd --system --uid 102 --gid cartesi --shell /usr/sbin/nologin --no-create-home cartesi
    passwd --lock cartesi
    apt-get update
    apt-get install -y --no-install-recommends \
        ca-certificates \
        curl \
        procps \
        ./cartesi-machine-emulator.deb \
        ./cartesi-rollups-node.deb
    rm -rf /var/lib/apt/lists/* cartesi-*.deb
    mkdir -p ${NODE_RUNTIME_DIR}/snapshots ${NODE_RUNTIME_DIR}/data ${NODE_RUNTIME_DIR}/logs
    chown -R cartesi:cartesi ${NODE_RUNTIME_DIR}
EOF

# Set user to low-privilege.
USER cartesi

WORKDIR ${NODE_RUNTIME_DIR}

HEALTHCHECK --interval=1s --timeout=1s --retries=5 \
    CMD curl -G -f -H 'Content-Type: application/json' http://127.0.0.1:10000/readyz

# Set the Go supervisor as the command.
CMD [ "cartesi-rollups-node" ]
