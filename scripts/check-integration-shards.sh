#!/bin/bash
# (c) Cartesi and individual authors (see AUTHORS)
# SPDX-License-Identifier: Apache-2.0 (see LICENSE)
#
# Shard coverage guard: verifies that every top-level integration test
# belongs to exactly one ordinary or manual shard and that every shard matches
# at least one test. Prevents false greens when a new integration test is added
# but not assigned to a shard.
#
# Usage: check-integration-shards.sh <shard>=<regex> ...
#   [--manual=<name>=<regex>]
#   [--profile=<name>=<regex>] [--profile-test=<name>=<TestName>] ...
# Manual shards are outside the default CI matrix but participate in exact-one
# coverage. Profiles overlap ordinary shards. Each listed profile test must
# exist and match.
#
# Test discovery parses Go-selected test files without compiling their imports
# or running TestMain. A plain Go toolchain suffices even for native fixtures.

set -euo pipefail

cd "$(dirname "$0")/.."

if [ "$#" -lt 1 ]; then
    echo "usage: $0 <shard>=<regex> [<shard>=<regex> ...]" >&2
    exit 1
fi

SHARD_NAMES=()
SHARD_REGEXES=()
MANUAL_NAMES=()
MANUAL_REGEXES=()
PROFILE_NAMES=()
PROFILE_REGEXES=()
PROFILE_TEST_NAMES=()
PROFILE_TESTS=()
for arg in "$@"; do
    kind=shard
    case "$arg" in
        --manual=*) kind=manual; arg="${arg#--manual=}" ;;
        --profile=*) kind=profile; arg="${arg#--profile=}" ;;
        --profile-test=*) kind=profile-test; arg="${arg#--profile-test=}" ;;
    esac
    name="${arg%%=*}"
    regex="${arg#*=}"
    if [ -z "$name" ] || [ -z "$regex" ] || [ "$name" = "$arg" ]; then
        echo "ERROR: malformed shard spec '$arg' (expected <name>=<regex>)" >&2
        exit 1
    fi
    case "$kind" in
        manual) MANUAL_NAMES+=("$name"); MANUAL_REGEXES+=("$regex") ;;
        profile) PROFILE_NAMES+=("$name"); PROFILE_REGEXES+=("$regex") ;;
        profile-test) PROFILE_TEST_NAMES+=("$name"); PROFILE_TESTS+=("$regex") ;;
        shard) SHARD_NAMES+=("$name"); SHARD_REGEXES+=("$regex") ;;
    esac
done

# Go selects files for the current platform and build tags; the syntax reader
# emits test names without linking the native runtime used by some fixtures.
if ! list_output=$(
    go list -json -tags=endtoendtests ./test/integration/... |
        go run ./dev/list-integration-tests
); then
    echo "ERROR: failed to list integration tests:" >&2
    echo "$list_output" >&2
    exit 1
fi

TESTS="$list_output"

if [ -z "$TESTS" ]; then
    echo "ERROR: no top-level integration tests discovered" >&2
    exit 1
fi

fail=0

# run-integration-tests.sh uses this literal suite to select delivery fixtures.
# A rename must update that selector too; otherwise release checks silently stop.
if ! printf '%s\n' "$TESTS" | grep -Fxq TestEchoAuthority; then
    echo "ERROR: delivery fixture selector TestEchoAuthority no longer exists" >&2
    fail=1
fi

while IFS= read -r t; do
    [ -n "$t" ] || continue
    count=0
    matched=""
    for i in "${!SHARD_NAMES[@]}"; do
        if printf '%s\n' "$t" | grep -Eq -- "${SHARD_REGEXES[$i]}"; then
            count=$((count + 1))
            matched="$matched ${SHARD_NAMES[$i]}"
        fi
    done
    for i in "${!MANUAL_NAMES[@]}"; do
        if printf '%s\n' "$t" | grep -Eq -- "${MANUAL_REGEXES[$i]}"; then
            count=$((count + 1))
            matched="$matched manual:${MANUAL_NAMES[$i]}"
        fi
    done
    if [ "$count" -eq 0 ]; then
        echo "ERROR: test $t matches no shard" >&2
        fail=1
    elif [ "$count" -gt 1 ]; then
        echo "ERROR: test $t matches multiple shards:$matched" >&2
        fail=1
    fi
done <<<"$TESTS"

for i in "${!SHARD_NAMES[@]}"; do
    if ! printf '%s\n' "$TESTS" | grep -Eq -- "${SHARD_REGEXES[$i]}"; then
        echo "ERROR: shard ${SHARD_NAMES[$i]} (${SHARD_REGEXES[$i]}) matches no tests" >&2
        fail=1
    fi
done

for i in "${!MANUAL_NAMES[@]}"; do
    if ! printf '%s\n' "$TESTS" | grep -Eq -- "${MANUAL_REGEXES[$i]}"; then
        echo "ERROR: manual shard ${MANUAL_NAMES[$i]} (${MANUAL_REGEXES[$i]}) matches no tests" >&2
        fail=1
    fi
done

# Profile overlap is intentional; only ordinary shards participate above.
for i in "${!PROFILE_NAMES[@]}"; do
    if ! printf '%s\n' "$TESTS" | grep -Eq -- "${PROFILE_REGEXES[$i]}"; then
        echo "ERROR: profile ${PROFILE_NAMES[$i]} matches no tests" >&2
        fail=1
    fi
done
for i in "${!PROFILE_TEST_NAMES[@]}"; do
    found=0
    for j in "${!PROFILE_NAMES[@]}"; do
        if [ "${PROFILE_TEST_NAMES[$i]}" != "${PROFILE_NAMES[$j]}" ]; then
            continue
        fi
        found=1
        if ! printf '%s\n' "$TESTS" | grep -Fxq -- "${PROFILE_TESTS[$i]}" ||
           ! printf '%s\n' "${PROFILE_TESTS[$i]}" | grep -Eq -- "${PROFILE_REGEXES[$j]}"; then
            echo "ERROR: profile ${PROFILE_NAMES[$j]} requires existing matching test ${PROFILE_TESTS[$i]}" >&2
            fail=1
        fi
    done
    if [ "$found" -eq 0 ]; then
        echo "ERROR: test ${PROFILE_TESTS[$i]} names unknown profile ${PROFILE_TEST_NAMES[$i]}" >&2
        fail=1
    fi
done

if [ "$fail" -ne 0 ]; then
    echo "FAIL: shard coverage check failed" >&2
    exit 1
fi

echo "OK: $(printf '%s\n' "$TESTS" | wc -l | tr -d ' ') tests covered by ${#SHARD_NAMES[@]} shards and ${#MANUAL_NAMES[@]} manual shards; ${#PROFILE_NAMES[@]} profiles checked"
