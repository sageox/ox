---
name: monitor-pr
description: >
  Watch an open pull request for new CI failures and review comments and
  drive it to a clean state. Uses the Monitor tool to stream PR status
  changes in real time so reactions are immediate instead of polled.
  Handles CodeRabbit nitpicks with judgment (do not blanket-skip) and
  treats "out of date" comments as still-relevant until proven otherwise.
  Replies to and resolves each thread as it's addressed. Triggers:
  "monitor the PR", "watch the PR for comments", "keep an eye on the PR",
  "address PR feedback as it lands", /monitor-pr.
---

# monitor-pr

Drives a pull request to green by **streaming** its state through the
`Monitor` tool and reacting the moment a check fails or a new review
comment lands. Designed for CodeRabbit-reviewed PRs but works for human
reviewers too.

## Architecture: use the `Monitor` tool, not a sleep loop

**This is load-bearing — do not substitute a Bash `sleep` loop.** A loop
in a single `Bash` call blocks the agent until it exits, so the agent
can't react to events concurrently and misses interleaved work.
`Monitor` streams each stdout line as a notification into the
conversation, so the agent keeps full agency between events.

Start exactly one monitor at the top of the task with:

- `persistent: true` — PR reviews can take hours; don't let a timeout
  kill the watch mid-review.
- `description` — specific, e.g. `"PR #493 state changes"`, because it
  appears in every notification.
- The polling script below as `command`.

Stop the monitor with `TaskStop` only when the exit condition is met or
the user cancels.

## The polling script

Resolve PR metadata first (once, before starting the monitor):

```bash
gh pr view --json number,url,headRepository,headRepositoryOwner,baseRepository
```

Then start the `Monitor` with this command (substitute `PR`, `OWNER`,
`REPO`). It emits **one line only when state changes** — a quiet PR
produces zero events, an eventful PR produces one event per transition.

```bash
PR=<number>; OWNER=<owner>; REPO=<repo>
last=""
while true; do
  head='?' total='?' failing='?' pending='?' required='?'
  if snapshot=$(gh pr view "$PR" --repo "$OWNER/$REPO" --json headRefOid,statusCheckRollup 2>/dev/null) &&
    rollup=$(jq -er '
      select(.headRefOid | type == "string" and test("^[0-9a-f]{40}$"))
      | select(.statusCheckRollup | type == "array")
      | [.headRefOid, (.statusCheckRollup | length)] | @tsv' <<<"$snapshot" 2>/dev/null); then
    read -r head reported <<<"$rollup"
    if [ "$reported" = "0" ]; then
      total=0 failing=0 pending=0 required=waiting
    # gh pr checks paginates and keeps the latest attempt for each check.
    elif checks=$(gh pr checks "$PR" --repo "$OWNER/$REPO" --json workflow,name,bucket 2>/dev/null) &&
      counts=$(jq -er '
        select(type == "array" and length > 0 and all(.[];
          (.workflow | type == "string") and (.name | type == "string")
          and (.bucket | IN("pass", "fail", "pending", "skipping", "cancel"))))
        | map(select(.workflow == "CI" and .name == "test")) as $required
        | [length, (map(select(.bucket | IN("fail", "cancel"))) | length),
           (map(select(.bucket == "pending")) | length),
           (if ($required | length > 0 and all(.[]; .bucket == "pass")) then "pass" else "waiting" end)]
        | @tsv' <<<"$checks" 2>/dev/null); then
      read -r total failing pending required <<<"$counts"
    fi
  fi
  unresolved=$(
    set -o pipefail
    gh api graphql --paginate -f query='
    query($o:String!,$r:String!,$n:Int!,$endCursor:String){
      repository(owner:$o,name:$r){
        pullRequest(number:$n){
          headRefOid
          reviewThreads(first:100, after:$endCursor){
            nodes{ isResolved }
            pageInfo{ hasNextPage endCursor }
          }
        }
      }
    }' -f o="$OWNER" -f r="$REPO" -F n="$PR" 2>/dev/null \
    | jq -es --arg head "$head" '
        map(.data.repository.pullRequest)
        | select(length > 0 and all(.[];
            (.headRefOid | type == "string" and test("^[0-9a-f]{40}$"))
            and ($head == "?" or .headRefOid == $head)
            and (.reviewThreads.nodes | type == "array" and all(.[]; (.isResolved | type) == "boolean"))))
        | map(.reviewThreads)
        | select(.[-1].pageInfo.hasNextPage == false and all(.[:-1][];
            .pageInfo.hasNextPage == true and (.pageInfo.endCursor | type == "string" and length > 0)))
        | [.[].nodes[] | select(.isResolved == false)]
        | length' 2>/dev/null
  ) || unresolved='?'
  state="checks=$total fail=$failing pending=$pending required=$required unresolved=$unresolved head=$head"
  if [ "$state" != "$last" ]; then
    if [ "$required" = "pass" ] &&
      [ "$failing" = "0" ] && [ "$pending" = "0" ] && [ "$unresolved" = "0" ]; then
      echo "clean: CI / test passed, no failing or pending checks, zero unresolved threads, head=$head"
    else
      echo "change: $state — triage needed"
    fi
    last="$state"
  fi
  sleep 60 || exit 0
done
```

Monitor discipline:
- **60s poll floor.** Don't drop below; you'll rate-limit yourself against
  the GitHub API and waste tokens on noise.
- **Only state transitions emit.** Stable state is silent.
- **Incomplete polls keep watching.** `checks=0` means there are no checks
  reported in the response. `?` means the corresponding data could not be
  read or validated. A clean poll needs `CI / test` to pass on the current
  PR head, no failing or pending checks, and a complete review-thread fetch
  for that same head. A skipped check cannot satisfy the required check.
- **One line per event** keeps notifications terse — Monitor turns every
  stdout line into a chat notification.

## Reacting to a `change:` event

When the monitor emits `change:`, do the
following. Keep the monitor running the whole time.

### 1. Failing checks

```bash
gh pr checks <pr>
gh run view --log-failed <run-id>
```

Fix the root cause in code. Never bypass with `--no-verify`, flaky-retry
loops, or skip directives.

### 2. Fetch every review thread with resolution + outdated state

REST doesn't expose `isResolved`/`isOutdated`. Use GraphQL, and
**paginate** via `--paginate` + an `$endCursor` variable so PRs with >100
threads don't silently truncate:

```bash
gh api graphql --paginate -f query='
query($owner:String!, $repo:String!, $number:Int!, $endCursor:String) {
  repository(owner:$owner, name:$repo) {
    pullRequest(number:$number) {
      reviewThreads(first:100, after:$endCursor) {
        nodes {
          id
          isResolved
          isOutdated
          path
          line
          originalLine
          comments(first:50) {
            nodes { databaseId author { login } body createdAt }
          }
        }
        pageInfo { hasNextPage endCursor }
      }
    }
  }
}' -f owner=<owner> -f repo=<repo> -F number=<pr>
```

`gh --paginate` walks `pageInfo.endCursor` until `hasNextPage: false` and
emits one JSON document per page to stdout. When consuming, slurp with
`jq -s` and iterate across pages (e.g. `jq -s '[.[].data.repository.pullRequest.reviewThreads.nodes[]] | ...'`).

### 3. Triage each unresolved thread

Judge each one individually. Do **not** blanket-skip any category.

- **Human comment** — address it.
- **CodeRabbit actionable** — address it.
- **CodeRabbit _nitpick_** — DO NOT auto-dismiss. CodeRabbit is often
  overly polite and hides real issues under "nitpick". Read each one and
  decide: is this a legit correctness/clarity/safety concern, or purely
  stylistic noise that conflicts with repo conventions? Only skip if the
  suggestion is actively wrong, contradicts `CLAUDE.md`, or is irrelevant
  to the change's intent. When in doubt, apply the fix.
- **Thread marked `isOutdated: true`** — DO NOT skip. "Outdated" means
  the line numbers moved since the comment was written, **not** that the
  feedback is obsolete. Re-read the comment against the current code at
  that region and decide whether the concern still applies. Usually it
  does.

### 4. Fix in code

Actually edit source. Never reply-without-fix. If a comment implies a
design decision the user should own, stop your own work and ask — but
**leave the monitor running**. It's silent while state is stable, costs
nothing, and will resume emitting as soon as the discussion ends in a
push or a resolve.

### 5. Commit + push

Skip this step when the round changed no code, for example when you
declined every thread.

Bundle the round into one commit following repo style (`CLAUDE.md`:
one-line `type(scope): summary`, ≤72 chars).

This repo's `CLAUDE.md` says: **"Always confirm with human before doing
a git commit or a git push."** Honor that unless the user has explicitly
told you to run autonomously.

**Do not stop the monitor after pushing.** A new push triggers new CI
runs and may draw new CodeRabbit follow-ups; the monitor will fire again
when they land, and the loop continues naturally.

**Greptile will not follow up on its own.** This repo's `greptile.json`
sets `triggerOnUpdates: false`, so Greptile reads the PR when it opens and
then not again until someone asks. CodeRabbit still re-reviews every push;
Greptile does not. That is what step 7 is for.

### 6. Reply + resolve each addressed thread

Reply after the push, so `<sha>` is the commit that holds the fix. A
`Not changed: <reason>.` reply names no commit: post it as soon as you
decide.

```bash
# Reply (the in_reply_to form of the review comments API). The && keeps the
# thread open if the reply fails.
gh api repos/<owner>/<repo>/pulls/<pr>/comments/<comment-databaseId>/replies \
  -f body="Fixed in <sha>." &&

# Resolve
gh api graphql -f query='
mutation($threadId:ID!) {
  resolveReviewThread(input:{threadId:$threadId}) {
    thread { isResolved }
  }
}' -f threadId=<thread-node-id>
```

For threads you intentionally skipped (e.g., a nitpick that's wrong),
reply `Not changed: <reason>.` in one sentence, then still resolve the thread.

### 7. Re-trigger Greptile on the final state

Once every thread is addressed and CI is green — i.e. right before you
would exit — ask Greptile to read the merged-ready state:

```bash
gh pr comment <n> --body "@greptileai"
```

(The same thing is available as the **"Re-trigger Greptile"** button in
Greptile's own comment footer.)

Then wait for the new review and triage whatever it returns exactly like
any other round: fix, push, reply, resolve, re-trigger. A PR should be
merged on a Greptile review of the code that is actually merging, not of
the first draft of it.

Skip this only when Greptile never reviewed the PR at all (it is not
installed on the repo, or the PR carries the `no-greptile` label).

## Exit

When the monitor emits `clean: ...`:

1. Check that step 7 covered the head named in the `clean:` event. If it
   has not covered that head, follow step 7 and wait for the review of
   that commit. If it opens new threads, go back to step 3.
2. After the review finishes, verify the current state before stopping.
   Run one fresh iteration of the polling script in Bash with the same PR
   and repository, an empty `last`, and `break` in place of `sleep 60 || exit 0`.
   Respect the 60s poll floor. The persistent monitor stays running and
   may be silent when nothing changed.
3. Only `TaskStop` if that fresh poll emits `clean:` for the reviewed head
   and no newer change has arrived. Otherwise keep watching, triage any
   changes, and repeat step 7 for a new head. If the poll fails or reports
   unknown data, retry verification even if the monitor stays silent.
4. Report a summary: what was fixed, what was intentionally skipped and
   why (one bullet per skipped thread), final check + thread counts, and
   whether the final Greptile re-trigger came back clean.

## Guardrails

- **Always use `Monitor`.** Not `sleep` in a Bash call, not manual
  repeated polling. Monitor streams events so the agent reacts
  immediately and runs concurrently with other work.
- **Never skip outdated comments blindly.** `isOutdated` = line moved.
- **Never blanket-dismiss CodeRabbit nitpicks.** Judge each on merit.
- **Never bypass failing checks** with `--no-verify` or similar.
- **Never merge on a stale Greptile read.** Greptile does not re-review on
  push here; re-trigger it at the final state (step 7).
- **Confirm before `git push`** unless running autonomously.
- **Pause and ask** if a comment implies a design decision the user
  should own, rather than guessing — but **keep the monitor running**
  during the discussion. It's silent while state is stable.
- **One-line commit messages**, detail in the PR body.

## Related

- `CLAUDE.md` — repo commit/PR conventions, CodeRabbit reply protocol.
- `greptile.json` — repo review config; `triggerOnUpdates: false` is why
  step 7 exists. `CONTRIBUTING.md` explains it for humans.
- `Monitor` tool — session-length, `persistent: true`, one stdout line =
  one event, stop with `TaskStop`.
