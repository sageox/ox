// Stamped pointers on a plan: this reader's pointer goes out with when it was
// sampled and the path it took, and another reader's comes back as motion.
// Failure prevented: a teammate's cursor that hops five times a second, or
// lags under a glide on top of playback; a pointer from an older client that
// no longer moves at all; a reader who asked for reduced motion seeing it
// travel; a trail that drags samples over one element onto another; a stale
// stamp, from a reconnect or a document that loads late, holding playback
// seconds behind; and a malformed stamp from a plan or a peer reaching the page.
import assert from 'node:assert/strict';
import { test } from 'node:test';
import { load } from './load.mjs';

const { parseDocumentMessage, parseHostMessage, envelope } = await load('protocol.ts');
const { trailer, playback } = await load('pointer.ts');
const { TRAIL_KEEP, TRAIL_MAX } = await load('../../presence/src/index.ts');

const I = 'inst-0001';
const doc = (m) => envelope(m, I);
const A = 'h0000000a', B = 'h0000000b';

// A model of one render's layout. Anchor A is a box 400 x 100 at (100, 50) in
// the viewport, with a child element [0], a word in bold, at (300, 60), 50 x
// 20; anchor B sits below it. A pointer over words lands on `words`, when set.
function layout() {
  const l = {
    scrollAt: [0, 0],
    words: null,
    boxes: { [A]: { left: 100, top: 50, width: 400, height: 100 }, [A + '/0']: { left: 300, top: 60, width: 50, height: 20 }, [B]: { left: 100, top: 160, width: 400, height: 100 } },
    box(at) {
      const b = l.boxes[at.path ? at.anchor + '/' + at.path.join('.') : at.anchor];
      return b ? { ...b, left: b.left - l.scrollAt[0], top: b.top - l.scrollAt[1] } : null;
    },
    place(at) {
      if (at.text !== undefined && l.words) return l.words;
      const b = l.box(at);
      return b ? [b.left + at.x * b.width, b.top + at.y * b.height] : null;
    },
    scroll: () => l.scrollAt,
    size: () => [1000, 800],
  };
  return l;
}

// A sender sweeping across anchor A at 300 px a second, sampled every 8 ms,
// sharing every 50 ms (the document tools' step) and sending every 200 ms
// (the host's): the moves another page receives, each [sent at, Locate].
// every: ms between sends. 200 is the 5 a second presence.ts sends while a pointer
// moves; 32 is a faster peer's, about 30 a second.
function sweep(until = 1200, key = 'p1', every = 200) {
  const tr = trailer();
  const box = { left: 100, top: 50, width: 400, height: 100 };
  const moves = [];
  for (let t = 0; t <= until; t += 8) {
    const x = 120 + t * 0.3, y = 100;
    tr.add(x, y, t);
    if (t % every === 0 && t > 0) {
      const at = { anchor: A, x: Math.round(((x - box.left) / box.width) * 1000) / 1000, y: 0.5 };
      moves.push([t, { key, at, ...tr.stamp(at, { x, y, t }, box) }]);
    }
  }
  return moves;
}

// plays moves arriving `trip` ms after they were sent, at 60 frames a second
function run(pb, moves, { until = 2000, trip = 30, still = false } = {}) {
  const frames = [];
  let q = 0, wanted = [];
  for (let now = 0; now <= until; now += 1000 / 60) {
    while (q < moves.length && moves[q][0] + trip <= now) {
      wanted = [moves[q++][1]];
      pb.feed(wanted, now, still);
    }
    frames.push(pb.frame(wanted, now));
  }
  return frames;
}

test('a stamp travels from the document to the host and on to the document, checked each way', () => {
  const at = { anchor: A, x: 0.5, y: 0.25 };
  const trail = [[0.1, 0.2, 40], [0.3, 0.2, 20]];
  assert.deepEqual(parseDocumentMessage(doc({ type: 'pointer', at, x: 4, y: 5, t: 1234.5, trail, name: 'Dana' }), I), { type: 'pointer', at, x: 4, y: 5, t: 1234.5, trail });
  // a stamp without its t is no stamp; bad entries are dropped, the pointer kept
  assert.deepEqual(parseDocumentMessage(doc({ type: 'pointer', at, trail }), I), { type: 'pointer', at });
  assert.deepEqual(parseDocumentMessage(doc({ type: 'pointer', at, t: 'soon', trail }), I), { type: 'pointer', at });
  assert.deepEqual(parseDocumentMessage(doc({ type: 'pointer', at, t: 100, trail: [[1, 2], [1, 2, -5], [NaN, 1, 3], 'x', [0.5, 0.5, 10]] }), I), { type: 'pointer', at, t: 100, trail: [[0.5, 0.5, 10]] });
  assert.deepEqual(parseDocumentMessage(doc({ type: 'pointer', at: null, t: 100, trail }), I), { type: 'pointer', at: null }, 'nowhere has no path');
  const long = Array.from({ length: TRAIL_MAX + 10 }, (_, i) => [0.5, 0.5, TRAIL_MAX + 10 - i]);
  assert.equal(parseDocumentMessage(doc({ type: 'pointer', at, t: 100, trail: long }), I).trail.length, TRAIL_MAX);

  assert.deepEqual(parseHostMessage(doc({ type: 'locate', points: [{ key: 'p1', at, t: 99, trail, age: 12, name: 'Dana' }] }), I), { type: 'locate', points: [{ key: 'p1', at, t: 99, trail, age: 12 }] });
  assert.deepEqual(parseHostMessage(doc({ type: 'locate', points: [{ key: 'p1', at, t: Infinity, trail, age: 12 }] }), I), { type: 'locate', points: [{ key: 'p1', at }] }, 'a bad stamp costs playback, not the place');
  assert.deepEqual(parseHostMessage(doc({ type: 'locate', points: [{ key: 'p1', at, t: 99, age: -1 }] }), I), { type: 'locate', points: [{ key: 'p1', at, t: 99, trail: [] }] });

  assert.deepEqual(parseDocumentMessage(doc({ type: 'located', points: [{ key: 'p1', x: 1, y: 2, live: true }, { key: 'p2', x: 1, y: 2, live: 'yes' }] }), I), { type: 'located', points: [{ key: 'p1', x: 1, y: 2, live: true }, { key: 'p2', x: 1, y: 2 }] });
});

test('a trail is kept over one anchor, as fractions of the box under the pointer now', () => {
  const tr = trailer();
  const boxA = { left: 100, top: 50, width: 400, height: 100 };
  // what came before the first location is over no known anchor: it starts there
  tr.add(100, 100, 0);
  assert.deepEqual(tr.stamp({ anchor: A, x: 0, y: 0.5 }, { x: 100, y: 100, t: 0 }, boxA), { t: 0, trail: [] });
  for (let t = 25; t <= 100; t += 25) tr.add(100 + t * 2, 100, t);
  const s = tr.stamp({ anchor: A, x: 0.5, y: 0.5 }, { x: 300, y: 100, t: 100 }, boxA);
  assert.equal(s.t, 100);
  assert.deepEqual(s.trail, [[0, 0.5, 100], [0.125, 0.5, 75], [0.25, 0.5, 50], [0.375, 0.5, 25]]);

  // into a word in bold, still anchor A: the path so far is kept, measured in
  // the word's box, but a sample outside that box is no place in its frame
  tr.add(310, 70, 125);
  const bold = tr.stamp({ anchor: A, path: [0], x: 0.2, y: 0.5 }, { x: 310, y: 70, t: 125 }, { left: 300, top: 60, width: 50, height: 20 });
  assert.deepEqual(bold.trail, [], 'the samples beside the word stay home');
  tr.add(320, 72, 150);
  tr.add(330, 74, 175);
  const word = tr.stamp({ anchor: A, path: [0], x: 0.6, y: 0.7 }, { x: 330, y: 74, t: 175 }, { left: 300, top: 60, width: 50, height: 20 });
  assert.deepEqual(word.trail, [[0.2, 0.5, 50], [0.4, 0.6, 25]], 'the ones over the word travel');
  for (const [x, y] of word.trail) assert.ok(x >= 0 && x <= 1 && y >= 0 && y <= 1);

  // onto anchor B: the trail starts again from there
  tr.add(300, 200, 200);
  assert.deepEqual(tr.stamp({ anchor: B, x: 0.5, y: 0.4 }, { x: 300, y: 200, t: 200 }, { left: 100, top: 160, width: 400, height: 100 }), { t: 200, trail: [] });
  // and so does another occurrence of a repeated anchor
  tr.add(300, 210, 225);
  assert.deepEqual(tr.stamp({ anchor: B, nth: 1, of: 2, x: 0.5, y: 0.5 }, { x: 300, y: 210, t: 225 }, { left: 100, top: 160, width: 400, height: 100 }).trail, []);
  tr.clear();
  assert.deepEqual(tr.stamp({ anchor: B, nth: 1, of: 2, x: 0.5, y: 0.5 }, { x: 300, y: 210, t: 400 }, { left: 100, top: 160, width: 400, height: 100 }).trail, []);
});

test('a fast mouse still sends the whole window of motion, in at most TRAIL_MAX samples', () => {
  const tr = trailer();
  tr.stamp({ anchor: A, x: 0, y: 0.5 }, { x: 0, y: 100, t: 0 }, { left: 0, top: 0, width: 4000, height: 200 });
  for (let t = 1; t <= 2000; t += 1) tr.add(t, 100, t); // a 1000 Hz mouse
  const s = tr.stamp({ anchor: A, x: 0.5, y: 0.5 }, { x: 2000, y: 100, t: 2000 }, { left: 0, top: 0, width: 4000, height: 200 });
  assert.ok(s.trail.length <= TRAIL_MAX, s.trail.length + ' samples');
  assert.ok(s.trail[0][2] >= TRAIL_KEEP - 50, 'reaches back ' + s.trail[0][2] + ' ms');
});

test('a stamped pointer is placed from playback: it moves every frame, never hops to each send', () => {
  const frames = run(playback(layout()), sweep(1200, 'p1', 32));
  // 0.33 s to 1.17 s: after the first share, before the hand stops at 1.2 s
  const live = frames.slice(20, 70).map((f) => f.out[0]);
  for (const p of live) assert.equal(p.live, true, 'every frame of playback says so, so the host does not glide it');
  for (let i = 1; i < live.length; i++) {
    const step = live[i].x - live[i - 1].x;
    assert.ok(step > 0, 'frame ' + i + ' stood still or went back: ' + step);
    assert.ok(step < 12, 'frame ' + i + ' hopped ' + step + ' px');
  }
  // and the frames still play until playback rests, then stop asking
  assert.equal(frames.at(-1).moving, false);
  assert.ok(frames.some((f) => f.moving));
});

test('a pointer with no stamp, or any pointer under reduced motion, is placed where it rests', () => {
  const moves = sweep().map(([t, p]) => [t, { key: p.key, at: p.at }]);
  for (const frames of [run(playback(layout()), moves), run(playback(layout()), sweep(), { still: true })]) {
    const shown = frames.filter((f) => f.out.length).map((f) => f.out[0]);
    assert.ok(shown.length > 0);
    for (const p of shown) assert.equal(p.live, undefined);
    assert.ok(frames.every((f) => !f.moving), 'nothing plays');
    // drawn as they land: one place per send
    assert.ok(new Set(shown.map((p) => p.x)).size <= moves.length);
  }
});

test('at rest a pointer stays where the hand stopped, unless its words are elsewhere here', () => {
  const l = layout();
  const moves = sweep(400);
  moves.at(-1)[1].at.text = 12; // the last send rests on words
  let frames = run(playback(l), moves);
  const hand = frames.at(-1).out[0];
  assert.equal(hand.live, true);
  // the same layout puts the words within a few pixels: the hand's place stands
  l.words = [hand.x + 6, hand.y - 8];
  frames = run(playback(l), moves);
  assert.deepEqual(frames.at(-1).out[0], hand);
  // another width put them two lines down: the pointer goes to its words
  l.words = [hand.x - 200, hand.y + 40];
  frames = run(playback(l), moves);
  assert.deepEqual(frames.at(-1).out[0], { key: 'p1', x: hand.x - 200, y: hand.y + 40 });
});

test('at rest, a reflow that brings the words into view brings the pointer with them', () => {
  const l = layout();
  const pb = playback(l);
  const moves = sweep(400);
  run(pb, moves, { until: 1500 });
  const last = moves.at(-1)[1];
  l.scrollAt = [0, 105]; // where the hand stopped is now 5 px above the viewport
  assert.equal(pb.frame([last], 1600).out.length, 0, 'out of view, not drawn');
  l.boxes[A] = { ...l.boxes[A], top: 65 }; // a reflow moves its words 15 px down, into view
  // the hand moved with its words, and the words are where it is: still the hand's
  assert.deepEqual(pb.frame([last], 1700).out[0], { key: 'p1', x: l.place(last.at)[0], y: 10, live: true });
});

test('playback moves with the page when it scrolls', () => {
  const l = layout();
  const pb = playback(l);
  const frames = run(pb, sweep(400), { until: 1500 });
  const before = frames.at(-1).out[0];
  l.scrollAt = [0, 30];
  const after = pb.frame([sweep(400).at(-1)[1]], 1600).out[0];
  assert.equal(before.live, true, 'drawn from playback, in document pixels');
  assert.equal(after.live, true);
  assert.equal(after.x, before.x);
  assert.equal(after.y, before.y - 30);
});

test('a pointer that leaves, or whose clock runs back, starts a new run', () => {
  const l = layout();
  const pb = playback(l);
  run(pb, sweep(400), { until: 1500 });
  // the sender's clock now reads earlier (another tab took the connection): its samples are not dropped as old
  const back = { key: 'p1', at: { anchor: B, x: 0.5, y: 0.5 }, t: 50, trail: [] };
  pb.feed([back], 1600, false);
  assert.deepEqual(pb.frame([back], 3000).out[0], { key: 'p1', x: 300, y: 210, live: true });
  // gone from the list, the run ends: back without a stamp, it is placed as it rests
  pb.feed([], 3100, false);
  const plain = { key: 'p1', at: back.at };
  assert.deepEqual(pb.frame([plain], 3200).out[0], { key: 'p1', x: 300, y: 210 });
});

test('a pointer whose location this render cannot show is hidden, moving or at rest', () => {
  const l = layout();
  const pb = playback(l);
  const moves = sweep(400);
  const frames = run(pb, moves, { until: 500, trip: 30 });
  const mid = frames.find((f) => f.moving);
  assert.ok(mid && mid.out[0].live, 'playing before the section closes');
  const wanted = [moves.at(-1)[1]];
  delete l.boxes[A]; // a closed section: the track still holds its old pixels
  assert.equal(pb.frame(wanted, 100).out.length, 0, 'hidden while moving');
  assert.equal(pb.frame(wanted, 5000).out.length, 0, 'hidden at rest');
});

test('a nested scroll moves a settled pointer with its words, even by less than SETTLE', () => {
  const l = layout();
  const pb = playback(l);
  const moves = sweep(400);
  const frames = run(pb, moves, { until: 1500 });
  const before = frames.at(-1).out[0];
  l.boxes[A] = { ...l.boxes[A], top: l.boxes[A].top - 20 }; // a scrolling panel; the window did not move
  const after = pb.frame([moves.at(-1)[1]], 1600).out[0];
  assert.equal(after.live, true, 'still the hand, not snapped to its words');
  assert.equal(after.x, before.x);
  assert.equal(after.y, before.y - 20);
});

test('a stamp sent again after a nested scroll leaves the pointer with its words', () => {
  const l = layout();
  const pb = playback(l);
  const moves = sweep(400);
  const frames = run(pb, moves, { until: 1500 });
  const before = frames.at(-1).out[0];
  l.boxes[A] = { ...l.boxes[A], top: l.boxes[A].top - 20 };
  // another peer's update makes the host locate everyone again: this stamp adds no sample
  pb.feed([moves.at(-1)[1]], 1550, false);
  const after = pb.frame([moves.at(-1)[1]], 1600).out[0];
  assert.equal(after.x, before.x);
  assert.equal(after.y, before.y - 20, 'not back where the box was');
});

test('a pointer that crosses into another element after a nested scroll does not jump back', () => {
  const l = layout();
  const pb = playback(l);
  const moves = sweep(400);
  const frames = run(pb, moves, { until: 1500 });
  const before = frames.at(-1).out[0];
  l.boxes[A] = { ...l.boxes[A], top: l.boxes[A].top - 20 };
  l.boxes[A + '/0'] = { ...l.boxes[A + '/0'], top: l.boxes[A + '/0'].top - 20 };
  // the next sample is over a word in bold, A's child [0]: a different box, scrolled with A
  const last = moves.at(-1)[1];
  pb.feed([{ key: 'p1', at: { anchor: A, path: [0], x: 0.5, y: 0.5 }, t: last.t + 200, trail: [] }], 1550, false);
  const first = pb.frame([{ key: 'p1', at: { anchor: A, path: [0], x: 0.5, y: 0.5 } }], 1560).out[0];
  assert.ok(Math.abs(first.y - (before.y - 20)) < 2, `starts where it was shown (${first.y}), not back where the box was`);
});

test('a pointer whose old element scrolled out of view starts afresh, not from stale pixels', () => {
  const l = layout();
  const pb = playback(l);
  const moves = sweep(400);
  run(pb, moves, { until: 1500 });
  // a nested scroll moves A's child [0] up 20 px and clips A itself out of view
  l.boxes[A + '/0'] = { ...l.boxes[A + '/0'], top: l.boxes[A + '/0'].top - 20 };
  delete l.boxes[A];
  const into = { key: 'p1', at: { anchor: A, path: [0], x: 0.5, y: 0.5 } };
  pb.feed([{ ...into, t: moves.at(-1)[1].t + 200, trail: [] }], 1550, false);
  const first = pb.frame([into], 1560).out[0];
  assert.deepEqual([first.x, first.y], [325, 50], 'drawn where its new sample is, not gliding from where A was');
});

test('a document that loads after a move shows where the pointer rests, not a replay', () => {
  const move = sweep(400).at(-1)[1];
  const pb = playback(layout());
  pb.feed([{ ...move, age: 5000 }], 10000, false);
  const f = pb.frame([move], 10000);
  assert.equal(f.moving, false);
  assert.equal(f.out[0].x, 100 + move.at.x * 400);
  // received just now instead, the same move would still be playing
  const fresh = playback(layout());
  fresh.feed([move], 10000, false);
  assert.equal(fresh.frame([move], 10000).moving, true);
});

// --- the host: what it draws and what it sends ---

class El {
  constructor() {
    this.children = [];
    this.parent = null;
    this.className = '';
    this.dataset = {};
    this.textContent = '';
    this.hidden = false;
    this.found = new Map();
    this.style = { transform: '', setProperty() {}, removeProperty() {} };
  }
  setAttribute() {}
  appendChild(c) { c.parent = this; this.children.push(c); return c; }
  remove() { if (this.parent) this.parent.children = this.parent.children.filter((c) => c !== this); this.parent = null; }
  set innerHTML(_) {}
  querySelector(s) { if (!this.found.has(s)) this.found.set(s, new El()); return this.found.get(s); }
  get offsetWidth() { return 0; }
}
const clock = { t: 1000 };
Object.defineProperty(globalThis, 'performance', { value: { now: () => clock.t, timeOrigin: 0 }, configurable: true, writable: true });
Date.now = () => clock.t;
Object.assign(globalThis, { document: { body: new El(), createElement: () => new El() }, innerWidth: 1000, innerHeight: 800, requestAnimationFrame: () => 1, cancelAnimationFrame() {} });
const { startPresence } = await load('presence.ts');
const REV = 'sha256:' + 'a'.repeat(64);
// the host holds a move until SEND_EVERY after the last, on a real timer
const settle = (ms = 5) => new Promise((r) => setTimeout(r, ms));

// host joins a room for test t, and leaves it when t ends, passed or not: a
// cursor left behind re-arms its stage timer on the frozen clock forever
function host(t) {
  const h = { sent: [], moves: [], on: null };
  h.port = { send: (m) => h.sent.push(m), listen() {} };
  h.presence = startPresence(h.port, { join: (_, on) => { h.on = on; return { move: (...a) => { h.moves.push(a); }, leave() {} }; } }, REV, new El());
  h.on({ type: 'welcome', self: 'me', peers: [] });
  h.locate = () => h.sent.filter((m) => m.type === 'locate').at(-1).points;
  h.cursor = () => document.body.children.at(-1).children[0];
  t.after(() => h.presence.leave());
  return h;
}
// a stamp rides inside the location, beside the x and y it extends
const dana = (at, stamp = {}) => ({ type: 'peer', peer: { id: 'c1', name: 'Dana', user: 'u1', revision: REV, at: { ...at, ...stamp } } });

test('a stamped peer is drawn from playback: no glide, even as it moves', (t) => {
  const h = host(t);
  h.on(dana({ anchor: A, x: 0.2, y: 0.5 }, { t: 5000, trail: [[0.1, 0.5, 40]] }));
  clock.t += 7;
  h.on({ type: 'leave', id: 'nobody' }); // any event asks the document to place everyone again
  assert.deepEqual(h.locate(), [{ key: 'p1', at: { anchor: A, x: 0.2, y: 0.5 }, t: 5000, trail: [[0.1, 0.5, 40]], age: 7 }]);
  h.presence.located([{ key: 'p1', x: 180, y: 100, live: true }]);
  h.on(dana({ anchor: A, x: 0.3, y: 0.5 }, { t: 5200, trail: [[0.25, 0.5, 100]] }));
  h.presence.located([{ key: 'p1', x: 184, y: 100, live: true }]);
  assert.equal(h.cursor().style.transform, 'translate(184px,100px)');
  assert.ok(!h.cursor().className.includes('rev-glide'), h.cursor().className);
});

test('a peer that does not stamp its moves still glides to each one', (t) => {
  const h = host(t);
  h.on(dana({ anchor: A, x: 0.2, y: 0.5 }));
  assert.deepEqual(h.locate(), [{ key: 'p1', at: { anchor: A, x: 0.2, y: 0.5 } }]);
  h.presence.located([{ key: 'p1', x: 180, y: 100 }]);
  h.on(dana({ anchor: A, x: 0.3, y: 0.5 }));
  h.presence.located([{ key: 'p1', x: 220, y: 100 }]);
  assert.ok(h.cursor().className.includes('rev-glide'), h.cursor().className);
});

test("this reader's stamp is sent once, with its location, and never stale", async (t) => {
  const h = host(t);
  await settle();
  const at = { anchor: A, x: 0.2, y: 0.5 }, stamp = { t: 900, trail: [[0.1, 0.5, 30]] };
  clock.t += 1000;
  h.presence.pointer(at, null, stamp);
  await settle(250);
  assert.deepEqual(h.moves.at(-1), [{ ...at, ...stamp }, null], 'the stamp rides inside the location');
  // a selection alone moves nothing: the location goes again, unstamped
  clock.t += 1000;
  h.presence.selection({ start: { anchor: A, text: 0 }, end: { anchor: A, text: 4 } });
  await settle(250);
  assert.deepEqual(h.moves.at(-1)[0], at);
  // the pointer went and came back between two sends: the motion still goes, though the location is the one last sent
  const away = { anchor: A, x: 0.6, y: 0.5 };
  h.presence.pointer(away, null, { t: 2000, trail: [[0.2, 0.5, 40]] });
  h.presence.pointer(at, null, { t: 2040, trail: [[0.6, 0.5, 40], [0.2, 0.5, 80]] });
  await settle(250);
  assert.deepEqual(h.moves.at(-1), [{ ...at, t: 2040, trail: [[0.6, 0.5, 40], [0.2, 0.5, 80]] }, { start: { anchor: A, text: 0 }, end: { anchor: A, text: 4 } }]);
  const count = h.moves.length;
  clock.t += 300;
  h.presence.selection(null);
  await settle(250);
  assert.deepEqual(h.moves.at(-1)[0], at, 'a sent stamp does not go again with the next selection');
  assert.equal(h.moves.length, count + 1);
  // a location the document gave long before it could be sent is where the pointer stopped, not motion
  h.presence.pointer({ anchor: A, x: 0.4, y: 0.5 }, null, { t: 1900, trail: [] });
  clock.t += 5000;
  h.on({ type: 'lost' });
  h.on({ type: 'welcome', self: 'me', peers: [dana({ anchor: A, x: 0.1, y: 0.1 }, { t: 1, trail: [] }).peer] });
  await settle();
  assert.deepEqual(h.moves.at(-1)[0], { anchor: A, x: 0.4, y: 0.5 });
  // and a stamp in a snapshot of who is here is not motion either
  assert.equal(h.locate()[0].t, undefined);
});

test('a stamp located before the layer starts plays from when it arrived, not from static placement', async () => {
  const { anchorFor } = await load('anchor.ts');
  const { pointerLayer } = await load('pointer.ts');
  const el = {
    parentElement: null,
    closest: () => null,
    cloneNode: () => ({ querySelectorAll: () => ({ forEach() {} }), textContent: 'hello' }),
    checkVisibility: () => true,
    getBoundingClientRect: () => ({ left: 100, top: 50, width: 400, height: 100, right: 500, bottom: 150 }),
  };
  const saved = ['window', 'MutationObserver', 'scrollX', 'scrollY', 'matchMedia'].map((k) => [k, Object.getOwnPropertyDescriptor(globalThis, k)]);
  const doc = globalThis.document;
  const onWindow = {};
  Object.assign(globalThis, { window: { addEventListener: (type, fn) => { onWindow[type] = fn; } }, MutationObserver: class { observe() {} }, scrollX: 0, scrollY: 0, matchMedia: () => ({ matches: false }) });
  globalThis.document = { ...doc, addEventListener() {}, querySelectorAll: () => [el], documentElement: {}, hidden: false };
  try {
    const out = [];
    const layer = pointerLayer('p', '.none', () => {}, (pts) => out.push(pts), () => {});
    const at = { anchor: anchorFor(el), x: 0.5, y: 0.5 };
    layer.locate([{ key: 'p1', at, t: 5000, trail: [[0.2, 0.5, 100]], age: 0 }]);
    clock.t += 20;
    layer.start();
    assert.equal(out.at(-1)[0].live, true, 'played from the stamp');
    onWindow.pagehide(); // start() armed a share timer: cancel it before the fakes go
  } finally {
    globalThis.document = doc;
    for (const [k, d] of saved) { if (d) Object.defineProperty(globalThis, k, d); else delete globalThis[k]; }
  }
});

test('a pointer that goes and comes back between two shares still shares that motion', async () => {
  const { anchorFor } = await load('anchor.ts');
  const { pointerLayer } = await load('pointer.ts');
  const el = {
    parentElement: null,
    closest: (sel) => (sel === 'p' ? el : null),
    cloneNode: () => ({ querySelectorAll: () => ({ forEach() {} }), textContent: 'hello' }),
    checkVisibility: () => true,
    getBoundingClientRect: () => ({ left: 100, top: 50, width: 400, height: 100, right: 500, bottom: 150 }),
  };
  const saved = ['window', 'MutationObserver', 'scrollX', 'scrollY', 'matchMedia', 'getSelection'].map((k) => [k, Object.getOwnPropertyDescriptor(globalThis, k)]);
  const doc = globalThis.document;
  const onWindow = {}, onDoc = {};
  Object.assign(globalThis, { window: { addEventListener: (type, fn) => { onWindow[type] = fn; } }, MutationObserver: class { observe() {} }, scrollX: 0, scrollY: 0, matchMedia: () => ({ matches: false }), getSelection: () => null });
  globalThis.document = { ...doc, addEventListener: (type, fn) => { onDoc[type] = fn; }, querySelectorAll: () => [el], elementsFromPoint: () => [el], documentElement: {}, hidden: false };
  try {
    anchorFor(el);
    const shared = [];
    const layer = pointerLayer('p', '.none', (at, _view, stamp) => shared.push({ at, stamp }), () => {}, () => {});
    layer.start();
    const move = (x, ts) => onDoc.pointermove({ pointerType: 'mouse', clientX: x, clientY: 100, timeStamp: ts });
    move(200, 10);
    await settle(80);
    const n = shared.length;
    assert.ok(n > 0 && shared.at(-1).at, 'the first place is shared');
    move(300, 30);
    move(200, 60); // back to the place last shared, within one share's wait
    await settle(80);
    assert.equal(shared.length, n + 1, 'the round trip is shared');
    assert.ok(shared.at(-1).stamp.trail.length > 0, 'with the motion it made');
    await settle(80);
    assert.equal(shared.length, n + 1, 'a pointer that has not moved shares nothing');
    onWindow.pagehide();
  } finally {
    globalThis.document = doc;
    for (const [k, d] of saved) { if (d) Object.defineProperty(globalThis, k, d); else delete globalThis[k]; }
  }
});

test('a reconnect resends the location only: motion from the dropped connection is stale', async (t) => {
  const h = host(t);
  await settle();
  const at = { anchor: A, x: 0.2, y: 0.5 };
  clock.t += 1000;
  h.presence.pointer(at, null, { t: 900, trail: [[0.1, 0.5, 30]] });
  await settle(250);
  h.on({ type: 'lost' });
  const away = { anchor: A, x: 0.6, y: 0.5 };
  h.presence.pointer(away, null, { t: 2000, trail: [[0.3, 0.5, 40]] }); // moved while down
  h.on({ type: 'welcome', self: 'me', peers: [] });
  await settle(250);
  assert.deepEqual(h.moves.at(-1)[0], away, 'the location, with no stamp');
  // the next fresh stamp after the reconnect goes as normal
  h.presence.pointer({ anchor: A, x: 0.7, y: 0.5 }, null, { t: 2100, trail: [[0.6, 0.5, 50]] });
  await settle(250);
  assert.deepEqual(h.moves.at(-1)[0], { anchor: A, x: 0.7, y: 0.5, t: 2100, trail: [[0.6, 0.5, 50]] });
});

test('a faded cursor wakes for a fresh stamp that carries motion, even back at its last place', (t) => {
  const h = host(t);
  const place = { anchor: A, x: 0.2, y: 0.5 };
  h.on(dana(place, { t: 5000, trail: [] }));
  h.presence.located([{ key: 'p1', x: 180, y: 100, live: true }]);
  clock.t += 60000;
  h.presence.located([{ key: 'p1', x: 180, y: 100, live: true }]);
  assert.equal(h.cursor().dataset.stage, 'faded');
  // a repeated stamp is not news
  h.on(dana(place, { t: 5000, trail: [] }));
  h.presence.located([{ key: 'p1', x: 180, y: 100, live: true }]);
  assert.equal(h.cursor().dataset.stage, 'faded');
  // an excursion that ended where it began is
  h.on(dana(place, { t: 5200, trail: [[0.6, 0.5, 40], [0.4, 0.5, 100]] }));
  h.presence.located([{ key: 'p1', x: 180, y: 100, live: true }]);
  assert.notEqual(h.cursor().dataset.stage, 'faded');
});
