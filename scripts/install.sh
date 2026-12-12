#!/usr/bin/env bash
#
# SageOx (ox) installation script
# Usage: curl -sSL https://raw.githubusercontent.com/sageox/ox/main/scripts/install.sh | bash
#
# IMPORTANT: This script must be EXECUTED, never SOURCED
#   WRONG: source install.sh (will exit your shell on errors)
#   CORRECT: bash install.sh
#   CORRECT: curl -sSL ... | bash

set -e

# Colors
RED='\033[0;31m'
GREEN='\033[0;32m'
YELLOW='\033[1;33m'
BLUE='\033[0;34m'
NC='\033[0m' # No Color

REPO="sageox/ox"
BINARY="ox"
# bundled adapter binaries shipped alongside ox in the release tarball
ADAPTER_BINARIES="ox-adapter-claude-code ox-adapter-gemini ox-adapter-codex ox-adapter-amp ox-adapter-opencode ox-adapter-pi ox-adapter-omp ox-adapter-aider ox-adapter-droid ox-adapter-goose ox-adapter-cursor ox-adapter-antigravity"
LAST_INSTALL_PATH=""

log_info() {
    echo -e "${BLUE}==>${NC} $1"
}

log_success() {
    echo -e "${GREEN}==>${NC} $1"
}

log_warning() {
    echo -e "${YELLOW}==>${NC} $1"
}

log_error() {
    echo -e "${RED}Error:${NC} $1" >&2
}

# Single-quote a string for pasting into a shell: the line must land in the
# rc file verbatim, with $PATH unexpanded.
shell_quote() {
    local q="'\\''"
    printf "'%s'" "${1//\'/$q}"
}

# Escape a path for the inside of a double-quoted string in the startup file,
# so a directory named with $, ` or " is read as text, never run. POSIX
# shells expand all three plus backslash; fish expands only $, " and \.
dq_escape_posix() {
    local s=${1//\\/\\\\}
    s=${s//\"/\\\"}
    s=${s//\$/\\\$}
    s=${s//\`/\\\`}
    printf '%s' "$s"
}

dq_escape_fish() {
    local s=${1//\\/\\\\}
    s=${s//\"/\\\"}
    s=${s//\$/\\\$}
    printf '%s' "$s"
}

# Name the startup file the bash in a new terminal reads, which is the
# environment an AI coding tool started from that terminal inherits
# (issue #1162). macOS terminals open login shells, which read the first of
# ~/.bash_profile, ~/.bash_login and ~/.profile that exists and never read
# ~/.bashrc on their own. Naming the one that already exists matters: a new
# ~/.bash_profile would stop bash from reading an existing ~/.profile. Linux
# terminals open non-login shells, which read ~/.bashrc.
# The name is display text with an unexpanded tilde.
# shellcheck disable=SC2088
bash_startup_file() {
    if [[ "$(uname -s)" == "Darwin" ]]; then
        local f
        for f in .bash_profile .bash_login .profile; do
            if [[ -n "${HOME:-}" && -f "$HOME/$f" ]]; then
                printf '~/%s' "$f"
                return 0
            fi
        done
        printf '~/.bash_profile'
        return 0
    fi
    printf '~/.bashrc'
}

# Marks the one block ox owns in ~/.zshenv, so a later run can find it, update
# it and remove it without touching the user's own lines. The Go side writes
# the same block (internal/doctor/checks/zshenv_path.go); keep the two in step.
ZSHENV_BLOCK_START="# >>> ox >>>"
ZSHENV_BLOCK_END="# <<< ox <<<"

# Why add_zshenv_path left ~/.zshenv alone; empty after a write.
ZSHENV_SKIP_REASON=""
# 1 when the last add_zshenv_path call appended the block.
ZSHENV_WROTE=0

is_root() {
    [[ ${EUID:-1} -eq 0 ]]
}

# 0 when the installer runs under sudo. HOME and ZDOTDIR can then still name the
# invoking person's files: running them would run their code as root, and a file
# root writes there is one they cannot edit. Same rule as the Go writer.
under_sudo() {
    is_root && [[ -n "${SUDO_USER:-}" ]]
}

# Put a directory on PATH for every zsh by writing a marked block to
# ~/.zshenv. A hook that runs in `zsh -c`, and any zsh that starts an AI coding
# tool, reads ~/.zshenv; the line we used to print went unread, and sessions
# never recorded (issue #1280). Returns 0 when the block is in place
# (written, or already there) and 1 when it was left alone, with the reason in
# ZSHENV_SKIP_REASON. It never fails the install: the caller prints the line
# for the person to add instead.
#
# Left alone on purpose: SAGEOX_NO_MODIFY_PATH set (modeled on rustup's
# --no-modify-path), ZDOTDIR set (zsh then reads $ZDOTDIR/.zshenv), and a
# symlinked ~/.zshenv (stow, chezmoi and home-manager own those).
# shellcheck disable=SC2088
add_zshenv_path() {
    local dir=$1
    local target="${HOME:-}/.zshenv"
    local path_line
    ZSHENV_SKIP_REASON=""
    ZSHENV_WROTE=0

    if [[ -z "${HOME:-}" ]]; then
        ZSHENV_SKIP_REASON="the home directory is unknown"
        return 1
    fi
    if under_sudo; then
        ZSHENV_SKIP_REASON="this runs under sudo, so ~/.zshenv is left to your own account"
        return 1
    fi
    # Ask before judging or editing the file: the install is done when a
    # hook-like zsh already runs this ox, whatever spelling got it there (a
    # line the person wrote, an older block, a dotfile manager's file) and
    # whether or not this script may edit ~/.zshenv. When zsh is missing
    # nothing can be asked, so carry on.
    if hook_shell_finds_installed_ox "$dir"; then
        return 0
    fi

    # the directory lands inside one line of a file every zsh runs
    # a newline ends the line; a colon makes a second PATH entry
    case "$dir" in
        *$'\n'* | *$'\r'* | *:*)
            ZSHENV_SKIP_REASON="the install directory has a newline, carriage return or colon in its name"
            return 1
            ;;
    esac
    if [[ -n "${SAGEOX_NO_MODIFY_PATH:-}" && "${SAGEOX_NO_MODIFY_PATH}" != "0" ]]; then
        ZSHENV_SKIP_REASON="SAGEOX_NO_MODIFY_PATH is set"
        return 1
    fi
    if [[ -n "${ZDOTDIR:-}" ]]; then
        ZSHENV_SKIP_REASON="ZDOTDIR is set, so zsh reads \$ZDOTDIR/.zshenv instead of ~/.zshenv"
        return 1
    fi
    if [[ -L "$target" ]]; then
        ZSHENV_SKIP_REASON="~/.zshenv is a symlink, so a dotfile manager owns it"
        return 1
    fi

    # Skip the export when dir is already a whole PATH entry: every zsh reads
    # ~/.zshenv and a nested one inherits the PATH its parent extended, so an
    # unconditional append lists dir once per level. The separator is added only
    # to a non-empty PATH, as an empty entry means the current directory. Same
    # line as the Go writer.
    local dir_escaped
    dir_escaped=$(dq_escape_posix "$dir")
    path_line="case \":\$PATH:\" in *\":$dir_escaped:\"*) ;; *) export PATH=\"\${PATH:+\$PATH:}$dir_escaped\" ;; esac"
    local lead=""
    if [[ -e "$target" ]]; then
        if [[ ! -f "$target" || ! -r "$target" ]]; then
            ZSHENV_SKIP_REASON="could not read ~/.zshenv"
            return 1
        fi
        if grep -qxF "$ZSHENV_BLOCK_START" "$target"; then
            # the line must sit inside the block, not merely appear in the file
            if sed -n "/^$ZSHENV_BLOCK_START\$/,/^$ZSHENV_BLOCK_END\$/p" "$target" | grep -qxF "$path_line"; then
                return 0
            fi
            ZSHENV_SKIP_REASON="~/.zshenv already has an ox block naming another directory; run: $BINARY doctor --fix-slug ox-in-path"
            return 1
        fi
    fi

    if [[ -e "$target" ]]; then
        # start the block on its own line, after a blank one
        if [[ -s "$target" ]]; then
            lead=$'\n'
            if [[ -n "$(tail -c1 "$target")" ]]; then
                lead=$'\n\n'
            fi
        fi
    fi

    # umask 077: a new startup file is private, since one others can write runs their code
    if ! (umask 077; printf '%s%s\n%s\n%s\n' "$lead" "$ZSHENV_BLOCK_START" "$path_line" "$ZSHENV_BLOCK_END" >> "$target") 2>/dev/null; then
        ZSHENV_SKIP_REASON="could not write ~/.zshenv"
        return 1
    fi
    ZSHENV_WROTE=1
    return 0
}

# 0 when dir is on the PATH a non-interactive shell starts with, before any
# startup file adds to it. Nothing needs writing for those.
in_default_hook_path() {
    case ":/usr/bin:/bin:/usr/sbin:/sbin:" in
        *":$1:"*) return 0 ;;
    esac
    return 1
}

# Seconds to wait for the probe shell. A ~/.zshenv that waits (a stalled
# network call, a prompt) must not hang an install whose binary is in place.
HOOK_PROBE_TIMEOUT=5

# Print what a non-interactive zsh finds as ox, empty when it finds none.
# The environment is scrubbed, so the answer is the one a `zsh -c` hook gets
# (Codex), not the one this terminal gets. Returns 1 when nothing can be asked
# (no zsh, a relative ZDOTDIR, or sudo), and 2 when it did not answer within
# HOOK_PROBE_TIMEOUT seconds (the shell is stopped; the answer is unknown).
# There is no `timeout` on a stock macOS, so a small watchdog does the stopping.
hook_shell_ox() {
    local zsh_bin dir pid watchdog timed_out=0 found
    zsh_bin=$(command -v zsh 2>/dev/null) || return 1
    if under_sudo; then
        return 1
    fi
    # zsh resolves a relative ZDOTDIR against the working directory, which can
    # be a checkout that ships its own .zshenv, so do not start it there
    if [[ -n "${ZDOTDIR:-}" && "$ZDOTDIR" != /* ]]; then
        return 1
    fi
    # A private directory (mode 0700): a file or marker in a shared temp
    # directory has a name another local user can plant as a symlink.
    dir=$(mktemp -d "${TMPDIR:-/tmp}/ox-hook-probe.XXXXXX" 2>/dev/null) || return 1
    # ~/.zshenv may print text with no newline after it. The leading newline
    # keeps the answer on a line of its own, and the empty line when ox is not
    # found keeps that text from being read as the answer. The Go probe in
    # internal/doctor/checks/ox_in_path.go does the same.
    env -i HOME="${HOME:-}" ${ZDOTDIR:+ZDOTDIR="$ZDOTDIR"} PATH="/usr/bin:/bin:/usr/sbin:/sbin" "$zsh_bin" -c 'printf "\n"; command -v ox || printf "\n"' >"$dir/out" 2>/dev/null </dev/null &
    pid=$!
    (
        waited=0
        while [[ $waited -lt $HOOK_PROBE_TIMEOUT ]]; do
            # no sleep, no watchdog: better an unbounded probe than a false timeout
            sleep 1 || exit 0
            waited=$((waited + 1))
            kill -0 "$pid" 2>/dev/null || exit 0
        done
        kill "$pid" 2>/dev/null && : > "$dir/timeout"
    ) >/dev/null 2>&1 &
    watchdog=$!
    wait "$pid" 2>/dev/null || true
    kill "$watchdog" 2>/dev/null || true
    wait "$watchdog" 2>/dev/null || true
    if [[ -e "$dir/timeout" ]]; then
        timed_out=1
    fi
    found=$(tail -n 1 "$dir/out" 2>/dev/null) || true
    if [[ -n "$dir" ]]; then
        rm -rf "$dir"
    fi
    if [[ $timed_out -eq 1 ]]; then
        return 2
    fi
    printf '%s\n' "$found"
}

# 0 when a non-interactive zsh already runs the ox installed in $1, by file
# identity. 1 when it finds none, finds another, or cannot be asked.
hook_shell_finds_installed_ox() {
    local found
    found=$(hook_shell_ox) || return 1
    [[ -n "$found" && "$found" -ef "$1/$BINARY" ]]
}

# A write is not a repair until a non-interactive zsh finds the ox just
# installed. A guard above the block, such as `[[ -o interactive ]] || return`,
# makes it a no-op, and another ox earlier on the hook PATH wins over ours. So
# ask a non-interactive zsh, and compare what it finds with $1/ox by file
# identity. Returns 1 when hooks would not run the ox just installed, 0
# otherwise (also when zsh is missing and nothing can be said).
warn_if_hook_shell_cannot_find_ox() {
    local install_dir=$1
    local found rc=0
    found=$(hook_shell_ox) || rc=$?
    if [[ $rc -eq 2 ]]; then
        log_warning "A non-interactive zsh did not answer within ${HOOK_PROBE_TIMEOUT}s, so I could not check that it finds $BINARY."
        echo "If ~/.zshenv waits on a slow command, hooks may fail the same way. Run '$BINARY doctor' later to check."
        echo ""
        return 0
    elif [[ $rc -ne 0 ]]; then
        return 0
    fi
    if [[ -z "$found" ]]; then
        log_warning "~/.zshenv is set up, but a non-interactive zsh still cannot find $BINARY."
        echo "Look in ~/.zshenv above the $BINARY block for a line that stops zsh early, such as [[ -o interactive ]] || return, and move the block above it."
        echo ""
        return 1
    elif [[ ! "$found" -ef "$install_dir/$BINARY" ]]; then
        log_warning "~/.zshenv is set up, but a non-interactive zsh finds $found, not the $BINARY just installed at $install_dir/$BINARY."
        echo "Remove the other $BINARY, or put $install_dir ahead of $(dirname "$found") on PATH."
        echo ""
        return 1
    fi
    return 0
}

# Tell the user what add_zshenv_path wrote and how to undo it, then check that
# a hook shell finds the ox. When nothing was written (the block was already
# there, or a hook shell already found ox), say only what is still true.
print_zshenv_added() {
    echo ""
    if [[ $ZSHENV_WROTE -eq 1 ]]; then
        log_success "Added $1 to PATH in ~/.zshenv so AI coding tools can find $BINARY."
        echo "Every zsh reads ~/.zshenv. AI coding tool hooks can miss a PATH set only in ~/.zshrc."
        echo "Open a new terminal, then restart your AI coding tool so it picks up the change."
        echo "To undo, delete the lines from '$ZSHENV_BLOCK_START' to '$ZSHENV_BLOCK_END' in ~/.zshenv."
        echo "To skip this step next time, set SAGEOX_NO_MODIFY_PATH=1."
        echo ""
    elif hook_shell_finds_installed_ox "$1"; then
        log_info "A non-interactive zsh already finds $BINARY, so ~/.zshenv is unchanged. Open a new terminal to use $BINARY there."
        echo ""
    fi
    warn_if_hook_shell_cannot_find_ox "$1"
}

# Print PATH guidance for AI coding tool hooks, naming the shell startup
# file that a non-interactive hook shell actually reads. No-op if the
# binary's directory is already on PATH.
#
# Tools differ. Codex runs hooks with `zsh -c`, which sources ~/.zshenv but
# never ~/.zshrc. Claude Code runs them with `sh -c` on the PATH it started
# with. A binary that only ends up on PATH via an interactive rc file works at
# the terminal but can stay invisible to hooks.
#
# zsh is the only shell here with a startup file a non-interactive `-c`
# invocation always reads (~/.zshenv). bash has no such file by default —
# non-interactive, non-login bash sources nothing unless $BASH_ENV is set,
# and we deliberately don't tell users to set that: it's obscure and it
# would affect every non-interactive bash invocation on the machine, not
# just hooks. So for bash/fish/unknown we give the honest explanation
# instead of the zsh-specific one, plus a restart reminder: the hook tool
# inherits the environment of the terminal that launched it, so adding the
# export to the interactive rc file and then restarting the tool from a
# fresh terminal works, even though the file itself is never read directly
# by the hook shell. Mirrors internal/constants/agent.go's
# oxNotOnPathFallback, cmd/ox/hooks_git.go's
# oxGitHookNotOnPathFallback, internal/doctor/checks/ox_in_path.go's
# explanationFor/shellRCFor, and the Makefile's install target. Keep the
# commands and rc files identical across all five. The explanation sentence is
# newer here and in the doctor check: the other three still say that hooks run
# in a non-interactive shell, and two of them are hook text ox writes into repos.
print_path_warning() {
    local binary_path=$1
    local install_dir
    install_dir=$(dirname "$binary_path")

    if [[ ":$PATH:" == *":$install_dir:"* ]]; then
        return 0
    fi

    local shell_name rc_file path_line restart_line explanation one_liner posix_dir fish_dir skip_note zshenv_target
    posix_dir=$(dq_escape_posix "$install_dir")
    fish_dir=$(dq_escape_fish "$install_dir")
    shell_name=$(basename "${SHELL:-}")
    skip_note=""

    # zsh is the one shell with a file that every instance reads, so write the
    # line instead of asking the user to paste it (issue #1280).
    if [[ "$shell_name" == "zsh" ]]; then
        if add_zshenv_path "$install_dir"; then
            # guidance only: finish_install decides the exit code
            print_zshenv_added "$install_dir" || true
            return 0
        fi
        skip_note="$BINARY did not edit ~/.zshenv: $ZSHENV_SKIP_REASON"
    fi
    restart_line=""
    one_liner=""
    # rc_file is never sourced or written to by this script: it is display
    # text, and for bash also the target the printed one-liner names, so the
    # tilde is intentionally left unexpanded (bash_startup_file only ever
    # returns a fixed ~/.name). The one-liner starts with a newline so the
    # line never glues onto an existing file's unterminated last line.
    # shellcheck disable=SC2088
    case "$shell_name" in
        zsh)
            rc_file="~/.zshenv"
            zshenv_target="~/.zshenv"
            if [[ -n "${ZDOTDIR:-}" ]]; then
                # zsh reads $ZDOTDIR/.zshenv, not ~/.zshenv, when ZDOTDIR is set
                rc_file="${ZDOTDIR}/.zshenv"
                zshenv_target=$(shell_quote "${ZDOTDIR}/.zshenv")
            fi
            path_line="export PATH=\"\$PATH:$posix_dir\""
            explanation="Every zsh reads $rc_file. AI coding tool hooks can miss a PATH set only in ~/.zshrc."
            one_liner="printf '\\n%s\\n' $(shell_quote "$path_line") >> $zshenv_target"
            ;;
        bash)
            rc_file=$(bash_startup_file)
            path_line="export PATH=\"\$PATH:$posix_dir\""
            one_liner="printf '\\n%s\\n' $(shell_quote "$path_line") >> $rc_file"
            restart_line="Then restart your AI coding tool from a new terminal so it picks up the change."
            explanation="AI coding tools inherit the environment of the terminal they were started from, not any change made after they launched."
            ;;
        fish)
            rc_file="~/.config/fish/config.fish"
            path_line="fish_add_path -- \"$fish_dir\""
            one_liner="mkdir -p ~/.config/fish && printf '\\n%s\\n' $(shell_quote "$path_line") >> ~/.config/fish/config.fish"
            restart_line="Then restart your AI coding tool from a new terminal so it picks up the change."
            explanation="AI coding tools inherit the environment of the terminal they were started from, not any change made after they launched."
            ;;
        *)
            rc_file="the startup file for your shell"
            path_line="export PATH=\"\$PATH:$posix_dir\""
            restart_line="Then restart your AI coding tool from a new terminal so it picks up the change."
            explanation="AI coding tools inherit the environment of the terminal they were started from, not any change made after they launched."
            ;;
    esac

    echo ""
    log_warning "$BINARY is installed at $binary_path but is not on PATH for non-interactive shells."
    echo "$explanation"
    echo "Add this line to $rc_file:"
    printf '    %s\n' "$path_line"
    if [[ -n "$skip_note" ]]; then
        echo "$skip_note"
    fi
    if [[ -n "$one_liner" ]]; then
        echo "Or paste this into your terminal to add it for you:"
        printf '    %s\n' "$one_liner"
    fi
    if [[ -n "$restart_line" ]]; then
        echo "$restart_line"
    fi
    echo ""
}

# Point users at `ox doctor` unconditionally on every successful install —
# not just when print_path_warning fires. The PATH check above only sees
# THIS shell's PATH; it can't catch a fix that only touched an interactive
# rc file (e.g. ~/.zshrc), which looks fine here and still leaves a hook
# shell unable to find ox. `ox doctor` spawns a scrubbed, non-interactive
# shell to check for exactly that gap, so it's the one thing in this flow
# that can actually confirm the install worked for AI coworker hooks.
print_doctor_hint() {
    echo "Next: run \`$BINARY doctor\` to confirm your AI coworker can actually see this install."
    echo ""
}

# Latest release tag (e.g. v0.25.0), read from the redirect behind
# github.com/<repo>/releases/latest. The REST API allows 60 anonymous
# requests per hour per IP, which shared NATs and CI runners exhaust (#1333);
# the redirect is not rate limited the same way. The API stays as a fallback.
latest_release_tag() {
    local latest_url="https://github.com/$REPO/releases/latest"
    local tag_url=""

    if command -v curl &> /dev/null; then
        tag_url=$(curl -fsSLI -o /dev/null -w '%{url_effective}' "$latest_url" 2>/dev/null || true)
    elif command -v wget &> /dev/null; then
        tag_url=$(wget -qS --max-redirect=0 -O /dev/null "$latest_url" 2>&1 |
            sed -nE 's/^[[:space:]]*[Ll]ocation:[[:space:]]*([^[:space:]]+).*/\1/p' | tail -n 1)
    fi

    if [[ "$tag_url" == */releases/tag/* && -n "${tag_url##*/releases/tag/}" ]]; then
        echo "${tag_url##*/releases/tag/}"
        return 0
    fi

    local api_url="https://api.github.com/repos/$REPO/releases/latest"
    local release_json=""
    # A GITHUB_TOKEN, when set, gets the fallback the authenticated quota. It
    # goes through stdin or a 0600 file, never argv, so `ps` can't show it.
    if command -v curl &> /dev/null; then
        if [[ -n "${GITHUB_TOKEN:-}" ]]; then
            release_json=$(printf 'Authorization: Bearer %s\n' "$GITHUB_TOKEN" | curl -fsSL -H @- "$api_url" || true)
        else
            release_json=$(curl -fsSL "$api_url" || true)
        fi
    elif command -v wget &> /dev/null; then
        if [[ -n "${GITHUB_TOKEN:-}" ]]; then
            local wgetrc
            wgetrc=$(mktemp)
            trap 'rm -f "$wgetrc"' EXIT
            trap 'rm -f "$wgetrc"; exit 130' INT TERM
            # WGETRC replaces ~/.wgetrc, so carry its proxy/CA settings over.
            cat "${WGETRC:-$HOME/.wgetrc}" > "$wgetrc" 2>/dev/null || true
            printf '\nheader = Authorization: Bearer %s\n' "$GITHUB_TOKEN" >> "$wgetrc"
            release_json=$(WGETRC="$wgetrc" wget -qO- "$api_url" || true)
            rm -f "$wgetrc"
            trap - EXIT INT TERM
        else
            release_json=$(wget -qO- "$api_url" || true)
        fi
    fi
    echo "$release_json" | grep '"tag_name"' | sed -E 's/.*"tag_name": "([^"]+)".*/\1/'
}

# Whether a release asset exists, checked with a HEAD request to the same
# github.com download URL the archive is fetched from (no API quota).
release_has_asset() {
    local asset_url=$1

    if command -v curl &> /dev/null; then
        curl -fsSLI -o /dev/null "$asset_url" 2>/dev/null
    else
        wget -q --spider "$asset_url" 2>/dev/null
    fi
}

# Re-sign binary for macOS to avoid slow Gatekeeper checks
resign_for_macos() {
    local binary_path=$1

    # Only run on macOS
    if [[ "$(uname -s)" != "Darwin" ]]; then
        return 0
    fi

    # Check if codesign is available
    if ! command -v codesign &> /dev/null; then
        log_warning "codesign not found, skipping re-signing"
        return 0
    fi

    # A release ships ox plus a dozen adapter binaries; announce the step
    # once and stay quiet per binary unless one fails.
    if [[ -z "${RESIGN_ANNOUNCED:-}" ]]; then
        log_info "Re-signing binaries for this Mac..."
        RESIGN_ANNOUNCED=1
    fi
    codesign --remove-signature "$binary_path" 2>/dev/null || true
    if ! codesign --force --sign - "$binary_path" 2>/dev/null; then
        log_warning "Failed to re-sign $(basename "$binary_path") (non-fatal)"
    fi
}

# Detect OS and architecture
detect_platform() {
    local os arch

    case "$(uname -s)" in
        Darwin)
            os="darwin"
            ;;
        Linux)
            os="linux"
            ;;
        FreeBSD)
            os="freebsd"
            ;;
        *)
            log_error "Unsupported operating system: $(uname -s)"
            log_error "For Windows, download manually from https://github.com/$REPO/releases"
            exit 1
            ;;
    esac

    case "$(uname -m)" in
        x86_64|amd64)
            arch="amd64"
            ;;
        aarch64|arm64)
            arch="arm64"
            ;;
        *)
            log_error "Unsupported architecture: $(uname -m)"
            exit 1
            ;;
    esac

    echo "${os}_${arch}"
}

# Where release binaries go: /usr/local/bin when writable, else ~/.local/bin.
default_install_dir() {
    if [[ -w /usr/local/bin ]]; then
        echo "/usr/local/bin"
    else
        mkdir -p "$HOME/.local/bin"
        echo "$HOME/.local/bin"
    fi
}

# Download and install from GitHub releases
install_from_release() {
    log_info "Installing $BINARY from GitHub releases..."

    local platform=$1
    local tmp_dir
    tmp_dir=$(mktemp -d)

    log_info "Fetching latest release..."
    if ! command -v curl &> /dev/null && ! command -v wget &> /dev/null; then
        log_error "Neither curl nor wget found. Please install one of them."
        return 1
    fi

    local version
    version=$(latest_release_tag)

    if [ -z "$version" ]; then
        log_error "Failed to fetch latest version"
        return 1
    fi

    log_info "Latest version: $version"

    # Download URL
    local archive_name="ox_${version#v}_${platform}.tar.gz"
    local download_url="https://github.com/$REPO/releases/download/${version}/${archive_name}"

    if ! release_has_asset "$download_url"; then
        log_warning "No prebuilt archive available for platform ${platform}. Falling back to source installation methods."
        rm -rf "$tmp_dir"
        return 1
    fi

    log_info "Downloading $archive_name..."

    cd "$tmp_dir"
    if command -v curl &> /dev/null; then
        if ! curl -fsSL -o "$archive_name" "$download_url"; then
            log_error "Download failed"
            cd - > /dev/null || cd "$HOME"
            rm -rf "$tmp_dir"
            return 1
        fi
    elif command -v wget &> /dev/null; then
        if ! wget -q -O "$archive_name" "$download_url"; then
            log_error "Download failed"
            cd - > /dev/null || cd "$HOME"
            rm -rf "$tmp_dir"
            return 1
        fi
    fi

    # Verify the archive before extracting or replacing any installed binary.
    # A missing or unverifiable checksum is a hard failure: this script is
    # commonly run through curl, so integrity must not be advisory.
    local checksums_url="https://github.com/$REPO/releases/download/${version}/checksums.txt"
    if command -v curl &> /dev/null; then
        if ! curl -fsSL -o checksums.txt "$checksums_url"; then
            log_error "Failed to download release checksums; refusing to install unverified binaries"
            cd - > /dev/null || cd "$HOME"
            rm -rf "$tmp_dir"
            return 1
        fi
    elif command -v wget &> /dev/null; then
        if ! wget -q -O checksums.txt "$checksums_url"; then
            log_error "Failed to download release checksums; refusing to install unverified binaries"
            cd - > /dev/null || cd "$HOME"
            rm -rf "$tmp_dir"
            return 1
        fi
    fi

    if ! grep -E "(^|[[:space:]*])${archive_name}$" checksums.txt > archive-checksum.txt; then
        log_error "Release checksums do not include $archive_name; refusing to install"
        cd - > /dev/null || cd "$HOME"
        rm -rf "$tmp_dir"
        return 1
    fi
    log_info "Verifying checksum..."
    if command -v sha256sum &> /dev/null; then
        if ! sha256sum -c archive-checksum.txt --quiet; then
            log_error "Checksum verification failed; refusing to install"
            cd - > /dev/null || cd "$HOME"
            rm -rf "$tmp_dir"
            return 1
        fi
    elif command -v shasum &> /dev/null; then
        if ! shasum -a 256 -c archive-checksum.txt --quiet; then
            log_error "Checksum verification failed; refusing to install"
            cd - > /dev/null || cd "$HOME"
            rm -rf "$tmp_dir"
            return 1
        fi
    else
        log_error "No SHA-256 verification tool found; refusing to install"
        cd - > /dev/null || cd "$HOME"
        rm -rf "$tmp_dir"
        return 1
    fi

    # Extract archive
    log_info "Extracting archive..."
    if ! tar -xzf "$archive_name"; then
        log_error "Failed to extract archive"
        cd - > /dev/null || cd "$HOME"
        rm -rf "$tmp_dir"
        return 1
    fi

    local install_dir
    install_dir=$(default_install_dir)

    # Install ox binary and bundled adapter binaries
    log_info "Installing to $install_dir..."
    for bin in "$BINARY" $ADAPTER_BINARIES; do
        if [[ ! -f "$bin" ]]; then
            # adapters may not exist in older releases — skip silently
            continue
        fi
        if [[ -w "$install_dir" ]]; then
            mv "$bin" "$install_dir/"
        else
            sudo mv "$bin" "$install_dir/"
        fi
        chmod +x "$install_dir/$bin"
        resign_for_macos "$install_dir/$bin"
    done

    LAST_INSTALL_PATH="$install_dir/$BINARY"
    log_success "$BINARY installed to $install_dir/$BINARY"

    cd - > /dev/null || cd "$HOME"
    rm -rf "$tmp_dir"
    return 0
}

# Check if Go is installed and meets minimum version
check_go() {
    if command -v go &> /dev/null; then
        local go_version=$(go version | awk '{print $3}' | sed 's/go//')
        log_info "Go detected: $(go version)"

        local major=$(echo "$go_version" | cut -d. -f1)
        local minor=$(echo "$go_version" | cut -d. -f2)

        if [ "$major" -eq 1 ] && [ "$minor" -lt 24 ]; then
            log_error "Go 1.24 or later is required (found: $go_version)"
            echo ""
            echo "Please upgrade Go:"
            echo "  - Download from https://go.dev/dl/"
            echo "  - Or use your package manager to update"
            echo ""
            return 1
        fi

        return 0
    else
        return 1
    fi
}

# Install using go install (fallback)
install_with_go() {
    log_info "Installing $BINARY and adapters using 'go install'..."

    # install ox and all bundled adapters in one go install invocation
    local packages="github.com/$REPO/cmd/ox@latest"
    for adapter in $ADAPTER_BINARIES; do
        packages="$packages github.com/$REPO/cmd/${adapter}@latest"
    done

    if go install $packages; then
        log_success "$BINARY and adapters installed via go install"

        local gobin
        gobin=$(go env GOBIN 2>/dev/null || true)
        if [ -n "$gobin" ]; then
            bin_dir="$gobin"
        else
            # GOPATH can list several directories; go install uses the first.
            local gopath
            gopath=$(go env GOPATH)
            bin_dir="${gopath%%:*}/bin"
        fi
        LAST_INSTALL_PATH="$bin_dir/$BINARY"

        # re-sign all binaries for macOS
        resign_for_macos "$bin_dir/$BINARY"
        for adapter in $ADAPTER_BINARIES; do
            resign_for_macos "$bin_dir/$adapter"
        done

        return 0
    else
        log_error "go install failed"
        return 1
    fi
}

# Build from source (last resort)
build_from_source() {
    log_info "Building $BINARY from source..."

    local tmp_dir
    tmp_dir=$(mktemp -d)

    cd "$tmp_dir"
    log_info "Cloning repository..."

    if git clone --depth 1 https://github.com/$REPO.git; then
        cd ox
        log_info "Building binaries..."

        # build ox and all bundled adapters
        local build_targets="./cmd/ox"
        for adapter in $ADAPTER_BINARIES; do
            build_targets="$build_targets ./cmd/${adapter}"
        done

        # Without -o, building several packages compiles them and discards
        # the binaries.
        if go build -o . $build_targets && [[ -f "$BINARY" ]]; then
            # Determine install location
            local install_dir
            if [[ -w /usr/local/bin ]]; then
                install_dir="/usr/local/bin"
            else
                install_dir="$HOME/.local/bin"
                mkdir -p "$install_dir"
            fi

            log_info "Installing to $install_dir..."
            for bin in "$BINARY" $ADAPTER_BINARIES; do
                if [[ ! -f "$bin" ]]; then
                    continue
                fi
                if [[ -w "$install_dir" ]]; then
                    mv "$bin" "$install_dir/"
                else
                    sudo mv "$bin" "$install_dir/"
                fi
                resign_for_macos "$install_dir/$bin"
            done

            log_success "$BINARY installed to $install_dir/$BINARY"
            LAST_INSTALL_PATH="$install_dir/$BINARY"

            cd - > /dev/null || cd "$HOME"
            rm -rf "$tmp_dir"
            return 0
        else
            log_error "Build failed"
            cd - > /dev/null || cd "$HOME"
            rm -rf "$tmp_dir"
            return 1
        fi
    else
        log_error "Failed to clone repository"
        rm -rf "$tmp_dir"
        return 1
    fi
}

# Report the install and exit. Succeeds only when running `ox` starts the
# binary just installed: an ox earlier on PATH would otherwise keep running
# while this script reports success.
finish_install() {
    local on_path
    on_path=$(command -v "$BINARY" 2>/dev/null) || true

    local install_dir
    install_dir=$(dirname "$LAST_INSTALL_PATH")
    local is_zsh=0
    local hooks_cannot_find_ox=0
    [[ "$(basename "${SHELL:-}")" == "zsh" ]] && is_zsh=1

    if [[ -z "$on_path" ]]; then
        # Writing ~/.zshenv puts ox where every zsh finds it,
        # so the install is done once the person opens a new terminal.
        if [[ $is_zsh -eq 1 ]] && add_zshenv_path "$install_dir"; then
            print_zshenv_added "$install_dir" || hooks_cannot_find_ox=1
        else
            log_error "$BINARY was installed to $LAST_INSTALL_PATH but is not in PATH"
            print_path_warning "$LAST_INSTALL_PATH"
            exit 1
        fi
    elif [[ ! "$on_path" -ef "$LAST_INSTALL_PATH" ]]; then
        log_error "Running '$BINARY' starts $on_path, not the $BINARY just installed at $LAST_INSTALL_PATH"
        echo "Remove that other $BINARY, or put $(dirname "$LAST_INSTALL_PATH") ahead of $(dirname "$on_path") on PATH."
        exit 1
    elif [[ $is_zsh -eq 1 ]] && ! in_default_hook_path "$install_dir"; then
        # The terminal finds ox, which proves nothing about hooks: a PATH set
        # only in ~/.zshrc, or a directory like /usr/local/bin that a hook
        # shell does not start with, is invisible to them (issue #1280). Keep
        # quiet when the file is off limits; the terminal works and doctor
        # reports it.
        if add_zshenv_path "$install_dir"; then
            if [[ $ZSHENV_WROTE -eq 1 ]]; then
                print_zshenv_added "$install_dir" || hooks_cannot_find_ox=1
            else
                # Nothing was written: hooks already find this ox, or the block
                # was already there. A line such as `[[ -o interactive ]] || return`
                # above that block still hides it from hooks, so ask again.
                warn_if_hook_shell_cannot_find_ox "$install_dir" || hooks_cannot_find_ox=1
            fi
        fi
    fi

    local version_output
    if ! version_output=$("$LAST_INSTALL_PATH" version 2>&1); then
        log_error "$LAST_INSTALL_PATH was installed but does not run: $version_output"
        exit 1
    fi

    # The binary runs, but a hook shell would not start it. Say so and fail:
    # a green "ready" with exit 0 hides that from scripts and from the user.
    if [[ $hooks_cannot_find_ox -eq 1 ]]; then
        log_error "$BINARY is installed at $LAST_INSTALL_PATH, but a non-interactive zsh does not run it yet. See the warning above."
        exit 1
    fi

    log_success "$BINARY is installed and ready!"
    echo ""
    echo "$version_output"
    echo ""
    echo "Get started:"
    echo "  New repo:"
    echo "    cd your-project"
    echo "    $BINARY login"
    echo "    $BINARY init"
    echo ""
    echo "  Existing repo (it has .sageox/ from a teammate or your other machine):"
    echo "    cd your-project"
    echo "    git pull"
    echo "    $BINARY login"
    echo "    $BINARY init    # sets up this machine; it changes no committed file"
    echo ""
    print_doctor_hint
    exit 0
}

# Main installation flow
main() {
    echo ""
    echo "SageOx (ox) Installer"
    echo ""

    log_info "Detecting platform..."
    local platform
    platform=$(detect_platform)
    log_info "Platform: $platform"

    # Try downloading from GitHub releases first
    if install_from_release "$platform"; then
        finish_install
    fi

    log_warning "Failed to install from releases, trying alternative methods..."

    # Try go install as fallback
    if check_go; then
        if install_with_go; then
            finish_install
        fi
    fi

    # Try building from source as last resort
    log_warning "Falling back to building from source..."

    if ! check_go; then
        log_warning "Go is not installed"
        echo ""
        echo "$BINARY requires Go 1.24 or later to build from source. You can:"
        echo "  1. Install Go from https://go.dev/dl/"
        echo "  2. Use your package manager:"
        echo "     - macOS: brew install go"
        echo "     - Ubuntu/Debian: sudo apt install golang"
        echo "     - Other Linux: Check your distro's package manager"
        echo ""
        echo "After installing Go, run this script again."
        exit 1
    fi

    if build_from_source; then
        finish_install
    fi

    # All methods failed
    log_error "Installation failed"
    echo ""
    echo "Manual installation:"
    echo "  1. Download from https://github.com/$REPO/releases/latest"
    echo "  2. Extract and move '$BINARY' to your PATH"
    echo ""
    echo "Or install from source:"
    echo "  1. Install Go from https://go.dev/dl/"
    echo "  2. Run: go install github.com/$REPO/cmd/ox@latest"
    echo ""
    exit 1
}

# Run unless sourced (the installer tests source it to call its functions).
# Piped through `curl | bash`, BASH_SOURCE is empty, so main still runs.
if [[ -z "${BASH_SOURCE[0]:-}" || "${BASH_SOURCE[0]}" == "$0" ]]; then
    main "$@"
fi
