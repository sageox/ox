// Builds @sageox/presence from src/ into dist/: one ESM entry, its types, and
// cursor.css. Compiled JavaScript is what ships because a bundler resolving a
// dependency's './x.js' import will not find the './x.ts' behind it (Next.js
// Turbopack fails with "Can't resolve './cursor.js'").
//
//   node build.mjs

import { build } from 'esbuild';
import { execFileSync } from 'node:child_process';
import { copyFileSync, mkdirSync, rmSync } from 'node:fs';
import { dirname, join } from 'node:path';
import { fileURLToPath } from 'node:url';

const root = dirname(fileURLToPath(import.meta.url));
const dist = join(root, 'dist');

rmSync(dist, { recursive: true, force: true });
mkdirSync(dist);
// tsc's JavaScript entry through node: Windows cannot run the extensionless .bin/tsc shim
execFileSync(process.execPath, [join(root, 'node_modules', 'typescript', 'bin', 'tsc'), '-p', join(root, 'tsconfig.build.json')], { stdio: 'inherit' }); // dist/*.d.ts
await build({
  entryPoints: [join(root, 'src', 'index.ts')],
  outfile: join(dist, 'index.js'),
  bundle: true,
  format: 'esm',
  target: 'es2020',
  charset: 'utf8',
  legalComments: 'none',
  logLevel: 'error',
});
copyFileSync(join(root, 'src', 'cursor.css'), join(dist, 'cursor.css'));
console.log('built dist/');
