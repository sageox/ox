// The rules another person's cursor follows once it stops moving, and which
// pictures a page will load for one. Failure prevented: a name that never
// tucks away or never comes back; a cursor that fades on a timer nobody
// wakes for, or stays faded after its owner moves; the fallback cursor
// picking up idle rules it never had; and a presence service making a
// signed-in page request an address it chose (plain http, a data: or
// javascript: address, one carrying credentials).
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { test } from 'node:test';
import { load } from './load.mjs';

const { CURSOR_STYLE, TUCK_AFTER, TUCK_AFTER_CROWD, FADE_AFTER, CROWD, NEAR, stageOf, stageEndsIn, named, isNear, initialOf, avatarOf } = await load('cursor.ts');

test('the cursor people get is the blend, and the fallback is in code only', () => {
  assert.equal(CURSOR_STYLE, 'blend');
});

test('a cursor moves, goes still, then fades, by how long it has been still', () => {
  const cases = [
    [0, 'move'], [TUCK_AFTER - 1, 'move'], [TUCK_AFTER, 'still'], [FADE_AFTER - 1, 'still'], [FADE_AFTER, 'faded'], [FADE_AFTER * 10, 'faded'],
    // a clock that ran backwards, or was never set, reads as just moved: never as gone
    [-50, 'move'], [NaN, 'move'],
  ];
  for (const [idle, want] of cases) assert.equal(stageOf(idle), want, 'idle ' + idle);
});

test('in a crowd the name tucks away sooner, and the fade does not change', () => {
  assert.equal(stageOf(TUCK_AFTER_CROWD, 'blend', CROWD - 1), 'move');
  assert.equal(stageOf(TUCK_AFTER_CROWD - 1, 'blend', CROWD), 'move');
  assert.equal(stageOf(TUCK_AFTER_CROWD, 'blend', CROWD), 'still');
  assert.equal(stageOf(FADE_AFTER - 1, 'blend', CROWD), 'still');
  assert.equal(stageOf(FADE_AFTER, 'blend', CROWD), 'faded');
});

test('the next change is scheduled for the moment the stage ends', () => {
  assert.equal(stageEndsIn(0), TUCK_AFTER);
  assert.equal(stageEndsIn(1000), TUCK_AFTER - 1000);
  assert.equal(stageEndsIn(TUCK_AFTER), FADE_AFTER - TUCK_AFTER);
  assert.equal(stageEndsIn(FADE_AFTER - 1), 1);
  assert.equal(stageEndsIn(FADE_AFTER), null, 'a faded cursor waits for a move, not a timer');
  assert.equal(stageEndsIn(-50), TUCK_AFTER, 'never longer than a full stage');
  assert.equal(stageEndsIn(200, 'blend', CROWD), TUCK_AFTER_CROWD - 200);
  // the timer always lands in the next stage, so it cannot spin
  for (const idle of [0, 1, 2999, 3000, 29999]) {
    const ends = stageEndsIn(idle);
    assert.notEqual(stageOf(idle + ends), stageOf(idle), 'idle ' + idle);
  }
});

test('a name shows while its cursor moves, and while still only when pointed near', () => {
  assert.equal(named('move', false), true);
  assert.equal(named('still', false), false);
  assert.equal(named('still', true), true);
  assert.equal(named('faded', true), false, 'a cursor that is gone from this screen has no name to show');
});

test('near is measured from the avatar, and covers the arrow too', () => {
  assert.equal(isNear(121, 225, 100, 200), true, 'on the avatar');
  assert.equal(isNear(100, 200, 100, 200), true, "on the arrow's tip");
  assert.equal(isNear(121 + NEAR - 1, 225, 100, 200), true);
  assert.equal(isNear(121 + NEAR, 225, 100, 200), false);
  assert.equal(isNear(121, 225 - NEAR, 100, 200), false);
});

test('the fallback cursor has no idle rule at all', () => {
  for (const idle of [0, TUCK_AFTER, FADE_AFTER, FADE_AFTER * 10]) {
    assert.equal(stageOf(idle, 'original'), 'move');
    assert.equal(stageEndsIn(idle, 'original'), null);
  }
  for (const stage of ['move', 'still', 'faded']) assert.equal(named(stage, false, 'original'), true);
});

test('an initial is one whole character', () => {
  assert.equal(initialOf('dana'), 'D');
  assert.equal(initialOf('  jordan  '), 'J');
  assert.equal(initialOf('😀 Riley'), '😀', 'a code point, never half of one');
  assert.equal(initialOf('   '), '?');
  assert.equal(initialOf(''), '?');
});

test('only an https picture without credentials is loaded, by the shared cases', () => {
  const cases = JSON.parse(readFileSync(new URL('../../../pkg/planreview/testdata/presence/avatars.json', import.meta.url), 'utf8'));
  for (const v of cases.valid) assert.equal(avatarOf(v), new URL(v).href, v);
  for (const [name, v] of Object.entries(cases.invalid)) assert.equal(avatarOf(v), null, name);
  for (const v of [null, undefined, {}, ['https://example.com/a.png']]) assert.equal(avatarOf(v), null);
});
