// Live pointers and selections, inside the plan document. The reviewer's
// pointer is shared as the content under it (PointerAt in protocol.ts), and
// the words they select as two places in the text (SelectionAt), never as
// screen coordinates. Another reviewer's location is turned back into a point
// in this document's viewport, unless this render cannot show that content,
// and their selection back into the same words, tinted in the color the host
// gave them. The host draws the cursors and the names; like the rest of the
// document tools, this reads no storage and makes no request.
//
// Motion travels as a stamp inside each location (@sageox/presence): when
// it was sampled, and the samples before it, so another reviewer's page plays
// the hand's path back instead of hopping between sends. The playback runs
// here, not in the host, because only this document can turn a location into
// a place: each sample is placed once, on arrival, into this document's own
// coordinates, and every frame of playback is then a subtraction of the
// scroll, with no message per sample. A host whose document tools predate
// stamps gets no `live` places and eases between locations as before.

import { markables, shownBox } from './draw.js';
import { arrive, decode, encode, play, record, track, type Sample, type Track } from '@sageox/presence';
import { COLORS, MAX_PATH, type Locate, type Located, type PointerAt, type SelectionAt, type Stamp, type TextAt, type Tinted } from './protocol.js';
import { r1 } from './region.js';

export interface PointerLayer {
  /** Places these pointers: answered now, again whenever the layout moves one, and every frame while a stamped one plays back. A pointer this render cannot show is left out. */
  locate(points: Locate[]): void;
  /** Tints these selections, each in its color, until the next call. A selection this render cannot find is left out. */
  selections(items: Tinted[]): void;
  /** The words the reviewer's open note is about, or null: shared as their selection while the page has none of its own. */
  hold(range: Range | null): void;
  /** The page is ready to anchor on: its diagrams are drawn. Nothing is shared, placed or tinted before. */
  start(): void;
}

// What is not the plan's own: marks the review layer paints in, and markup
// that never renders. anchorText leaves out the same.
const SKIP = '.rev-glyph, script, style, noscript, template';
const STEP = 33; // ms between captures of a moving pointer (about 30 a second)
// Playback options for a peer's pointer. Hosts send a moving pointer every 200 ms
// (presence.ts SEND_EVERY); a cap on how far behind playback runs that is under
// that interval holds the cursor still before each send arrives, then jumps.
// At 5 a second, 0.2.0's quicker easing (16 ms) stops the cursor on about 15%
// of moving frames over a lossy link; 40 ms brings that near 0.1's level at
// the same lag.
const PLAYOUT = { delayMax: 200, ease: 40 };
const NOWHERE = '[null,null]'; // no pointer over the document, as share() remembers it
const REHASH_EVERY = 250; // ms: the most often a plan that keeps changing has its anchors hashed again
const SETTLE = 24; // px: a pointer at rest further than this from where its words are here was sent from another layout, and moves to its words

const kids = (el: Element): Element[] => Array.prototype.filter.call(el.children, (c: Element) => !c.matches(SKIP)) as Element[];
const nonSpace = (s: string) => s.replace(/\s+/g, '').length;
const frac = (d: number, size: number) => (size >= 1 ? Math.round(Math.min(1, Math.max(0, d / size)) * 1000) / 1000 : 0.5);
const words = (root: Element) => document.createTreeWalker(root, NodeFilter.SHOW_ELEMENT | NodeFilter.SHOW_TEXT, {
  acceptNode: (n) => (n.nodeType === 3 ? NodeFilter.FILTER_ACCEPT : (n as Element).matches(SKIP) ? NodeFilter.FILTER_REJECT : NodeFilter.FILTER_SKIP),
});

// caretAt is the text position under a point: caretPositionFromPoint where
// the browser has it, else WebKit's caretRangeFromPoint.
function caretAt(x: number, y: number): [Node, number] | null {
  const d = document as unknown as {
    caretPositionFromPoint?: (x: number, y: number) => { offsetNode: Node; offset: number } | null;
    caretRangeFromPoint?: (x: number, y: number) => Range | null;
  };
  if (d.caretPositionFromPoint) {
    const p = d.caretPositionFromPoint(x, y);
    return p ? [p.offsetNode, p.offset] : null;
  }
  const r = d.caretRangeFromPoint ? d.caretRangeFromPoint(x, y) : null;
  return r ? [r.startContainer, r.startOffset] : null;
}
function charBox(node: Text, i: number): DOMRect | null {
  if (i < 0 || i >= node.data.length) return null;
  const range = document.createRange();
  range.setStart(node, i);
  range.setEnd(node, i + 1);
  const r = range.getBoundingClientRect();
  return r.height ? r : null;
}
// pathTo is the child path from host down to el, or null when el sits in
// markup the review layer added; follow walks it back.
function pathTo(host: Element, el: Element): number[] | null {
  const path: number[] = [];
  for (let n = el; n !== host; ) {
    const p = n.parentElement;
    const i = p ? kids(p).indexOf(n) : -1;
    if (!p || i < 0 || path.length === MAX_PATH) return null;
    path.unshift(i);
    n = p;
  }
  return path;
}
function follow(host: Element, path: number[]): Element | null {
  let n: Element | undefined = host;
  for (let i = 0; n && i < path.length; i++) n = kids(n)[path[i]];
  return n || null;
}
// charsBefore is how many non-space characters of host precede offset off of
// its text node; undefined when node sits in a mark the review layer painted.
function charsBefore(host: Element, node: Text, off: number): number | undefined {
  let n = 0;
  const w = words(host);
  for (let t = w.nextNode(); t; t = w.nextNode()) {
    if (t === node) return n + nonSpace(node.data.slice(0, off));
    n += nonSpace((t as Text).data);
  }
  return undefined;
}
// charOf finds host's non-space character k, counting from 0: its text node
// and index. Just past the last one, it names the last one, as past.
function charOf(host: Element, k: number): { t: Text; i: number; past: boolean } | null {
  let n = 0, last: { t: Text; i: number; past: boolean } | null = null;
  const w = words(host);
  for (let t = w.nextNode() as Text | null; t; t = w.nextNode() as Text | null) {
    for (let i = 0; i < t.data.length; i++) {
      if (/\s/.test(t.data.charAt(i))) continue;
      if (n++ === k) return { t, i, past: false };
      last = { t, i, past: true };
    }
  }
  return n === k ? last : null;
}

const thousandth = (n: number) => Math.round(n * 1000) / 1000;
// runOf names the content a trail is taken over: a new anchor, or another
// occurrence of a repeated one, starts a new trail.
const runOf = (at: PointerAt) => at.anchor + ':' + (at.nth || 0) + ':' + (at.of || 1);
/** The element whose box a location's x and y are fractions of: its anchor's occurrence, and the path inside it. */
const boxKeyOf = (at: PointerAt) => runOf(at) + ':' + (at.path ? at.path.join('.') : '');

/** A box in document pixels: the viewport box plus the scroll. */
export interface PageBox {
  left: number;
  top: number;
  width: number;
  height: number;
}

/**
 * trailer keeps this reader's own pointer lately, in document pixels on this
 * page's clock, and stamps each location shared with it.
 */
export function trailer() {
  let raw: Sample[] = [];
  let run = '';
  return {
    /** A pointer sample; record thins them, so a fast mouse still fills the whole window. */
    add(x: number, y: number, t: number): void {
      record(raw, { x, y, t });
    },
    /**
     * The stamp for at, located from the sample `now`: its time, and the
     * samples before it as fractions of box, the element at's x and y are
     * fractions of. A trail shares its anchor: when at names another, only
     * `now` is kept. Within one anchor it survives the pointer crossing into
     * another element (a word in bold, a node of a diagram), but only the
     * samples inside box travel: a fraction outside [0, 1] is no place in
     * at's frame, which at's own x and y never leave. The receiver already
     * holds the earlier sends.
     */
    stamp(at: PointerAt, now: { x: number; y: number; t: number }, box: PageBox): Stamp | null {
      record(raw, now);
      if (runOf(at) !== run) {
        raw.splice(0, raw.length - 1);
        run = runOf(at);
      }
      const newest = raw[raw.length - 1];
      if (!newest) return null;
      const sized = box.width >= 1 && box.height >= 1;
      const inside = (n: number) => n >= 0 && n <= 1;
      const older = sized
        ? raw.slice(0, -1).map((s) => ({ x: thousandth((s.x - box.left) / box.width), y: thousandth((s.y - box.top) / box.height), t: s.t })).filter((s) => inside(s.x) && inside(s.y))
        : [];
      return encode([...older, { x: at.x, y: at.y, t: newest.t }]);
    },
    /** The pointer left the plan: the next trail starts afresh. */
    clear(): void {
      raw = [];
      run = '';
    },
  };
}

/** How playback reaches this render's layout; pointerLayer passes the page's own, tests a model of one. */
export interface Layout {
  /** The viewport box at's x and y are fractions of, or null when this render cannot show at. */
  box(at: PointerAt): { left: number; top: number; width: number; height: number } | null;
  /** Where at lands on this render, in viewport pixels: on its words when it names them; null when it cannot be shown. */
  place(at: PointerAt): [number, number] | null;
  /** How far the page is scrolled, in pixels. */
  scroll(): [number, number];
  /** The viewport's width and height: a place outside it is not shown. */
  size(): [number, number];
}

/**
 * playback plays stamped pointers back on this render. Each sample is placed
 * once, as it arrives, in document pixels through the box of the location it
 * came with; a frame subtracts the scroll. Placed here, the anchors of one
 * page share one frame, so a pointer that crosses from one to the next keeps
 * its one track and its one clock rather than starting again, as playing in
 * each anchor's fractions would have to. A pointer with no stamp, or any
 * pointer while the reader asks for reduced motion, is placed where it rests,
 * as before.
 */
export function playback(layout: Layout) {
  // by key: the track, its newest sample's time, and the location its held
  // samples were placed through, with that box's document-pixel origin then
  const runs = new Map<string, { tr: Track; newest: number; at: PointerAt | null; origin: [number, number] }>();
  return {
    /** Takes the stamps of these pointers, received `age` ms before now. Any other pointer's playback ends. */
    feed(points: readonly Locate[], now: number, still: boolean): void {
      const kept = new Set<string>();
      for (const p of points) {
        const samples = still ? null : decode(p.at.x, p.at.y, p.t, p.trail);
        if (!samples) continue;
        kept.add(p.key);
        let run = runs.get(p.key);
        // a clock that ran back is another sender's: two clocks never share a track
        if (!run || p.t! < run.newest) runs.set(p.key, run = { tr: track(PLAYOUT), newest: -Infinity, at: null, origin: [0, 0] });
        const b = layout.box(p.at);
        if (!b) continue; // not shown here: nothing to play until it is
        const [sx, sy] = layout.scroll();
        const left = b.left + sx, top = b.top + sy;
        // the samples held were placed through a box where it was then: carry
        // them by how far that box has moved since (a nested scroll), so all
        // of them share the one origin frame measures from, even when this
        // feed adds none (a stamp sent again). Never by the gap between two
        // boxes: crossing into another element moves nothing already placed.
        const then = run.at && (boxKeyOf(run.at) === boxKeyOf(p.at) ? b : layout.box(run.at));
        if (then) for (const s of run.tr.path) { s.x += then.left + sx - run.origin[0]; s.y += then.top + sy - run.origin[1]; }
        // that box is out of view now (scrolled out of its panel): where its
        // samples belong is unknown, so playback starts afresh from this feed
        else if (run.at) run.tr = track(PLAYOUT);
        run.at = p.at;
        run.origin = [left, top];
        arrive(run.tr, samples.map((s) => ({ x: left + s.x * b.width, y: top + s.y * b.height, t: s.t })), now - (p.age && p.age > 0 ? p.age : 0));
        run.newest = Math.max(run.newest, p.t!);
      }
      for (const k of [...runs.keys()]) if (!kept.has(k)) runs.delete(k);
    },
    /** Where each pointer is drawn on the frame at `now`, and whether any is still moving. */
    frame(points: readonly Locate[], now: number): { out: Located[]; moving: boolean } {
      const out: Located[] = [];
      let moving = false;
      const [sx, sy] = layout.scroll(), [w, h] = layout.size();
      const outside = (x: number, y: number) => x < 0 || y < 0 || x > w || y > h;
      for (const p of points) {
        const run = runs.get(p.key);
        const played = run ? play(run.tr, now) : null;
        const b = played ? layout.box(p.at) : null;
        // a location this render cannot show (a closed section) hides the
        // pointer, moving or not: its cached track still holds old pixels
        if (played && !b) continue;
        if (!played || !run || !b) {
          const pt = layout.place(p.at);
          if (pt) out.push({ key: p.key, x: pt[0], y: pt[1] });
          continue;
        }
        // the box moved since the samples were placed (a nested scroll, a
        // reflow): the cursor goes with its words, even by less than SETTLE
        let x = played.x + (b.left + sx - run.origin[0]) - sx, y = played.y + (b.top + sy - run.origin[1]) - sy;
        let live = true;
        if (played.moving) moving = true;
        else {
          // at rest: where the hand stopped, unless its words are elsewhere
          // here (the sender's page was laid out at another width), or a
          // reflow since moved them into view while that place stayed out
          const pt = layout.place(p.at);
          if (!pt) continue;
          if (Math.hypot(pt[0] - x, pt[1] - y) > SETTLE || outside(x, y)) { x = pt[0]; y = pt[1]; live = false; }
        }
        if (outside(x, y)) continue;
        out.push(live ? { key: p.key, x: r1(x), y: r1(y), live: true } : { key: p.key, x, y });
      }
      return { out, moving };
    },
  };
}

/**
 * pointerLayer shares this document's pointer through moved and its selection
 * through selected, places other reviewers' pointers through located, and
 * tints their selections, among the elements markables(selector, exclude)
 * lists.
 */
export function pointerLayer(selector: string, exclude: string, moved: (at: PointerAt | null, view: [number, number] | null, stamp: Stamp | null) => void, located: (points: Located[]) => void, selected: (sel: SelectionAt | null) => void): PointerLayer {
  // the CSS Custom Highlight API tints ranges without touching the page's
  // DOM; without it, other reviewers' selections are not shown
  const HL = !!(window.CSS && CSS.highlights && window.Highlight);
  let started = false;
  // what can be pointed at, by element and by anchor. A plan that keeps
  // changing (a ticking clock) is hashed again at most every REHASH_EVERY ms,
  // not every frame; once it settles, its last change is placed too.
  let index: { of: Map<Element, string>; by: Record<string, Element[]> } | null = null;
  let stale = false, hashed = 0;
  let rehash: ReturnType<typeof setTimeout> | undefined;
  function idx() {
    const wait = hashed + REHASH_EVERY - Date.now();
    if (index && stale && wait > 0) {
      if (rehash === undefined) rehash = setTimeout(() => { rehash = undefined; relayout(); }, wait);
      return index;
    }
    if (!index || stale) {
      const of = new Map<Element, string>(), by: Record<string, Element[]> = Object.create(null);
      markables(selector, exclude).forEach(({ el, anchor }) => { of.set(el, anchor); (by[anchor] = by[anchor] || []).push(el); });
      index = { of, by };
      stale = false;
      hashed = Date.now();
    }
    return index;
  }

  // nameOf names the innermost markable element holding el: its anchor and,
  // when that anchor repeats, which occurrence of how many. Null off the plan.
  function nameOf(el: Element): { host: Element; anchor: string; nth?: number; of?: number } | null {
    const host = el.closest(selector), i = idx();
    const anchor = host && i.of.get(host);
    if (!host || !anchor) return null;
    const same = i.by[anchor];
    return same.length > 1 ? { host, anchor, nth: same.indexOf(host), of: same.length } : { host, anchor };
  }

  // --- sharing: the content under this reviewer's pointer, and the words they selected ---
  let point: [number, number] | null = null; // the pointer, in viewport pixels, while it is over this document
  let pointT = 0; // when point was last sampled, or last moved over the content by a scroll, on this page's clock
  const trail = trailer();
  let sent = NOWHERE; // the location and viewport place last shared, as JSON
  let moves = 0, movesSent = 0; // pointer events seen, and how many had been when the location was last shared
  let selDirty = false; // the selection may have changed since it was last shared
  let selSent = 'null'; // the selection last shared, as JSON
  let held: Range | null = null; // the words the open note is about
  let timer: ReturnType<typeof setTimeout> | undefined;
  let last = 0;
  function share() {
    if (timer !== undefined || !started) return;
    timer = setTimeout(() => {
      timer = undefined;
      last = Date.now();
      const loc = point ? locationAt(point[0], point[1]) : null, at = loc ? loc.at : null;
      // the viewport place goes too, so the host can tell what this reader
      // points near even over a gap that names no content
      const s = JSON.stringify([at, point]);
      // a pointer that went and came back between two shares is at the place
      // last shared, but its motion is news
      if (s !== sent || (at && moves !== movesSent)) {
        sent = s;
        movesSent = moves;
        let stamp: Stamp | null = null;
        if (loc && point) {
          const r = loc.box;
          stamp = trail.stamp(loc.at, { x: point[0] + scrollX, y: point[1] + scrollY, t: pointT }, { left: r.left + scrollX, top: r.top + scrollY, width: r.width, height: r.height });
        } else trail.clear();
        moved(at, point, stamp);
      }
      if (!selDirty) return;
      const sel = selectionNow(), j = JSON.stringify(sel);
      // read through an anchor index still waiting to be rebuilt, the
      // selection may name an anchor its element no longer has: read it
      // again when the rebuild's relayout comes
      selDirty = stale;
      if (j !== selSent) { selSent = j; selected(sel); }
    }, Math.max(0, last + STEP - Date.now()));
  }
  // locationAt is the content under a point, and the box its x and y are fractions of
  function locationAt(cx: number, cy: number): { at: PointerAt; box: DOMRect } | null {
    // what the reader sees there, looking through the ink layer
    let hit: Element | null = null;
    for (const e of document.elementsFromPoint(cx, cy)) if (!e.closest('.rev-ink')) { hit = e; break; }
    // off the plan, or on the host's controls
    if (!hit || hit.closest(exclude)) return null;
    const m = nameOf(hit);
    if (!m) return null;
    const host = m.host, at: PointerAt = { anchor: m.anchor, x: 0.5, y: 0.5 };
    if (m.of) { at.nth = m.nth; at.of = m.of; }
    const path = pathTo(host, hit);
    if (path && path.length) at.path = path;
    const r = (path ? hit : host).getBoundingClientRect();
    at.x = frac(cx - r.left, r.width);
    at.y = frac(cy - r.top, r.height);
    const t = textAt(host, cx, cy);
    if (t !== undefined) at.text = t;
    return { at, box: r };
  }
  // textAt is how many non-space characters of host precede the pointer when
  // it rests on host's words; undefined beside or between them, where a caret
  // still snaps to the nearest words.
  function textAt(host: Element, cx: number, cy: number): number | undefined {
    const c = caretAt(cx, cy);
    if (!c || c[0].nodeType !== 3 || !host.contains(c[0])) return undefined;
    const node = c[0] as Text, off = c[1];
    const r = charBox(node, off < node.data.length ? off : off - 1);
    if (!r || cy < r.top || cy > r.bottom || cx < r.left - r.height || cx > r.right + r.height) return undefined;
    return charsBefore(host, node, off);
  }
  // selectionNow is this reviewer's selection as two places in the plan's
  // text: the page's own selection, else the words the open note is about,
  // since clicking into the note takes the page's selection away.
  function selectionNow(): SelectionAt | null {
    const s = getSelection();
    const own = s && !s.isCollapsed && s.rangeCount ? selOf(s.getRangeAt(0)) : null;
    return own || (held ? selOf(held) : null);
  }
  // selOf names a range from its first selected words to its last, past
  // whitespace and any text outside a markable element at either edge; null
  // when none of it is on the plan.
  function selOf(r: Range): SelectionAt | null {
    const root = r.commonAncestorContainer;
    const texts: Node[] = [];
    if (root.nodeType === 3) texts.push(root);
    else for (let w = document.createTreeWalker(root, NodeFilter.SHOW_TEXT), t = w.nextNode(); t; t = w.nextNode()) texts.push(t);
    const parts: Array<[Text, number, number]> = []; // each text node's selected part
    for (const n of texts) {
      const t = n as Text;
      if (!r.intersectsNode(t) || !t.parentElement || t.parentElement.closest(SKIP + ', ' + exclude)) continue;
      const from = t === r.startContainer ? r.startOffset : 0, to = t === r.endContainer ? r.endOffset : t.data.length;
      if (/\S/.test(t.data.slice(from, to))) parts.push([t, from, to]);
    }
    let start: TextAt | null = null, end: TextAt | null = null;
    for (let i = 0; i < parts.length && !start; i++) start = placeOf(parts[i][0], parts[i][1]);
    for (let i = parts.length - 1; i >= 0 && !end; i--) end = placeOf(parts[i][0], parts[i][2]);
    return start && end ? { start, end } : null;
  }
  // placeOf names a place in a text node by its markable element and how many
  // of that element's non-space characters precede it; null off the plan.
  function placeOf(node: Text, off: number): TextAt | null {
    const m = node.parentElement && nameOf(node.parentElement);
    const text = m ? charsBefore(m.host, node, off) : undefined;
    if (!m || text === undefined) return null;
    const t: TextAt = { anchor: m.anchor, text };
    if (m.of) { t.nth = m.nth; t.of = m.of; }
    return t;
  }

  // --- placing: where another reviewer's pointer lands on this render ---
  let wanted: Locate[] = [];
  let wantedAt = 0; // when locate last ran before start, on performance.now()
  const reducedMotion = () => !!window.matchMedia && matchMedia('(prefers-reduced-motion: reduce)').matches;
  let told = '[]'; // the answer last sent, as JSON
  let frame = 0;
  const playing = playback({ box: boxOf, place, scroll: () => [scrollX, scrollY], size: () => [innerWidth, innerHeight] });
  function answer() {
    frame = 0;
    if (!started) return;
    // the plan's content changed under the tints: find their words again
    if (tinted.length && idx() !== tintedOn) tint();
    const { out, moving } = playing.frame(wanted, performance.now());
    const s = JSON.stringify(out);
    if (s !== told) { told = s; located(out); }
    // a pointer playing back is placed again next frame, until it rests
    if (moving) frame = requestAnimationFrame(answer);
  }
  // boxOf is the viewport box at's x and y are fractions of on this render,
  // found as place finds it; null when it cannot be shown
  function boxOf(at: PointerAt): DOMRect | null {
    const same = idx().by[at.anchor] || [];
    if (same.length !== (at.of || 1)) return null;
    const host = same[at.nth || 0];
    if (!shownBox(host)) return null;
    const el = at.path ? follow(host, at.path) : host;
    return el && (el === host || shownBox(el)) ? el.getBoundingClientRect() : null;
  }
  // place is where at lands on this render, in viewport pixels; null when its
  // element is gone, repeats a different number of times than for the
  // sender, is collapsed or not shown, or the point is off screen.
  function place(at: PointerAt): [number, number] | null {
    const same = idx().by[at.anchor] || [];
    if (same.length !== (at.of || 1)) return null;
    const host = same[at.nth || 0];
    if (!shownBox(host)) return null;
    let pt = at.text === undefined ? null : textPoint(host, at.text);
    if (!pt) {
      const el = at.path ? follow(host, at.path) : host;
      if (!el || (el !== host && !shownBox(el))) return null;
      const r = el.getBoundingClientRect();
      pt = [r.left + at.x * r.width, r.top + at.y * r.height];
    }
    if (pt[0] < 0 || pt[1] < 0 || pt[0] > innerWidth || pt[1] > innerHeight) return null;
    return [r1(pt[0]), r1(pt[1])];
  }
  // textPoint is where this render draws host's character k non-space
  // characters in, or the end of its last one when k is past them.
  function textPoint(host: Element, k: number): [number, number] | null {
    const c = charOf(host, k);
    const r = c && c.t.parentElement && shownBox(c.t.parentElement) ? charBox(c.t, c.i) : null;
    return c && r ? [c.past ? r.right : r.left, r.top + r.height / 2] : null;
  }

  // --- tinting: the words other reviewers have selected ---
  let tinted: Tinted[] = [];
  let tintedOn: object | null = null; // the anchor index the tints were found with
  function tint() {
    tintedOn = idx();
    if (!HL) return;
    const by: Range[][] = [];
    tinted.forEach((s) => { const r = rangeOf(s.sel); if (r) (by[s.color] = by[s.color] || []).push(r); });
    for (let c = 0; c < COLORS; c++) {
      if (!by[c]) { CSS.highlights.delete('rev-sel-c' + c); continue; }
      const hl = new Highlight();
      by[c].forEach((r) => hl.add(r));
      CSS.highlights.set('rev-sel-c' + c, hl);
    }
  }
  // rangeOf is where a selection's words are on this render; null when either
  // end cannot be placed, or nothing lies between them.
  function rangeOf(sel: SelectionAt): Range | null {
    const a = placeIn(sel.start, false), b = placeIn(sel.end, true);
    if (!a || !b) return null;
    const r = document.createRange();
    r.setStart(a[0], a[1]);
    r.setEnd(b[0], b[1]);
    return r.collapsed ? null : r;
  }
  // placeIn is where a place in the text falls on this render: a start just
  // before the character after it, an end just past the one before it. Null
  // when its element is gone, repeats a different number of times than for
  // the sender, or has fewer characters.
  function placeIn(t: TextAt, isEnd: boolean): [Text, number] | null {
    const same = idx().by[t.anchor] || [];
    if (same.length !== (t.of || 1)) return null;
    const back = isEnd && t.text > 0;
    const c = charOf(same[t.nth || 0], back ? t.text - 1 : t.text);
    if (!c || (back && c.past)) return null;
    return [c.t, c.past || back ? c.i + 1 : c.i];
  }

  // The layout moved under the pointers: a scroll, a resize, a toggle, new
  // content. Placed again once a frame, and what lies under a still pointer,
  // or a selection the content may have moved, is shared again.
  function relayout() {
    if ((wanted.length || tinted.length) && !frame) frame = requestAnimationFrame(answer);
    // content that moves under a still pointer moves the pointer over the content, now
    if (point) pointT = performance.timeOrigin + performance.now();
    if (point || selDirty) share();
  }

  document.addEventListener('pointermove', (e) => {
    if (e.pointerType === 'touch') return; // a finger scrolls and taps; it does not point
    // every position the hand passed through since the last event, not only the last
    const all = typeof e.getCoalescedEvents === 'function' ? e.getCoalescedEvents() : [];
    for (const c of all.length ? all : [e]) trail.add(c.clientX + scrollX, c.clientY + scrollY, performance.timeOrigin + c.timeStamp);
    moves++;
    point = [e.clientX, e.clientY];
    // never back: a scroll may have stamped a later time than an event still queued
    pointT = Math.max(pointT, performance.timeOrigin + Math.max(e.timeStamp, all.length ? all[all.length - 1].timeStamp : 0));
    share();
  }, { capture: true, passive: true });
  // the pointer left the window, or the frame
  document.addEventListener('pointerout', (e) => { if (!e.relatedTarget) { point = null; share(); } }, true);
  document.addEventListener('visibilitychange', () => { if (document.hidden) { point = null; share(); } });
  // the reviewer selected words, or let go of them
  document.addEventListener('selectionchange', () => { selDirty = true; share(); });
  // the document is going away, a reload or a navigation: nothing it sends
  // afterwards is heard, so its pointer leaves the plan now, not on a timer
  window.addEventListener('pagehide', () => {
    point = null;
    clearTimeout(timer);
    timer = undefined;
    if (sent !== NOWHERE) { sent = NOWHERE; moved(null, null, null); }
    if (selSent !== 'null') { selSent = 'null'; selected(null); }
  });
  document.addEventListener('scroll', relayout, { capture: true, passive: true });
  window.addEventListener('resize', relayout);
  document.addEventListener('toggle', relayout, true);
  document.addEventListener('change', relayout, true);
  if (window.ResizeObserver) new ResizeObserver(relayout).observe(document.documentElement);
  // the plan's own content changed; the host's controls and the ink layer
  // drawn into this document are not the plan
  new MutationObserver((records) => {
    for (const r of records) {
      const el = r.target.nodeType === 1 ? (r.target as Element) : r.target.parentElement;
      if (el && el.closest(exclude + ', .rev-ink')) continue;
      stale = true;
      selDirty = true; // the selected words may have changed with it
      relayout();
      return;
    }
  }).observe(document.documentElement, { childList: true, characterData: true, subtree: true });

  return {
    locate(points) {
      wanted = points;
      // before start the anchors may still name a diagram's source: nothing is played until they do not
      if (started) playing.feed(points, performance.now(), reducedMotion());
      else wantedAt = performance.now();
      if (frame) cancelAnimationFrame(frame);
      told = ''; // always answered, so the host knows which placements are current
      answer();
    },
    selections(items) {
      tinted = items;
      if (started) tint();
    },
    hold(range) {
      held = range;
      selDirty = true;
      share();
    },
    start() {
      started = true;
      index = null; // answer() then tints with the rebuilt index
      // stamps that arrived before the page was ready play from when they arrived
      playing.feed(wanted, wantedAt, reducedMotion());
      selDirty = true; // words selected before the page was ready
      answer();
      share();
    },
  };
}
