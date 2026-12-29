# Plan review: live presence, shared pointers and selections

**Status:** client side implemented (#1527): `@sageox/plan-review` 0.8.0
shares, places and draws pointers in both hosts, and `ox plan review` joins
its page to the plan's presence room. 0.12.0 adds selections: the words a
reviewer selects are tinted, in their color, on every other page on the same
revision. The presence service that relays them is a separate implementation
of section 4; until a service answers, the review page reads and reviews as
it did before.

**Goal:** an author reviewing a saved plan in `ox plan review` sees a
teammate's pointer moving over the plan, with their name, and the words they
select, while that teammate reviews the same plan on a hosted viewer, and the
teammate sees the author's. Two `ox plan review` pages on the same saved plan
see each other the same way. Opening the plan is enough: no screen share, no
Ledger sync, no reload.

```mermaid
sequenceDiagram
  participant D as Document tools (in the plan)
  participant H as Host controls (trusted)
  participant S as Presence service
  participant H2 as Another host
  D->>H: pointer {at} / selection {sel}: content locations
  H->>S: move {at, sel?} (latest only, ≤ 5/s)
  S->>H2: peer {id, name, user, revision, at, sel?}
  H2->>D: locate [{key, at}], selections [{color, sel}] (no names)
  D->>H2: located [{key, x, y}]
  Note over H2: draws the cursor and name over the plan, and the document tints the selected words
```

## 1. A pointer is content, not a screen position

A pointer location (`PointerAt` in `packages/plan-review/src/protocol.ts`)
names what lies under the pointer:

| Field | Meaning |
|---|---|
| `anchor` | The innermost markable element under the pointer: its `h` content anchor, the one review marks use (`anchor.ts`) |
| `nth`, `of` | When that anchor occurs more than once: which occurrence, of how many. Both or neither; `of` ≥ 2 |
| `path` | Child-element indexes from that element down to the element under the pointer, skipping the review layer's own marks and markup that never renders. At most 16 steps |
| `x`, `y` | The pointer's place in that element's box, as fractions in [0, 1] |
| `text` | Over words: how many non-space characters of the markable element precede the pointer |

The document places a location on its own render by finding the element by
anchor (and occurrence), then, in order: the character `text` counts to; else
the element at `path`, at `x`, `y` in its box. Since an anchor hashes the
element's text and its section heading, the location names the same words at
any width, zoom and scroll position, and a reflow that moves those words moves
the pointer with them.

A pointer that cannot be placed reliably is not drawn: no element has its
anchor or its path leads nowhere, the anchor occurs a different number of
times than it did for the sender, the content is collapsed (a closed
`<details>`, an unchecked tab), not rendered or clipped, or the point is off
screen. A plan that keeps changing, such as one with a ticking clock, has its
anchors hashed again at most every 250 ms, not on every change.

`pkg/planreview/testdata/presence/pointers.json` holds the cases every reader
applies: the package's `pointerAt`, the `ox plan review` bridge (section 5),
and a presence service.

### A pointer may carry its motion

A location sent just after the pointer moved carries a stamp inside it,
beside the `x` and `y` it extends (`StampedAt` in `protocol.ts`; the wire
trail of `@sageox/presence`):

| Field | Meaning |
|---|---|
| `t` | When `x`, `y` was sampled, in ms on the sender's clock |
| `trail` | Up to 24 older samples from the last 500 ms, oldest first, each `[x, y, ms before t]`, fractions of the same box, each in [0, 1] |

- **Optional.** A reader that knows neither reads the location as before.
- **Checked by shape and size** (`stampOf`): a numeric `t`, at most 24
  entries, each three numbers with an age above 0 and at most 1000 ms
  (`TRAIL_AGE_MAX`). An older sample would hold other pages' playback on it
  for as long as it claims.
- **One frame.** The sender clears its trail when the anchor or occurrence
  changes, and sends only the samples inside the box `x`, `y` are fractions of.

### A selection is two places in the text

A selection (`SelectionAt`) is `{start, end}`, the first and last selected
places, in document order. Each is a `TextAt`, named the way a pointer's
words are, and never carries the selected words themselves:

| Field | Meaning |
|---|---|
| `anchor` | The markable element holding the place: its `h` content anchor |
| `nth`, `of` | As for a pointer: which occurrence of a repeated anchor, of how many |
| `text` | How many non-space characters of that element precede the place; required, at most 1048576 |

In review mode, a note open on highlighted words shares those words as the
reviewer's selection whenever the page has no selection of its own: clicking
into the note takes the page's selection away, and teammates keep seeing the
words it is about until it closes.

A selection's edges skip whitespace, and any words outside every markable
element: a selection that starts in a `<summary>` on an authored page, which
is not markable, is shared from the first markable words after it. The
document places each end on its own render, a start just before the character
`text` counts to and an end just past the one before it, and tints the range
between them with the CSS Custom Highlight API, so the tint follows the words
through any scroll or reflow without being placed again; when the plan's own
content changes, the sender shares the selection again under the anchors the
change gives its elements, once its anchor index is rebuilt. A selection is not
tinted when an end names an element this render lacks, one whose anchor
occurs a different number of times than for the sender, or one with fewer
characters, or when its ends are inverted. Selected words inside content
collapsed on this render stay in the range, and the browser paints none of
them until they show. `pkg/planreview/testdata/presence/selections.json` holds the
cases every reader applies.

## 2. The frame boundary

A host that frames a plan in an opaque-origin sandbox keeps names,
connections and credentials on its side, as for every other review message.
Five messages carry pointers and selections across the frame; each is checked
by `parseDocumentMessage` or `parseHostMessage` like the rest:

| Message | Direction | Content |
|---|---|---|
| `{type:'pointer', at, x, y, t, trail}` | document → host | Where this reviewer's pointer rests, or `null` when it left the plan. `x`, `y` are where it is in the document's viewport, present while it is over the document at all, even over a gap that names no content: the host uses them to tell which still cursor its reader points near, and never sends them on. `t`, `trail`: at's stamp, which the host puts inside `at` once, while fresh. Sent at most every 50 ms, and only when it changed |
| `{type:'locate', points}` | host → document | Up to 64 `{key, at}`: other reviewers' pointers to place. `key` is minted by the host (`p1`, `p2`, …), never a name or a connection id. A stamped one adds `t`, `trail` and `age`, ms since the host received it |
| `{type:'located', points}` | document → host | Each placed key, `{key, x, y}` in the document's viewport pixels; a key left out is not drawn. Sent again whenever a scroll, resize, toggle or content change moves one, and every frame while a stamped one plays back, marked `live: true` |
| `{type:'selection', sel}` | document → host | The words this reviewer has selected, or `null`. Sent at most every 50 ms, and only when it changed |
| `{type:'selections', items}` | host → document | Up to 64 `{color, sel}`: other reviewers' selections to tint, `color` one of the host's eight cursor colors (0–7), never a name. Sent only when the list changes, and again when the document loads |

The host draws each cursor and its name over the frame's box, clipped to it;
the document tints each selection, in the `rev-sel-c0` … `rev-sel-c7`
highlights `document.css` colors like the host's cursors. A plan's own script
can read `locate`, `located` and `selections`, so it can learn that some
reviewer points at or selects some content, and which of eight colors they
were given, never who. It can also answer `located`
itself and misplace a cursor within its own frame, or forge `pointer`, which
the host checks and sends no faster than any other pointer. A document that
goes away, by a reload or a navigation, reports its pointer gone as it
unloads, since nothing it sends afterwards is heard. The messages are
additive to protocol 3: a document or host from before 0.8.0 drops them, and
presence does not appear; one from before 0.12.0 drops the selection
messages, and shows pointers only. `x` and `y` on `pointer` came with 0.13.0:
without them a still cursor keeps its name tucked away until it moves.

## 3. The host

`mountHostControls` takes `presence`, a `PresenceTransport`, beside the
`revision` the page shows. The bar then lists who else has the plan open, one
chip per person in their cursor's color, and draws the pointers of those on
the same revision.

```ts
interface PresenceTransport {
  join(revision: string, on: (e: PresenceEvent) => void): PresenceLink;
}
interface PresenceLink {
  move(at: StampedAt | null, sel: SelectionAt | null): void | Promise<unknown>; // only the latest matters; a promise holds the next move until it settles
  leave(): void;
}
type PresenceEvent =
  | { type: 'welcome'; self: string; peers: Peer[] } // joined, or joined again: everyone here now
  | { type: 'peer'; peer: Peer }                     // someone joined or moved; the latest wins
  | { type: 'leave'; id: string }                    // someone left, or was expired
  | { type: 'lost' };                                // the connection dropped
interface Peer { id: string; name: string; user: string; revision: string; at: StampedAt | null; sel?: SelectionAt | null; avatar?: string | null }
```

The transport authenticates as the signed-in reviewer and keeps the
connection up: after a drop it says `lost`, reconnects, and says `welcome`
again. The controls own the rest:

- **Revision.** A pointer is placed, and a selection tinted, only for a peer
  showing the same `revision`. A peer on another revision is listed as such
  ("Avery on another revision"), and neither is ever drawn on this one.
- **Rate and order.** This reviewer's pointer and selection travel together
  in one move, sent at most every 200 ms, one move at a time, coalesced to
  the latest of both, so a slow move is never overtaken by an older one. A
  stamp goes once, with the location it came with, and only while under a
  second old: a selection alone or a resend after a reconnect carries none.
- **Playback.** A stamped peer is played back along its path, a little
  behind real time (the playout in `@sageox/presence`), so its cursor moves
  every frame instead of hopping between sends.
  - The document tools play it: each sample is placed once, on arrival, in
    the document's own coordinates, so a frame is a subtraction of the scroll.
  - At rest the cursor holds the hand's place, unless the location's words
    land more than 24 px away (another layout); then it moves to them.
  - An unstamped peer glides between places over 200 ms, as before. With
    `prefers-reduced-motion`, neither plays back nor glides.
- **Color.** A peer's selection is tinted in their cursor's color, the color
  of their chip in the bar.
- **Cursor.** A cursor is an arrow in the peer's color and a label holding
  their avatar and name. The avatar is the peer's `avatar` picture, or their
  initial when they have none or it does not load.
- **Going still.** A cursor follows its peer's last move, timed on the page
  that draws it:

  | Still for | The cursor |
  |---|---|
  | under 3 s | shows the name |
  | 3 s | tucks the name behind the avatar; pointing within 36 px of it shows the name again |
  | 30 s | fades from this page; the peer's next move brings it back |

  With 15 or more cursors on screen the name tucks away after 1.2 s. A peer
  whose pointer leaves the plan, or whose tab is hidden, sends `at: null` and
  its cursor goes at once. Nothing fades on the peer's own screen: their
  pointer is the system's. The fade is display only and sends nothing.
- **Motion.** The name eases open and shut, a cursor that arrives or returns
  from a fade grows in from the arrow's tip, and a fade takes a second. With
  `prefers-reduced-motion` nothing travels, grows or blurs: names and cursors
  come and go by a short fade.
- **Fallback.** `CURSOR_STYLE` in `packages/presence/src/cursor.ts` picks
  the cursor. `original` draws the arrow and an always-on name, with no
  avatar and no idle rule, as shipped through 0.12. It is a switch in code,
  not an option a host or a reader can set.
- **Transient.** Nothing is stored: no outbox, no `localStorage`, no Ledger
  record. On `lost` every peer is forgotten; on `welcome` the controls send
  where the pointer is now, never the moves made while disconnected.
- **Self.** Events about the controls' own connection (`self`) are ignored.
- **Identity.** A peer's `name` is shown as text, never as markup; a peer
  whose fields are malformed, `sel` included, is dropped. An `avatar` the
  page will not load (section 4) costs the peer its picture, not its place.

A host without a presence service passes no `presence`, and the controls
behave exactly as before.

## 4. The presence service

The contract a service implements for both hosts. Paths are relative to the
SageOx API base the CLI already uses.

**Join.** `GET /api/v1/plans/{plan_id}/presence?revision=<sha256:…>` with
`Authorization: Bearer <token>` and `Accept: text/event-stream`.

- `plan_id` is the saved plan's canonical `pln_` id; `revision` is the
  `sha256:` digest of the plan bytes the page shows (the `revision` review
  drawings are stamped with).
- `200` opens a stream that stays open, with a keepalive comment at least
  every 25 seconds. A client ends a stream that is silent for 75 seconds and
  joins again.
- `401`, `403` or `404`: the service declines this reviewer or plan. A client
  waits minutes before asking again. Any other failure is retried with backoff
  from one second to 30.
- The service resolves the plan and admits only callers allowed to see its
  reviewers; a link to the plan alone is not enough.

**Events**, each one SSE event with a JSON `data` line:

| `event:` | `data` |
|---|---|
| `welcome` | `{"self": "<connection id>", "peers": [Peer, …]}`, first on every stream |
| `peer` | a Peer: `{"id", "name", "user", "revision", "at", "sel", "avatar"}`, on every join and move; `sel` only while that connection has a selection; `avatar` only for an account with a picture |
| `leave` | `{"id": "<connection id>"}`, when a stream closes or the service expires it |

`name` is the account's display name, never empty (the service supplies one
for an account without), and `user` a stable key for the account, both from
the token the connection joined with, never from anything a client sends. `id`, `user` and `revision` are at most 128 characters, `name` at most
200, an event's data at most 256 KiB. A client ignores events about its own
`self`, and fields it does not know: one peer carrying a field a client
predates must not fail the whole `welcome`.

`avatar` is optional: the address of the account's picture, from the token
like `name`. The page that draws the cursor requests it, so a client loads
only an `https` address of at most 2048 characters with no credentials in it,
sends no referrer, and draws the initial for anything else. A picture on
another origin is read anonymously, without the reader's cookies or HTTP
credentials for that host, so that host must allow the read with
`Access-Control-Allow-Origin`; a picture whose host does not is not shown. A
picture on the page's own origin is requested as the page's own resources
are, with its cookies.
`pkg/planreview/testdata/presence/avatars.json` holds the cases. A service
that sends none changes nothing: every cursor shows an initial.

**Move.** `POST /api/v1/plans/{plan_id}/presence/{connection}` with the same
token and `{"at": StampedAt | null, "sel": SelectionAt | null}`. `sel` is
optional, and a client omits it while nothing is selected, so a move with
neither a selection nor a stamp is the same bytes as before selections. The service checks the token
owns the connection, checks `at` and `sel` by section 1, and relays them as a
`peer` event, a stamp inside `at` untouched. A client whose stamped move is
refused (a service from before stamps) sends that connection locations
without one. A move replaces the connection's whole state: one without `sel`
clears its selection. A
client sends at most 30 moves a second per connection. A service may turn
faster ones away with HTTP 429; the client then sends its latest place again
on its next interval, so the place a pointer stops at always arrives. Any
other failed move is fire-and-forget: the next move or the next `welcome`
carries the pointer again.

**Lifecycle.** The stream is the connection: it lasts while its stream is
open, and a service that ends a connection, on expiry or lost access, closes
its stream, which the client joins again. Each tab is its own connection:
closing a stream leaves only that one, and the service tells the others with
`leave`. A connection whose stream is gone without a close, such as one held
by a server that crashed, is expired within about a minute.

**Nothing is kept.** Pointer positions and selections are never written to a
database, the Ledger, analytics or logs, and a reconnect starts from current
presence, not a replay.

## 5. `ox plan review`

The review page is served by a localhost server that holds no account
credentials in the page. The server joins the room on the page's behalf, as
the user signed in with `ox login`:

| Page → server | Server → service |
|---|---|
| `GET /events?t=<review token>&rev=<revision>&k=<page key>`: the live-reload stream, which also carries the room's events as `event: presence` | one join per open page, for the plan the server serves |
| `POST /presence` with `X-Review-Token` and `{"key", "at", "sel"}` | the page's latest pointer and selection, at most every 200 ms; `sel` only when there is one; a stamp inside `at` as the page sent it |

- The server joins only the saved plan it serves, by the `pln_` id in its
  event log. The page names its revision and a key, never a plan, room, path
  or identity; `/presence` refuses unknown fields and malformed pointers,
  stamps and selections. A stamp the service relays that this server would
  refuse costs the peer its playback, not its pointer.
- A page whose stream closes leaves the room, and a page whose server is
  gone stops showing anyone until it is back. When the review loop ends
  (Approve, idle, Ctrl-C), the server closes the pages' streams, so they leave
  the room and the command exits even with a tab open. A pointer move writes
  nothing, reloads nothing, and does not keep an idle review loop open.
- A service from before selections refuses a move carrying `sel`. The server
  then sends that connection the pointer alone, starting with the refused
  move at the next interval, so the pointer never stalls while words are
  selected and moves stay within the rate; a new connection offers
  selections again.
- A service from before stamps refuses a stamped pointer. The server drops
  the stamp first, then the selection if that is refused too, each once per
  connection, the same way.
- With no login for the project's endpoint, or no `pln_` id (a plan saved
  before ids existed), the server makes no presence request at all, and the
  page carries none of it. A declined join is asked again only after five
  minutes, and so is one whose login the auth server rejects; a login refresh
  lost on the network is retried like any transient failure. Reading, drafts,
  submission and Approve never wait on presence.

## 6. Revisions across hosts

A pointer is drawn, and a selection tinted, only between pages showing the
same revision. For an
authored HTML plan, `ox plan review` and a host that frames the stored
`plan.html` show the same bytes, so the same revision. For a markdown plan,
`ox plan review` renders its page from `plan.md` and names that revision,
while a host that frames the stored render names the render's: each lists the
other on another revision, and draws no pointer or selection. Two `ox plan
review` pages on one markdown plan see each other's pointers and selections.

## 7. Evidence

| Test | Proves |
|---|---|
| `TestBrowser_LocalAndFramedReviewersSeeEachOthersPointers` | A local page (1280 px) and a framed host (an offset frame in a 1000 px window) see each other's named pointer on the same word, through a scroll; a pointer in a section collapsed on the other side is drawn only once it is opened there; each tints exactly the words the other selects, across elements and at its own width, painted translucently in the other's chip color, from the first markable words, and clears them when they are let go; the word Devon's open note is about stays tinted for Avery after he clicks into the note, until he closes it; the framed plan hears no name or connection id; a reload leaves one cursor, not a ghost; a reloaded frame leaves no stale pointer; with its server gone, the page shows no one |
| `TestBrowser_PointerOnAnotherRevisionIsNeverDrawn` | Two local pages on one plan, on different revisions, list each other as on another revision and never draw each other's pointer |
| `TestReviewLoop_PresenceRelaysTheRoomBothWays` | The server relays joins, moves, selections and leaves between a page and a hosted viewer, under the service's names; a move with nothing selected carries no `sel`; a second tab leaves alone; live reloads share the stream |
| `TestReviewLoop_PresenceMovesAreCheckedAndScoped` | `/presence` refuses a missing token, a name, extra fields (the selected words among them), out-of-range values, a malformed stamp, half a selection, a key with no open stream, and oversized bodies |
| `TestPresenceBridge_RejoinSendsOnlyTheCurrentPointer` | A dropped connection says `lost`, rejoins, and sends only the current pointer |
| `TestPresenceBridge_SelectionsFallBackOnAnOlderService` | A service that refuses `sel` still gets every pointer, no sooner than the move interval after the refusal, and is offered a selection once per connection |
| `TestReviewLoop_PresenceRelaysStamps` | A page's stamp reaches the room as sent, and a hosted viewer's reaches the page; a malformed one from the service costs the peer its playback, not its pointer |
| `TestPresenceBridge_StampsFallBackOnAnOlderService` | A service that refuses stamps gets every pointer without one, keeps the selection it accepts, and is offered a stamp once per connection |
| `pointer-stamps.test.mjs` | The sender's trail, its anchor and box rules; playback moving every frame, scrolling, settling, restarting and honoring reduced motion; the host sending a stamp once, inside `at`, and drawing a stamped peer without a glide |
| `pointer-playout.test.mjs` (`@sageox/presence`) | Playback of the shared scenarios, frame for frame, in every copy that replays `pointer-playout.vectors.json` |
| `TestBrowser_SelectionFollowsARewrittenParagraph` | A selection is shared again under its paragraph's new anchor after each rewrite, including one that lands while the anchor index waits to be rebuilt |
| `TestPresenceBridge_ReconnectingPageReplacesItsConnection` | A page reconnecting under its key leaves the room once, not twice |
| `TestPresenceBridge_JoinsWithTheCurrentLogin` | A rejoin uses the login on disk, so signing in anew takes effect |
| `TestBrowser_PointerMovesNeverOverlap` | The controls send one move at a time, then the latest |
| `TestBrowser_ChangingPlanIsNotRehashedEveryFrame` | A plan rewriting itself every 16 ms is hashed a few times a second, not every frame |
| `TestPlanReview_ReportsHowTheSessionEnded` | A review session ends, and exits, with the reviewer's tab still open |
| `TestPresenceBridge_RetriesOnlyWhatMayRecover` | Declined joins are not retried soon; transient failures are; a silent stream is dropped and joined again |
| `TestNewPresenceBridge_OnlyForASavedPlanAndASignedInUser` | No login or no `pln_` id: no bridge and no request; a refresh lost on the network is retried soon, a rejected login waits |
| `TestPresence_SharedCases`, `protocol.test.mjs` | The Go bridge and the package apply the same pointer and selection rules |
| `TestBrowser_LocalAndFramedReviewersSeeEachOthersPointers` (still cursors) | A cursor held still tucks its name behind an avatar showing its initial, and pointing near it shows the name again: on the local page, over a framed plan whose host cannot see where its reader points, and at an avatar that hangs over no plan content |
| `cursor.test.mjs` (`@sageox/presence`) | When a cursor is moving, still or faded, by how long it has been still and how many are on screen; the timer for the next change always lands in the next stage; the fallback has no idle rule |
| `TestPresence_AvatarCases`, `cursor.test.mjs` | The Go bridge and the package load only an https avatar without credentials, and a bad one never costs a peer its cursor |

`fakePresence` in `cmd/ox/plan_review_presence_test.go` is a section 4
service for one plan, used by these tests.

## 8. Not covered

- **The presence service itself** is a separate implementation; end-to-end
  acceptance against it is pending that work and a released package.
- **Touch** pointers are not shared: a finger scrolls and taps, it does not
  hover.
- **Off-screen peers** are listed in the bar but have no edge indicator.
- **Clicks** are not shared: a peer's click draws nothing on other screens.
  That needs a new move field and a service that relays it.
- **How long a peer was still before this page met it** is unknown: a cursor
  already on the plan when a reader joins starts as just moved.
- **Words outside every markable element** at a selection's edge are not
  shared, the same content a pointer cannot name.
- **A selection is one range.** Dragged across content collapsed on the
  reviewer's page, such as a closed `<details>` or a hidden tab, it still
  covers that content, and a teammate who has it open sees it tinted.
- **A browser without the CSS Custom Highlight API** shares its reviewer's
  selection but tints no one else's.
- **A host that mounts the review controls only for review** shows presence
  only while they are mounted.
