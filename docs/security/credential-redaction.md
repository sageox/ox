# Credential Redaction

> For ox's security-review pipeline and threat model (contributor-facing), see [`security/`](../../security/).

ox watches for credentials at every step where data crosses a trust boundary.
This page is the operator's map: what's caught, what isn't, and what to do
when something slips through.

## What's caught at write time

Every session entry ox records — whether it comes from the daemon's session
watcher tailing a live agent, a CLI log entry, an import, reconstructed history,
or recovery — passes through the canonical writer before bytes touch disk in
`.sageox/cache/sessions/<n>/raw.jsonl`:

1. **Command-allowlist redaction** runs first. For known credential-emitting
   commands (`aws sso login`, `aws sts assume-role`, `aws sts get-session-token`,
   `aws configure export-credentials`, `gh auth login`, `gh auth token`,
   `glab auth login`, `glab auth token`, `vault read auth/...`, `op item get`),
   the entire `tool_output` is replaced with `[REDACTED:credential-output:<cmd>]`.
   No regex needs to match every credential shape inside — the whole output
   block goes.

2. **Pattern-based redaction** runs second. Matched substrings are replaced
   with stable `[REDACTED_*]` slugs. The detector set includes:

   | Class | Pattern | Slug |
   |---|---|---|
   | AWS access key | `AKIA…` (20 chars) | `[REDACTED_AWS_KEY]` |
   | AWS STS session key | `ASIA…` (20 chars) | `[REDACTED_AWS_STS_KEY]` |
   | AWS secret key | `aws_secret_access_key=…` (40 chars) | `[REDACTED_AWS_SECRET]` |
   | GitHub PAT | `ghp_/gho_/ghs_/ghr_/ghu_…` | `[REDACTED_GITHUB_TOKEN]` |
   | GitHub fine-grained PAT | `github_pat_…` | `[REDACTED_GITHUB_PAT]` |
   | GitLab PAT | `glpat-…` | `[REDACTED_GITLAB_TOKEN]` |
   | GitLab OAuth / deploy / runner / feed | `gloas-`, `gldt-`, `glrt-`, `glft-` | `[REDACTED_GITLAB_OAUTH]` etc. |
   | SageOx share-session cookie | `sox_share_session=…` | `[REDACTED_SOX_SHARE_SESSION]` |
   | SageOx API key | `mk_…` | `[REDACTED_SAGEOX_API_KEY]` |
   | AgentX key | `axk_…` (exactly 32 chars) | `[REDACTED_AGENTX_KEY]` |
   | Slack token | `xoxb-/xoxp-/xoxa-/xoxs-/xoxr-` | `[REDACTED_SLACK_TOKEN]` |
   | Stripe key | `sk_/rk_live_test_…` | `[REDACTED_STRIPE_KEY]` |
   | Twilio, SendGrid, Mailchimp, NPM, PyPI, Heroku UUID | various | various |
   | Private key headers | `-----BEGIN … PRIVATE KEY-----` | `[REDACTED_PRIVATE_KEY]` |
   | HTTP Bearer header | `Authorization: Bearer …` | `Authorization: Bearer [REDACTED_BEARER_TOKEN]` |
   | HTTP Basic header | `Authorization: Basic …` | `Authorization: Basic [REDACTED_BASIC_AUTH]` |
   | URL with embedded password | `https://user:password@host/…` | `[REDACTED_URL_WITH_CREDENTIALS]` |
   | Database connection string | `postgres://user:pass@…` | `[REDACTED_CONNECTION_STRING]` |
   | Generic `api_key=`, `access_token=`, `secret=`, `password=` assignments | various | `[REDACTED_API_KEY]` etc. |
   | JWT | `eyJ…eyJ….…` | `[REDACTED_JWT]` |

   The `[REDACTED_*]` slugs are a stable contract — downstream consumers can
   `grep` for them without worrying about version drift.

The complete upstream Gitleaks catalog and contextual env/Helm/URL detection live in
`internal/secretguard/`; legacy detectors in `internal/session/secrets.go` and
project rules are additive. Structured name/value pairs and nested tool data are
scanned together so an opaque value does not need a provider-specific prefix.
Custom rules cannot disable mandatory detection or introduce an unchecked secret.

Each upstream rule runs with the filters that define it upstream:

- **Entropy** thresholds apply as configured.
- **Keywords** gate a rule only when its expression proves no literal of its
  own. Sourcegraph's bare 40-hex alternative is the example: without the
  `sgp_` / `sourcegraph` keyword it would claim every git commit SHA. The
  keyword must sit on the matched line, so mentioning a provider anywhere in a
  long session does not arm the rule everywhere. A rule anchored on its own
  literal (Airtable's `pat…`) runs even when upstream's keyword is absent,
  which is stricter than upstream.
- **Rule allowlists** (`[[rules.allowlists]]`) apply their content conditions:
  secret, match and line regexes, and stopwords. These are how upstream keeps
  `generic-api-key` off stage lists, import lines and letters-only values.
  Path conditions never hold, because captured session content has no
  repository location, so a path cannot excuse a session credential.
- The catalog-wide `[allowlist]` is a repository-scanning policy (lockfiles,
  vendored files, images) and is not applied.

Contextual env detection treats a syntactic placeholder as no value: a
words-only `<slot>`, `${NAME}`, or a single-case `$NAME`. Natural-language
values such as `your-api-key` are still treated as values. A JSON record in a
JSONL file is judged by its decoded strings, the same unit capture redacts, so
publication never refuses a file over escapes in its raw form. A JSON document
that repeats a key is refused outright: decoding keeps only one of the values,
and parsers disagree on which.
Per-project custom rules live in `.sageox/REDACT.md` (literal-string redactions); see the
existing `docs/security/redaction-policy.md` for the rule format.

## What's caught at push time

Before session content leaves the machine, ox independently checks:

1. **Uploaded bytes:** session, trace, single-blob and recovery uploads validate
   the exact immutable buffers the transport sends, including already-present
   server responses when content was supplied.
2. **Committed bytes:** every supported Ledger push checks all newly reachable
   session blobs, including merged side branches and earlier versions later
   redacted or deleted. A clean working tree is not proof about Git history.
3. **Current rules:** publication fetches the current upstream default-branch
   Gitleaks catalog automatically. Gitleaks intentionally follows latest rules;
   no new ox release is needed for publication to recognize a new upstream rule.
   Missing, malformed or unsupported rules hold publication for retry.

Local capture and import previews use the complete bundled catalog while offline.
Import publication has the same fresh-rule requirement as live recordings.
`make sync-gitleaks-rules` refreshes the bundled offline fallback.

Detected credentials, unreadable content and scan failures cannot be overridden
with `OX_ALLOW_SECRETS` or another flag. Where safe, the CLI redacts or preserves
content in local quarantine; remaining unsafe history stays local until repaired.
Errors report detector information, never matched credential values.

## What's caught in the GitHub PR / Issue cache

ox writes ledger-tracked JSON for each GitHub PR and Issue at
`<ledger>/data/github/YYYY/MM/DD/{pr,issue}/N-<hash>.json`. User-authored
fields — Title, Body, Comments, commit messages — are scrubbed via the same
pattern redactor before serialization. This closes the historical leak where
PR descriptions containing pasted curl examples carried real Bearer tokens
into the cloud Ledger.

## What's NOT caught

These are explicit non-goals for this layer of defense:

- **Entropy-only detection**. Random-looking strings without a recognizable
  prefix (e.g. arbitrary base64 secrets) are not flagged. False-positive cost
  is too high to enable by default. Run `ox doctor --check=ledger-secrets`
  manually if you want to spot-check; it uses the same pattern set as the
  write-time redactor.
- **Audio**. Voice-mode recordings are not transcribed and scanned.
- **Secrets split across records**. Multiline text within an entry is scanned,
  but fragments distributed across unrelated turns may lack the context needed
  for detection. Audit commands can also have narrower line-oriented coverage.
- **Base64-of-credentials**. If a value is base64-encoded before being
  pasted, the encoded form is opaque to text detectors.
- **Arbitrary adapter binaries**. ox cannot sandbox external adapter
  binaries (`ox-adapter-*`). The hook-content validator
  (`ox doctor --check=hook-content-integrity`) detects known-suspicious
  shapes in already-installed hooks; it doesn't prevent an adapter from
  writing what it wants when invoked.

## Recovery when a credential slips through

The sequence matters:

1. **Rotate the credential first.** Faster than any tooling: revoke the
   leaked token, mint a new one. This is true even if the leak hasn't been
   pushed yet — assume it was screenshotted or backed up.

   | Provider | Action |
   |---|---|
   | AWS IAM (`AKIA…`) | IAM console → security credentials → deactivate / delete |
   | AWS STS (`ASIA…`) | Tokens are short-lived; rotate the underlying role's policy if needed |
   | GitHub (`ghp_…`, `gho_…`, `github_pat_…`) | Settings → Developer settings → Personal access tokens → revoke |
   | GitLab (`glpat-…`, `gloas-…`, `gldt-…`, `glrt-…`, `glft-…`) | User Settings → Access Tokens → revoke |
   | SageOx (`mk_…`) | `ox login` re-issues credentials; revoke at sageox.ai/settings |
   | Database connection strings | rotate the DB user's password and update connection configs |
   | Generic Bearer / Basic | identify the issuer (usually obvious from context) and revoke through their portal |

2. **Find what else is exposed.** Run the local audit:

   ```sh
   ox doctor --check=ledger-secrets
   ```

   This is a local working-tree check and reports detector findings without
   printing matched bytes. Size limits, unreadable files, LFS pointers and prior
   Git versions limit its coverage. A clean result does not establish that a
   token never reached remote storage or another historical object; those need
   a separate authorized remote/history audit.

3. **Clean up local working tree.** For findings in commits that haven't
   been pushed yet:

   ```sh
   ox session redact-history          # interactive, per-finding
   ox session redact-history --dry-run # list only, no changes
   ```

   The tool snapshots the Ledger to an immutable backup at
   `~/.local/share/sageox/backups/redact-history/<name>-<timestamp>.tar.gz`
   (mode 0400, SHA-256 reported) before any modification. For each affected
   file, you approve or skip individually — there's no bulk-approve flag.
   Approved files are redacted in place and the holding commit is amended
   so the original session identity is preserved.

4. **Already pushed?** The `redact-history` tool will list those findings
   but refuse to act on them — rewriting pushed history requires a
   force-push that affects every clone of the Ledger. The current
   recommended response is:

   - The credential rotation in step 1 is the load-bearing fix.
   - The leaked bytes remain in the pushed history. Anyone with read access
     to the Ledger can still see them, but they're now revoked.
   - If the leak is severe enough to warrant a force-push history rewrite,
     follow up with the team — the gated V2 tool (issue ox-54cm) covers
     that flow but requires customer comms + per-finding approval and is
     intentionally not auto-runnable.

## Embedded credentials in `.git/config`

A separate class of leak: when ox cloned a Ledger before the credential-helper
migration shipped, the GitLab PAT was embedded directly in the `origin` URL
of every Ledger's `.git/config`. Time Machine, iCloud, Dropbox, and
`git remote -v` all expose this.

The migration sweep runs automatically on every daemon startup and strips the
embedded PAT, installing the ox credential helper instead so subsequent
`git fetch`/`push` operations resolve credentials via the keychain or
encrypted file store. To check or trigger manually:

```sh
ox doctor --check=ledger-embedded-creds         # report only
ox doctor --check=ledger-embedded-creds --fix   # strip + install helper
```

After migration, PAT rotation becomes a single credential-store write rather
than per-Ledger `.git/config` rewrites. `git remote -v` shows clean URLs.

## Adding a new detector

Add a `SecretPattern` entry to `DefaultPatterns()` in
`internal/session/secrets.go`. Conventions:

- Order matters. More-specific patterns first (prefix-anchored like
  `glpat-` before generic shapes like `connection_string`). Existing test
  cases pin specific slugs for representative inputs; new patterns should
  not preempt those — the test suite enforces this.
- Use the `SkipIf` field for whitelisting already-masked or sentinel
  shapes (e.g. `:x-oauth-basic@` for GitHub URLs that aren't really
  credentials).
- Add positive + negative test cases in `internal/session/secrets_test.go`.
- Update this document with the new slug and one-line description.

Every PR introducing a new detector goes through team review. The pattern
set is shared across write-time, push-time, audit, and history-rewrite
tooling, so a careless regex affects every surface.
