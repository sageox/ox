// What a host imports. Failure prevented: a rule or a playout call that a
// surface needs is left out of the package's one entry, so a consumer copies
// the file again instead of importing it.
import assert from 'node:assert/strict';
import { test } from 'node:test';
import { load } from './load.mjs';

test('the package exports the whole playout and every cursor rule', async () => {
  const names = Object.keys(await load('index.ts')).sort();
  assert.deepEqual(names, [
    'CROWD', 'CURSOR_STYLE', 'FADE_AFTER', 'NEAR', 'PLAYOUT', 'TRAIL_AGE_MAX', 'TRAIL_GAP', 'TRAIL_KEEP', 'TRAIL_MAX', 'TUCK_AFTER', 'TUCK_AFTER_CROWD',
    'arrive', 'avatarOf', 'decode', 'encode', 'initialOf', 'isNear', 'named', 'play', 'record', 'stageEndsIn', 'stageOf', 'track', 'tuckAfter',
  ]);
});
