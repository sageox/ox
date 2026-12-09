#!/usr/bin/env bash
#
# Publish one frozen Attest export to SageOx with a pinned, checksum-verified
# ox release. action.yml runs this; every input arrives as an INPUT_* variable
# and the token as SAGEOX_TOKEN.
#
# Exit codes: ox's own (0 published, 1 not published and may succeed on a
# rerun unless status is deleted, 3 rejected and final); 2 when the action's inputs are invalid; 1 when
# ox cannot be installed (download failure or checksum mismatch).

set -euo pipefail

readonly OX_REPO="sageox/ox"
# Diagnostics come from the service; bound what one summary line may carry.
readonly SUMMARY_MESSAGE_CHARS=200

summary() {
    if [[ -n "${GITHUB_STEP_SUMMARY:-}" ]]; then
        printf '%s\n' "$1" >>"$GITHUB_STEP_SUMMARY"
    fi
}

# Values come from the service's response, so drop line breaks that would
# start a second output line.
set_output() {
    if [[ -n "${GITHUB_OUTPUT:-}" ]]; then
        printf '%s=%s\n' "$1" "${2//[$'\r\n']/}" >>"$GITHUB_OUTPUT"
    fi
}

# fail CODE MESSAGE. Messages can include input values, so they are escaped
# as GitHub requires for workflow command data: a line break must not start a
# second command.
fail() {
    local message=${2//%/%25}
    message=${message//$'\r'/%0D}
    message=${message//$'\n'/%0A}
    printf '::error::%s\n' "$message"
    summary "SageOx Attest: not published. ${2//[$'\r\n']/ }"
    exit "$1"
}

usage_error() { fail 2 "$1"; }
install_error() { fail 1 "$1"; }

absolute_path() {
    case "$1" in
        /*) printf '%s' "$1" ;;
        *) printf '%s/%s' "$PWD" "$1" ;;
    esac
}

sha256_of() {
    if command -v sha256sum >/dev/null 2>&1; then
        sha256sum "$1" | awk '{ print $1 }'
    else
        shasum -a 256 "$1" | awk '{ print $1 }'
    fi
}

# One default --out per export: a retry of the same export resumes its own
# journal, and a second export in the same job can't adopt the first one's run
# (ox resumes whatever journal it finds in --out).
default_out_dir() {
    local key
    key=$(printf '%s' "$1" | sha256_of - | cut -c1-16)
    printf '%s/attest-publication-%s' "${RUNNER_TEMP:?RUNNER_TEMP is not set}" "$key"
}

# Sets PLATFORM. Called directly, not through $(...), so an ::error:: it prints
# reaches the log instead of a captured variable.
release_platform() {
    local os arch
    case "$(uname -s)" in
        Linux) os=linux ;;
        Darwin) os=darwin ;;
        *) install_error "This action supports Linux and macOS runners, not $(uname -s)." ;;
    esac
    case "$(uname -m)" in
        x86_64 | amd64) arch=amd64 ;;
        aarch64 | arm64) arch=arm64 ;;
        *) install_error "This action supports amd64 and arm64 runners, not $(uname -m)." ;;
    esac
    PLATFORM="${os}_${arch}"
}

# verify_archive ARCHIVE ASSET_NAME CHECKSUMS_FILE
# Fails closed: a missing, duplicated or mismatched entry stops the install
# before anything is extracted.
verify_archive() {
    local archive=$1 asset=$2 checksums=$3 expected actual
    expected=$(awk -v name="$asset" '$2 == name { print $1 }' "$checksums")
    if [[ ! "$expected" =~ ^[0-9a-f]{64}$ ]]; then
        install_error "The release checksums have no single entry for $asset; refusing to install."
    fi
    actual=$(sha256_of "$archive")
    if [[ "$actual" != "$expected" ]]; then
        install_error "$asset does not match the release checksum; refusing to install."
    fi
}

# install_ox VERSION DIR -> sets OX_BIN to the verified ox binary
install_ox() {
    local version=$1 dir=$2 asset base
    release_platform
    asset="ox_${version}_${PLATFORM}.tar.gz"
    base="https://github.com/${OX_REPO}/releases/download/v${version}"
    local fetch=(curl -fsSL --proto "=https" --tlsv1.2 --retry 3 --retry-delay 2)
    if ! "${fetch[@]}" -o "$dir/$asset" "$base/$asset"; then
        install_error "Could not download $asset from ox release v$version."
    fi
    if ! "${fetch[@]}" -o "$dir/checksums.txt" "$base/checksums.txt"; then
        install_error "Could not download the checksums for ox release v$version; refusing to install."
    fi
    verify_archive "$dir/$asset" "$asset" "$dir/checksums.txt"
    tar -xzf "$dir/$asset" -C "$dir" ox
    OX_BIN="$dir/ox"
}

# summary_line RESULT_JSON EXIT_CODE
summary_line() {
    local result=$1 code=$2
    if [[ -z "$result" ]]; then
        printf "SageOx Attest: not published (ox exited %s with no result; see this step's log)." "$code"
        return
    fi
    jq -r --argjson max "$SUMMARY_MESSAGE_CHARS" '
        def clean: tostring | gsub("[[:cntrl:]]"; " ");
        "SageOx Attest: \(.status | clean) (run \(.run_id // "unknown" | clean))"
        + (if .url then " [open the report](\(.url | clean))" else "" end)
        + (if (.diagnostics // []) | length > 0
           then ". " + ([.diagnostics[] | "\(.code | clean): \(.message | .[0:$max] | clean)"] | join("; "))
           else "" end)
    ' <<<"$result"
}

main() {
    if [[ -z "${SAGEOX_TOKEN//[[:space:]]/}" ]]; then
        printf '::notice::%s\n' "No SageOx token was provided, so this Attest run was not published."
        summary "SageOx Attest: not published (no token)."
        set_output status skipped
        return 0
    fi
    # Masks the token even when it came from somewhere other than a secret.
    local line
    while IFS= read -r line; do
        if [[ -n "$line" ]]; then printf '::add-mask::%s\n' "$line"; fi
    done < <(printf '%s\n' "$SAGEOX_TOKEN")

    [[ -n "${INPUT_EXPORT:-}" ]] || usage_error "The export input is required."
    local version=${INPUT_OX_VERSION:-}
    version=${version#v}
    if [[ ! "$version" =~ ^[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.]+)?$ ]]; then
        usage_error "ox-version must be an exact release such as 0.29.0."
    fi
    local timeout=${INPUT_TIMEOUT:-10m}
    if [[ ! "$timeout" =~ ^(0|([0-9]+(\.[0-9]+)?(ns|us|ms|s|m|h))+)$ ]]; then
        usage_error "timeout must be a duration such as 10m, or 0 for no limit."
    fi
    local tool
    for tool in curl tar jq awk; do
        command -v "$tool" >/dev/null 2>&1 || install_error "This action needs $tool on the runner."
    done
    if ! command -v sha256sum >/dev/null 2>&1 && ! command -v shasum >/dev/null 2>&1; then
        install_error "This action needs sha256sum or shasum on the runner."
    fi

    local export_dir out_dir
    export_dir=$(absolute_path "$INPUT_EXPORT")
    [[ -d "$export_dir" ]] || usage_error "The export directory $INPUT_EXPORT does not exist."
    if [[ -n "${INPUT_OUT:-}" ]]; then
        out_dir=$(absolute_path "$INPUT_OUT")
    else
        # Key on the canonical path so attest-export, ./attest-export/ and a
        # symlink to it share one journal and a retry resumes. ox still gets
        # export_dir as given: canonicalizing only one of --from and --out
        # would hide an overlap from older ox releases. The path is absolute,
        # so CDPATH cannot redirect the cd.
        local canonical_export
        canonical_export=$(cd -- "$export_dir" && pwd -P)
        out_dir=$(default_out_dir "$canonical_export")
    fi

    local work
    work=$(mktemp -d "${RUNNER_TEMP:-${TMPDIR:-/tmp}}/ox-release.XXXXXX")
    install_ox "$version" "$work"

    cd "${INPUT_WORKING_DIRECTORY:-.}" || usage_error "The working-directory $INPUT_WORKING_DIRECTORY does not exist."
    # ox's output can carry service text; pause workflow commands so none of it
    # can be read as one.
    local stop_token code
    stop_token=$(od -An -N16 -tx1 /dev/urandom | tr -d ' \n')
    printf '::stop-commands::%s\n' "$stop_token"
    set +e
    "$OX_BIN" attest publish --from="$export_dir" --out="$out_dir" --json --no-input --timeout="$timeout" >"$work/result.out"
    code=$?
    set -e
    cat "$work/result.out"
    printf '::%s::\n' "$stop_token"

    # ox prints its --json result as one line; anything before it is not part
    # of that contract.
    local result
    result=$(grep '^{' "$work/result.out" | tail -n 1 || true)
    if [[ -n "$result" ]] && ! jq -e 'type == "object" and has("status")' >/dev/null 2>&1 <<<"$result"; then
        result=""
    fi
    if [[ -n "$result" ]]; then
        set_output status "$(jq -r '.status // empty' <<<"$result")"
        set_output run-id "$(jq -r '.run_id // empty' <<<"$result")"
        set_output url "$(jq -r '.url // empty' <<<"$result")"
    fi
    summary "$(summary_line "$result" "$code")"
    exit "$code"
}

if [[ "${BASH_SOURCE[0]}" == "$0" ]]; then
    main "$@"
fi
