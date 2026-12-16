// Smooth playback of another person's pointer from timestamped samples.
//
// A pointer is sampled on its sender's clock, then arrives in bursts: a 5 Hz
// send, a coalescing relay and a lossy network all bunch positions together.
// Drawing the newest one as it lands makes a cursor jump, stall and jump. A
// track instead plays one peer back a little behind real time, on the sender's
// own clock, so a burst comes out as the motion the hand made.
//
// How far behind adapts. `offset` is the quickest recent trip plus the two
// clocks' difference, so no clock sync is needed. `delay` covers the worst
// lateness recent samples needed to arrive in time, plus a margin. Kyber
// doubles it, which a drawing canvas can afford; a cursor someone is talking
// over cannot: at 5 sends a second doubling puts it about 530 ms behind the
// hand instead of 300 (the presence-5hz-batched scenario, median real lag,
// measured 2026-12-16). `delayMax` then caps it: a sample later than the cap
// is a brief hold and a catch-up, which beats a cursor that lags for seconds.
// Playback reaches its target by running at most `pace` faster or slower than
// real time, never by jumping back or stopping.
//
// A sender keeps the last TRAIL_KEEP ms of samples and sends them all each
// time (record, encode). A send dropped or replaced by a newer one then loses
// no motion: the next carries it, and the receiver skips what it has.
//
// Pure: time comes in as arguments; no DOM, timers or clock. Units are the
// caller's (pixels, fractions of a box); only times must be milliseconds.
// Lineage: the playout in Kyber's shared drawing demo (reylosql/kyber, MIT).

/** One sampled pointer position: where, and when its sender sampled it, in ms on the sender's clock. */
export interface Sample {
  readonly x: number;
  readonly y: number;
  readonly t: number;
}

export interface PlayoutOptions {
  /** The delay before any sample has said how late samples come, ms. Held to `delayMax`. */
  readonly delayStart: number;
  /**
   * The most playback ever runs behind its offset, ms. A sample later than this shows as a brief hold, then a
   * catch-up at `pace`, never a backwards step. Without a cap one late burst holds a cursor someone is talking
   * over a long way behind the hand for as long as `memory`; each surface picks the lag it will trade for stalls.
   */
  readonly delayMax: number;
  /** How many times over the recent lateness the delay covers, so a burst later than any lately still lands in time. */
  readonly delayScale: number;
  /** Kept over that, ms. */
  readonly delayMargin: number;
  /** How long a late arrival keeps the delay up, ms. */
  readonly memory: number;
  /** The most playback runs off real time to reach its target, as a fraction of real time. */
  readonly pace: number;
  /** How far from its target, ms, playback runs the full pace off. */
  readonly paceOff: number;
  /** Playback slows over this last stretch before its newest sample rather than stopping dead, ms. */
  readonly ease: number;
  /** A gap this long between two samples is a pause, not slow motion, ms. A moving pointer reports every frame. */
  readonly pause: number;
  /** After a pause the pointer sets off this long before its next sample, about a frame, ms. Less than `pause`. */
  readonly setOff: number;
  /** A frame this long after the last restarts playback at its target (a hidden tab paints nothing), ms. */
  readonly resync: number;
}

export const PLAYOUT: PlayoutOptions = {
  delayStart: 120,
  delayMax: 150,
  delayScale: 1,
  delayMargin: 10,
  memory: 1000,
  pace: 0.12,
  paceOff: 50,
  ease: 16,
  pause: 100,
  setOff: 16,
  resync: 250,
};

/**
 * How long a sender keeps samples and resends them, ms. It must cover two send
 * intervals, so one lost send costs nothing: at 5 sends a second, 300 ms left
 * a 100 ms hole after each loss, which played back as a jump.
 */
export const TRAIL_KEEP = 500;
/** The least time between two kept samples, ms: about 45 a second, which playback's straight lines between them hide. */
export const TRAIL_GAP = 22;
/** The most samples a sender keeps; past it the oldest go. TRAIL_KEEP / TRAIL_GAP fits. About 600 bytes as JSON. */
export const TRAIL_MAX = 24;
/**
 * The oldest a trail sample may be, ms before its message's t. A sender keeps
 * TRAIL_KEEP; twice that is slack. Playback runs near real time, so a sample
 * much older would hold a cursor on old motion for as long as it claims to
 * have been moving: a peer could freeze everyone's view of its pointer.
 */
export const TRAIL_AGE_MAX = 2 * TRAIL_KEEP;

/** How close to its newest sample playback counts as there, ms. */
const SETTLE = 0.5;

/** Bounds on what a track holds, so a page that stops painting (a hidden tab) cannot grow it without end. */
const MAX_PATH = 600;
const MAX_LOG = 512;

interface Point {
  x: number;
  y: number;
  t: number;
  /** Inserted where a pause ends: playback may skip to it rather than crawl across the gap. */
  rest: boolean;
}

/** One peer's pointer: the samples not yet played past, and where playback has got. */
export interface Track {
  readonly opts: PlayoutOptions;
  path: Point[];
  /** Each sample lately: when it arrived on this page's clock, and that less its sending time. */
  trips: Array<[arrived: number, late: number]>;
  /** Each sample lately: when it arrived, and that less the time of the sample playback needed it for. */
  needs: Array<[arrived: number, late: number]>;
  offset: number;
  delay: number;
  /** Where playback is, on the sender's clock; undefined before the first frame. */
  s: number | undefined;
  /** The receiver time playback last advanced. */
  at: number;
}

/** Where a peer's pointer is drawn on a frame, and whether playback still has samples ahead of it. */
export interface Played {
  x: number;
  y: number;
  moving: boolean;
}

/** A track for one peer. Start a new one when the pointer jumps to somewhere it cannot glide from. */
export function track(opts: Partial<PlayoutOptions> = {}): Track {
  const merged = { ...PLAYOUT, ...opts };
  const o: PlayoutOptions = { ...merged, setOff: Math.min(merged.setOff, merged.pause / 2) };
  return { opts: o, path: [], trips: [], needs: [], offset: 0, delay: Math.min(o.delayStart, o.delayMax), s: undefined, at: 0 };
}

const finite = (n: unknown): n is number => typeof n === 'number' && Number.isFinite(n);

/**
 * Takes samples, oldest first, that arrived at `arrived` on this page's clock.
 * A sample not newer than the newest already held is skipped, so a resent
 * trail costs nothing. Returns how many were taken.
 */
export function arrive(tr: Track, samples: readonly Sample[], arrived: number): number {
  const { path, opts } = tr;
  let taken = 0;
  for (const { x, y, t } of samples) {
    if (!finite(x) || !finite(y) || !finite(t)) continue;
    const last = path[path.length - 1];
    if (last && t <= last.t) continue;
    if (last && t - last.t >= opts.pause) path.push({ x: last.x, y: last.y, t: t - opts.setOff, rest: true });
    path.push({ x, y, t, rest: false });
    tr.trips.push([arrived, arrived - t]);
    // Playing between the two samples before this one needs this one, for the turn it takes at the second.
    const n = path.length;
    const before = path[n - 2]?.rest ? path[n - 2] : path[n - 3];
    if (before) tr.needs.push([arrived, arrived - before.t]);
    taken++;
  }
  if (taken === 0) return 0;
  if (path.length > MAX_PATH) path.splice(0, path.length - MAX_PATH);
  const old = arrived - opts.memory;
  trim(tr.trips, old);
  trim(tr.needs, old);
  tr.offset = least(tr.trips);
  const wanted = tr.needs.length > 0 ? (most(tr.needs) - tr.offset) * opts.delayScale + opts.delayMargin : opts.delayStart;
  tr.delay = Math.min(wanted, opts.delayMax);
  return taken;
}

function trim(log: Array<[number, number]>, old: number): void {
  let drop = 0;
  while (drop < log.length - 1 && log[drop]![0] < old) drop++;
  drop = Math.max(drop, log.length - MAX_LOG);
  if (drop > 0) log.splice(0, drop);
}

function least(log: Array<[number, number]>): number {
  let v = Infinity;
  for (const [, d] of log) if (d < v) v = d;
  return v;
}

function most(log: Array<[number, number]>): number {
  let v = -Infinity;
  for (const [, d] of log) if (d > v) v = d;
  return v;
}

/**
 * Moves playback to frame time `now` on this page's clock and says where to
 * draw the pointer; null before any sample. Calling it twice for one frame
 * changes nothing, so a cursor and the ink under it agree.
 */
export function play(tr: Track, now: number): Played | null {
  const { path, opts } = tr;
  if (path.length === 0 || !finite(now)) return null;
  const newest = path[path.length - 1]!.t;
  const target = now - tr.offset - tr.delay;
  if (tr.s === undefined || now - tr.at > opts.resync) {
    // never back: a resync after a long frame only ever skips ahead
    tr.s = tr.s === undefined ? target : Math.max(tr.s, target);
    tr.at = now;
  } else if (now > tr.at) {
    const off = Math.max(-1, Math.min(1, (target - tr.s) / opts.paceOff));
    const step = (now - tr.at) * (1 + opts.pace * off);
    tr.s += step * Math.min(1, Math.max(0, newest - tr.s) / opts.ease);
    // The ease closes in on the newest sample without ever reaching it; this close, it has arrived,
    // so `moving` turns false and a frame loop waiting for rest can stop.
    if (newest - tr.s < SETTLE) tr.s = newest;
    tr.at = now;
  }
  let i = 0;
  while (i + 1 < path.length && path[i + 1]!.t <= tr.s) i++;
  // A pointer at rest shows nothing new until it moves, so playback skips to that, or to where it should be by now.
  const next = path[i + 1];
  if (next?.rest) tr.s = Math.max(tr.s, Math.min(target, next.t));
  tr.s = Math.min(tr.s, newest);
  while (path.length > 3 && path[2]!.t <= tr.s) path.shift();
  const p = positionAt(path, tr.s);
  return { x: p.x, y: p.y, moving: tr.s < newest };
}

function positionAt(path: readonly Point[], s: number): { x: number; y: number } {
  const first = path[0]!;
  if (s <= first.t) return first;
  for (let i = 0; i + 1 < path.length; i++) {
    const a = path[i]!;
    const b = path[i + 1]!;
    // later point wins a shared time (setOff 0 puts a rest point and a sample at one t)
    if (s < b.t) {
      const f = (s - a.t) / (b.t - a.t);
      return { x: a.x + (b.x - a.x) * f, y: a.y + (b.y - a.y) * f };
    }
  }
  return path[path.length - 1]!;
}

/** n rounded to a tenth, the wire's resolution for times. */
const tenth = (n: number) => Math.round(n * 10) / 10;

/**
 * Adds a sample to a sender's trail, keeping the last `keep` ms, samples at
 * least `gap` ms apart, and at most `max` of them. The newest sample is always
 * kept, provisionally: while it is less than `gap` after the one before it, the
 * next sample replaces it.
 *
 * The latest call is where the pointer is, whatever its time says. A coarse
 * clock (Firefox rounds to whole ms, or more when resisting fingerprinting)
 * stamps two places alike, and a caller mixing `event.timeStamp` with
 * `performance.now()` stamps a later place earlier. Times compare at the wire's
 * resolution, a tenth of a ms, because `encode` rounds to it and a receiver
 * skips a sample not newer than the last it holds. A sample that would not be
 * newer after rounding is dated a tenth after the newest, so the receiver
 * still plays where the pointer stopped. Only a repeat of the newest place is
 * ignored; distinct times keep their own.
 */
export function record(trail: Sample[], s: Sample, keep = TRAIL_KEEP, max = TRAIL_MAX, gap = TRAIL_GAP): void {
  if (!finite(s.x) || !finite(s.y) || !finite(s.t)) return;
  const n = trail.length;
  const last = trail[n - 1];
  if (last && tenth(s.t) <= tenth(last.t)) {
    if (s.x === last.x && s.y === last.y) return;
    s = { x: s.x, y: s.y, t: tenth(last.t) + 0.1 };
  }
  if (n >= 2 && last!.t - trail[n - 2]!.t < gap) trail[n - 1] = s;
  else trail.push(s);
  let drop = 0;
  while (drop < trail.length - 1 && trail[drop]!.t < s.t - keep) drop++;
  drop = Math.max(drop, trail.length - Math.max(1, max));
  if (drop > 0) trail.splice(0, drop);
}

/**
 * A trail on the wire, added to a pointer message beside its x and y (the
 * newest sample): `t`, when that was sampled, and `trail`, the older samples
 * oldest first as [x, y, ago], ago ms before t. Both optional: a receiver that
 * knows neither draws x and y as it always did.
 */
export interface WireTrail {
  t: number;
  trail: Array<[number, number, number]>;
}

/** The wire form of a trail, or null for an empty one. x and y of the message are the last sample's. */
export function encode(trail: readonly Sample[]): WireTrail | null {
  const newest = trail[trail.length - 1];
  if (!newest) return null;
  const t = tenth(newest.t);
  // only what `decode` takes back unchanged: rounding can leave an age of 0, or two entries alike, which it drops
  const out: Array<[number, number, number]> = [];
  let previous = Infinity;
  for (const s of trail.slice(0, -1)) {
    const ago = tenth(t - s.t);
    if (!(ago > 0 && ago <= TRAIL_AGE_MAX && ago < previous)) continue;
    out.push([s.x, s.y, ago]);
    previous = ago;
  }
  return { t, trail: out };
}

/**
 * The samples a pointer message carries, oldest first: its trail, then x and
 * y at t. Null when it carries no usable t, so the caller stamps x and y with
 * their arrival time instead. Entries that are not three finite numbers with
 * a positive age, or are out of order, are dropped; past `max` the oldest go.
 */
export function decode(x: unknown, y: unknown, t: unknown, trail: unknown, max = TRAIL_MAX): Sample[] | null {
  if (!finite(x) || !finite(y) || !finite(t)) return null;
  const out: Sample[] = [];
  if (Array.isArray(trail)) {
    for (const e of trail.slice(-Math.max(0, max))) {
      if (!Array.isArray(e) || e.length !== 3) continue;
      const [ex, ey, ago] = e as unknown[];
      if (!finite(ex) || !finite(ey) || !finite(ago) || ago <= 0 || ago > TRAIL_AGE_MAX) continue;
      const st = t - ago;
      const last = out[out.length - 1];
      if (last && st <= last.t) continue;
      out.push({ x: ex, y: ey, t: st });
    }
  }
  out.push({ x, y, t });
  return out;
}
