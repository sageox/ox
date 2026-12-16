// What a consumer's bundler actually loads. Failure prevented: the package
// ships TypeScript, or an entry that imports a './x.js' with no file behind
// it, so a Next.js or Vite consumer fails to resolve it. This test runs the
// built dist/index.js with no TypeScript step; `npm run build` comes first.
import assert from 'node:assert/strict';
import { existsSync } from 'node:fs';
import { test } from 'node:test';

const entry = new URL('../dist/index.js', import.meta.url);

test('the built entry loads in plain Node and exports the whole package', async () => {
  assert.ok(existsSync(entry), 'run `npm run build` before the tests');
  const names = Object.keys(await import(entry.href)).sort();
  assert.deepEqual(names, [
    'COLORS', 'CROWD', 'CURSOR_STYLE', 'FADE_AFTER', 'NEAR', 'PLAYOUT', 'TRAIL_AGE_MAX', 'TRAIL_GAP', 'TRAIL_KEEP', 'TRAIL_MAX', 'TUCK_AFTER', 'TUCK_AFTER_CROWD',
    'arrive', 'avatarOf', 'colorOf', 'decode', 'encode', 'fnv1a', 'initialOf', 'isNear', 'named', 'play', 'record', 'stageEndsIn', 'stageOf', 'track', 'tuckAfter',
  ]);
});

test('the stylesheet ships beside it', () => {
  assert.ok(existsSync(new URL('../dist/cursor.css', import.meta.url)));
});
