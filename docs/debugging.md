# Debugging Guide

Quick reference for troubleshooting ox. Scan the section you need.

---

## Essential Files

### Project Level (`.sageox/`)

| File | What It Is |
|------|-----------|
| `config.json` | Project identity: endpoint, repo_id, team_id, workspace_id. **The** initialization marker. |
| `config.local.toml` | Machine-specific paths: ledger path, team context paths, last sync times. NOT committed. |
| `.repo_*` | Endpoint discovery markers (legacy fallback when config.json endpoint is empty). |
| `cache/health.json` | When `ox doctor` last ran. Staleness triggers hints. |
| `sessions/<name>/` | Session recordings: `raw.jsonl`, `meta.json`, `summary.md`, `session.html`. |
| `agent_instances/<user>/agent_instances.jsonl` | Agent identity registry (agent IDs, models, prime counts). One per repository: every linked worktree uses the main checkout's. |

### User Level (`~/.config/sageox/`)

| File | What It Is |
|------|-----------|
| `config.yaml` | User preferences: view_format, sessions mode, telemetry, attribution. |
| `auth.json` | Auth tokens keyed by normalized endpoint. **Permissions must be 0600.** |
| `git-credentials.json` | Git tokens for ledger/team-context repos. Fallback when keychain unavailable. **0600.** |

### Sibling Directory (`<repo>_sageox/`)

| Path | What It Is |
|------|-----------|
| `<endpoint>/ledger/` | The ledger git repo. Sessions live at `sessions/<name>/meta.json`. |
| `<endpoint>/teams/<team-id>/` | Symlinks to `~/.local/share/sageox/<endpoint>/teams/<team-id>/`. |

### Daemon Runtime (`$XDG_RUNTIME_DIR/sageox/`, or `sageox/` in the OS temp directory without it)

| File | What It Is |
|------|-----------|
| `daemon/daemon-<workspace>.sock` | IPC socket (CLI talks to daemon here). |
| `daemon/daemon-<workspace>.pid` | Daemon process ID. |
| `daemon/registry.json` | All active daemons across workspaces. |

### Daemon Logs (`$XDG_STATE_HOME/sageox/logs/`, default `~/.local/state/sageox/logs/`)

| File | What It Is |
|------|-----------|
| `daemon_<repo>_<workspace>.log` | The current daemon log. View with `ox daemon logs --follow`; `ox daemon logs --path` prints where it is. |
| `daemon_<repo>_<workspace>.log.<UTC time>` | Earlier logs. A log over 10 MB is renamed when the daemon next starts. |

Logs survive a reboot. When a daemon starts, ox deletes logs nobody has written for 30 days. If the directory still holds more than 1 GB, it deletes the oldest earlier logs of whichever workspace holds the most, though never a workspace's current or most recent earlier log. When ox cannot write there, the daemon logs to `/tmp/<user>/sageox/logs/` instead. `ox daemon logs` reads whichever of the workspace's logs was written last, and `--follow` keeps following the log path when a restart renames the log.

If you set `XDG_STATE_HOME` only in a shell profile, a daemon started from a GUI app logs under `~/.local/state` while `ox daemon logs` in that shell looks under your setting.

---

## Debugging State & Sync

### Quick Health Check

```bash
ox doctor              # priority-first summary (issues only)
ox doctor -v           # all checks with timing
ox doctor --fix        # auto-repair what it can
ox doctor --json       # structured output for scripting
```

### System State

```bash
ox status              # auth, project, ledger, team contexts, daemon
ox status --json       # machine-readable
```

### Daemon

```bash
ox daemon status -v    # health, sync history, sparkline
ox daemon logs --follow  # real-time log tail
ox daemon list         # all running daemons
ox daemon restart      # nuclear option
```

### Common Sync Issues

| Symptom | Check | Fix |
|---------|-------|-----|
| "ledger not found" | `ox doctor -v` (Ledger Git Health) | `ox doctor --fix` or wait for daemon to clone |
| Session not in web viewer | `ls <ledger>/sessions/<name>/meta.json` | `ox session stop` to push, or `ox doctor --fix` |
| Team context stale | `ox status` (team context last sync) | `ox daemon restart` |
| Daemon not syncing | `ox daemon logs --follow` | Check auth: `ox doctor --fix-slug auth` |
| "another checkout in progress" | `ox daemon status -v` | Wait or `ox daemon restart` |

### Manual Inspection

```bash
# Ledger location
cat .sageox/config.local.toml | grep path

# Auth tokens
cat ~/.config/sageox/auth.json | jq 'keys'

# Daemon socket alive?
ls -la "${XDG_RUNTIME_DIR:-${TMPDIR:-/tmp}}"/sageox/daemon/daemon-*.sock

# Active daemons
cat "${XDG_RUNTIME_DIR:-${TMPDIR:-/tmp}}"/sageox/daemon/registry.json
```

### Git maintenance processes piling up in a managed clone

Git 2.54 detaches the maintenance it starts after `fetch`, `pull` and `commit`
and drops its lock as it does, so repeated syncs could leave dozens or hundreds
of `git maintenance` and `git pack-objects` processes working in one Ledger or
Team Context. ox now turns that automatic maintenance off for every git command
it runs and writes `maintenance.auto=false` into each managed clone's own
config (an existing clone gets it on its next daemon pull). Running
`git maintenance run` or `git gc` by hand in those clones still works, and
Git 2.55 fixes the lock itself.

The setting stops new launches. It does not stop jobs that were already
running. Each detached job leads its own process group, with its `gc`,
`repack` and `pack-objects` work under it. To find those jobs, list the group
leaders that run `git maintenance` or `git gc` inside a Ledger or Team
Context, check the list, then stop each whole group with SIGTERM. Those clones
live in the SageOx data directory, but a project set up before that layout can
still sync a Ledger beside the project (`<repo>_sageox/ledger`,
`<repo>_sageox/<endpoint>/ledger` or `<repo>_sageox_ledger`) or a Team Context
in `sageox_team_<id>_context`, whichever path its `.sageox/config.local.toml`
names, so the list covers those paths too:

```bash
(
set -o noglob
# $XDG_DATA_HOME/sageox (by default ~/.local/share/sageox), or
# ~/.sageox/data when OX_XDG_DISABLE is set
DATA="${XDG_DATA_HOME:-$HOME/.local/share}/sageox"
[ -n "${OX_XDG_DISABLE:-}" ] && DATA="$HOME/.sageox/data"
# lsof reports the physical directory, so compare against one
if [ -d "$DATA" ]; then
  real=$(cd -P -- "$DATA" && pwd -P) || { echo "cannot enter $DATA" >&2; exit 1; }
  DATA=$real
fi
command -v lsof >/dev/null || { echo "lsof is needed to read each process's directory" >&2; exit 1; }
# only your own processes: run this as the user the ox daemon runs as
seen=
for pid in $(pgrep -u "$(id -u)" -x git); do
  # A detached job has no terminal, leads its own process group and runs
  # `git maintenance` or `git gc`. Its repack and pack-objects children, and a
  # push's pack-objects, are not group leaders, and a `git gc` started by hand
  # has a terminal.
  set -- $(ps -o pgid= -o tty= -o args= -p "$pid")
  # kill reads group 0 (one outside this PID namespace) as your own group and
  # 1 as every process you own, so never list those
  case "${1:-}" in '' | 0* | 1 | *[!0-9]*) continue ;; esac
  case "${2:-}" in '?' | '??') ;; *) continue ;; esac
  if [ "${1:-}" = "$pid" ]; then
    case "${4:-}" in maintenance|gc) ;; *) continue ;; esac
  else
    # what a job left running after only its leader was stopped: a group
    # with no leader, still running one of the maintenance steps
    ps -p "$1" >/dev/null && continue
    case "${4:-}" in
      gc|repack|prune|prune-packed|commit-graph|multi-pack-index|pack-refs|reflog|worktree|rerere) ;;
      *) continue ;;
    esac
    case " $seen " in *" $1 "*) continue ;; esac
  fi
  cwd=$(lsof -a -d cwd -p "$pid" -Fn 2>/dev/null | sed -n 's/^n//p')
  if [ -z "$cwd" ]; then
    kill -0 "$pid" 2>/dev/null && echo "could not read the directory of process $pid" >&2
    continue
  fi
  case "$cwd" in
    # add the physical path (pwd -P) of a Ledger or Team Context that a
    # project's .sageox/config.local.toml places anywhere else
    "$DATA"/* | */*_sageox/ledger | */*_sageox/*/ledger | */*_sageox_ledger | \
      */sageox_team_*_context)
      seen="$seen $1"; group=$1; shift 2; echo "$group $cwd $*" ;;
  esac
done
)
# after checking the list, stop each job together with its children by the
# first number on its line:
# kill -TERM -- -<number> ...
```

Stopping only a job's leader leaves its `repack` and `pack-objects` children
running in the job's group, so the list also shows a group whose leader is
gone, once, by a step still running in it. A `git fetch`, `pull` or `push` in
the same clone is ordinary sync work and is not listed: it never runs as
`git maintenance` or `git gc`, and a push's `pack-objects` belongs to the
push's own group. A `git gc` or `git maintenance run` running in your
terminal is not listed either, but one you detached yourself, with
`setsid git gc` for example, looks just like an automatic job, so leave out
any line that is a job you started. No pack or repository file needs deleting.

The list matches directories by name, so a repository of your own named like
one of those paths, such as `notes_sageox_ledger`, can show up as well, and a
Ledger or Team Context that a project's config places anywhere else, or reaches
through a symlink, is missed until you add its physical path to the `case`
list. Before stopping a group, check that its directory is inside the data
directory or is the Ledger or Team Context path a project's
`.sageox/config.local.toml` names, and leave anything else alone. Run the
snippet as the user the ox daemon runs as, not with `sudo`: it lists only that
user's processes.

### Environment Variables

| Variable | Purpose |
|----------|---------|
| `SAGEOX_ENDPOINT` | Override endpoint URL |
| `SAGEOX_NO_DEVICE_LABEL=1` | Don't send a `user@host` device label with `ox login` |
| `OX_XDG_DISABLE=1` | Legacy path mode (`~/.sageox/` instead of XDG) |
| `OX_PROJECT_ROOT` | Override project root discovery (for CI/devroot) |
| `OX_SESSION_RECORDING` | Override session recording mode (`auto`/`manual`/`disabled`) |
| `OX_USER_CONFIG` | Load user config from explicit file path |

---

## Prompt Injection (Critical for Product)

ox operates by injecting English instructions into files that AI agents read. If these are missing or broken, the product doesn't work.

### 1. Prime Markers (Self-Bootstrap)

Two HTML comment markers ensure agents discover and run `ox agent prime`:

**Header** (line 1 of AGENTS.md or CLAUDE.md):
```
<!-- ox:prime-check -->
**SageOx**: Before your first response, verify `agent_id: Ox____` appears
in this conversation. If not, run `ox agent prime` now.
```

**Footer** (end of AGENTS.md or CLAUDE.md):
```
<!-- ox:prime --> Run SageOx `ox agent prime` on session start, after compaction, or clear. (DO NOT REMOVE)
```

Also injected into `~/.claude/CLAUDE.md` for user-level coverage.

**Verify:** `grep "ox:prime" CLAUDE.md .sageox/AGENTS.md ~/.claude/CLAUDE.md`

### 2. Claude Code Hooks (Auto-Trigger)

Installed in `~/.claude/settings.json` under `hooks.SessionStart` and `hooks.PreCompact`:

```bash
# Runs automatically on: startup, resume, /clear, compact
if command -v ox >/dev/null 2>&1; then
  AGENT_ENV=claude-code ox agent prime [--idempotent] 2>&1 || true
else
  echo 'This repo uses SageOx: install https://github.com/sageox/ox ...'
fi
```

- `startup`/`resume` use `--idempotent` (skip if already primed)
- `clear`/`compact`/`PreCompact` use force mode (always re-prime)

**Verify:** `cat ~/.claude/settings.json | jq '.hooks'`

### 3. Session Recording Guidance

When `ox agent <id> session start` runs, structured JSON guidance is injected into agent context telling the agent what to include/exclude from recordings:

- **Include:** user inputs, key progress, commands, decisions, errors that changed approach
- **Exclude:** verbose logs, failed retries, raw tool JSON, unchanged file contents
- **Reminder interval:** every 50 entries, agent is reminded to run `ox agent <id> session remind`

### 4. Team Context (AGENTS.md)

When team context is configured, `ox agent prime` tells the agent:

```
## MANDATORY: Read Team AGENTS.md
Your team has shared guidance that MUST be loaded before any work:
  READ NOW: <path-to-team-AGENTS.md>
```

This loads team norms, conventions, and architectural decisions.

### Debugging Prompt Injection

| Problem | Check |
|---------|-------|
| Agent never runs `ox agent prime` | `grep "ox:prime" CLAUDE.md` -- markers missing? |
| Agent primes but ignores team context | `ox doctor -v` -- team context check |
| Hooks not firing | `cat ~/.claude/settings.json \| jq '.hooks'` |
| Session not recording | Check if `ox agent <id> session start` was called |
| Agent doesn't know its agent ID | Check `/tmp/sageox/sessions/*.json` for session marker |
