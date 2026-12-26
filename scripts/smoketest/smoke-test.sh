#!/usr/bin/env bash
# smoke-test.sh - Main orchestrator for ox CLI smoke tests
# Runs core ox commands against a SageOx cloud endpoint to verify functionality.
#
# The run gets a temporary HOME, so it never reads or changes your own ox login,
# settings or daemon, even if it is killed part-way.
#
# Required environment variables:
#   SAGEOX_CI_PASSWORD - Password for test-ox-cli@sageox.ai account
#
# Optional environment variables:
#   SAGEOX_ENDPOINT - API endpoint (default: https://test.sageox.ai)
#   OX_BINARY - Path to ox binary (default: ./bin/ox, else ox in PATH)
#   SAGEOX_CI_TEAM_ID - Team for the test repos (default: the account's first team);
#     setting it also runs the video import test, which is skipped otherwise

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "$SCRIPT_DIR/../.." && pwd)"

# colors for output
RED='\033[0;31m'
GREEN='\033[0;32m'
YELLOW='\033[0;33m'
BLUE='\033[0;34m'
NC='\033[0m' # no color

# test account (public, password is secret)
export SAGEOX_CI_EMAIL="test-ox-cli@sageox.ai"

# defaults
SAGEOX_ENDPOINT="${SAGEOX_ENDPOINT:-https://test.sageox.ai}"
export SAGEOX_ENDPOINT="${SAGEOX_ENDPOINT%/}"

# find ox binary
if [[ -n "${OX_BINARY:-}" ]]; then
    OX="$OX_BINARY"
elif [[ -x "$REPO_ROOT/bin/ox" ]]; then
    OX="$REPO_ROOT/bin/ox"
elif command -v ox &>/dev/null; then
    OX="ox"
else
    echo -e "${RED}error: ox binary not found. Run 'make build' first.${NC}" >&2
    exit 1
fi

# track results
TESTS_RUN=0
TESTS_PASSED=0
TESTS_FAILED=0
TESTS_SKIPPED=0
FAILED_TESTS=()

# A test script exits with this when it checked nothing. Not the usual 77: curl
# uses that for a bad CA file, and set -e would turn its failure into a skip.
SKIP_EXIT=120

log_info() {
    echo -e "${BLUE}[INFO]${NC} $*"
}

log_pass() {
    echo -e "${GREEN}[PASS]${NC} $*"
    ((TESTS_PASSED++)) || true
}

log_fail() {
    echo -e "${RED}[FAIL]${NC} $*"
    ((TESTS_FAILED++)) || true
    FAILED_TESTS+=("$1")
}

log_skip() {
    echo -e "${YELLOW}[SKIP]${NC} $*"
    ((TESTS_SKIPPED++)) || true
}

log_warn() {
    echo -e "${YELLOW}[WARN]${NC} $*"
}

run_test() {
    local name="$1"
    local script="$2"
    local status=0

    log_info "Running: $name"

    isolated bash "$SCRIPT_DIR/$script" || status=$?
    if [[ $status -eq $SKIP_EXIT ]]; then
        log_skip "$name"
        return 0
    fi

    ((TESTS_RUN++)) || true
    if [[ $status -eq 0 ]]; then
        log_pass "$name"
        return 0
    else
        log_fail "$name"
        return 1
    fi
}

# isolated CMD...: run CMD with the temporary HOME and only the variables listed
# here. A list of what to keep, not what to drop: any SAGEOX_TOKEN, agent id or
# XDG path from your shell would point ox back at your own account and files.
isolated() {
    local keep=() name
    for name in PATH TERM LANG LC_ALL SSL_CERT_FILE SSL_CERT_DIR \
        HTTPS_PROXY HTTP_PROXY NO_PROXY ALL_PROXY https_proxy http_proxy no_proxy all_proxy \
        SAGEOX_ENDPOINT SAGEOX_CI_EMAIL SAGEOX_CI_TEAM_ID SMOKE_TEST_TEAM SMOKE_TEST_WORKDIR OX; do
        [[ -n "${!name:-}" ]] && keep+=("$name=${!name}")
    done
    # OX_GIT_CREDENTIALS_FILE also keeps ox out of the OS keychain, which a
    # temporary HOME does not separate. GIT_CONFIG_NOSYSTEM drops the keychain
    # credential helper that Apple's git sets for every user. OX_TRUST_ENDPOINT
    # answers the first-login question for a SAGEOX_ENDPOINT you chose yourself.
    env -i "${keep[@]}" \
        HOME="$SMOKE_HOME" \
        TMPDIR="$SMOKE_TEST_WORKDIR/tmp" \
        XDG_CONFIG_HOME="$SMOKE_HOME/.config" \
        XDG_DATA_HOME="$SMOKE_HOME/.local/share" \
        XDG_CACHE_HOME="$SMOKE_HOME/.cache" \
        XDG_STATE_HOME="$SMOKE_HOME/.local/state" \
        OX_GIT_CREDENTIALS_FILE="$SMOKE_HOME/.config/sageox/git-credentials.json" \
        GIT_CONFIG_NOSYSTEM=1 \
        GIT_TERMINAL_PROMPT=0 \
        SKIP_BROWSER=1 \
        OX_TRUST_ENDPOINT=1 \
        "$@"
}

cleanup() {
    [[ -n "${SMOKE_TEST_WORKDIR:-}" && -d "$SMOKE_TEST_WORKDIR" ]] || return 0
    log_info "Cleaning up test artifacts..."

    # ox init leaves a daemon running for each repo
    local repo
    for repo in "$SMOKE_TEST_WORKDIR"/*/.sageox; do
        [[ -d "$repo" ]] || continue
        (cd "$repo/.." && isolated "$OX" daemon stop) >/dev/null 2>&1 || true
    done
    rm -rf "$SMOKE_TEST_WORKDIR"
}

trap cleanup EXIT

main() {
    echo ""
    echo "========================================"
    echo "  ox CLI Smoke Tests"
    echo "========================================"
    echo ""
    log_info "Endpoint: $SAGEOX_ENDPOINT"
    log_info "Binary: $OX"
    log_info "Test account: $SAGEOX_CI_EMAIL"
    echo ""

    # validate required env vars
    if [[ -z "${SAGEOX_CI_PASSWORD:-}" ]]; then
        log_fail "SAGEOX_CI_PASSWORD environment variable is required"
        exit 1
    fi

    # directly under /tmp: macOS limits a daemon socket path to 104 characters,
    # and its default temp directory uses up half of that
    SMOKE_TEST_WORKDIR=$(cd "$(mktemp -d /tmp/ox-smoke.XXXXXX)" && pwd -P)
    SMOKE_HOME="$SMOKE_TEST_WORKDIR/home"
    mkdir -p "$SMOKE_HOME/.config" "$SMOKE_TEST_WORKDIR/tmp"
    # the tests change directory, so a relative OX_BINARY has to be resolved now
    if [[ "$OX" == */* ]]; then
        OX="$(cd "$(dirname "$OX")" && pwd)/$(basename "$OX")"
    fi
    export SMOKE_TEST_WORKDIR OX
    # out of the ox checkout, whose own .sageox config would make ox pick that
    # project's team instead of asking for the test account's teams
    cd "$SMOKE_TEST_WORKDIR"
    log_info "Working directory: $SMOKE_TEST_WORKDIR"
    echo ""

    # every other test needs this login, and ox init would register a repo
    # without it, so a failed sign-in ends the run. The password goes in on
    # stdin: an argument to env would show it in the process list.
    if ! run_test "Authentication" "smoke-test-auth.sh" < <(printf '%s\n' "$SAGEOX_CI_PASSWORD"); then
        log_warn "Not signed in, so no other test ran"
        exit 1
    fi

    # with no terminal to read, ox takes a question's default or fails; it can
    # never wait for an answer nobody is there to give
    exec </dev/null

    # so ox init has to be told which team the test repos belong to
    SMOKE_TEST_TEAM="${SAGEOX_CI_TEAM_ID:-}"
    if [[ -z "$SMOKE_TEST_TEAM" ]]; then
        SMOKE_TEST_TEAM=$(isolated "$OX" team list --json | jq -r '[.teams[].team_id] | sort | .[0] // empty') || true
    fi
    if [[ -z "$SMOKE_TEST_TEAM" ]]; then
        log_fail "The test account has no team, so ox init cannot run. Set SAGEOX_CI_TEAM_ID"
        exit 1
    fi
    export SMOKE_TEST_TEAM
    log_info "Team: $SMOKE_TEST_TEAM"

    run_test "ox init" "smoke-test-init.sh" || true
    run_test "ox doctor cloud" "smoke-test-doctor.sh" || true
    run_test "ox status" "smoke-test-status.sh" || true
    run_test "ox init (re-init)" "smoke-test-reinit.sh" || true
    run_test "ox agent prime" "smoke-test-prime.sh" || true
    run_test "ox session list" "smoke-test-sessions.sh" || true
    run_test "Clone without ox" "smoke-test-clone-no-ox.sh" || true
    run_test "ox import (video)" "smoke-test-import.sh" || true
    # skip checkout test for now - requires team setup
    # run_test "ox team context add" "smoke-test-checkout.sh" || true

    # optional slow tests (take 60-90s due to daemon tick intervals)
    if [[ "${SMOKE_TEST_SLOW:-}" == "true" ]]; then
        run_test "Recording reminder" "smoke-test-recording-reminder.sh" || true
    fi

    # summary
    echo ""
    echo "========================================"
    echo "  Summary"
    echo "========================================"
    echo ""
    echo "Tests run:    $TESTS_RUN"
    echo -e "Tests passed: ${GREEN}$TESTS_PASSED${NC}"
    echo -e "Tests failed: ${RED}$TESTS_FAILED${NC}"
    echo -e "Tests skipped: ${YELLOW}$TESTS_SKIPPED${NC}"

    if [[ $TESTS_FAILED -gt 0 ]]; then
        echo ""
        echo "Failed tests:"
        for test in "${FAILED_TESTS[@]}"; do
            echo "  - $test"
        done
        echo ""
        log_warn "Smoke tests completed with failures"
        exit 1
    elif [[ $TESTS_SKIPPED -gt 0 ]]; then
        echo ""
        log_warn "No smoke test failed, but $TESTS_SKIPPED did not run"
        exit 0
    else
        echo ""
        log_pass "All smoke tests passed"
        exit 0
    fi
}

main "$@"
