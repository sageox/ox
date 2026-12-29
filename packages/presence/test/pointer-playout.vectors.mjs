// Scenarios every copy of pointer-playout must play back identically. Each
// is fully determined (a seeded generator, no clock): a sender sampling a
// moving pointer on its own clock, a network delivering the samples in
// bursts, late or not at all, and a receiver painting at 60 Hz. run() plays
// one through a track and returns every frame, rounded, so a copy in another
// repository can compare its frames against the JSON this writes.
//
//   node test/pointer-playout.vectors.mjs > test/pointer-playout.vectors.json

import { pathToFileURL } from 'node:url';

const FRAME = 1000 / 60;
/** n rounded to a tenth of a ms, the resolution sample times are kept at. */
const tenth = (n) => Math.round(n * 10) / 10;

/** A seeded generator, so jitter is the same on every run and in every repository. */
function lcg(seed) {
  let s = seed >>> 0;
  return () => (s = (Math.imul(s, 1664525) + 1013904223) >>> 0) / 2 ** 32;
}

/** Where the hand is at sender time t: a loop, so every frame moves. */
function hand(t) {
  const a = t / 400;
  return { x: Math.round((200 + 150 * Math.cos(a)) * 100) / 100, y: Math.round((150 + 90 * Math.sin(2 * a)) * 100) / 100 };
}

/**
 * A scenario: samples taken every `every` ms on the sender's clock (skewed by
 * `skew` from the receiver's), sent every `sendEvery` ms carrying the last
 * `keep` ms of samples, each send taking `trip` ms plus up to `jitter` ms,
 * a fraction `loss` of sends lost; `pauses` are [from, to] sender-time spans
 * with no motion. `stamped` false: the receiver stamps samples with their
 * arrival (a sender that sends no time).
 */
export const SCENARIOS = [
  { name: 'steady-30hz', every: 33.3, sendEvery: 33.3, keep: 0, trip: 20, jitter: 0, loss: 0, skew: 0, pauses: [], stamped: true, seed: 1, until: 3000 },
  { name: 'presence-5hz-batched', every: 1000 / 60, sendEvery: 200, keep: 500, trip: 60, jitter: 40, loss: 0, skew: 5000, pauses: [], stamped: true, seed: 2, until: 4000 },
  { name: 'wifi-jitter-and-loss', every: 1000 / 60, sendEvery: 1000 / 60, keep: 300, trip: 15, jitter: 90, loss: 0.15, skew: -12345, pauses: [], stamped: true, seed: 3, until: 4000 },
  { name: 'pause-then-move', every: 1000 / 60, sendEvery: 50, keep: 300, trip: 30, jitter: 20, loss: 0, skew: 0, pauses: [[1000, 2200]], stamped: true, seed: 4, until: 4000 },
  { name: 'arrival-stamped-30hz', every: 33.3, sendEvery: 33.3, keep: 0, trip: 5, jitter: 25, loss: 0, skew: 0, pauses: [], stamped: false, seed: 5, until: 3000 },
];

/** The deliveries a scenario makes: [arrived, samples], in arrival order. */
export function deliveries(sc) {
  const rnd = lcg(sc.seed);
  const paused = (t) => sc.pauses.some(([a, b]) => t >= a && t < b);
  // the hand's own clock stops during a pause and resumes where it left off, so a pause ends without a leap;
  // sample times stay on the sender's clock
  const stopped = (t) => sc.pauses.reduce((sum, [a, b]) => sum + Math.max(0, Math.min(t, b) - a), 0);
  const samples = [];
  for (let t = 0; t <= sc.until; t += sc.every) if (!paused(t)) samples.push({ ...hand(t - stopped(t)), t: tenth(t) });
  const out = [];
  for (let send = 0; send <= sc.until; send += sc.sendEvery) {
    const late = sc.trip + rnd() * sc.jitter;
    if (rnd() < sc.loss) continue;
    // sample and send times compared rounded alike, or a sample sampled at the send is deferred by float noise
    const sentAt = tenth(send);
    const from = tenth(send - Math.max(sc.keep, sc.sendEvery));
    const batch = samples.filter((s) => s.t <= sentAt && s.t > from);
    if (batch.length === 0) continue;
    out.push([send + late, batch]);
  }
  out.sort((a, b) => a[0] - b[0]);
  return out.map(([arrived, batch]) => [arrived, batch.map((s) => ({ x: s.x, y: s.y, t: sc.stamped ? s.t + sc.skew : arrived }))]);
}

const r6 = (n) => Math.round(n * 1e6) / 1e6;

/** Plays a scenario through a track from `mod` (a pointer-playout module); every frame as [x, y, moving]. `opts` overrides the defaults, which the shared JSON uses. */
export function run(mod, sc, opts) {
  const tr = mod.track(opts);
  const queue = deliveries(sc);
  const frames = [];
  let q = 0;
  for (let now = 0; now <= sc.until + 600; now += FRAME) {
    while (q < queue.length && queue[q][0] <= now) {
      mod.arrive(tr, queue[q][1], queue[q][0]);
      q++;
    }
    const p = mod.play(tr, now);
    frames.push(p ? [r6(p.x), r6(p.y), p.moving ? 1 : 0] : null);
  }
  return frames;
}

if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) {
  const { load } = await import('./load.mjs');
  const mod = await load('pointer-playout.ts');
  // Self-contained, so a copy elsewhere replays it without this generator: for
  // each frame at i * frameMs, arrive every delivery due by then, then play.
  const scenarios = SCENARIOS.map((sc) => ({
    name: sc.name,
    frameMs: FRAME,
    frameCount: run(mod, sc).length,
    deliveries: deliveries(sc).map(([arrived, batch]) => [arrived, batch.map((s) => [s.x, s.y, s.t])]),
    frames: run(mod, sc),
  }));
  process.stdout.write(JSON.stringify({ version: 1, about: 'pointer-playout shared scenarios: see test/pointer-playout.vectors.mjs in @sageox/presence', scenarios }) + '\n');
}
