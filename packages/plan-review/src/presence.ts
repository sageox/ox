// Live presence, in the trusted host: who else has this plan open, their
// pointers, drawn as cursors labeled with their avatar and name, and the
// words they have selected, tinted in the same colors. A cursor held still
// tucks its name away, then fades (cursor.ts says when). The presence service names
// everyone from their sign-in; the document tools only turn pointers and
// selections into content locations and back (pointer.ts), under keys and
// colors the host gives them, so a framed plan never learns who points at or
// selects what. Nothing here is stored or queued: only this reviewer's latest
// pointer and selection are sent, every peer is forgotten when the connection
// drops, and a reconnect starts from the service's own word on who is here now.
//
// A location may carry a stamp (StampedAt in protocol.ts): when the pointer
// was sampled, and its path over the last moments. The document tools play a
// stamped pointer back along that path (pointer.ts says why there) and say so
// with `live` places, which are drawn as they come; a pointer without one
// eases to each new place as before.

// the published types name no type of @sageox/presence, whose source this
// package's bundle carries but its installs never fetch
import { CURSOR_STYLE, avatarOf, colorOf, initialOf, isNear, named, stageEndsIn, stageOf, type CursorStage } from '@sageox/presence';
import type { HostPort } from './ports.js';
import { MAX_POINTERS, pointerAt, selectionAt, stampOf, type Locate, type Located, type PointerAt, type SelectionAt, type Stamp, type StampedAt, type Tinted } from './protocol.js';

/** Another connection to the plan, as the presence service describes it. */
export interface Peer {
  /** The connection: one per tab, unique in the plan's room. */
  id: string;
  /** The account's display name, from its sign-in. */
  name: string;
  /** A stable key for the account, so one person's tabs share a color. */
  user: string;
  /** The revision that connection shows: "sha256:" and the hex SHA-256 of its plan bytes. */
  revision: string;
  /**
   * Where its pointer rests on the plan, or null. From a client that stamps
   * its moves it carries their `t` and `trail` too, and this page plays the
   * pointer's path back; without them, the cursor eases to each new place.
   */
  at: StampedAt | null;
  /** The words it has selected; absent or null when none. */
  sel?: SelectionAt | null;
  /** The account's picture, an https address; absent or null when it has none, and its initial is drawn. */
  avatar?: string | null;
}

/** What a presence service says, in order. */
export type PresenceEvent =
  /** Joined, or joined again after a drop: this connection's id, and everyone else here now. */
  | { type: 'welcome'; self: string; peers: Peer[] }
  /** Someone joined or moved: the whole peer, the latest wins. */
  | { type: 'peer'; peer: Peer }
  /** Someone left, or the service expired them. */
  | { type: 'leave'; id: string }
  /** The connection dropped: nobody is known to be here until the next welcome. */
  | { type: 'lost' };

/** How a host reaches its presence service, with the reviewer's credentials. */
export interface PresenceTransport {
  /**
   * join enters the plan's room as the signed-in reviewer showing revision,
   * and stays: after a drop it says `lost`, reconnects, and says `welcome`
   * again. A service that offers this reviewer no presence on this plan
   * never says welcome, and the plan reads as it always did.
   */
  join(revision: string, on: (e: PresenceEvent) => void): PresenceLink;
}

export interface PresenceLink {
  /**
   * Where this reviewer's pointer rests now and the words they have
   * selected, each null when there is none. Only the latest matters: drop
   * any not yet sent. A promise returned holds the next move until it
   * settles, so moves never overlap and cannot arrive out of order.
   * `at` carries a stamp (`t` and `trail`) when the pointer moved just now,
   * so other pages play its path back. A service from before stamps may
   * refuse a location that has one: send it pointerAt(at), which drops
   * both, and only that smoothness is lost.
   */
  move(at: StampedAt | null, sel: SelectionAt | null): void | Promise<unknown>;
  /** Leave the room. */
  leave(): void;
}

export interface Presence {
  /**
   * This reviewer's pointer, as the document tools located it, and where it
   * is in the document's viewport: view is set even over a gap that names
   * no content, stays on this page, and decides which still cursor it is near.
   * stamp is at's, from document tools that stamp.
   */
  pointer(at: PointerAt | null, view?: { x: number; y: number } | null, stamp?: Stamp | null): void;
  /** The words this reviewer has selected, as the document tools located them. */
  selection(sel: SelectionAt | null): void;
  /** Where the document placed the peers' pointers. */
  located(points: Located[]): void;
  /** The document is listening: ask it to place the pointers and tint the selections again. */
  ready(): void;
  /** The frame moved in this window: the cursors follow it. */
  reposition(): void;
  leave(): void;
}

// ms: the most often a moving pointer is sent (5 a second). Each move is an HTTP
// request, and a service's edge may count requests per address, an address a
// whole office shares, so faster pointers wait for a socket. host.css glides an
// unstamped cursor this long.
const SEND_EVERY = 200;
const MAX_NAME = 200;
const GLIDE = 200; // ms an unstamped cursor takes to reach its peer's new place (host.css)
// ms: a stamp the document tools gave longer ago than this is where the
// pointer stopped, not motion; sent as motion, it would read to every other
// page as a burst that came very late, and hold their playback back
const STAMP_FRESH = 1000;
const NAME_MAX = 180; // px: the widest a name is drawn before it is cut short (host.css)
const ARROW = '<svg width="16" height="20" viewBox="0 0 16 20" aria-hidden="true"><path d="M1 1l13.5 10.2-6.1.9-3.3 6.4z" fill="currentColor" stroke="#111411" stroke-width="1.2" stroke-linejoin="round"/></svg>';

const color = (user: string) => 'rev-c' + colorOf(user);
const short = (v: unknown, n: number): v is string => typeof v === 'string' && v.length > 0 && v.length <= n;

/** A peer as this page holds it: its location plain, and the stamp it came with beside it. */
type Seen = Omit<Peer, 'at'> & { at: PointerAt | null; t?: number; trail?: Stamp['trail'] };

// peerOf checks one peer the transport delivered; the service is trusted, but
// its words still reach this page's markup, and a location the document
// would refuse drops the whole locate.
function peerOf(v: unknown): Seen | null {
  const p = v as Record<string, unknown> | null;
  if (!p || typeof p !== 'object' || !short(p.id, 128) || !short(p.name, MAX_NAME) || !short(p.user, 128) || !short(p.revision, 128)) return null;
  // no location, or null: pointing nowhere; the same for a selection
  const at = p.at == null ? null : pointerAt(p.at);
  const sel = p.sel == null ? null : selectionAt(p.sel);
  if ((p.at != null && !at) || (p.sel != null && !sel)) return null;
  // a picture this page should not load costs the peer its picture, not its place
  const peer: Seen = { id: p.id, name: p.name, user: p.user, revision: p.revision, at, sel, avatar: avatarOf(p.avatar) };
  // and a malformed stamp its playback
  const raw = p.at as Record<string, unknown> | null;
  const stamp = at && raw && stampOf(at, raw.t, raw.trail);
  if (stamp) { peer.t = stamp.t; peer.trail = stamp.trail; }
  return peer;
}

/** One drawn cursor: its elements, and what they were last told to show. */
interface Drawn {
  el: HTMLElement;
  av: HTMLElement;
  nm: HTMLElement;
  name: string;
  avatar: string | null;
  stage: CursorStage | '';
  bloom: boolean;
  glideUntil: number; // on this page's clock: a glide to its peer's last move is still in flight
}

/**
 * startPresence joins transport's room showing revision, lists who is here
 * in `here`, and draws their cursors over the plan: over frame when the plan
 * is framed, else over this window. port reaches the document tools, which
 * place each pointer. style is cursor.ts's fallback switch: hosts never pass
 * it, and mountHostControls offers no way to.
 */
export function startPresence(port: HostPort, transport: PresenceTransport, revision: string, here: HTMLElement, frame?: HTMLIFrameElement, style: 'blend' | 'original' = CURSOR_STYLE): Presence {
  let self = '';
  let live = false;
  let gone = false;
  const peers = new Map<string, Seen>();
  // The document places pointers under keys minted here, never the
  // service's connection ids
  const keys = new Map<string, string>(), ids = new Map<string, string>();
  let minted = 0;
  let placed: Located[] = [];
  const glide = new Set<string>(); // keys whose peer moved since the last placement: they ease to the new spot
  const movedAt = new Map<string, number>(); // by connection: when its pointer last moved, on this page's clock
  const stampedAt = new Map<string, number>(); // by connection: when its latest stamp arrived, on this page's clock
  const layer = document.createElement('div');
  layer.className = 'rev-cursors' + (style === 'original' ? ' rev-cursors-original' : '');
  layer.setAttribute('aria-hidden', 'true');
  document.body.appendChild(layer);
  const cursors = new Map<string, Drawn>();
  // Where this reader points, in the document's viewport, the space the
  // document places cursors in; null off the document.
  let me: { x: number; y: number } | null = null;
  let redraw = 0; // an animation frame waiting to draw again
  let wake: ReturnType<typeof setTimeout> | undefined; // when a still cursor next changes by itself
  // A name measured before its font arrived is measured again once it has:
  // the label's own weight is often the first use of it on the page.
  const fonts = typeof document.fonts?.addEventListener === 'function' ? document.fonts : null;
  const remeasure = () => { cursors.forEach((c) => { c.name = ''; }); draw(); };
  fonts?.addEventListener('loadingdone', remeasure);
  let listed = ''; // who the chips show, as JSON
  let tinted = ''; // the selections the document was last asked to tint, as JSON

  let mine: PointerAt | null = null, mySel: SelectionAt | null = null, sent = '[null,null]', last = 0, moving = false;
  // mine's stamp and when the document tools gave it; and the t of the last stamp sent
  let myStamp: Stamp | null = null, myStampAt = 0, stampedSent: number | null = null;
  let timer: ReturnType<typeof setTimeout> | undefined;
  const link = transport.join(revision, on);

  function on(e: PresenceEvent) {
    if (gone) return;
    switch (e.type) {
      case 'welcome':
        self = typeof e.self === 'string' ? e.self : '';
        peers.clear();
        movedAt.clear();
        stampedAt.clear();
        // where each peer is now, not motion: a stamp in it is however old
        // its last move is, so the next move starts playback afresh
        (Array.isArray(e.peers) ? e.peers : []).forEach((p) => add(p, true));
        live = true;
        // the service knows nothing of this connection yet: tell it where the pointer is now
        sent = '';
        // the resend carries the location only: motion recorded while the
        // connection was down is stale; the next fresh stamp goes as normal
        stampedSent = myStamp ? myStamp.t : null;
        send(true);
        break;
      case 'peer':
        add(e.peer);
        break;
      case 'leave':
        peers.delete(e.id);
        movedAt.delete(e.id);
        stampedAt.delete(e.id);
        break;
      case 'lost':
        live = false;
        peers.clear();
        movedAt.clear();
        stampedAt.clear();
        break;
    }
    update();
  }
  function add(v: unknown, snapshot = false) {
    const p = peerOf(v);
    if (!p || p.id === self) return;
    if (snapshot) { delete p.t; delete p.trail; }
    const was = peers.get(p.id);
    const moved = !was || JSON.stringify(was.at) !== JSON.stringify(p.at);
    // read before any stamp is inherited: a fresh stamp is news
    const fresh = p.t !== undefined && p.t !== was?.t;
    // a move with no stamp to a place unchanged (a selection, a snapshot)
    // is no news about motion: the stamp the place came with stands
    if (was && !moved && p.t === undefined && was.t !== undefined) { p.t = was.t; p.trail = was.trail; }
    if (fresh) stampedAt.set(p.id, performance.now());
    if (p.t === undefined) stampedAt.delete(p.id);
    if (was && moved) glide.add(keyOf(p.id));
    // a pointer that arrives or moves is awake; one that only changed its
    // selection has not moved. How long a peer was still before this page
    // met it is unknown, so it starts awake. A fresh stamp with motion wakes
    // it too, even back at its last place: that excursion is played, so it
    // must be seen.
    if ((moved || (fresh && p.trail?.length)) && p.at) movedAt.set(p.id, performance.now());
    peers.set(p.id, p);
  }
  function keyOf(id: string) {
    let k = keys.get(id);
    if (!k) {
      k = 'p' + (++minted);
      keys.set(id, k);
      ids.set(k, id);
    }
    return k;
  }

  // send passes this reviewer's latest pointer and selection to the service,
  // at most once every SEND_EVERY ms; now sends them at once.
  function send(now: boolean) {
    if (!live || gone || (timer !== undefined && !now)) return;
    clearTimeout(timer);
    timer = setTimeout(flush, now ? 0 : Math.max(0, last + SEND_EVERY - Date.now()));
  }
  function flush() {
    timer = undefined;
    const at = mine, sel = mySel, s = JSON.stringify([at, sel]);
    // a stamp goes once, known by its t, and only while fresh: a selection
    // alone, or a resend after a reconnect, moves nothing. A fresh one goes
    // even to the location last sent: the pointer went and came back between
    // two sends, and that motion is news.
    const stamp = at && myStamp && myStamp.t !== stampedSent && performance.now() - myStampAt < STAMP_FRESH ? myStamp : undefined;
    if (!live || gone || moving || (s === sent && !stamp)) return;
    sent = s;
    last = Date.now();
    moving = true;
    if (stamp) stampedSent = stamp.t;
    const stamped: StampedAt | null = at && stamp ? { ...at, t: stamp.t, trail: stamp.trail } : at;
    Promise.resolve().then(() => link.move(stamped, sel)).catch(() => {}).then(() => { moving = false; send(false); });
  }

  // update lists who is here and asks the document to place every pointer,
  // and tint every selection, on this revision; neither is ever drawn on
  // another revision.
  function update() {
    if (gone) return;
    keys.forEach((k, id) => { if (!peers.has(id)) { keys.delete(id); ids.delete(k); } });
    renderHere();
    const points: Locate[] = [];
    const sels: Tinted[] = [];
    const now = performance.now();
    peers.forEach((p) => {
      if (p.revision !== revision) return;
      if (p.at && points.length < MAX_POINTERS) {
        const point: Locate = { key: keyOf(p.id), at: p.at };
        // the document places each sample once, on arrival; resent, it skips the ones it has
        if (p.t !== undefined) { point.t = p.t; point.trail = p.trail || []; point.age = Math.round(now - (stampedAt.get(p.id) ?? now)); }
        points.push(point);
      }
      if (p.sel && sels.length < MAX_POINTERS) sels.push({ color: colorOf(p.user), sel: p.sel });
    });
    port.send({ type: 'locate', points });
    // unlike pointers, which glide, a selection changes rarely: the document
    // tints it again only when it does
    const s = JSON.stringify(sels);
    if (s !== tinted) { tinted = s; port.send({ type: 'selections', items: sels }); }
    // a cursor whose peer left, or whose pointer left the plan, goes now,
    // not at the document's next answer
    cursors.forEach((c, k) => {
      const id = ids.get(k), p = id ? peers.get(id) : undefined;
      if (!p || !p.at) { c.el.remove(); cursors.delete(k); }
    });
  }

  // watching is whether any cursor on screen has tucked its name away, so
  // that where this reader points decides what is drawn.
  function watching() {
    if (style === 'original') return false;
    for (const c of cursors.values()) if (c.stage === 'still') return true;
    return false;
  }

  // Who is here, one chip per person, in their cursor's color. A person on
  // another revision is named as such, since their pointer is never drawn
  // on this one. The chips are redrawn only when that changes, not on every
  // move: a chip's title, the only place its full name shows, would vanish
  // under the reader's hover.
  function renderHere() {
    const people = new Map<string, { name: string; same: boolean }>();
    peers.forEach((p) => {
      const was = people.get(p.user);
      people.set(p.user, { name: p.name, same: (!!was && was.same) || p.revision === revision });
    });
    const now = JSON.stringify([...people]);
    if (now === listed) return;
    listed = now;
    here.textContent = '';
    here.hidden = !people.size;
    let other = 0, otherName = '';
    people.forEach((p, user) => {
      const chip = document.createElement('span');
      chip.className = 'rev-peer ' + color(user) + (p.same ? '' : ' rev-peer-other');
      chip.textContent = (Array.from(p.name.trim())[0] || '?').toUpperCase(); // a code point, never half of one
      chip.title = p.same ? p.name + ' is here' : p.name + ' is viewing another revision of this plan';
      here.appendChild(chip);
      if (!p.same) { other++; otherName = p.name; }
    });
    if (other) {
      const note = document.createElement('span');
      note.className = 'rev-here-note';
      note.textContent = (other === 1 ? otherName : other + ' people') + ' on another revision';
      here.appendChild(note);
    }
  }

  // draw puts a cursor where the document placed each pointer, offset by the
  // frame's box and clipped to it, in the stage its stillness puts it in.
  // applied is true when the document has just answered with new placements:
  // only then does a peer's move start its glide, so a redraw that comes
  // first, for a name or a stage, cannot spend the glide on the old place.
  function draw(applied = false) {
    let b = { left: 0, top: 0, right: innerWidth, bottom: innerHeight };
    if (frame) {
      // the framed document's viewport: the frame's box inside its border
      const r = frame.getBoundingClientRect(), left = r.left + frame.clientLeft, top = r.top + frame.clientTop;
      b = { left, top, right: left + frame.clientWidth, bottom: top + frame.clientHeight };
    }
    const clip = { left: Math.max(b.left, 0), top: Math.max(b.top, 0), right: Math.min(b.right, innerWidth), bottom: Math.min(b.bottom, innerHeight) };
    const drawn = new Set<string>();
    const now = performance.now();
    let next: number | null = null; // ms until the first cursor here changes stage by itself
    const shown: Array<{ p: Located; id: string; peer: Peer; x: number; y: number }> = [];
    placed.forEach((p) => {
      const id = ids.get(p.key), peer = id ? peers.get(id) : undefined;
      if (!id || !peer || !peer.at) return;
      const x = b.left + p.x, y = b.top + p.y;
      if (x < clip.left || y < clip.top || x > clip.right || y > clip.bottom) return;
      shown.push({ p, id, peer, x, y });
    });
    // in a crowd a name tucks away sooner, so names never bury the plan
    shown.forEach(({ p, id, peer, x, y }) => {
      let c = cursors.get(p.key);
      const fresh = !c;
      if (!c) cursors.set(p.key, c = make());
      label(c, peer);
      const idle = now - (movedAt.get(id) ?? now);
      const stage = stageOf(idle, style, shown.length);
      // p and me are both in the document's viewport, so the frame's offset cancels
      const isNamed = named(stage, !!me && isNear(me.x, me.y, p.x, p.y), style);
      // a glide outlasts this draw: a later redraw must not cut it short. A
      // place from playback is already in motion: easing toward it as well
      // would lag it, so it is drawn as it comes, and ends any glide
      if (p.live) c.glideUntil = 0;
      else if (applied && glide.has(p.key)) c.glideUntil = now + GLIDE;
      c.el.className = 'rev-cursor ' + color(peer.user) + (isNamed ? ' rev-named' : '') + (now < c.glideUntil ? ' rev-glide' : '');
      // a cursor that arrives, or comes back from a fade, blooms in from the arrow's tip
      if (style !== 'original' && stage !== 'faded' && (fresh || c.stage === 'faded')) {
        c.bloom = !c.bloom;
        c.el.dataset.bloom = c.bloom ? 'a' : 'b'; // two names for one animation: changing the name restarts it
      }
      if (c.stage !== stage) c.el.dataset.stage = c.stage = stage;
      c.el.style.transform = 'translate(' + x + 'px,' + y + 'px)';
      drawn.add(p.key);
      const ends = stageEndsIn(idle, style, shown.length);
      if (ends !== null && (next === null || ends < next)) next = ends;
    });
    if (applied) glide.clear();
    cursors.forEach((c, k) => { if (!drawn.has(k)) { c.el.remove(); cursors.delete(k); } });
    clearTimeout(wake);
    wake = next === null ? undefined : setTimeout(() => draw(), next + 16);
  }
  function make(): Drawn {
    const el = document.createElement('div');
    el.innerHTML = '<div class="rev-cursor-in">' + ARROW + '<span class="rev-cursor-tag"><span class="rev-cursor-av"></span><span class="rev-cursor-nm"><span class="rev-cursor-name"></span></span></span></div>';
    layer.appendChild(el);
    return { el, av: el.querySelector('.rev-cursor-av') as HTMLElement, nm: el.querySelector('.rev-cursor-name') as HTMLElement, name: '', avatar: null, stage: '', bloom: false, glideUntil: 0 };
  }
  // label writes who a cursor is: their name as text, never markup, and
  // their picture over the initial that stands in until it loads, and for
  // good when it does not. The initial is drawn by host.css from an
  // attribute, so the cursor's text stays the name alone.
  function label(c: Drawn, peer: Peer) {
    if (c.name !== peer.name) {
      c.name = peer.name;
      c.nm.textContent = peer.name;
      c.av.dataset.initial = initialOf(peer.name);
      // the name's own width, so host.css can ease the label open and shut;
      // unmeasurable while the page is not laid out, and then it does not ease
      const w = c.nm.offsetWidth;
      if (w) c.el.style.setProperty('--rev-nw', Math.min(w, NAME_MAX) + 1 + 'px');
      else c.el.style.removeProperty('--rev-nw');
    }
    const avatar = peer.avatar || null;
    if (c.avatar === avatar) return;
    c.avatar = avatar;
    c.av.textContent = '';
    if (!avatar) return;
    const img = document.createElement('img');
    img.alt = '';
    img.decoding = 'async';
    img.referrerPolicy = 'no-referrer'; // the address of the plan stays here
    // read across origins without this reader's cookies or sign-in for that
    // host: the address is the service's to choose, and must not become a
    // request made as the reader. A host that does not allow such a read
    // costs the picture, and the initial shows.
    img.crossOrigin = 'anonymous';
    img.onerror = () => img.remove();
    img.src = avatar;
    c.av.appendChild(img);
  }

  return {
    pointer(at, view, stamp) {
      mine = at;
      myStamp = at && stamp ? stamp : null;
      myStampAt = performance.now();
      send(false);
      me = view || null;
      // only a still cursor cares where this reader points
      if (watching() && !redraw) redraw = requestAnimationFrame(() => { redraw = 0; if (!gone) draw(); });
    },
    selection(sel) {
      mySel = sel;
      send(false);
    },
    located(points) {
      placed = points;
      draw(true);
    },
    ready() {
      tinted = ''; // a document that loaded again has tinted nothing
      update();
    },
    reposition: () => draw(),
    leave() {
      if (gone) return;
      gone = true;
      clearTimeout(timer);
      clearTimeout(wake);
      cancelAnimationFrame(redraw);
      fonts?.removeEventListener('loadingdone', remeasure);
      link.leave();
      port.send({ type: 'locate', points: [] });
      port.send({ type: 'selections', items: [] });
      layer.remove();
      here.textContent = '';
      here.hidden = true;
    },
  };
}
