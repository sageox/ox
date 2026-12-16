# @sageox/plan-review

**You don't need this to use SageOx: install the ox CLI.** This package is a
building block of SageOx's own apps and plan pages.

Plan review in the browser, shared by the ox CLI and any host that shows
SageOx plans. It has two halves that talk only through a small message
protocol:

- **Document tools** run inside the plan. They find what a reviewer points at
  (an element, or the words they selected) or draws a loop around, and paint
  the marks and drawings the host sends. They read no storage and make no
  request, so they run in an opaque-origin frame.
- **The host** is trusted. It owns review mode, the composer, drafts,
  identity and submission: `mountHostControls` draws them, with an outbox
  that delivers what a reviewer submits. Nothing a document sends can
  submit, approve, resolve or name a reviewer.

The ox CLI does not install this package. It builds the same source into
`internal/plan/assets/review.js` and `review.css`, committed with
`review.manifest.json`, so building ox needs neither node nor a registry.

| Export | What it is |
|---|---|
| `@sageox/plan-review` | `PROTOCOL`, the message types, `parseDocumentMessage`, `parseHostMessage`, `pointerAt`, `stampOf` (checks a pointer's stamp), `connectFrame` (the host's end of a framed plan), `mountHostControls` (the review controls, their outbox, and live presence), the `PresenceTransport` types, and `forgetAccount` (clears an account's review from storage). A host that draws pointers of its own imports the playout from `@sageox/presence` |
| `@sageox/plan-review/host.css` | The review controls' styles |
| `@sageox/plan-review/document-tools-script` | The document tools for a framed plan, as a string to inline (default export) |
| `@sageox/plan-review/document-tools.iife.js` | The same script, as a file |
| `@sageox/plan-review/frame-plan` | `framePlan`: a stored plan, ready to frame, with the document tools and, for a plan with a diagram, ox's vendored Mermaid build inlined |
| `@sageox/plan-review/document-tools` | `startDocumentTools` and `localPorts`, for a plan in the host's own window |
| `@sageox/plan-review/document-tools.css` | The marks' styles for that same-window case; the framed script carries its own |
| `@sageox/plan-review/manifest.json` | Version, protocol, a digest of the source, and the SHA-256 of every other file in `dist/` |

## Install

The package is published to GitHub Packages under the `@sageox` scope. It is
public, as is this repository, and has no dependencies.

```ini
# .npmrc
@sageox:registry=https://npm.pkg.github.com
//npm.pkg.github.com/:_authToken=${NODE_AUTH_TOKEN}
```

GitHub Packages asks for a token even to install. Use one with
`read:packages`, or, in GitHub Actions, `GITHUB_TOKEN` once the package's
settings grant your repository read access.

Pin the exact version and commit your lockfile:

```sh
npm install --save-exact @sageox/plan-review@0.10.0
```

Pinning matters because the host end and the document script must come from
one version: the protocol moves with the package. `manifest.json` names the
protocol a build speaks.

Each release's tarball has a provenance attestation from this repository's
release workflow, naming the tag it was built from. Check a tarball before you
pin it:

```sh
npm pack @sageox/plan-review@0.10.0
gh attestation verify sageox-plan-review-0.10.0.tgz -R sageox/ox \
  --signer-workflow sageox/ox/.github/workflows/plan-review-release.yml \
  --source-ref refs/tags/packages/plan-review/v0.10.0
```

## Frame a plan

1. **Name the frame load.** Mint an instance id for every load: 8–64
   characters of `[A-Za-z0-9_-]`. Messages from an earlier load of the same
   frame carry the old id and are dropped.

2. **Connect before the frame loads.** The document says `ready` once.

   ```js
   import { connectFrame } from '@sageox/plan-review';

   const instance = crypto.randomUUID();
   const port = connectFrame(iframe, instance);
   port.listen(onDocumentMessage);
   ```

3. **Prepare the page with `framePlan`** and frame it with
   `sandbox="allow-scripts"` only. It splices the document tools in before the
   plan's last `</body>`. When the plan has a Mermaid diagram, it also swaps the
   jsDelivr Mermaid script, which the policy below blocks, for ox's vendored
   build inlined, the same one `ox plan render --artifact` uses.

   ```js
   import { framePlan } from '@sageox/plan-review/frame-plan';

   iframe.setAttribute('sandbox', 'allow-scripts');
   iframe.srcdoc = framePlan(planHTML, { documentTools: true, instance });
   ```

   A document served from a URL can carry the id in the frame URL's fragment,
   `#i=<instance>`: prepare it with `framePlan(planHTML, { documentTools: true })`
   where it is served. `frame-plan` carries the 2.7 MB build, so import it
   there, not in the host page's bundle.

4. **Keep the frame opaque.** The script runs under this policy, which is the
   one to serve a framed plan with:

   ```
   sandbox allow-scripts; default-src 'none'; script-src 'unsafe-inline';
   style-src 'unsafe-inline'; img-src data:; font-src data:; connect-src 'none';
   form-action 'none'; base-uri 'none'; object-src 'none'
   ```

   Do not add `allow-same-origin`: the plan is untrusted content. A `srcdoc`
   frame inherits the host page's CSP, so that policy must allow the inline
   script too. Serve a plan from a URL with `frame-ancestors` naming your host,
   so no other page can frame it.

   The plan's own scripts see every message you send it, and no CSP stops a
   frame from navigating itself, which can carry them away. Send only what the
   plan may know: the protocol carries no reviewer names and no notes, and
   your composer and rail stay in your page.

5. **Drive it.** `connectFrame` takes the first `ready` from that frame's
   window, from the opaque origin `"null"`, for this instance and protocol.
   It carries a `MessagePort` the document opened, and every later message
   travels on that port, so a page the frame navigates to afterwards is not
   heard. Each message must have the shape below, and your handler gets a
   fresh object holding only these fields.

   | Host → document | Effect |
   |---|---|
   | `{type:'mode', on, open, draw}` | Review mode on or off, whether your composer is open (so Esc is the document's to forward), and whether the Draw tool is up: then a stroke on the plan draws instead of picking |
   | `{type:'paint', items, drawings}` | Paint these marks and drawings; answered by `placed` |
   | `{type:'focus', anchor}` | Tint the words this anchor's note is about; `null` clears |
   | `{type:'reveal', anchor, nth}` | Scroll to the `nth` placed mark with this anchor and flash it. For a drawing, first show it: reopen what its capture had open or checked |
   | `{type:'locate', points}` | Place these pointers, `{key, at}`, at most 64: other reviewers' (see [Live presence](#live-presence)); answered by `located`. A stamped pointer adds `t`, `trail` and `age`, and is played back along its path |

   | Document → host | Meaning |
   |---|---|
   | `{type:'ready'}` | Listening: send `mode` and `paint` |
   | `{type:'target', target}` | In review mode the reviewer picked an element (`h` anchor) or highlighted words (`q` anchor, with `quote`). `target.rect` is where your composer opens below, in the frame's viewport pixels |
   | `{type:'capture', capture, rect}` | With the Draw tool up, the reviewer drew a loop: the stroke, the ellipse fitted to it, the elements it encloses and what lay under them. It is a proposal, as fresh fields only; your controls stamp it (see below). `rect` is where your composer opens below |
   | `{type:'refused', reason}` | A highlight that cannot anchor: `cross-section`, or `repeated` with the `quote` and its `count`. A stroke that made no capture: `no-target`, `too-large`, `too-small`, `layout-changed` or `cancelled` (Esc) |
   | `{type:'dismiss'}` | A click that picked nothing, in review mode or out of it: close your composer. In review mode a click on the plan's own form control, label or summary picks nothing and does its own job, such as switching a tab; a link stays a pick |
   | `{type:'placed', items}` | Every painted mark in reading order, with its section and label. A mark you painted that is not here has lost its text. Every drawing is here with its `outcome` (`exact`, `moved`, `reflowed`, `hidden`, `missing`, `ambiguous`); a missing or ambiguous one comes last and is not on the page. It is sent again when a resize, a toggle or a scrolled panel moves a drawing |
   | `{type:'key', key}` | `r` or `Escape`, pressed inside the frame |
   | `{type:'pointer', at, x, y, t, trail}` | Where the reviewer's pointer rests, as the content under it, or `null` once it leaves the plan. `x`, `y`: where it is in the frame's viewport, for your page's own drawing only. `t`, `trail`: its stamp, sent on with `at` |
   | `{type:'located', points}` | Where each pointer `locate` named lands, `{key, x, y}` in the frame's viewport pixels; one left out cannot be drawn here. Sent again whenever the layout moves one, and every frame while one plays back, marked `live: true`: draw that one as it comes, without easing |

   A `PaintItem` is `{anchor, kind: 'unsent'|'committed', status, state?, glyph,
   tint, quote?, section?, label?}`, with `glyph` inserted as text. Only
   anchors the document computes, `h` or `q` plus eight hex digits, can be
   painted; a message carrying any other is dropped whole, so list the rest
   (the whole plan's `plan`, say) only in your own UI. A `DrawingPaint` is
   `{anchor: 'q-<id>', kind, tint, ellipse, targets, open, checked}`: what
   placement needs from a drawing's record, and nothing about who drew it.
   See `src/protocol.ts`; `paintItem` and `drawingPaint` check one item each.

## Mount the review controls

Mount them in your page, never in the plan's frame: they hold notes, identity
and credentials.

```js
import { connectFrame, mountHostControls } from '@sageox/plan-review';
import '@sageox/plan-review/host.css';

const port = connectFrame(iframe, instance);
const controls = mountHostControls(port, {
  account: user.id,          // drafts and the outbox are kept per account…
  plan: plan.id,             // …and per plan: its id, not a slug two plans share
  slug: plan.slug,           // shown to the reviewer
  committed: review.items,   // CommittedItem[]: what the Ledger holds
  problems: review.problems, // records it could not read, and operations stored with differing content
  reviewer: user.name,       // signed in: shown on the bar; your server stamps identity
  frame: iframe,             // target rects are in the frame's viewport; the controls sit over it
  transport: { send },
  resolve: canResolve,       // this reviewer may Accept or Reopen what the author addressed
  reviewing: true,           // the reviewer asked to review: open in review mode
  revision: plan.revision,   // "sha256:<hex>" of the bytes the frame shows: offers Draw
  presence,                  // PresenceTransport: who else is here, and their pointers
  autoSubmit: true,          // no Submit: comments post together when the reviewer is done
});
controls.update(items, problems); // after you read the review again
controls.setReviewing(false); // switch to reading without leaving presence or replacing the controls
controls.destroy(); // before another account signs in, or another plan mounts
```

Leave `resolve` off for a reviewer your server will not let resolve: an
addressed item then opens the mark-up composer instead of offering Accept and
Reopen.

With `autoSubmit`, a reviewer never has to remember Submit. Their comments go
out together as one round when they leave review mode, when the page is
hidden, two minutes after their last note closes, and when the host destroys
the controls. Comments left from an earlier visit go out on mount. The bar
says when comments will post, and Submit becomes Post now, shown only while
comments wait. A send as the tab closes may not finish; the round is stored
first, so it goes out on the next mount. It needs a transport and a reviewer. ox's local review page
leaves it off, because the AI coworker waiting on `ox plan review await` acts
on each round it gets.

### Drawings

Pass `revision`, the SHA-256 of the plan bytes your frame shows, and the bar
offers **Draw**: the reviewer loops around part of the plan, sees the ellipse
fitted to the stroke, and writes a note. Your page never reads the bytes its
frame loads, so frame a named revision, and have your server serve no other
bytes for it. Without `revision` there is no Draw.

- **The controls stamp, the plan proposes.** A capture from the frame is
  checked by the rules your server applies through `ParseRoundRequest` in
  `pkg/planreview` (both run `testdata/drawn-context/regions.json`), keeps
  only the fields a region names, and gets an id the controls mint, your
  `revision` and the time. It opens a note only while the reviewer has the
  Draw tool up.
- **Each drawing is its own comment:** anchor `q-<id>`, label `Drawing: …`,
  and the record in `region`. A `CommittedItem` with a `region` is painted
  where the plan's current text puts it, listed in the rail with its outcome,
  and opens its note from its row; a mark on it, a reopen and an edit carry
  its region.
- **View original** redraws a drawing in your page from its record alone:
  what lay under it, its revision and layout, and whether that is the revision
  shown. Record text goes in as text.
- **Requests:** a round with a drawing sends its items under `marks`, with
  `items` empty, so a server that predates drawings refuses it instead of
  storing it without them. `pkg/planreview` v0.4.0 and later accepts it.
- **Esc** ends a stroke, then closes a note, then puts the pen down, then
  leaves review mode.

The format, its limits and the placement rules are in
`docs/specs/plan-review-drawn-context.md` in the ox repository.

With `frame`, the bar, rail, note and status lines sit over the frame's box
rather than the window, so your page's own navigation and actions stay clear;
the rail stays fixed at every width. Set `--rev-z` on your page to stack the
controls under your own dialogs (default `2147483000`).

The frame is untrusted, and so is every committed item: a member wrote it.
The controls hold to that:

- A `target` opens a note only in review mode, over the frame's box, and the
  note always names what it is about.
- Nothing the frame sends (`target`, `dismiss`, `key`, `refused`) closes or
  replaces a note the reviewer opened from the rail or has typed into; their
  own Esc, Save and Delete still do. The rail's comment on the whole plan is
  always there to write.
- An anchor the frame places more than once is listed once in the rail.
- A committed item whose `status` or `state` is outside `STATUSES` or
  `STATES` is left out and counted with `problems`; Ledger text is escaped and
  never becomes a class name.
- Each paint item is checked with `paintItem` before it is sent, so one bad
  item cannot drop the paint.

### Live presence

Pass `presence` with `revision`: the bar lists who else has the plan open,
and the pointers of everyone on the same revision move over it, each a cursor
labeled with that person's avatar and name. A cursor held still for 3 seconds
tucks its name behind the avatar until you point near it, and one still for
30 seconds fades from your screen until its owner moves. A peer may carry
`avatar`, an `https` picture address on a host that allows cross-origin reads
(`Access-Control-Allow-Origin`): a picture on another origin is requested
without the reader's cookies.
Without one the cursor shows their initial. A pointer travels as the content under it, so it lands on the same
words at any width, zoom or scroll, and is hidden where this render collapses
or lacks them. The frame sees only content locations under keys the controls
mint; names stay in your page. Someone on another revision is listed without
a pointer.

`presence` is how your page reaches your presence service as the signed-in
reviewer. `join` opens the plan's room, and the transport keeps it open,
saying `lost` after a drop and `welcome` again once it reconnects:

```js
const room = `/api/v1/plans/${plan.id}/presence`;
const presence = {
  join(revision, on) {
    let self = '';
    const es = new EventSource(`${room}?revision=${encodeURIComponent(revision)}`);
    es.addEventListener('welcome', (e) => { const d = JSON.parse(e.data); self = d.self; on({ type: 'welcome', ...d }); });
    es.addEventListener('peer', (e) => on({ type: 'peer', peer: JSON.parse(e.data) }));
    es.addEventListener('leave', (e) => on({ type: 'leave', id: JSON.parse(e.data).id }));
    es.onerror = () => on({ type: 'lost' }); // EventSource reconnects by itself
    return {
      move(at) { if (self) return send(`${room}/${self}`, { at }); }, // with the reviewer's credentials; at carries its stamp
      leave() { es.close(); },
    };
  },
};
```

The controls send the pointer at most 30 times a second, only its latest place,
and never store it: after a reconnect they send where it is now, not where it
went.

A pointer that just moved carries a stamp inside `at`, beside its x and y:

- **`t`** is when it was sampled; **`trail`** its path over the last half
  second, `[x, y, ms before t]`, fractions of the same box, each in [0, 1].
- **Relay both untouched** on the peer, after checking them with `stampOf`.
  Never store or log them.
- **A service that refuses a stamped `at`** (one from before stamps) gets
  `pointerAt(at)` instead, which has none.
- **A peer whose `at` has a stamp** is played back along its path; one
  without, or under reduced motion, eases or snaps to each place as before.

Return the request's promise from `move`, and the next waits for it, so
pointers cannot arrive out of order. `docs/specs/plan-review-presence.md` in the ox repository is the
service's contract and the placement rules.

A committed item can carry `resolutionNote`, the author's note on its latest
resolution; the rail shows it under the item while that resolution stands.

In review mode the rail offers a comment on the whole plan, kept and sent
like any other. Its anchor is `plan` (`WholePlanAnchor` in
`pkg/planreview`), with an empty section and the label `Whole plan`; the
controls never paint it, and list it first in the rail.

`send(op)` stores one operation with your server. `op` carries `account`
(never send it with another account's credentials), `id` (the same on every
attempt: your idempotency key), `kind` (`round` for a submission or a reopen,
`resolution` for an accept) and `body`, the frozen request to send unchanged.

| Receipt | When | The outbox |
|---|---|---|
| `{state:'owned', id, synced}` | Your server holds the record for `id`; a hosted one, once it is published | clears the operation, and the drafts it carried unless edited since |
| `{state:'refused', message}` | It refuses these bytes on every attempt: malformed, too large, the id stored with other content | drops the operation; its drafts stay |
| `{state:'failed', message}` | Not stored this time | keeps it and offers Retry |
| `{state:'offline'}` | Unreachable | keeps it, and resends it on the next Submit, `setOffline(false)`, the browser coming back online, or the next mount |

Each draft and operation is one `localStorage` key under
`ox-review:<account>:<plan>:`, stored before anything is sent; what storage
refuses is never sent. Operations go out oldest first, one at a time.

When an account signs out, `forgetAccount(localStorage, account)` deletes
everything it kept, on every plan, including operations not yet sent.

## A plan in your own window

This is how the CLI's review page runs:

```js
import { localPorts, startDocumentTools } from '@sageox/plan-review/document-tools';
import '@sageox/plan-review/document-tools.css';

const { host, document: tools } = localPorts();
host.listen(onDocumentMessage); // before starting: the tools say ready once
startDocumentTools(tools);
```

ox's page passes `host` to `mountHostControls` instead of listening itself,
with no `frame` and no `reviewer`: it asks for a name and sends it with each
request. Any reviewer of a local review may resolve, so it passes
`resolve: true`. Its `presence` reaches the room through the `ox plan review`
server, which joins as the user signed in to ox, so the page holds no account
credentials.

Messages between local ports are plain function calls, so a click has opened
your composer by the time its handler returns.

## Anchors

An element's anchor is `"h"` plus FNV-1a over its normalized section heading
and text. A highlight's anchor is `"q"` plus the same hash over the heading
and its words. Every Ledger already holds anchors computed this way, and
`AnchorFor` in `github.com/sageox/ox/pkg/planreview` computes the same ones in
Go. The tests check both against `pkg/planreview/testdata/anchors.json`.

## Developing

Edit `src/`, never `internal/plan/assets/review.*`.

- `make plan-review` builds `dist/` and regenerates the CLI's assets.
- `make plan-review-check` is what CI runs: the assets match the source, the
  tests pass, and the packed tarball is reproducible, installs offline, loads
  and type-checks.
- `make plan-review && make test-browser` runs the real-Chrome proofs, the
  framed ones included.

## Releasing

1. Raise `version` in `package.json`, run `make plan-review`, and merge the
   source with the regenerated assets.
2. Tag that commit `packages/plan-review/v<version>` and push the tag.
3. Run the **Publish @sageox/plan-review** workflow on the tag:
   `gh workflow run "Publish @sageox/plan-review" --ref packages/plan-review/v<version>`.
   Its build job, which can only read, refuses a tag whose commit is not on
   `main`, runs `make plan-review-check`, and packs the tarball. Its publish
   job runs none of the build's code: it checks the tarball's SHA-256, attests
   it, publishes it with no lifecycle scripts under the dist-tag `latest`
   (`next` for a prerelease), and writes its integrity to the run summary.
