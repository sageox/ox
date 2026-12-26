import { expect, test } from 'bun:test';
import type { PluginAPI } from '@ampcode/plugin';
import { chmodSync, existsSync, mkdirSync, mkdtempSync, readFileSync, realpathSync, rmSync, writeFileSync } from 'node:fs';
import { homedir, tmpdir } from 'node:os';
import { join } from 'node:path';

const home = realpathSync(homedir());
if (!home.startsWith(realpathSync(tmpdir()))) {
  throw new Error('run bridge tests with a throwaway HOME');
}
const { bridge } = await import('./ox-bridge.ts');
const workspace = mkdtempSync(join(tmpdir(), 'amp-capture-workspace-'));
const sidecar = (id: string) => join(home, '.cache', 'amp', 'ox-sessions', `${id}.jsonl`);
const entries = (id: string): Record<string, unknown>[] =>
  readFileSync(sidecar(id), 'utf8').trim().split('\n').map((line) => {
    const row = JSON.parse(line);
    return { ...row, type: row.type === 'reconciled' ? row.entry_type : row.type };
  });

function stringsIn(value: unknown): string[] {
  if (typeof value === 'string') return [value];
  if (value && typeof value === 'object') return Object.values(value).flatMap(stringsIn);
  return [];
}

function recorder() {
  const handlers = new Map<string, (event: unknown) => unknown>();
  const amp = {
    on: (name: string, handler: (event: unknown) => unknown) => handlers.set(name, handler),
    system: { workspaceRoot: { toString: () => workspace } },
    helpers: { filePathFromURI: (uri: { toString(): string }) => uri.toString() },
    logger: { log() {} },
  } as unknown as PluginAPI;
  bridge(amp);
  return (name: string, thread: string, event: Record<string, unknown>) =>
    handlers.get(name)?.({ thread: { id: thread }, ...event });
}

// Windows does not enforce POSIX permission bits. A separate process exercises
// startup over an older cache without sharing the plugin's module cache.
test.skipIf(process.platform === 'win32')('native cache stays owner-only with a permissive umask and older files', () => {
  const isolatedHome = mkdtempSync(join(tmpdir(), 'amp-private-cache-'));
  const dir = join(isolatedHome, '.cache', 'amp', 'ox-sessions');
  try {
    mkdirSync(dir, { recursive: true });
    chmodSync(dir, 0o777);
    for (const name of ['T-old.jsonl', 'T-old.prompt-offset']) {
      writeFileSync(join(dir, name), name.endsWith('.jsonl') ? '{"type":"user","content":"kept"}' : '0');
      chmodSync(join(dir, name), 0o666);
    }
    const result = Bun.spawnSync([process.execPath, '-e', `
      import { bridge, writeBoundary } from ${JSON.stringify(join(import.meta.dir, 'ox-bridge.ts'))};
      import { statSync, readFileSync } from 'node:fs';
      process.umask(0);
      const handlers = new Map();
      bridge({ on: (name, handler) => handlers.set(name, handler),
        system: { workspaceRoot: { toString: () => ${JSON.stringify(workspace)} } },
        helpers: { filePathFromURI: uri => uri.toString() } });
      for (const id of ['T-old', 'T-new']) {
        handlers.get('session.start')({ thread: { id } });
        writeBoundary(id, 42);
      }
      const dir = ${JSON.stringify(dir)};
      const mode = path => statSync(path).mode & 0o777;
      console.log(JSON.stringify({ directory: mode(dir),
        files: ['T-old.jsonl', 'T-new.jsonl', 'T-old.prompt-offset', 'T-new.prompt-offset'].map(name => mode(dir + '/' + name)),
        original: JSON.parse(readFileSync(dir + '/T-old.jsonl', 'utf8').split('\\n')[0]).content }));
    `], { env: { ...process.env, HOME: isolatedHome, AMP_ORB: '' } });
    expect(result.exitCode).toBe(0);
    expect(JSON.parse(result.stdout.toString())).toEqual({
      directory: 0o700, files: [0o600, 0o600, 0o600, 0o600], original: 'kept',
    });
  } finally {
    rmSync(isolatedHome, { recursive: true, force: true });
  }
});

test('completed turns recover server tools in source order without private or unknown payloads', () => {
  const fire = recorder();
  const tid = 'T-capture-server';
  fire('agent.start', tid, { id: 'prompt-1', message: 'Check the job' });
  fire('agent.end', tid, { id: 'prompt-1', messages: [
    { role: 'user', id: 'prompt-1', content: [{ type: 'text', text: 'Check the job' }] },
    { role: 'assistant', id: 'reply-1', content: [
      { type: 'thinking', thinking: 'PRIVATE_THINKING', text: 'PRIVATE_ALIAS' },
      { type: 'text', text: 'Checking.' },
      { type: 'tool_use', id: 'remote-1', name: 'remote_job', input: { job: 7 } },
    ] },
    { role: 'user', id: 'result-1', content: [
      { type: 'tool_result', toolUseID: 'remote-1', status: 'done', output: 'Job ready' },
    ] },
    { role: 'assistant', id: 'reply-2', content: [
      { type: 'text', text: 'Done.' },
      { type: 'future_private', text: 'UNKNOWN_PAYLOAD' },
    ] },
  ] });
  const rows = entries(tid);
  expect(rows.map((e) => [e.type, e.content ?? e.tool_name])).toEqual([
    ['user', 'Check the job'], ['assistant', 'Checking.'], ['tool_use', 'remote_job'],
    ['tool_result', 'Job ready'], ['assistant', 'Done.'],
    ['system', '[Amp content omitted: unsupported block type]'],
  ]);
  expect(rows[1].source_message_id).toBe('reply-1');
  expect(rows[1].source_block_index).toBe(1);
  expect(rows[2].call_id).toBe('remote-1');
  expect(rows[3].call_id).toBe('remote-1');
  expect(rows[0].capture_from).toBeUndefined();
  expect(rows.slice(1).map((e) => e.capture_from)).toEqual([0, 0, 0, 0, 0]);
  const raw = readFileSync(sidecar(tid), 'utf8');
  expect(raw.trim().split('\n').slice(1).map((line) => JSON.parse(line).type)).toEqual(Array(5).fill('reconciled'));
  for (const value of stringsIn(rows)) {
    for (const hidden of ['PRIVATE_THINKING', 'PRIVATE_ALIAS', 'UNKNOWN_PAYLOAD']) expect(value).not.toContain(hidden);
  }
});

test('live callbacks and a replayed completed turn each write a tool once, even after reload', () => {
  let fire = recorder();
  const tid = 'T-capture-reload';
  const end = { id: 0, messages: [
    { role: 'assistant', id: 1, content: [
      { type: 'tool_use', id: 'call-1', name: 'shell_command', input: { command: 'pwd' } },
      { type: 'tool_use', id: 'call-2', name: 'shell_command', input: { command: 'pwd' } },
    ] },
    { role: 'user', id: 2, content: [
      { type: 'tool_result', toolUseID: 'call-1', status: 'done', output: '/work' },
      { type: 'tool_result', toolUseID: 'call-2', status: 'done', output: '/work' },
    ] },
    { role: 'assistant', id: 3, content: [{ type: 'text', text: 'Finished' }] },
  ] };
  fire('agent.start', tid, { id: 0, message: 'Show the directory' });
  fire('tool.call', tid, { toolUseID: 'call-1', tool: 'shell_command', input: { command: 'pwd' } });
  fire('tool.result', tid, { toolUseID: 'call-1', status: 'done', output: '/work' });
  fire('agent.end', tid, end);
  const before = readFileSync(sidecar(tid), 'utf8');
  fire = recorder();
  fire('agent.end', tid, end);
  expect(readFileSync(sidecar(tid), 'utf8')).toBe(before);
  const rows = entries(tid);
  expect(rows.filter((e) => e.type === 'tool_use').map((e) => e.call_id)).toEqual(['call-1', 'call-2']);
  expect(rows.filter((e) => e.type === 'tool_result').map((e) => e.call_id)).toEqual(['call-1', 'call-2']);
  // Identical visible text with a different native identity is new work.
  fire('agent.end', tid, { messages: [{ role: 'assistant', id: '3', content: [{ type: 'text', text: 'Finished' }] }] });
  expect(entries(tid).filter((e) => e.type === 'assistant')).toHaveLength(2);
  expect(entries(tid).at(-1)?.capture_from).toBe(-1);
  fire('agent.end', 'T-capture-independent', end);
  expect(entries('T-capture-independent').filter((e) => e.type === 'tool_use')).toHaveLength(2);
});

test('pending results remain recoverable and structured output declares omitted images without their URLs or bytes', () => {
  const fire = recorder();
  const tid = 'T-capture-media';
  const result = (status: string, output: unknown) => ({ messages: [
    { role: 'user', id: 'result', content: [{ type: 'tool_result', toolUseID: 'call', status, output }] },
  ] });
  fire('agent.end', tid, result('running', 'not final'));
  expect(existsSync(sidecar(tid))).toBe(false);
  fire('agent.end', tid, result('error', [
    { type: 'text', text: 'Public failure' },
    { type: 'image', mimeType: 'image/png', url: 'https://invalid.test/PRIVATE_URL', data: 'PRIVATE_BYTES' },
    { type: 'thinking', text: 'PRIVATE_RESULT' },
  ]));
  expect(entries(tid).map((e) => [e.type, e.content, e.is_error])).toEqual([
    ['tool_result', 'Public failure\n[Amp image omitted: attachment capture unavailable]\n[Amp content omitted: unsupported block type]', true],
  ]);
  for (const value of stringsIn(entries(tid))) {
    for (const hidden of ['PRIVATE_URL', 'PRIVATE_BYTES', 'PRIVATE_RESULT']) expect(value).not.toContain(hidden);
  }
});

test('a failed append can be retried without losing its earlier successful records', () => {
  const fire = recorder();
  const tid = 'T-capture-write-failure';
  fire('agent.start', tid, { id: 'prompt', message: 'Keep this prompt' });
  const before = readFileSync(sidecar(tid));
  rmSync(sidecar(tid));
  mkdirSync(sidecar(tid));
  const end = { messages: [{ role: 'assistant', id: 'reply', content: [{ type: 'text', text: 'Recovered reply' }] }] };
  try {
    expect(() => fire('agent.end', tid, end)).toThrow();
  } finally {
    rmSync(sidecar(tid), { recursive: true });
    writeFileSync(sidecar(tid), before);
  }
  fire('agent.end', tid, end);
  fire('agent.end', tid, end);
  expect(entries(tid).map((e) => e.content)).toEqual(['Keep this prompt', 'Recovered reply']);
});

test('reload preserves a torn native tail and recovers missing blocks without joining two JSON records', () => {
  const tid = 'T-capture-torn';
  // A complete JSON object without its newline must not be replayed either.
  const end = { messages: [{ role: 'assistant', id: 'reply', content: [
    { type: 'text', text: 'First block' }, { type: 'text', text: 'Second block' },
  ] }] };
  let fire = recorder();
  fire('agent.end', tid, { messages: [{ ...end.messages[0], content: [end.messages[0].content[0]] }] });
  const first = readFileSync(sidecar(tid), 'utf8').trimEnd();
  writeFileSync(sidecar(tid), first);
  fire = recorder();
  fire('agent.end', tid, end);
  expect(entries(tid).map((e) => e.content)).toEqual(['First block', 'Second block']);

  const other = 'T-capture-partial';
  const torn = '{"type":"assistant","content":"incomplete';
  writeFileSync(sidecar(other), torn);
  recorder()('agent.end', other, end);
  const raw = readFileSync(sidecar(other), 'utf8');
  expect(raw.startsWith(torn + '\n')).toBe(true);
  expect(raw.trim().split('\n').slice(1).map((line) => JSON.parse(line).content)).toEqual(['First block', 'Second block']);

  // A UTF-8 character cut mid-write must not shift later prompt byte offsets.
  const unicode = 'T-capture-partial-unicode';
  const prefix = Buffer.concat([Buffer.from(torn), Buffer.from([0xe2, 0x82])]);
  writeFileSync(sidecar(unicode), prefix);
  recorder()('agent.start', unicode, { id: 'prompt', message: 'New work' });
  recorder()('agent.end', unicode, { ...end, id: 'prompt' });
  const data = readFileSync(sidecar(unicode));
  expect(data.subarray(0, prefix.length)).toEqual(prefix);
  const recovered = data.subarray(prefix.length + 1).toString('utf8').trim().split('\n').map((line) => JSON.parse(line));
  expect(recovered.slice(1).map((row) => row.capture_from)).toEqual([prefix.length + 1, prefix.length + 1]);
});
