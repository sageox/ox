// The messages between a trusted host and the document tools running inside
// a plan document. The host owns review mode, the composer, drafts and
// submission; the document tools find what the reviewer points at or draws
// around, and paint what the host tells them to. Nothing here can submit,
// approve, resolve or name a reviewer: those never leave the host.
//
// A framed document is untrusted, so every message from it goes through
// parseDocumentMessage, which returns a fresh object holding only the fields
// below, or null. Nothing the host sends may be secret from the plan: a
// plan's own script reads it and can carry it off by navigating its frame.
// So a paint names what to mark and how, never who marked it or what they
// wrote.

import { COLORS as PEER_COLORS, decode, encode } from '@sageox/presence';
import { all, captureOf, DRAWING, LIMITS, type Box, type Capture, type Ellipse } from './region.js';

/** Version of these messages and of the review requests the package freezes. */
export const PROTOCOL = 3;

export type Status = 'approve' | 'request-change' | 'flag' | 'comment';
export type State = 'open' | 'addressed' | 'verified' | 'wontfix';
export type Tint = 'sage' | 'amber' | 'red' | 'gold' | 'faint';

/** One mark to paint: on an element ("h" anchor) or on a highlight's words ("q" anchor). */
export interface PaintItem {
  anchor: string;
  /** "unsent": the reviewer's draft; "committed": already in the Ledger. */
  kind: 'unsent' | 'committed';
  status: Status;
  state?: State;
  /** Margin glyph, inserted as text. */
  glyph: string;
  /** Highlight color. */
  tint: Tint;
  /** A highlight's words, its section heading and its label; absent for element marks. */
  quote?: string;
  section?: string;
  label?: string;
}

/**
 * One drawing to place and paint (anchor "q-<id>"): what placement needs from
 * its record, never who drew it or what they wrote.
 */
export interface DrawingPaint {
  anchor: string;
  kind: 'unsent' | 'committed';
  tint: Tint;
  ellipse: Ellipse;
  targets: Array<{ anchor: string; box: Box; nth?: number; of?: number }>;
  /** What capture recorded as open and checked, which Show restores. */
  open: string[];
  checked: string[];
}

/**
 * Where a drawing landed on this render (drawn-context spec, section 3):
 * exact or moved, painted where it was drawn; reflowed, its targets outlined;
 * hidden, a target collapsed or on another tab; missing, a target's text is
 * gone; ambiguous, a target's text occurs a different number of times than
 * when it was drawn. Missing and ambiguous drawings are not on the page.
 */
export type Outcome = 'exact' | 'moved' | 'reflowed' | 'hidden' | 'missing' | 'ambiguous';

/** Why a stroke made no capture. */
export type DrawRefusal = 'no-target' | 'too-large' | 'too-small' | 'layout-changed' | 'cancelled';

/** What the reviewer pointed at: an element, or the words they selected. */
export interface Target {
  anchor: string;
  section: string;
  label: string;
  quote?: string;
  /** Where the composer opens below, in the document's viewport pixels. */
  rect: { left: number; bottom: number };
}

/** A painted mark or placed drawing, in document order; drawings not on the page come last. */
export interface Placed {
  anchor: string;
  section: string;
  label: string;
  quote?: string;
  /** A drawing's outcome; absent for marks. */
  outcome?: Outcome;
}

/**
 * Where a reviewer's pointer rests, as the plan's content rather than the
 * screen: the innermost markable element under it ("h" anchor; nth of `of`
 * when that anchor repeats), the child path from it to the element under the
 * pointer, the pointer's place in that element's box as fractions, and, over
 * words, how many non-space characters of the markable precede it. It names
 * the same content at any width, zoom or scroll position.
 */
export interface PointerAt {
  anchor: string;
  nth?: number;
  of?: number;
  path?: number[];
  x: number;
  y: number;
  text?: number;
}

/**
 * A place in the plan's text: the markable element ("h" anchor; nth of `of`
 * when that anchor repeats) and how many of its non-space characters precede
 * the place, counted the way PointerAt.text is.
 */
export interface TextAt {
  anchor: string;
  nth?: number;
  of?: number;
  text: number;
}

/** The words a reviewer has selected, as two places in the plan's text; start comes first in document order. */
export interface SelectionAt {
  start: TextAt;
  end: TextAt;
}

/** A selection to tint, in one of the COLORS cursor colors the host gave its owner. */
export interface Tinted {
  color: number;
  sel: SelectionAt;
}

/**
 * Where a pointer lands, in the document's viewport pixels. `key` is the
 * host's name for it, never a person's. `live`: the place is a frame of
 * playback, sent again every frame while it moves, so the host draws it as
 * it is and never eases toward it.
 */
export interface Located {
  key: string;
  x: number;
  y: number;
  live?: boolean;
}

/**
 * A pointer's motion (WireTrail in @sageox/presence): `t`, when its location
 * was sampled, in ms on its sender's clock, and `trail`, the samples before
 * it, oldest first, each [x, y, ms before t] in fractions of the location's
 * box. Declared here, the same shape, so this package's types stand alone.
 */
export interface Stamp {
  t: number;
  trail: Array<[number, number, number]>;
}

/**
 * A pointer location as a client that stamps its moves sends it: its stamp
 * rides inside, beside the x and y it extends. A reader that knows neither
 * field reads the location as before.
 */
export type StampedAt = PointerAt & Partial<Stamp>;

/**
 * A pointer the host asks the document to place. From a peer that stamps its
 * moves it also carries the stamp, and `age`, how long ago the host received
 * it, in ms, so a document that loads later still knows when it arrived.
 */
export interface Locate {
  key: string;
  at: PointerAt;
  t?: number;
  trail?: Stamp['trail'];
  age?: number;
}

export type HostMessage =
  | { type: 'mode'; on: boolean; open: boolean; draw: boolean }
  | { type: 'paint'; items: PaintItem[]; drawings: DrawingPaint[] }
  | { type: 'focus'; anchor: string | null }
  | { type: 'reveal'; anchor: string; nth: number }
  | { type: 'locate'; points: Locate[] }
  | { type: 'selections'; items: Tinted[] };

export type DocumentMessage =
  | { type: 'ready' }
  | { type: 'target'; target: Target }
  | { type: 'capture'; capture: Capture; rect: { left: number; bottom: number }; anchor?: string }
  | { type: 'refused'; reason: 'cross-section' }
  | { type: 'refused'; reason: 'repeated'; quote: string; count: number }
  | { type: 'refused'; reason: DrawRefusal }
  | { type: 'dismiss' }
  | { type: 'placed'; items: Placed[] }
  | { type: 'key'; key: 'Escape' | 'r' }
  // x, y: where the pointer is in the document's viewport, while it is over
  // the document at all; the host draws with them and never sends them on.
  // t, trail: the stamp the host sends on with at (Locate says what they are)
  | { type: 'pointer'; at: PointerAt | null; x?: number; y?: number; t?: number; trail?: Stamp['trail'] }
  | { type: 'located'; points: Located[] }
  | { type: 'selection'; sel: SelectionAt | null };

/** Every message travels inside this envelope; instance names one load of one framed document. */
export interface Envelope {
  ox: 'review';
  v: number;
  instance: string;
}

const MAX_TEXT = 65536; // UTF-16 units in any one string
const MAX_ITEMS = 10000;
// what the document tools compute and can place: "h" or "q" plus eight hex digits
const ANCHOR = /^[hq][0-9a-f]{8}$/;
/** Every Status, for validating one read back from storage or a message. */
export const STATUSES: readonly Status[] = ['approve', 'request-change', 'flag', 'comment'];
/** Every State, for validating one a host read back from its store. */
export const STATES: readonly State[] = ['open', 'addressed', 'verified', 'wontfix'];
const TINTS = ['sage', 'amber', 'red', 'gold', 'faint'];
const OUTCOMES = ['exact', 'moved', 'reflowed', 'hidden', 'missing', 'ambiguous'];
const DRAW_REFUSALS = ['no-target', 'too-large', 'too-small', 'layout-changed', 'cancelled'];
/** The most pointers a host asks the document to place at once. */
export const MAX_POINTERS = 64;
/** The deepest child path a pointer location carries. */
export const MAX_PATH = 16;
/** How many cursor colors a host gives reviewers: @sageox/presence's cursor.css .rev-c0 … .rev-c7, document.css rev-sel-c0 … rev-sel-c7. */
export const COLORS = PEER_COLORS;
const MAX_TEXT_OFFSET = 1 << 20;
const KEY = /^[A-Za-z0-9_-]{1,32}$/;

type Obj = Record<string, unknown>;

function obj(v: unknown): v is Obj {
  return typeof v === 'object' && v !== null && !Array.isArray(v);
}
function text(v: unknown): v is string {
  return typeof v === 'string' && v.length <= MAX_TEXT;
}
function optText(v: unknown): boolean {
  return v === undefined || text(v);
}
function num(v: unknown): v is number {
  return typeof v === 'number' && isFinite(v);
}
function nums(v: unknown, n: number): v is number[] {
  return Array.isArray(v) && v.length === n && all(v, num);
}
function oneOf(v: unknown, list: readonly string[]): boolean {
  return typeof v === 'string' && list.indexOf(v) >= 0;
}
function list(v: unknown): v is unknown[] {
  return Array.isArray(v) && v.length <= MAX_ITEMS;
}
function rect(r: unknown): { left: number; bottom: number } | null {
  return obj(r) && num(r.left) && num(r.bottom) ? { left: r.left, bottom: r.bottom } : null;
}
// a mark or a drawing: what reveal, focus and placed may name
function markAnchor(a: unknown): a is string {
  return typeof a === 'string' && (ANCHOR.test(a) || DRAWING.test(a));
}

// open checks the envelope and returns the message body, or null.
function open(data: unknown, instance: string): Obj | null {
  if (!obj(data) || data.ox !== 'review' || data.v !== PROTOCOL || data.instance !== instance) return null;
  return typeof data.type === 'string' ? data : null;
}

/** envelope wraps a message for postMessage. */
export function envelope<M extends { type: string }>(msg: M, instance: string): M & Envelope {
  return Object.assign({ ox: 'review' as const, v: PROTOCOL, instance }, msg);
}

/** parseDocumentMessage validates a message from the document tools; null when it is not one. */
export function parseDocumentMessage(data: unknown, instance: string): DocumentMessage | null {
  const d = open(data, instance);
  if (!d) return null;
  switch (d.type) {
    case 'ready':
    case 'dismiss':
      return { type: d.type };
    case 'target': {
      const t = d.target;
      if (!obj(t) || typeof t.anchor !== 'string' || !ANCHOR.test(t.anchor)) return null;
      if (!text(t.section) || !text(t.label) || !optText(t.quote)) return null;
      // a highlight is its words; an element mark has none
      if ((t.anchor.charAt(0) === 'q') !== (t.quote !== undefined)) return null;
      const r = rect(t.rect);
      if (!r) return null;
      const target: Target = { anchor: t.anchor, section: t.section, label: t.label, rect: r };
      if (t.quote !== undefined) target.quote = t.quote as string;
      return { type: 'target', target };
    }
    case 'capture': {
      const c = captureOf(d.capture), r = rect(d.rect);
      if (!c || !r || (d.anchor !== undefined && (typeof d.anchor !== 'string' || !DRAWING.test(d.anchor)))) return null;
      const message: DocumentMessage = { type: 'capture', capture: c, rect: r };
      if (typeof d.anchor === 'string') message.anchor = d.anchor;
      return message;
    }
    case 'refused':
      if (d.reason === 'cross-section') return { type: 'refused', reason: 'cross-section' };
      if (d.reason === 'repeated' && text(d.quote) && num(d.count) && d.count >= 2 && Math.floor(d.count) === d.count) {
        return { type: 'refused', reason: 'repeated', quote: d.quote, count: d.count };
      }
      if (oneOf(d.reason, DRAW_REFUSALS)) return { type: 'refused', reason: d.reason as DrawRefusal };
      return null;
    case 'placed': {
      if (!list(d.items)) return null;
      const items: Placed[] = [];
      for (const it of d.items) {
        if (!obj(it) || !markAnchor(it.anchor)) return null;
        if (!text(it.section) || !text(it.label) || !optText(it.quote)) return null;
        // a drawing comes with its outcome, and only a drawing
        if (DRAWING.test(it.anchor) !== oneOf(it.outcome, OUTCOMES)) return null;
        const p: Placed = { anchor: it.anchor, section: it.section, label: it.label };
        if (it.quote !== undefined) p.quote = it.quote as string;
        if (it.outcome !== undefined) p.outcome = it.outcome as Outcome;
        items.push(p);
      }
      return { type: 'placed', items };
    }
    case 'key':
      return d.key === 'Escape' || d.key === 'r' ? { type: 'key', key: d.key } : null;
    case 'pointer': {
      const at = d.at === null ? null : pointerAt(d.at);
      if (d.at !== null && !at) return null;
      // a place or a stamp that is malformed is left out, not refused: the pointer still travels
      const m: Extract<DocumentMessage, { type: 'pointer' }> = num(d.x) && num(d.y) ? { type: 'pointer', at, x: d.x, y: d.y } : { type: 'pointer', at };
      const stamp = at && stampOf(at, d.t, d.trail);
      if (stamp) { m.t = stamp.t; m.trail = stamp.trail; }
      return m;
    }
    case 'located': {
      if (!Array.isArray(d.points) || d.points.length > MAX_POINTERS) return null;
      const points: Located[] = [];
      for (const p of d.points) {
        if (!obj(p) || typeof p.key !== 'string' || !KEY.test(p.key) || !num(p.x) || !num(p.y)) return null;
        points.push(p.live === true ? { key: p.key, x: p.x, y: p.y, live: true } : { key: p.key, x: p.x, y: p.y });
      }
      return { type: 'located', points };
    }
    case 'selection': {
      if (d.sel === null) return { type: 'selection', sel: null };
      const sel = selectionAt(d.sel);
      return sel ? { type: 'selection', sel } : null;
    }
  }
  return null;
}

/** parseHostMessage validates a message from the host; null when it is not one. */
export function parseHostMessage(data: unknown, instance: string): HostMessage | null {
  const d = open(data, instance);
  if (!d) return null;
  switch (d.type) {
    case 'mode':
      return typeof d.on === 'boolean' && typeof d.open === 'boolean' && typeof d.draw === 'boolean' ? { type: 'mode', on: d.on, open: d.open, draw: d.draw } : null;
    case 'focus':
      if (d.anchor === null) return { type: 'focus', anchor: null };
      return markAnchor(d.anchor) ? { type: 'focus', anchor: d.anchor } : null;
    case 'reveal':
      if (!markAnchor(d.anchor)) return null;
      return num(d.nth) && d.nth >= 0 && Math.floor(d.nth) === d.nth ? { type: 'reveal', anchor: d.anchor, nth: d.nth } : null;
    case 'paint': {
      if (!list(d.items) || !list(d.drawings)) return null;
      const items: PaintItem[] = [];
      for (const it of d.items) {
        const p = paintItem(it);
        if (!p) return null;
        items.push(p);
      }
      const drawings: DrawingPaint[] = [];
      for (const it of d.drawings) {
        const p = drawingPaint(it);
        if (!p) return null;
        drawings.push(p);
      }
      return { type: 'paint', items, drawings };
    }
    case 'locate': {
      if (!Array.isArray(d.points) || d.points.length > MAX_POINTERS) return null;
      const points: Locate[] = [];
      for (const p of d.points) {
        const at = obj(p) && typeof p.key === 'string' && KEY.test(p.key) ? pointerAt(p.at) : null;
        if (!at) return null;
        const point: Locate = { key: p.key as string, at };
        // a malformed stamp costs the pointer its playback, not its place
        const stamp = stampOf(at, p.t, p.trail);
        if (stamp) {
          point.t = stamp.t;
          point.trail = stamp.trail;
          if (num(p.age) && p.age >= 0) point.age = p.age;
        }
        points.push(point);
      }
      return { type: 'locate', points };
    }
    case 'selections': {
      if (!Array.isArray(d.items) || d.items.length > MAX_POINTERS) return null;
      const items: Tinted[] = [];
      for (const it of d.items) {
        const sel = obj(it) && whole(it.color, COLORS - 1) ? selectionAt(it.sel) : null;
        if (!sel) return null;
        items.push({ color: it.color as number, sel });
      }
      return { type: 'selections', items };
    }
  }
  return null;
}

const whole = (v: unknown, max: number): v is number => num(v) && v >= 0 && v <= max && Math.floor(v) === v;
const unit = (v: unknown): v is number => num(v) && v >= 0 && v <= 1;

/** pointerAt validates a pointer location, as a fresh object; null when it is not one. A host checks each one a presence service relays. */
export function pointerAt(v: unknown): PointerAt | null {
  if (!obj(v) || typeof v.anchor !== 'string' || !ANCHOR.test(v.anchor) || v.anchor.charAt(0) !== 'h' || !unit(v.x) || !unit(v.y)) return null;
  const at: PointerAt = { anchor: v.anchor, x: v.x, y: v.y };
  if (!occurrence(v, at)) return null;
  if (v.path !== undefined) {
    if (!Array.isArray(v.path) || !v.path.length || v.path.length > MAX_PATH || !all(v.path, (i) => whole(i, MAX_ITEMS))) return null;
    at.path = (v.path as number[]).slice();
  }
  if (v.text !== undefined) {
    if (!whole(v.text, MAX_TEXT_OFFSET)) return null;
    at.text = v.text;
  }
  return at;
}

/**
 * stampOf validates the stamp a pointer at carries, as a fresh Stamp; null
 * when it has no usable t. The trail is held to decode's rules, the ones every
 * receiver applies: at most TRAIL_MAX entries, each three finite numbers with
 * a positive age, in order; the rest are dropped. A host checks each one a
 * presence service relays, reading t and trail from inside the location
 * (StampedAt). Trail x and y are fractions of at's box, like at's own; this
 * package sends them inside [0, 1], and reads any finite ones.
 */
export function stampOf(at: PointerAt, t: unknown, trail: unknown): Stamp | null {
  const samples = decode(at.x, at.y, t, trail);
  return samples && encode(samples);
}

/** selectionAt validates a selection, as a fresh object; null when it is not one. A host checks each one a presence service relays. */
export function selectionAt(v: unknown): SelectionAt | null {
  const start = obj(v) ? textAt(v.start) : null, end = obj(v) ? textAt(v.end) : null;
  return start && end ? { start, end } : null;
}

function textAt(v: unknown): TextAt | null {
  if (!obj(v) || typeof v.anchor !== 'string' || !ANCHOR.test(v.anchor) || v.anchor.charAt(0) !== 'h' || !whole(v.text, MAX_TEXT_OFFSET)) return null;
  const t: TextAt = { anchor: v.anchor, text: v.text };
  return occurrence(v, t) ? t : null;
}

// occurrence copies v's nth and of onto out: they come together, and only
// for an anchor that repeats. False when they are malformed.
function occurrence(v: Obj, out: { nth?: number; of?: number }): boolean {
  if (v.nth === undefined && v.of === undefined) return true;
  if (!whole(v.nth, MAX_ITEMS) || !whole(v.of, MAX_ITEMS) || v.of < 2 || v.nth >= v.of) return false;
  out.nth = v.nth;
  out.of = v.of;
  return true;
}

/** paintItem validates one item a host paints; null when it is not one. A host checks each before it sends, since one bad item drops the whole paint. */
export function paintItem(it: unknown): PaintItem | null {
  if (!obj(it) || typeof it.anchor !== 'string' || !ANCHOR.test(it.anchor)) return null;
  if ((it.kind !== 'unsent' && it.kind !== 'committed') || !oneOf(it.status, STATUSES) || !oneOf(it.tint, TINTS)) return null;
  if ((it.state !== undefined && !oneOf(it.state, STATES)) || !text(it.glyph)) return null;
  if (!optText(it.quote) || !optText(it.section) || !optText(it.label)) return null;
  const p: PaintItem = { anchor: it.anchor, kind: it.kind, status: it.status as Status, glyph: it.glyph, tint: it.tint as Tint };
  if (it.state !== undefined) p.state = it.state as State;
  if (it.quote !== undefined) p.quote = it.quote as string;
  if (it.section !== undefined) p.section = it.section as string;
  if (it.label !== undefined) p.label = it.label as string;
  return p;
}

/** drawingPaint validates one drawing a host paints, as a fresh object; null when it is not one. */
export function drawingPaint(it: unknown): DrawingPaint | null {
  if (!obj(it) || typeof it.anchor !== 'string' || !DRAWING.test(it.anchor)) return null;
  if ((it.kind !== 'unsent' && it.kind !== 'committed') || !oneOf(it.tint, TINTS)) return null;
  const e = it.ellipse;
  if (!obj(e) || !nums(e.center, 2) || !nums(e.radii, 2) || !num(e.rotation) || !num(e.start) || (e.dir !== 1 && e.dir !== -1)) return null;
  const strs = (v: unknown) => Array.isArray(v) && v.length <= LIMITS.layoutKeys && all(v, text);
  if (!Array.isArray(it.targets) || !it.targets.length || it.targets.length > LIMITS.targets || !strs(it.open) || !strs(it.checked)) return null;
  const targets: DrawingPaint['targets'] = [];
  for (const t of it.targets) {
    if (!obj(t) || typeof t.anchor !== 'string' || !ANCHOR.test(t.anchor) || t.anchor.charAt(0) !== 'h' || !nums(t.box, 4)) return null;
    const o: DrawingPaint['targets'][number] = { anchor: t.anchor, box: [t.box[0], t.box[1], t.box[2], t.box[3]] };
    if (t.nth !== undefined || t.of !== undefined) {
      if (!num(t.nth) || !num(t.of)) return null;
      o.nth = t.nth;
      o.of = t.of;
    }
    targets.push(o);
  }
  return {
    anchor: it.anchor, kind: it.kind, tint: it.tint as Tint,
    ellipse: { center: [e.center[0], e.center[1]], radii: [e.radii[0], e.radii[1]], rotation: e.rotation, start: e.start, dir: e.dir },
    targets, open: (it.open as string[]).slice(), checked: (it.checked as string[]).slice(),
  };
}
