# Knowledge-Bubble Sync — daemon model, multi-daemon coordination, doctor parity

> How knowledge bubbles (kb) are synced to disk, why N concurrent daemons don't
> step on each other, what `ox daemon status` / `ox doctor` report, and the one
> deliberately-deferred question (agents without a git repo).

A knowledge bubble is a Curator-maintained, read-only synthesis of a team's
distilled conversations for one area of work (ox ADR-028; sageox-mono
ADR-073/097). Bubbles do **not** replace ledgers or team contexts — those are
permanent conversation stores and sync via their own pipelines. What bubbles
*share* with them is the transport shape: a single git repo cloned into a
canonical XDG path and kept fresh by the daemon, mounted so AI coworkers can
navigate the published knowledge locally. This doc records how the CLI side
handles that sync so the model isn't re-derived every time someone touches it.

> **Updated for epic `ox-cag9` (2026-07-28):** the sync now runs against the
> scoped list API (`GET /api/v1/kb?scope_type=&scope_id=`) over the project's
> ambient scopes — v1 is the repo's team only; the caller's personal scope
> joins once the ADR-086 personal-team backfill lands (bead `ox-cag9.8`).
> Cadence is a uniform 60s for every bubble type (curator bubbles change
> only when a synthesis publishes). Per-project symlinks live under
> `.sageox/kb/team/<slug>` (`me/` reserved for the deferred personal scope),
> mirroring the server's `/t/<team>/kb/<slug>` and `/me/kb/<slug>` URL split.

---

## On-disk layout

```
~/.local/share/sageox/<endpoint>/kb/<kb_id>/      # one clone per bubble (immutable kb_id key)
  .git/
  .sageox/
    meta.json        # daemon-written: {type, slug, scope_type, scope_id, name,
                     #   description, topics, owner_user_id, viewer_role, last_sync}
    kb.yaml          # server-pushed bubble metadata
    sync.manifest    # sparse-checkout rules
```

`paths.KBDir(kb_id)` is the canonical path; `paths.KBDir("")` is the per-endpoint
root. Bubbles are keyed by the **immutable** `kb_id`, never the renameable slug.

### Keeping the symlinks out of git

Per-project bubble symlinks under `<project>/.sageox/kb/` are derived state and
must never be committed. The ignore rule lives in **`<project>/.sageox/.gitignore`
as `kb/`** — a file ox already owns, writes, and commits.

It is deliberately **not** in the project's root `.gitignore`. Earlier versions
wrote `.sageox/kb/` there on the theory that a top-level rule is more visible to
humans browsing the repo; GH #732 established that developers do not want ox
editing the file at the top of their repo, and that visibility was not worth the
intrusion. Patterns in a nested `.gitignore` resolve relative to their own
directory, so `kb/` covers exactly the same paths.

Both `ox init` and the daemon reconciler write the rule (via
`internal/sageoxignore`); only the foreground commands (`ox init`, `ox doctor
--fix`) will *remove* a stale `.sageox/kb/` line from a root `.gitignore`, and
only once the replacement is verifiably present.

---

## Who syncs bubbles — each project's daemon, for its own team

There is **one daemon per ledger/worktree**, so a user with N projects open runs
N daemons. They share one on-disk kb store. Each daemon lists and syncs the
bubbles of **its own project's team**. A bubble therefore stays fresh while any
project on its team has a daemon running.

```mermaid
flowchart TD
    subgraph host["One machine, N daemons (same endpoint)"]
        DA["Daemon A (team 1, holds the lease)"]
        DB["Daemon B (team 1)"]
        DC["Daemon C (team 2)"]
    end
    DA -->|"every Team Context"| TC["Team Contexts"]
    DA -->|"team 1 bubbles"| KBLock["kb-locks/&lt;kb_id&gt;.lock"]
    DB -->|"team 1 bubbles"| KBLock
    DC -->|"team 2 bubbles"| KBLock
    KBLock --> Disk["shared XDG kb store<br/>KBDir(kb_id)"]
```

- **Not gated by the global-sync lease.** That lease still picks one daemon per
  endpoint for Team Context pulls. Bubbles used to follow it, but the owner lists
  only its own team, so bubbles of every other team silently stopped syncing.
- **Per-kb lock** (`internal/daemon/kb_lock.go`). `reconcileBubble` takes a
  `LOCK_EX|LOCK_NB` on `kb-locks/<kb_id>.lock` before any clone/pull. Two daemons on
  one team never touch the same bubble at once, and GC cannot rename a clone
  mid-write. The kernel releases the lock on process death.
- **Cost.** A daemon lists at most once per `SyncIntervalRead` (the pull cadence),
  not on every `TeamContextSyncInterval` tick.

Escape hatch: `OX_KB_DISABLE=1` takes the daemon's kb sync loop offline, mirroring
the client-side merger short-circuit in `internal/kb/merge.go`.

---

## `ox daemon status` — what's synced

`StatusData.Workspaces["kb"]` carries one row per locally-cloned bubble, scanned
from disk (`SyncScheduler.kbWorkspaceStatus` in `internal/daemon/status_kb.go`):
`kb_id`, name, slug, type, team, `.git` existence, and `last_sync` from
`meta.json`. Because it's a pure disk scan, **any** daemon reports every team's
bubbles.

Rows are labeled by name, because every team's own bubble has the slug `team`. A
row older than `KBStaleSyncThreshold` is `stale` in `--json`, and the row says more:

| Bubble belongs to | Row says |
|---|---|
| this project's team | not syncing (a fault) |
| another team | syncs from its own project (this daemon cannot tell whether that project is open) |

---

## `ox doctor` — kb checks, at parity with ledger/team-context

A bubble is a daemon-managed git checkout like a ledger, so it shares the same
failure modes. The kb checks (`cmd/ox/doctor_kb.go`,
`doctor_kb_repo_health.go`, `doctor_kb_global_sync.go`):

| kb check | Mirrors | What it catches | Fix |
|---|---|---|---|
| `kb-orphans` | `orphaned-team-dirs` | on-disk kb_id from this project's kb scopes, absent from its API list | daemon kb GC move-aside (`trigger_kb_gc`) |
| `kb-missing-clone` | (inverse of orphans) | API bubble with no local clone | kick daemon sync |
| `kb-wedged` | `ledger-unmerged-paths` | stuck merge/rebase (U-state / rebase dir) — **Critical**, blocks the owner's sync for every project | kick daemon sync, else manual `rebase --abort` |
| `kb-sparse-checkout` | `ledger-sparse-checkout`, `team-sparse-checkout` | `.sageox` dropped from sparse cone | kick daemon sync (reapply from manifest) |
| `kb-stale-sync` | (kb-specific) | `meta.json` `last_sync` > 1h | kick daemon sync |
| `kb-failed-provision` | (kb-specific) | server `lifecycle_state=provision-failed` | requires-agent (server side) |
| `kb-global-sync-no-owner` | (kb-specific, ox-6zme) | an endpoint with daemons but no lease holder | check-only |
| `kb-project-config-migrate` | (kb-specific, ADR-017) | legacy `config.json` → `config.yaml` | **REMOVED** (ox ADR-028 / epic `ox-6hvs`): its repo→KB provisioning premise never holds under ADR-073, so it could not complete and misreported repos as "orphans" |

**Design rule — repairs go through the daemon, not the CLI.** The daemon owns kb
git writes and serializes them with the per-kb flock. A kb doctor repair therefore
*kicks a daemon sync* (`kbHookSync`) rather than committing/aborting inline the way
the CLI-owned ledger checks do — a CLI write into a daemon-managed tree would race
the per-kb lock. Detection is read-only and runs CLI-side. See the header comment
in `doctor_kb_repo_health.go`.

**Intentionally deferred (not yet ported from ledger/team):**

- **Secret scanning** (`ledger-secrets`). Ledger scans its `sessions/` tree for
  credential patterns. Bubbles have no `sessions/` — under ox ADR-028 they hold
  Curator-published synthesis, not raw conversation content (sessions, murmurs,
  recordings all live in conversation stores). Whether Curator output warrants
  a scan of its own is a server-side question (the Curator publishes, not the
  CLI); no kb-side check is planned.
- **Dirty-workdir / cache-tracked auto-commit** (`ledger-clean-workdir`,
  `ledger-cache-tracked`). These auto-commit from the CLI. For a daemon-managed
  tree that's the wrong owner; if needed, the repair belongs in the daemon's
  reconcile pass, not in doctor.
- **Remote-URL / embedded-creds audit** (`ledger-url-api-match`,
  `ledger-embedded-creds`). Bubble remotes are set by the daemon at clone time;
  the daemon is the right place to correct drift, not a CLI doctor check.

---

## Future / open question — agents without a git repo (Cloud Co-Work)

Today the CLI is **repo-bound**: endpoint resolution and credentials flow from a
project root, and the daemon's `syncBubbles` returns early when `ProjectRoot == ""`.

> **Superseded contract (2026-07-28):** an earlier revision of this section
> described bubbles binding to the current repo via a cwd marker
> (`internal/kb/resolve.go`) and sketched resolving a "current bubble" from an
> `OX_KB` env var or XDG-global marker. That current-KB binding model is
> removed by [ox ADR-028](../adr/ADR-028-kb-as-curated-synthesis.md) — there
> is no "current bubble"; the project's **ambient scope** (its team, plus the
> caller's personal scope once `ox-cag9.8` lands) determines which bubbles are
> listed and mounted. Do not implement the marker/env-var contract.

Cloud Co-Work may run an AI coworker with **no git repo at all**. Bubbles are
not tied to repos, so the repo-bound assumption doesn't carry over cleanly.

**Decision (now): keep the CLI repo-bound.** Breaking the repo binding touches
endpoint resolution, daemon lifecycle, and selection — too much blast radius for
a case that doesn't exist in the product yet. When it does, the likely surface
is **no-repo scope resolution**: derive the ambient scopes (a chosen team, the
caller's personal scope) from an explicit flag or environment instead of a
project root, leaving the repo path unchanged. Captured here so the tradeoff
isn't re-litigated; no implementation until Cloud Co-Work needs it.

---

## Pointers

- Per-kb serialization: `internal/daemon/kb_lock.go`
- Sync tick: `internal/daemon/sync.go` (`syncTeamsAndBubbles`)
- Reconcile: `internal/daemon/sync_bubbles.go`
- Status scan: `internal/daemon/status_kb.go`
- Doctor checks: `cmd/ox/doctor_kb*.go`
- Domain model (cloud): `sageox-mono` ADR-028, ADR-030, ADR-032
