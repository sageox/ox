// pack-check: the package the way a consumer gets it, after `npm run build`.
// It packs twice and compares the tarballs (reproducible), installs one into an
// empty project with no network (no dependencies), loads every export, and
// type-checks a consumer under nodenext.

import { execFileSync } from 'node:child_process';
import { createHash } from 'node:crypto';
import { mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { dirname, join } from 'node:path';
import { fileURLToPath } from 'node:url';

const root = dirname(fileURLToPath(import.meta.url));
const tmp = mkdtempSync(join(tmpdir(), 'presence-pack-'));
const run = (cmd, args, cwd) => execFileSync(cmd, args, { cwd, encoding: 'utf8', stdio: ['ignore', 'pipe', 'inherit'] });
// On Windows npm is npm.cmd, which Node runs only through cmd.exe. Every argument is quoted there,
// so a space or an & in a path is never read as syntax; nothing else goes through a shell.
const windows = process.platform === 'win32';
const npm = (args, cwd) => execFileSync(windows ? 'npm.cmd' : 'npm', windows ? args.map((a) => `"${a}"`) : args, { cwd, encoding: 'utf8', stdio: ['ignore', 'pipe', 'inherit'], shell: windows });
const sha256 = (data) => createHash('sha256').update(data).digest('hex');
function pack(name) {
  const dest = join(tmp, name);
  mkdirSync(dest);
  // npm versions return either an array or an object keyed by package name.
  const [r] = Object.values(JSON.parse(npm(['pack', '--json', '--ignore-scripts', '--pack-destination', dest], root)));
  return join(dest, r.filename);
}

const consumerJS = `
import assert from 'node:assert/strict';
import { createRequire } from 'node:module';
import { COLORS, colorOf, fnv1a, play, track } from '@sageox/presence';

const require = createRequire(import.meta.url);
assert.equal(fnv1a('dana'), '3b72ac50');
assert.equal(colorOf('dana'), 0);
assert.ok(colorOf('jordan') < COLORS);
assert.equal(play(track(), 0), null);
require.resolve('@sageox/presence/cursor.css');
`;

const consumerTS = `
import { COLORS, CURSOR_STYLE, colorOf, play, track, type CursorStage, type Played } from '@sageox/presence';

const stage: CursorStage = 'move';
const played: Played | null = play(track(), 0);
const n: number = COLORS + colorOf('dana') + (played ? 1 : 0) + stage.length + CURSOR_STYLE.length;
console.log(n);
`;

try {
  const a = pack('a'), b = pack('b');
  if (sha256(readFileSync(a)) !== sha256(readFileSync(b))) throw new Error('npm pack produced different tarballs from one build');
  const app = join(tmp, 'app');
  mkdirSync(app);
  writeFileSync(join(app, 'package.json'), JSON.stringify({ name: 'consumer', private: true, type: 'module' }));
  npm(['install', '--offline', '--ignore-scripts', '--no-audit', '--no-fund', a], app);
  writeFileSync(join(app, 'check.mjs'), consumerJS);
  run(process.execPath, ['check.mjs'], app);
  writeFileSync(join(app, 'check.ts'), consumerTS);
  writeFileSync(join(app, 'tsconfig.json'), JSON.stringify({
    compilerOptions: { module: 'nodenext', moduleResolution: 'nodenext', target: 'es2020', lib: ['es2020', 'dom'], strict: true, noEmit: true, skipLibCheck: false },
    files: ['check.ts'],
  }));
  run(process.execPath, [join(root, 'node_modules', 'typescript', 'bin', 'tsc'), '-p', join(app, 'tsconfig.json')], app);
  console.log('packed ' + a.split('/').pop() + ' (sha256 ' + sha256(readFileSync(a)) + '): reproducible, installs offline, loads and type-checks');
} finally {
  rmSync(tmp, { recursive: true, force: true });
}
