# ADR-008: Privacy

> ⚠️ **INTERNAL AND ASPIRATIONAL — do not hand this document to a customer as
> a description of the shipped product.** It mixes real, shipped behavior
> with commitments and CLI surfaces that were never built. The document
> below is retained unmodified; the checklist immediately following this
> banner (added 2026-09-10, bead ox-6p5y.14) is the correction layer —
> read it first, then treat every claim below it as unverified until you've
> checked it against the cited code.

**Status:** Accepted (aspirational in parts — see banner and checklist above)
**Date:** 2025-12-22
**Deciders:** SageOx Engineering
**Amended:** 2026-10-31 — signed-in production usage names the SageOx person, with per-event UUIDs and raw murmur-list facts (see the 2026-10-31 addendum); 2026-09-27 — usage events also go to PostHog, keyed by a persistent install ID and tagged with the repository's and team's SageOx IDs (see "Addendum (2026-09-27): PostHog usage events" at the end); 2026-09-30 — the plan-review commands say how they ended (D7 in that addendum)

## Implementation status (added 2026-09-10)

Audited against the code as of this annotation. Anything not listed here and
not contradicted below should still be independently verified before it is
repeated to a customer — this checklist covers what one audit pass found,
not an exhaustive line-by-line reconciliation.

| Claim in this ADR | Status |
|---|---|
| `ox telemetry off` / `ox telemetry status` / `ox telemetry on` | **Not implemented.** No `ox telemetry` subcommand exists. The real control is `ox config set telemetry off\|on` (`cmd/ox/config_settings.go`'s `"telemetry"` catalog entry, backed by `UserConfig.TelemetryEnabled` in `internal/config/user_config.go`). |
| `~/.config/sageox/telemetry.json` state file, `{"enabled": ..., "disabled_at": ...}` | **Does not exist.** The opt-out is a field (`telemetry_enabled`) in the ordinary user config file, `~/.config/sageox/config.yaml` — no dedicated telemetry state file, no `disabled_at` timestamp. |
| `ox init --offline` | **Not implemented.** `ox init` has no `--offline` flag today. |
| `ox deregister` | **Not implemented.** No such command exists. |
| First-run telemetry notice ("ox collects anonymous usage telemetry...") | **Implemented 2026-09-27, with different text; revised 2026-10-31.** A three-line notice goes to stderr once per notice version (the `telemetry_notice_v2_shown` flag, so people who saw the earlier notice see the new one; see the 2026-10-31 addendum), the first time a person runs ox at a terminal; AI coworker transcripts and `--json` output never get it (`showTelemetryNoticeOnce` in `cmd/ox/telemetry_posthog.go`). It points to `ox config get telemetry`, since `ox telemetry` does not exist. |
| Quarterly transparency report | **Not implemented.** Never published. |
| "What We NEVER Collect" table: **Machine identifiers** | **Inaccurate as written.** `internal/telemetry/types.go`'s `Event.RepoID` is sent on every telemetry event — a per-repository identifier that lets events be correlated over time for that repo. It is not a hardware ID, but the table's blanket "machine identifiers: never" reads stronger than what the code actually does. Since 2026-09-27, PostHog events also carry a persistent random install ID and, inside an initialized repository, its repo and team IDs; see the addendum. |
| **Precedence:** "Config file > Environment variable > Default" | **Backwards.** `internal/telemetry/client.go`'s `NewClient` checks `DO_NOT_TRACK` and `SAGEOX_TELEMETRY` **before** falling back to the config file — env wins, not config. |
| `export SAGEOX_TELEMETRY=0` / `=1` | **Wrong values.** The real check is `strings.EqualFold(os.Getenv("SAGEOX_TELEMETRY"), "false")` — only the literal string `false` (any case) disables telemetry. Setting `SAGEOX_TELEMETRY=0` as this ADR instructs does **not** disable anything; it silently falls through to the config file. |
| `ox cache clear` / `ox cache clear --user` | **Not implemented.** No `ox cache` command exists. |
| `ox config set check_updates false` (Privacy Summary Matrix) | **Not a real setting.** No `check_updates` key exists in the config catalog. |
| Local event queue location | Not named in the ADR's prose; the real path is project-local `.sageox/cache/telemetry.jsonl`, flushed lazily (`internal/telemetry/file_queue.go`), not the batched-in-memory-only picture the Data Flow diagram implies. |

What the audit did **not** find contradicted: the opt-out itself works (env
and config both genuinely gate export, just not in the order written above);
telemetry payloads do not include file contents, file paths, command
arguments, or git history, matching the "What We NEVER Collect" table apart
from the RepoID row above; and §6 (Auth Session Metadata / device label,
`SAGEOX_NO_DEVICE_LABEL=1`) is accurate and implemented as described.

## Context

Privacy is foundational to `ox`. Users trust us with visibility into their infrastructure, development patterns, and team workflows. This trust must be earned and maintained.

**User spectrum:**
- Individual developers wanting convenience
- Privacy-conscious users who minimize data sharing
- Enterprises with strict data residency requirements
- Air-gapped environments with zero external communication

**Related ADRs:**
- [ADR-006: Offline Mode](006-offline-mode.md) - Privacy via no network
- [ADR-009: Repo Salt Security](009-repo-salt-security.md) - Identity isolation

## Decision

Adopt a **privacy-first architecture** with these principles:

1. **Local by default**: Process data locally whenever possible
2. **Explicit consent**: Cloud features require opt-in registration
3. **Minimal collection**: Only what's needed, nothing more
4. **Easy opt-out**: Single commands to disable any data sharing
5. **Transparency**: Document exactly what we collect and why

---

## Privacy Domains

### 1. Telemetry

Implement **opt-out telemetry** with transparent data collection and strict minimization.

#### Telemetry Principles

1. **Minimal collection**: Only what's needed to improve the product
2. **No PII**: Never collect names, emails, file contents, secrets
3. **Transparent**: Document exactly what's collected
4. **Easy opt-out**: Single command to disable completely
5. **Local-first**: Aggregate locally, transmit summaries

#### What We Collect

| Data | Purpose | Example |
|------|---------|---------|
| Command name | Usage patterns | `ox review` |
| Success/failure | Reliability | `exit_code: 0` |
| Duration | Performance | `1.2s` |
| ox version | Compatibility | `0.8.0` |
| OS/arch | Platform support | `darwin/arm64` |
| Agent detected | Integration usage | `claude-code` |
| Error type | Bug fixing | `config_parse_error` |

#### What We NEVER Collect

| Data | Why Excluded |
|------|--------------|
| File contents | Privacy, secrets |
| File paths | May contain usernames, project names |
| Command arguments | May contain secrets |
| Environment variables | Secrets |
| Git history | Code/IP |
| API responses | Team data |
| IP addresses | PII |
| Machine identifiers | Tracking |

#### Anonymization

```go
// internal/telemetry/event.go
type Event struct {
    Timestamp   time.Time // Rounded to hour
    Command     string    // e.g., "review"
    Duration    int       // Milliseconds
    Success     bool
    OxVersion   string
    OS          string    // e.g., "darwin"
    Arch        string    // e.g., "arm64"
    Agent       string    // e.g., "claude-code" or ""
    ErrorType   string    // Categorized, not raw message
    SessionID   string    // Random per-session, not persisted
}
```

**Session ID:** Generated fresh each `ox` invocation, not stored, not linkable across sessions.

#### Opt-Out Mechanisms

```bash
# Disable telemetry (immediate, permanent)
ox telemetry off

# Verify status
ox telemetry status

# Re-enable
ox telemetry on
```

**Storage:** `~/.config/sageox/telemetry.json`
```json
{
  "enabled": false,
  "disabled_at": "2025-12-22T00:00:00Z"
}
```

**Environment variable override:**
```bash
export SAGEOX_TELEMETRY=0  # Disable
export SAGEOX_TELEMETRY=1  # Enable (if not disabled in config)
```

**Precedence:** Config file > Environment variable > Default (enabled)

#### Enterprise Controls

For teams that prohibit telemetry:

1. **User-level disable**: Individual opt-out
2. **Project-level disable**: `.sageox/config.json`
   ```json
   {
     "telemetry": false
   }
   ```
3. **Network block**: Telemetry endpoint can be blocked at firewall
4. **Air-gap**: No network = no telemetry (obviously)

#### Data Flow

```
┌─────────────────────────────────────────────────────────────┐
│                    ox command execution                      │
└─────────────────────────────────┬───────────────────────────┘
                                  │
                                  ▼
┌─────────────────────────────────────────────────────────────┐
│                 Local Event Buffer                           │
│  - Batched (up to 10 events or 5 minutes)                   │
│  - Stored in memory only                                     │
└─────────────────────────────────┬───────────────────────────┘
                                  │
                                  ▼
                    ┌─────────────────────────┐
                    │  Telemetry enabled?     │
                    └────────────┬────────────┘
                                 │
              ┌──────────────────┴──────────────────┐
              ▼                                     ▼
      ┌──────────────┐                      ┌──────────────┐
      │     YES      │                      │      NO      │
      │  Send batch  │                      │   Discard    │
      └──────────────┘                      └──────────────┘
              │
              ▼
┌─────────────────────────────────────────────────────────────┐
│              SageOx Telemetry Endpoint                       │
│  POST /api/v1/telemetry                                     │
│  - TLS encrypted                                            │
│  - No cookies/tracking                                      │
│  - 202 Accepted (fire-and-forget)                          │
└─────────────────────────────────────────────────────────────┘
```

#### Data Retention

| Data | Retention | Justification |
|------|-----------|---------------|
| Raw events | 30 days | Debugging, recent analysis |
| Aggregated stats | 2 years | Trend analysis |
| Error patterns | 90 days | Bug fixing window |

**Deletion:** Users can request deletion via support (we have no user ID to self-serve).

#### Compliance

| Regulation | Compliance Method |
|------------|-------------------|
| GDPR | No PII, easy opt-out, deletion on request |
| CCPA | Same as GDPR |
| SOC 2 | Documented collection, access controls |

#### Transparency Report

We commit to publishing:
- What telemetry we collect (this document)
- Aggregate usage statistics (quarterly blog post)
- Any changes to telemetry (changelog)

## Consequences

### Positive
- Product improvement driven by real usage data
- Bug detection through error pattern analysis
- Feature prioritization based on actual usage
- Performance monitoring across platforms

### Negative
- Some users will disable (less data)
- Anonymization limits analysis depth
- Cannot correlate events across sessions
- Enterprise adoption friction

### Tradeoffs Accepted

| We Chose | Over | Because |
|----------|------|---------|
| Opt-out | Opt-in | Higher data quality, industry standard |
| No PII | Richer profiles | Privacy-first, GDPR compliance |
| Session-only IDs | Persistent IDs | No tracking, simpler compliance |
| Batched sends | Real-time | Lower overhead, better UX |

## Implementation Notes

### Failure Handling

```go
func sendTelemetry(events []Event) {
    // Fire-and-forget: never block user
    ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
    defer cancel()

    resp, err := http.Post(telemetryURL, events)
    if err != nil {
        // Silently discard - telemetry is best-effort
        return
    }
    // Don't care about response beyond 2xx
}
```

### First-Run Notice

On first `ox` invocation, display:
```
ox collects anonymous usage telemetry to improve the product.
Run 'ox telemetry off' to disable. See 'ox telemetry --help' for details.
```

Display once, then store flag in config.

### Audit Logging

For `--dangerously-skip-security` flag usage:
- Always logged locally (even if telemetry disabled)
- Location: `~/.config/sageox/audit.log`
- Retention: 90 days
- Purpose: Security incident investigation

---

### 2. Local Caching

**What's cached:**
- Team guidance (conventions, patterns)
- Cloud provider version limits
- Signed prompts for offline use

**Privacy properties:**
- Cached in `.sageox/offline/` (project-local)
- User-level cache in `~/.config/sageox/cache/`
- Never contains code or file contents
- Automatically expires (see [ADR-006](006-offline-mode.md))

**User control:**
```bash
ox cache clear          # Remove all cached data
ox cache clear --user   # Remove user-level cache
```

---

### 3. Cloud Registration

**Opt-in only:** Cloud features require explicit `ox init` (without `--offline`).

**What's shared on registration:**
| Data | Purpose |
|------|---------|
| Repo ID (derived from salt) | Unique identifier |
| Git remote URL | Team association |
| ox version | Compatibility |

**What's NOT shared:**
- Code, commits, or file contents
- Developer identities
- Local file paths
- Environment variables

**Deregistration:**
```bash
ox deregister           # Remove from SageOx cloud
ox init --offline       # Re-init without cloud
```

---

### 4. Prompt Injection

When `ox` injects prompts into coding agents:

**Privacy guarantees:**
- Prompts are signed (see [ADR-005](005-signed-prompts.md))
- No user data embedded in prompts
- Prompts are generic + team conventions (not user-specific)

**What agents see:**
- Team coding conventions
- Infrastructure patterns
- Review checklists

**What agents DON'T see (from ox):**
- User identity
- Other users' activity
- Cross-repo information

---

### 5. Privacy Mode

For maximum privacy:

```bash
# Initialize without any cloud connection
ox init --offline

# Disable telemetry
ox telemetry off

# Use only bundled (signed) prompts
ox --offline review
```

**Result:**
- Zero network requests to SageOx
- All processing local
- Bundled prompts only (no personalization)
- No usage data transmitted

---

### 6. Auth Session Metadata

`ox login` sends a **device label** — `user@host`, e.g. `ryan@laptop` —
with the device-flow token exchange. It is stored against the PAT and shown
in `/settings/security` so a user can tell their laptop from their
devcontainer from their CI runner when deciding which session to revoke.

**This is deliberately outside the "What We NEVER Collect" rule above**, and
the distinction is the scope of that rule, not an exception to it:

| | Telemetry (§1) | Device label |
|---|---|---|
| Audience | SageOx, aggregated across users | The user, on their own account page |
| Purpose | Product analytics | Identifying a credential to revoke |
| Identity | Deliberately anonymous | Already authenticated — the server knows who |
| Risk of a machine id | **Correlates an anonymous user's sessions** | Low; identity is already established, so it adds no linkability |

A stable machine identifier is banned in telemetry precisely because it
de-anonymizes an otherwise anonymous stream. That hazard does not exist for
metadata attached to a credential the user is knowingly creating, stored on
their own account, and displayed back to them. Every comparable product
(GitHub, Google, 1Password, Slack) ships this, because the alternative is a
device list of indistinguishable rows and no safe way to revoke one.

**Be precise about what it contains.** The label is `user@host`, where `user`
is the **local OS account name**. So it identifies the machine *and* the
account on it — which for a single-user laptop is a person. It is not
anonymous, and this section does not claim otherwise.

What makes that acceptable here, and not in telemetry, is that the request is
already authenticated: the server knows exactly who is logging in before the
label arrives. The label therefore reveals nothing about *identity* it did not
already have; it only adds *which device*. The residual disclosure is the local
account name itself — e.g. that `r.snodgrass` rather than `ryan` is the account
on this host — which is why the opt-out exists and why the hostname is reduced
to its first DNS label.

**Opt-out**, per principle 4:

```bash
SAGEOX_NO_DEVICE_LABEL=1 ox login
```

The field is `omitempty`, so opting out makes the request byte-identical to
what ox sent before device labels existed.

**Data minimization applied:**
- Only the first DNS label of the hostname (`laptop`, not
  `laptop.corp.internal`) — the domain identifies an employer far more than
  it identifies a machine.
- The OS account name, not a git-config or profile name.
- Allowlisted to `[A-Za-z0-9._-]`, truncated to 32 (user) + 63 (host).
- Never a local machine id — such a value would be an
  HMAC key, and transmitting it would leak a local secret.

---

## Privacy Summary Matrix

| Feature | Data Transmitted | Opt-out Method |
|---------|------------------|----------------|
| Telemetry | Anonymous usage stats | `ox telemetry off` |
| Cloud registration | Repo ID, remote URL | `ox init --offline` |
| Guidance sync | None (download only) | `--offline` flag |
| Prompt delivery | None (download only) | `--offline` flag |
| Version check | ox version, OS | `ox config set check_updates false` |
| Device label (`ox login`) | `user@host` — local OS account + short hostname, shown only to that user | `SAGEOX_NO_DEVICE_LABEL=1` |

---

## Addendum (2026-09-27): PostHog usage events

**Decided by:** Madhur Shrimal, 2026-09-27. Amends §1 (Telemetry) and the "Session-only IDs over persistent IDs" tradeoff, for PostHog events only.

### Context

The SageOx telemetry endpoint (`/api/v1/telemetry`) labels each event with a random ID minted per invocation, as this ADR decided. That supports counting commands, but not the questions product analytics exist to answer: how many installs are active, whether they come back, where setup stalls, and which teams use ox. The first three need an ID that stays the same for an install; the last needs the team. SageOx already uses PostHog for server-side feature flags.

### Decision

- **D1.** ox sends one PostHog event, `ox command run`, per command. Only release builds send: the project key and host are set by ldflags in `.config/goreleaser.yml`, and every other build leaves them empty.
- **D2.** Events are keyed by an install ID: a random UUID saved as `client_id` in ox's config directory on first use, and read back by the CLI and the daemon on every later run (`config.InstallID`). It is not derived from the hardware, the OS account, or the SageOx account. `SAGEOX_CLIENT_ID` overrides it; deleting the file gives the next run a new ID. The SageOx endpoint keeps its per-invocation IDs.
- **D3.** An event creates no PostHog person profile (`$process_person_profile: false`), turns off GeoIP (`$geoip_disable: true`), and carries only: the command path, the names of the flags given, success, exit code, an error category (one of the kinds in `internal/errkind`: interrupted, auth, not_logged_in, not_initialized, version_unsupported, daemon, timeout, network, usage, checks_failed, other), which failure it was, named without any value from its message (the first line of the message's wording in ox's source, before values are filled in; the `ox doctor` check categories that failed; or the Go type of the underlying error, with the operating system's description when it is an OS error), duration, ox version, OS, CPU architecture, whether a person, an AI coworker, or CI ran it (and which AI coworker), whether the repository is initialized, the ephemeral-mode reason, and, inside an initialized repository, its `repo_id` and `team_id` from `.sageox/config.json`. It never carries argument or flag values, paths, values from an error message, the team's name, or the endpoint URL.
- **D4.** Commands that run automatically are not sent: coding-agent hooks other than SessionStart and SessionEnd, the git credential helper, git hooks, and any ox started by another ox (a hook running prime or a local query, sync starting the daemon). Each ox sets `OX_STARTED_BY_OX` for the processes it starts.
- **D5.** Sending never delays or alters the command. At exit, ox starts a detached copy of itself that posts the event and gives up after 10 seconds. At most four senders run at once; when all four are busy (for example, on a network that silently drops packets to PostHog) the event is dropped. Builds without a PostHog key skip the event entirely, and a failure while capturing is recovered and ignored.
- **D6.** The existing opt-outs cover these events: `ox config set telemetry off`, `DO_NOT_TRACK=1`, and `SAGEOX_TELEMETRY=false`. They are checked again when the command ends, so turning telemetry off does not report itself. The first-run notice this ADR promised now ships (see the status table).
- **D7.** (Added 2026-09-30, by Madhur Shrimal.) Two commands exit 0 however they end, so their event also says how they ended — an addition to D3's list for these two commands only. `plan review` carries `review_outcome`: `approved` (a reviewer approved the plan in the browser), `idle` (the session timed out), `closed` (interrupted), `reused` (a review server for the plan was already running), or `static` (the page was exported to a file instead of served: `--no-serve`, no display, or no free port). A served session also carries the `rounds`, `items`, and `highlights` (items commenting on selected words) that reviewers submitted during it. `plan review await` carries `await_status`: `feedback`, `approved`, or `timeout`. These are counts and fixed words: no plan name, no reviewer name, nothing a reviewer wrote. Context: on 2026-09-30 PostHog held 3 `plan review` runs and 5 `plan review await` runs in the previous 30 days, every one a success; nothing showed whether a review got feedback or was abandoned.

### Consequences

- Active installs, retention, and setup funnels become measurable per install, and usage per repository and team.
- The events are pseudonymous, not anonymous. The repository and team IDs mean nothing to PostHog, but SageOx can map them to a team, and for a one-person team, to a person. No names, emails, or login details are sent.
- An environment that does not keep ox's config directory, such as a fresh container, gets a new ID each time. The `actor` and `ephemeral` properties let those events be filtered out.
- "IP addresses: never" now depends on the PostHog project's IP data capture setting being "discard". Every request necessarily reaches PostHog from the client's IP.
- The privacy policy should name PostHog as a processor of usage data.

### Alternatives considered

- **posthog-go inside the command.** It sends from a background timer, so a command that exits first loses the event unless it waits in `Close()`. Measured 2026-09-24: at least 100 ms per command, about 190 ms counting a fresh HTTPS round trip to PostHog, and 10.1 s on a network that silently drops the connection. Rejected.
- **Relaying through the SageOx endpoint.** Least client code, but it makes PostHog depend on the SageOx backend. Rejected, because PostHog was wanted as an independent destination.
- **Identifying logged-in users.** It would make these events personal and needs a policy decision. Deferred.
- **Hashing the repository and team IDs.** They are already opaque outside SageOx, and SageOx could hash its own IDs to join them, so a hash would hide them from no one. Rejected.
- **PostHog group analytics (`$groups`).** A paid add-on that does not apply to events without a person profile. Breaking events down by the `team_id` property counts usage per team without it. Not used.

ADR-027 (consultation-attribution privacy) governs who-read-what data in the Ledger. These events carry no Ledger content and no reader identity, so it is unaffected.

### References

- `internal/config/install_id.go`: the install ID
- `internal/telemetry/posthog.go`: capture and the detached sender
- `cmd/ox/telemetry_posthog.go`: what an event contains, the skip list, and the first-run notice
- `cmd/ox/telemetry_posthog_e2e_test.go`: a release-style build reporting commands under one install ID and honoring `DO_NOT_TRACK`
- `cmd/ox/plan_review.go` (`reportReviewSession`) and `cmd/ox/plan_review_await.go` (`emitAwait`): the outcome properties of D7, recorded through `cli.Context.SetOutcome`


## Addendum (2026-10-31): Person, actor and event identity

**Decided by:** Scott ("option 1"). Amends D2 and D3 of the PostHog addendum.

This also supersedes that addendum's "No names, emails, or login details"
statement and its deferral of identifying logged-in users. Names and emails
remain excluded; signed-in production events now carry the SageOx user ID.

- **D2 amended.** Events from signed-in production accounts use the person's
  SageOx user ID as `distinct_id` and `user_id`. Every event also carries
  `install_id`, the existing random `client_id`. Signed-out, team-token,
  environment-token and non-production runs keep the install as `distinct_id`
  without `user_id`. Identity lookup is local and makes no network request.
  The person is read when the command starts, so `ox logout` names who logged
  out; `ox login`, and a command that picks another endpoint mid-run, read it
  when they end.
  Deleting `client_id` changes the install ID, not the signed-in person ID.
- **D3 amended.** The closed property list also includes `user_id`, `install_id`,
  `cli_version`, `env` (`production` or `test`), `surface` (`cli`), `cli_actor`,
  `event_version`, `murmur_count` and `newest_murmur_at`. `actor` uses `person`,
  `ai_coworker` or `ci`; `cli_actor` retains `human`, `agent` or `ci` for
  existing dashboards. Murmur-list facts contain only the count matched in the
  window (before `--limit`) and the newest UTC RFC 3339 instant, never content,
  topic or author.
- Each event has its own UUID and UTC capture timestamp. A caller may supply
  both to preserve an occurrence during replay. Command capture remains after
  the command returns: start time is the end timestamp minus `duration_ms`.
- The allowed event names also include `context.used` and `murmur.published`;
  their senders are added separately. Their property lists are below.
- Events still create no person profile (`$process_person_profile: false`),
  disable GeoIP (`$geoip_disable: true`), and carry no email, name, path,
  prompt, token, free-text argument values or free text (an argument is sent
  only as an exact SageOx ID or one of the fixed values listed here). Product usage is not gated by
  marketing-site consent or region. The existing telemetry switches and
  `DO_NOT_TRACK=1` still stop collection.
- The updated notice is shown once to people who saw the earlier notice,
  using the versioned `telemetry_notice_v2_shown` flag.

Session metadata synced to the Ledger also starts carrying the filled-in
SageOx user ID (for a login stored before this change, read from the access
token's `usr_` subject until the next sign-in). That is the intended repair to identity loading, separate
from the PostHog property contract.

### Clarification (2026-11-01): Context use and murmur publication

The two event names approved above now have CLI senders. They use the same
person rule, telemetry switches and detached sender as `ox command run`.
They create no person profile, disable GeoIP, make no retries and drop an
event when all sender slots are occupied. A failed capture never changes
the command's output or exit code.

- `context.used` is sent after a successful context-use trace append. Its
  closed property list is `ref` (optional), `ref_type`, `evidence` (`reported`
  or `none`), `session_id` (only while a SageOx recording is active: the
  recording's ID), `agent_type`, and optional `repo_id` / `team_id`.
  `ref` is included only for an exact canonical SageOx conversation,
  recording or plan ID; paths, URLs and free-text slugs are excluded.
  `ref_type` is empty, `session`, `discussion`, `doc`, `file`, `murmur`,
  `plan`, `kb` or `other`. Unknown types become `other`. Titles, aliases,
  URLs and the reader's `--why` text are never sent.
  No `context.used` is sent while the recording is paused (ADR-020): pause
  is fail-closed, and an event key derived from the session ID could be
  re-linked once the session is published. While `session_publishing` is
  manual (resolved now, or recorded when the session started), the event
  omits `session_id`, so a held session is never named to the server. A
  recording without a session ID (started by an older ox) also omits
  `session_id`.
- `murmur.published` is sent after a successful IPC hand-off or outbox
  write. Its closed property list is `murmur_id`, `importance`, `scope`,
  optional `team_id` and `topic`. The allowed topics are `general`, `wip`,
  `lint`, `architecture` and `conflict`; every other value becomes `other`.
  Murmur text, files and principal details are never sent.
- Both events also carry `actor`, `cli_actor`, `surface: cli`, `env` and
  `event_version: 1`, plus the sender's existing `install_id`, optional
  `user_id`, `cli_version`, `$lib`, `$lib_version`, `os`, `arch`,
  `$process_person_profile` and `$geoip_disable` properties.
- The fixed UUIDv5 namespace is `6d8961b7-070a-585f-aeae-ae2b06ad2ce1`
  (UUIDv5 of the URL namespace and `https://sageox.ai/ox/telemetry`).
  Context-use occurrence names are `session_id:occurrence_seq`; the
  occurrence ordinal is persisted under a file lock independently of the
  existing turn `seq`. A trace without a recording retains a random session
  scope until that cache trace is removed; that scope keys the event UUID
  only and is never sent as `session_id`. Murmur occurrence names are the
  murmur ID. Both use the stored occurrence timestamp on replay. PostHog
  collapses a replay only when the distinct ID also matches, and the person
  ID is resolved at send time: a replay after signing in or out is counted
  again in PostHog. The layer dedupes on the UUID alone.

This fills in the already-approved event names and preserves the existing
no-free-text promise. The notice's wording now includes context use and
murmur publication; its version remains unchanged.

### Clarification (2026-12-17): Unrecorded-session counts

A hook that cannot find ox records nothing and sends nothing, so ox counts
those sessions afterwards. `session.coverage` follows the person rule,
telemetry switches and detached sender of `ox command run`.

- **When.** At most once a day per repository, after a command that sends
  `ox command run` or after one of ox's git hooks, while session recording
  resolves to `auto`. A count that
  finds no session sends nothing and is retried after an hour. Ephemeral
  machines send none.
- **What is read.** A detached ox process reads the Claude Code and Codex
  session files written in the last seven days, to tell this repository's
  sessions from others and whether ox recorded them. Until now ox read these
  files only for `ox session import`. Nothing is written or uploaded from
  them. `ox status` reads the same files to show its note about unrecorded
  sessions; that stays on the machine and follows no telemetry switch.
- **Closed property list.** `window_days`, `ledger_present`, `sessions`,
  `recorded`, `unrecorded`, `imported`, `claude_sessions`,
  `claude_unrecorded`, `codex_sessions`, `codex_unrecorded`,
  `unrecorded_ox_off_path`, `unrecorded_ox_not_installed`,
  `unrecorded_ox_not_found`, `unrecorded_ox_ran`,
  `unrecorded_hooks_not_installed`, `unrecorded_hooks_untrusted`,
  `unrecorded_hooks_blocked`, `unrecorded_unknown`, and optional `repo_id` / `team_id`, plus the common
  properties of the events above. No session ID, path, title, prompt or
  content.
- **Occurrence name.** `coverage:repo_id:UTC date`. Each event covers a
  rolling week, so analysis takes one per install and repository per week
  and never sums them.

