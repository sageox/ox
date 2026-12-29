#!/usr/bin/env bash
# smoke-test-auth.sh - Sign in to SageOx as the test account
#
# Runs the real `ox login`, and approves its device code the way the web page
# does: sign in with a password, look up the code, approve it. ox then writes
# its own login file, into the temporary config directory smoke-test.sh made.
#
# Required environment variables (set by smoke-test.sh):
#   SAGEOX_ENDPOINT - API endpoint
#   SAGEOX_CI_EMAIL - Test account email
#   SMOKE_TEST_WORKDIR - Temporary directory for this run
#   OX - Path to ox binary
#
# Standard input: the test account's password, on one line

set -euo pipefail

: "${SAGEOX_ENDPOINT:?SAGEOX_ENDPOINT is required}"
: "${SAGEOX_CI_EMAIL:?SAGEOX_CI_EMAIL is required}"
: "${SMOKE_TEST_WORKDIR:?SMOKE_TEST_WORKDIR is required}"
: "${OX:?OX is required}"

# not exported, so ox never sees it
IFS= read -r PASSWORD
[[ -n "$PASSWORD" ]] || { echo "error: no password on standard input"; exit 1; }

COOKIES="$SMOKE_TEST_WORKDIR/cookies.txt"
RESPONSE="$SMOKE_TEST_WORKDIR/response.json"
LOGIN_OUTPUT="$SMOKE_TEST_WORKDIR/ox-login.txt"

# the web session is only needed to approve the code
trap 'rm -f "$COOKIES" "$RESPONSE"' EXIT

# request METHOD PATH [curl args...]: prints the HTTP status. The body goes to
# $RESPONSE and is never printed whole, because a sign-in response holds a token.
# The server refuses a POST that carries a cookie but no trusted Origin.
request() {
    local method="$1" path="$2"
    shift 2
    curl -sS --max-time 30 -o "$RESPONSE" -w '%{http_code}' \
        -b "$COOKIES" -c "$COOKIES" -H "Origin: $SAGEOX_ENDPOINT" \
        -X "$method" "$SAGEOX_ENDPOINT$path" "$@"
}

fail() {
    local reason
    reason=$(jq -r '.code // .error // .message // empty' "$RESPONSE" 2>/dev/null || true)
    echo "error: $1${reason:+ ($reason)}"
    exit 1
}

echo "Signing in as $SAGEOX_CI_EMAIL at $SAGEOX_ENDPOINT..."

# only in jq's own environment and on curl's stdin, so the password is escaped
# correctly and never appears in a process's arguments
status=$(PASSWORD="$PASSWORD" jq -n '{email: env.SAGEOX_CI_EMAIL, password: env.PASSWORD}' |
    request POST /api/auth/sign-in/email -H "Content-Type: application/json" --data-binary @-) ||
    fail "could not reach $SAGEOX_ENDPOINT"
[[ "$status" == "200" ]] || fail "sign-in failed with status $status"

# ox waits here until its code is approved below
"$OX" login --endpoint "$SAGEOX_ENDPOINT" >"$LOGIN_OUTPUT" 2>&1 </dev/null &
login_pid=$!
# shellcheck disable=SC2064 # expand the pid now
trap "kill $login_pid 2>/dev/null || true; rm -f '$COOKIES' '$RESPONSE'" EXIT

user_code=""
for _ in $(seq 1 60); do
    # "Code:  ABCD2345  (match this ...)" or "Enter code: ABCD2345"
    user_code=$(sed -nE 's/^(Enter code|Code): +([A-Z0-9-]+).*/\2/p' "$LOGIN_OUTPUT" | head -1 | tr -d '-')
    [[ -n "$user_code" ]] && break
    kill -0 "$login_pid" 2>/dev/null || break
    sleep 0.5
done
if [[ -z "$user_code" ]]; then
    echo "error: ox login did not show a device code"
    cat "$LOGIN_OUTPUT"
    exit 1
fi

# a code can only be approved by the session that looked it up
status=$(request GET "/api/auth/device?user_code=$user_code") || fail "could not look up the device code"
[[ "$status" == "200" ]] || fail "looking up the device code failed with status $status"

status=$(jq -n --arg code "$user_code" '{userCode: $code}' |
    request POST /api/auth/device/approve -H "Content-Type: application/json" --data-binary @-) ||
    fail "could not approve the device code"
[[ "$status" == "200" ]] || fail "approving the device code failed with status $status"

if ! wait "$login_pid"; then
    echo "error: ox login failed"
    cat "$LOGIN_OUTPUT"
    exit 1
fi

if [[ "$("$OX" status --json 2>/dev/null | jq -r '.auth.authenticated' 2>/dev/null)" != "true" ]]; then
    echo "error: ox login finished, but ox status does not report a login"
    exit 1
fi

echo "Authentication successful"
