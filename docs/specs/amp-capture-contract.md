# Amp capture contract

Amp exports provide a read-only source for coding-thread and Space history, but
export access does not establish live recording or complete coverage. The
structural probe establishes source availability; the coding bridge reconciles
the current completed turn. Neither installs a recorder, imports history,
changes credentials, or proves real SageOx delivery.

The proof separates source availability, capture fidelity, live upload, and
browser visibility. Each needs its own evidence before claiming that all Amp
work reaches the correct Ledger or appears live.

## Two sources cover different work

| Surface | Current source | Proven boundary | Remaining boundary |
|---|---|---|---|
| Coding thread on an orb or local executor | `ox-bridge` plugin sidecar | Adapter parsing and bridge lifecycle pass local tests | Fresh executor setup, live-write credentials, and destination need a real end-to-end run |
| Child coding thread | Its own plugin sidecar or authorized export | A known child can be exported by explicit ID | Automatic discovery and authoritative parent/fork links are unproved |
| Space conversation | Authorized `amp threads export` | A known Space can be exported without a plugin | No Space recorder or reconciliation worker exists in this proof |
| Desktop app | The thread's executor, not the app window | Historical coding threads remain exportable | Opening the app does not provision each executor's recorder |

Amp's [plugin guide](https://ampcode.com/docs/customize/plugins) and
[API reference](https://ampcode.com/docs/plugin-api) define the plugin boundary.
Spaces do not load plugins. `tool.call` and `tool.result` omit tools that run on
Amp's servers. The bridge recovers those tools from the completed message list
on `agent.end`, subject to the recording-window checks below. This is turn-end
catch-up, not token-by-token or server-tool real-time capture.

The bridge's sidecar is local to its executor. Installation on one machine is
not evidence of recording in another orb or runner. The existing bridge already
handles first-prompt start and idle-end/resume; this proof does not replace it.

## Coding recovery preserves consent and native identity

The bridge keeps immediate prompt and local-tool callbacks. At `agent.end` it
selects public text, tool calls, and terminal tool results from that turn's
messages. It excludes thinking blocks and never flattens unknown block payloads
into text. Images and unsupported blocks produce fixed omission notices with no
attachment URL or bytes. Attachment retrieval is not implemented.

Message/block identities and tool call IDs prevent duplicate native rows across
callbacks, completed-turn replay, and plugin reload. A failed append rebuilds
that identity cache from successful rows. An interrupted native tail is preserved
and newline-fenced before retry; the writer never rewrites an acknowledged
prefix. Distinct messages with identical text remain distinct. Newly recovered
blocks follow source order, but they cannot reorder callbacks already streamed.

The native cache directory is owner-only (0700), and sidecars and prompt-boundary
files are owner-readable/writable (0600), including older files when accessed.
This cache precedes canonical consent and redaction checks; permissions prevent
other local accounts from reading it on hosts enforcing POSIX modes.

Every recovered row carries the byte offset of the original prompt as
`capture_from`, or -1 when the origin is unknown. The canonical writer captures
the row only if the entire interval through its append position fits inside a
known recording start and stop, crosses no pause, and contains no observed
other-project row. Unknown boundaries withhold content and declare a gap;
off-record/other-project work stays off record. Immediate callbacks retain their
own positions. A trusted resume in the current source permits later turns even
when an inherited pause has no start position. Stop-time rebuilds enforce the
same deferred-window checks. Their published entry count includes content-free
gaps, even when no original turns are retained; summaries use retained turns
only. Canonical redaction and exact-byte publication validation still own
persistence and sharing.

Recovered native rows use `type: "reconciled"` with `entry_type` naming their
public content type, so older adapters ignore them. New adapters refuse to
return deferred content to an ox consumer whose compiled `OX_PROTOCOL_DATE`
predates 2026-12-26, retaining the incremental cursor on refusal. This is an
internal protocol capability supplied by ox, not a user recording setting.
Upgrade ox, its daemon, and bundled adapters together; installing a new bridge
alone does not enable safe recovery on older binaries.

Synthetic Bun tests drive the real bridge, including server-tool recovery,
reload deduplication, independent threads, failed append, torn-tail retry, and
private/media exclusion, plus permissive-umask and legacy-cache protection on
POSIX hosts. The Go wrapper reads a bridge-produced sidecar through
the real one-shot adapter dispatch and decodes its protocol response. Shared
writer tests verify start/pause/stop and other-project boundaries, including a
late-only batch after returning from another project and inherited-pause resumes.
A CLI reconstruction test checks header-only rebuilds with unknown and pre-start
origins, exact output/footer counts, and summaries excluding withheld turns.
These are local evidence, not a real Amp-to-browser end-to-end run.

## The read-only probe reports structure, not session content

Run `python3 scripts/amp_capture_probe.py --thread T-UUID` with an actual thread
ID you are authorized to read. Repeat `--thread` for additional samples and add
`--repeat` for two immediate exports per sample. The only Amp operation it runs
is `amp threads export <explicit-ID>`; it does not enumerate other threads.

Output contains fixed counters for message identities, version availability,
timestamp-string availability, roles, block categories, and presence of selected
relationship/lifecycle fields. Sample numbers follow argument order. IDs,
titles, users, tool names, attachment paths/URLs, payloads, private reasoning,
unknown source keys, and subprocess error text are not emitted. Raw JSON stays
in process memory and is never written by the probe. The diagnostic is not a
session writer or a replacement for the canonical redaction boundary.

`ok` means the export succeeded and its envelope was recognized. It does not
mean every message has an identity, the export includes all historical turns,
or anything was uploaded. Empty exports remain visibly empty. Unavailable,
timed-out, failed, malformed, and wrong-thread exports have distinct failure
statuses where distinguishable and cause a nonzero exit. An export refusal is
not automatically diagnosed as an authentication failure.

Identity comparison prefers `protocolMessageID`, falls back to integer
`messageId`, and scopes identities to one thread. It reports added, removed,
shared, and changed-version identities only when both snapshots have complete,
unique identities. It compares version numbers, not visible content. Equal
snapshots do not establish bounded update latency or an ongoing subscription.

## Authorized snapshots establish feasibility, not completeness

Read-only observations on 2026-12-25 used Amp CLI
`0.0.1798234648-gc63f79`. Four explicitly selected sources were sampled: a Space,
this investigation's child coding thread, a completed setup coding thread, and
a historical coding child containing an image. No raw exports or real thread
identifiers are checked in. Synthetic tests exercise the observed envelope field
names with invented identities and payloads.

| Capability | Observation | What it does not prove |
|---|---|---|
| Export authorization | All four explicit exports succeeded | SageOx live-write authorization, account-wide discovery, or consent to publish |
| Identity and versions | Every sampled message had a unique selected identity and a version; both stayed stable across immediate repeat exports | Stability through edits, compaction, deletion, or actual forks |
| Timestamps | Most messages had nonempty `createdAt` strings; some did not | A reliable capture timestamp for every event |
| Tools | Exports contained `tool_use` and `tool_result`; the child sample also exposed server-tool names during read-only inspection | Lossless normalization, nested-call correlation, or parity with every server tool |
| Media | The historical child had an `image` block with `source` and `sourcePath` fields | Retrieval permission, durable attachment bytes, or rendering in SageOx |
| Relationships | Five candidate parent/fork/Space field names were absent at the root and `meta` of all four exports | That no other Amp API exposes relationships; a known child is not proof of true fork behavior |
| Lifecycle | `meta.deleted`, `meta.lastKnownAgentState`, and root `updatedAt` fields were present | Pause timing, retention after deletion, resurrection safety, or authoritative live state |
| Updates | Immediate repeats shared identities without version changes | How quickly a new turn appears, token-by-token streaming, or history completeness after compaction |

`amp threads list --help` advertises `--json`, `--include-archived`, `--limit`,
and `--offset`. These are candidate discovery primitives, not a tested complete
Space/child/fork inventory or a durable change feed. This proof deliberately
does not crawl the account, create a fork, mutate a thread, or delete data.

## Existing local tests cover the upload protocol separately

`go test ./cmd/ox-adapter-amp ./internal/livesession` passed against the existing
implementation. The adapter package includes the bridge's Bun tests with an
isolated home. Live-session tests use the shared in-process server, synthetic
authentication, temporary storage, and an offline redaction catalog.

| Existing evidence | Tests |
|---|---|
| Resume preserves acknowledgment; failed open leaves no false live state | `TestOpenAgainResumesSameLayerKeepingAck`, `TestOpenFailureLeavesNoLiveState` |
| Auth refusal preserves local spool; unjudged team-token data sends nothing | `TestDrainAuthRefusalKeepsSpoolAndAck`, `TestOpenOfANewStreamAwaitingItsVerdictSendsNothing` |
| Lost replies retry without duplicating stored bytes | `TestDrainDropAfterWriteStoresEachByteOnce` |
| Close waits for acknowledged bytes; offline close can finish later | `TestCloseSendsWholeStreamHashOnlyAfterFullAck`, `TestCloseWithServerDownLeavesClosingWithinBudgetAndLaterFinishes` |
| Media bytes survive upload and retry | `TestMediaUploadsThenStreamsLineAtThePastedTurn`, `TestMediaRetriesAfterNetworkFailureWithoutLosingTheTurn` |
| Server deletion holds publication off the Ledger | `TestDrainSessionDeletedHoldsTheSessionOffTheLedger` |

These tests do not prove an actual Amp export reaches a Ledger, that a real
token can write, or that the browser lists it. The new diagnostic tests compare
exact JSON output and fail on content leakage, malformed exports, wrong-thread
identity, missing/duplicate identity comparisons, or lost earlier observations.
Run them with `python3 -m unittest discover -s scripts -p amp_capture_probe_test.py`.
The existing `make coverage-ratchet-test` CI lane includes them; no live account
or new CI job is required.

## Keep the next implementation bounded

Coding reconciliation covers only the current completed turn. It does not read
`ctx.thread.messages`, sweep exports, discover other threads, retrieve media,
establish fork lineage, or turn recovered history into Live. A crash before
`agent.end`, edits, compaction, deletion, and missing native identities still need
separate source and lifecycle proofs. Any future export normalizer must select
public content explicitly and use the same canonical guarded writers.

Before the conditional Space collector (PR5), prove discovery, edit/compaction
behavior, attachment retrieval, real fork lineage, update latency, and
pause/deletion/consent semantics in a disposable test setup. Keep the destination
distinction: repository coding work belongs to its Ledger; shared Space posts
belong to Team Context. Do not make a projectless Space acquire an arbitrary
repository merely to appear on a live-session page.

PR3/PR4 must separately verify executor setup, live-write authentication, and
repository/team destination. PR6/PR7 must prove authorized hierarchy and browser
live/history state against the real local stack. Preserve final-only sharing
for team-token runs awaiting a verdict. No production or recording configuration
changes are part of this PR.
