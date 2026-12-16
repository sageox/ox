// How another person's pointer plays back from timestamped samples. Failure
// prevented: a cursor that jumps when a burst lands, stalls between sends,
// crawls across a pause, runs backward, depends on the two machines' clocks
// agreeing, or loses motion when a send is dropped; and a trail on the wire
// that a hostile or older peer can use to break the page.
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { test } from 'node:test';
import { load } from './load.mjs';
import { SCENARIOS, deliveries, run } from './pointer-playout.vectors.mjs';

const mod = await load('pointer-playout.ts');
const { track, arrive, play, record, encode, decode, PLAYOUT, TRAIL_KEEP, TRAIL_MAX, TRAIL_GAP, TRAIL_AGE_MAX } = mod;
const scenario = (name) => SCENARIOS.find((s) => s.name === name);
const step = (a, b) => Math.hypot(b[0] - a[0], b[1] - a[1]);

test('every copy of the playout plays the shared scenarios to the same frames', () => {
  const want = JSON.parse(readFileSync(new URL('./pointer-playout.vectors.json', import.meta.url), 'utf8'));
  for (const sc of SCENARIOS) assert.deepEqual(run(mod, sc), want.scenarios.find((w) => w.name === sc.name).frames, sc.name);
  // and replaying the JSON alone, as a copy in another repository does, gives the same frames
  for (const w of want.scenarios) {
    const tr = track();
    let q = 0;
    const frames = [];
    for (let i = 0; i < w.frameCount; i++) {
      const now = i * w.frameMs;
      while (q < w.deliveries.length && w.deliveries[q][0] <= now) {
        const [arrived, batch] = w.deliveries[q++];
        arrive(tr, batch.map(([x, y, t]) => ({ x, y, t })), arrived);
      }
      const p = play(tr, now);
      frames.push(p ? [Math.round(p.x * 1e6) / 1e6, Math.round(p.y * 1e6) / 1e6, p.moving ? 1 : 0] : null);
    }
    assert.deepEqual(frames, w.frames, w.name + ' replayed from JSON');
  }
});

test('a burst every 200 ms plays back as even motion, with no frame standing still', () => {
  const frames = run(mod, scenario('presence-5hz-batched'));
  // once playing, the hand never stops, so neither may the cursor
  const live = frames.slice(30, 220);
  for (let i = 1; i < live.length; i++) assert.ok(step(live[i - 1], live[i]) > 0.05, 'frame ' + i + ' stood still');
  // and no frame jumps: the hand moves under 10 px a frame, so a burst landing must not show as a leap
  for (let i = 1; i < live.length; i++) assert.ok(step(live[i - 1], live[i]) < 13, 'frame ' + i + ' jumped ' + step(live[i - 1], live[i]));
});

test('the same bursts drawn as they land stall and jump, which is what playback fixes', () => {
  const sc = scenario('presence-5hz-batched');
  const queue = deliveries(sc);
  const frames = [];
  let q = 0;
  let last = null;
  for (let now = 0; now <= sc.until; now += 1000 / 60) {
    while (q < queue.length && queue[q][0] <= now) last = queue[q++][1].at(-1);
    if (last) frames.push([last.x, last.y]);
  }
  const steps = frames.slice(30, 220).map((f, i, a) => (i ? step(a[i - 1], f) : 1)).slice(1);
  assert.ok(steps.filter((s) => s === 0).length > 100, 'drawn as they land, most frames stand still');
  assert.ok(Math.max(...steps) > 20, 'and the rest jump');
});

test('the two clocks need not agree: a skewed sender plays back the same', () => {
  const sc = scenario('presence-5hz-batched');
  const a = run(mod, { ...sc, skew: 0 });
  const b = run(mod, { ...sc, skew: 987654 });
  assert.deepEqual(a, b);
});

test('playback never moves backward on the sender clock, even when a late burst raises the delay', () => {
  const tr = track();
  let t = 0;
  let now = 0;
  let last = -Infinity;
  for (let i = 0; i < 400; i++) {
    now += 1000 / 60;
    // every 50th frame a burst arrives 400 ms late
    if (i % 50 !== 49) {
      t += 1000 / 60;
      arrive(tr, [{ x: t, y: 0, t }], now);
    }
    play(tr, now);
    assert.ok(tr.s >= last, 'frame ' + i);
    last = tr.s;
  }
});

test('a late burst raises the delay, and it comes back down once lateness has been gone a while', () => {
  const tr = track();
  let now = 0;
  const feed = (late, n) => {
    for (let i = 0; i < n; i++) {
      now += 1000 / 60;
      arrive(tr, [{ x: now, y: 0, t: now - late }], now);
      play(tr, now);
    }
  };
  feed(20, 60);
  const calm = tr.delay;
  feed(20, 1);
  arrive(tr, [{ x: 0, y: 0, t: now - 300 }], now); // older than held: skipped, changes nothing
  assert.equal(tr.delay, calm);
  now += 1000 / 60;
  // one sample that comes 250 ms late
  arrive(tr, [{ x: now, y: 0, t: now }], now + 250);
  assert.ok(tr.delay > calm + 200, 'raised: ' + tr.delay);
  feed(20, Math.ceil((PLAYOUT.memory + 500) / (1000 / 60)));
  assert.ok(tr.delay < calm + 10, 'back down: ' + tr.delay);
});

test('a pause does not drag: after it, playback catches up within a few frames of the new motion', () => {
  const sc = scenario('pause-then-move');
  const frames = run(mod, sc);
  // the pause ends at sender time 2200; the receiver gets it about trip + delay later
  const resumed = Math.round((2200 + 400) / (1000 / 60));
  const after = frames.slice(resumed, resumed + 30);
  for (let i = 1; i < after.length; i++) assert.ok(step(after[i - 1], after[i]) < 13, 'no leap after the pause, frame ' + i);
});

test('a dropped send loses nothing when every send carries the last 300 ms', () => {
  const sc = scenario('wifi-jitter-and-loss');
  const tr = track();
  const seen = new Set();
  for (const [arrived, batch] of deliveries(sc)) {
    arrive(tr, batch, arrived);
    for (const s of batch) seen.add(s.t);
  }
  // with 15% of sends lost, every sample still arrives in a later send's trail
  const sent = deliveries({ ...sc, loss: 0 }).flatMap(([, b]) => b.map((s) => s.t));
  const missing = [...new Set(sent)].filter((t) => !seen.has(t));
  assert.equal(missing.length, 0);
});

test('a pointer that comes to rest stops moving, so a frame loop can stop', () => {
  const tr = track();
  let now = 0;
  for (let i = 0; i < 30; i++) {
    now += 1000 / 60;
    arrive(tr, [{ x: i, y: 0, t: now }], now + 20);
  }
  let stoppedAt = null;
  for (let i = 0; i < 120; i++) {
    now += 1000 / 60;
    const p = play(tr, now);
    if (!p.moving && stoppedAt === null) stoppedAt = i;
    if (stoppedAt !== null) assert.equal(p.moving, false, 'stays stopped, frame ' + i);
  }
  assert.ok(stoppedAt !== null && stoppedAt < 40, 'stopped within about half a second of its last sample: ' + stoppedAt);
  assert.equal(play(tr, now + 1000).x, 29, 'and rests exactly on the newest sample');
});

test('samples older than what a track holds are skipped, so a resent trail costs nothing', () => {
  const tr = track();
  assert.equal(arrive(tr, [{ x: 1, y: 1, t: 10 }, { x: 2, y: 2, t: 20 }], 100), 2);
  assert.equal(arrive(tr, [{ x: 1, y: 1, t: 10 }, { x: 2, y: 2, t: 20 }, { x: 3, y: 3, t: 30 }], 120), 1);
  assert.equal(tr.path.length, 3);
});

test('garbage samples are dropped and a track stays bounded however long nobody paints', () => {
  const tr = track();
  assert.equal(arrive(tr, [{ x: NaN, y: 0, t: 1 }, { x: 0, y: Infinity, t: 2 }, { x: 0, y: 0, t: NaN }], 0), 0);
  assert.equal(play(tr, 0), null);
  for (let i = 1; i <= 5000; i++) arrive(tr, [{ x: i, y: i, t: i * 16 }], i * 16 + 20);
  assert.ok(tr.path.length <= 600);
  assert.ok(tr.trips.length <= 512 && tr.needs.length <= 512);
});

test('a hidden tab coming back skips ahead to where playback should be, never back', () => {
  const tr = track();
  for (let i = 0; i < 60; i++) arrive(tr, [{ x: i, y: 0, t: i * 16 }], i * 16 + 20);
  play(tr, 400);
  const before = tr.s;
  for (let i = 60; i < 300; i++) arrive(tr, [{ x: i, y: 0, t: i * 16 }], i * 16 + 20);
  const p = play(tr, 300 * 16);
  assert.ok(tr.s > before);
  assert.ok(p.x > 200, 'skipped ahead: ' + p.x);
});

test('a 5 Hz sender loses nothing to one lost send: its trail covers two sends', () => {
  // the hand sampled at 120 Hz, as coalesced pointer events report it; a send every 200 ms, the second lost
  const trail = [];
  const sends = [];
  for (let t = 0; t <= 1000; t += 1000 / 120) {
    record(trail, { x: t, y: 0, t });
    if (Math.abs(t % 200) < 1000 / 120 && t > 0) sends.push([...trail]);
  }
  const got = [sends[0], ...sends.slice(2)].flat();
  const tr = track();
  let arrived = 0;
  for (const s of [sends[0], ...sends.slice(2)]) arrive(tr, s, (arrived += 200));
  // no two consecutive samples the receiver holds are further apart than a kept gap allows, across the lost send
  const ts = [...new Set(got.map((s) => s.t))].sort((a, b) => a - b).filter((t) => t >= sends[0][0].t);
  for (let i = 1; i < ts.length; i++) assert.ok(ts[i] - ts[i - 1] < TRAIL_GAP * 2, 'hole of ' + (ts[i] - ts[i - 1]) + ' ms at ' + ts[i]);
  assert.ok(TRAIL_KEEP >= 2 * 200 && TRAIL_KEEP / TRAIL_GAP <= TRAIL_MAX + 1);
});

test('a 5 Hz presence cursor never jumps when one send in twenty is lost', () => {
  const sc = { ...scenario('presence-5hz-batched'), trip: 80, jitter: 40, loss: 0.05, skew: 0 };
  for (const seed of [2, 7, 13, 21, 34]) {
    const frames = run(mod, { ...sc, seed });
    const live = frames.slice(48).filter(Boolean);
    for (let i = 1; i < live.length; i++) assert.ok(step(live[i - 1], live[i]) < 13, 'seed ' + seed + ' frame ' + i + ' jumped ' + step(live[i - 1], live[i]).toFixed(1));
  }
});

test('a sender keeps the last TRAIL_KEEP ms, samples TRAIL_GAP apart, and at most TRAIL_MAX', () => {
  const trail = [];
  for (let t = 0; t <= 1000; t += 10) record(trail, { x: t, y: 0, t });
  assert.ok(trail.length <= TRAIL_MAX);
  assert.equal(trail.at(-1).t, 1000, 'the newest is always kept');
  for (let i = 1; i < trail.length - 1; i++) assert.ok(trail[i].t - trail[i - 1].t >= TRAIL_GAP, 'spaced');
  const slow = [];
  for (let t = 0; t <= 1000; t += 50) record(slow, { x: t, y: 0, t });
  assert.ok(slow[0].t >= 1000 - TRAIL_KEEP);
  record(slow, { x: 1000, y: 0, t: 1000 });
  assert.equal(slow.at(-1).t, 1000, 'a repeat of the newest place is ignored');
});

test('a later place stamped no later than the newest still wins, so the cursor rests where the hand stopped', () => {
  // a coarse clock stamps two places alike; a caller mixing event.timeStamp
  // with performance.now() stamps a later place earlier
  for (const lateT of [100, 99.97, 60]) {
    const trail = [];
    record(trail, { x: 0, y: 0, t: 40 });
    record(trail, { x: 10, y: 0, t: 100 });
    const first = encode(trail);
    record(trail, { x: 40, y: 0, t: lateT });
    const second = encode(trail);
    assert.equal(trail.at(-1).x, 40, 'the latest place is the newest sample');
    assert.ok(second.t > first.t, `t moves on, even after rounding (${lateT})`);
    // sender to receiver: the second send is not skipped as stale
    const tr = track();
    arrive(tr, decode(10, 0, first.t, first.trail), 1000);
    arrive(tr, decode(40, 0, second.t, second.trail), 1001);
    let rest;
    for (let now = 1001; now < 3000; now += 16) rest = play(tr, now);
    assert.deepEqual([rest.x, rest.y, rest.moving], [40, 0, false], `rests at the last place (${lateT})`);
  }
});

test('a trail survives the wire, and decode drops what it cannot trust', () => {
  const trail = [{ x: 1, y: 2, t: 1000.04 }, { x: 3, y: 4, t: 1016.7 }, { x: 5, y: 6, t: 1033.3 }];
  const wire = encode(trail);
  assert.deepEqual(JSON.parse(JSON.stringify(wire)), wire);
  const back = decode(5, 6, wire.t, wire.trail);
  assert.deepEqual(back.map((s) => [s.x, s.y]), [[1, 2], [3, 4], [5, 6]]);
  for (const s of back) assert.ok(Math.abs(s.t - trail.find((o) => o.x === s.x).t) < 0.11);
  // an older peer sends no t: the caller stamps x and y with their arrival
  assert.equal(decode(5, 6, undefined, wire.trail), null);
  // hostile entries cost the entry, never the message
  const hostile = decode(5, 6, 2000, ['x', [1, 2], [1, 2, -5], [1, 2, 0], [NaN, 1, 5], [1, 1, 10], [2, 2, 20]], 10);
  assert.deepEqual(hostile.map((s) => s.t), [1990, 2000]);
  // a sample claiming more than TRAIL_AGE_MAX of motion would hold the cursor on it that long
  assert.deepEqual(decode(5, 6, 5000, [[1, 1, 1e9], [2, 2, TRAIL_AGE_MAX + 1], [3, 3, TRAIL_AGE_MAX]]).map((s) => s.t), [5000 - TRAIL_AGE_MAX, 5000]);
  // past max the oldest go
  const many = Array.from({ length: 100 }, (_, i) => [i, i, 100 - i]);
  assert.equal(decode(0, 0, 1000, many, 8).length, 9);
  assert.equal(encode([]), null);
});
