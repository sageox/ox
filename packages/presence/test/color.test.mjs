// Failure prevented: a person's color changes when the hash moves out of
// plan-review, so the same reviewer is green on one surface and blue on
// another, or the hash drifts from the one every stored anchor was made with.
// The pinned values were computed by plan-review's own hue before the move.
import assert from 'node:assert/strict';
import { test } from 'node:test';
import { load } from './load.mjs';

const { COLORS, colorOf, fnv1a } = await load('index.ts');

const PINNED = [
  ['dana', '3b72ac50', 0],
  ['jordan', 'f8a09aa2', 2],
  ['user_01', '8b389490', 0],
  ['acct-123', '6e1ea8c8', 0],
  ['Dana Example', 'b3ddc5eb', 3],
  ['a', 'e40c292c', 4],
  ['', '811c9dc5', 5],
  ['team_northwind', '71a10138', 0],
  ['ünï', '2fbfb954', 4],
  ['0190a1b2-c3d4-7e5f-8a9b-0c1d2e3f4a5b', 'eef1739e', 6],
];

test('colorOf gives every person the color plan-review always gave them', () => {
  for (const [user, , color] of PINNED) assert.equal(colorOf(user), color, JSON.stringify(user));
});

test('fnv1a is the hash anchors were made with, in the same eight digits', () => {
  for (const [user, hash] of PINNED) assert.equal(fnv1a(user), hash, JSON.stringify(user));
});

test('a color is always one of the COLORS the stylesheet defines', () => {
  assert.equal(COLORS, 8);
  for (let i = 0; i < 500; i++) {
    const c = colorOf('user-' + i);
    assert.ok(Number.isInteger(c) && c >= 0 && c < COLORS, 'user-' + i);
  }
});
