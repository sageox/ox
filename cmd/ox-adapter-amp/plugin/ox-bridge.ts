/**
 * ox-bridge — minimal SageOx ↔ Amp session-recording plugin.
 *
 * Amp does not persist conversation transcripts. This plugin tails Amp's
 * Plugin API events and appends one JSONL line per event to
 * `~/.cache/amp/ox-sessions/<thread-id>.jsonl`, in the schema the
 * `ox-adapter-amp` Go binary already understands (`session_meta`,
 * `user`, `assistant`, `tool_use`, `tool_result`).
 *
 * Installed by `ox-adapter-amp install-hooks` into Amp's system plugin dir
 * (`$XDG_CONFIG_HOME/amp/plugins/`, else `~/.config/amp/plugins/`) so one
 * plugin serves every project.
 *
 * Orbs (sageox/ox#1314). Amp has no thread-end event, and an orb pauses
 * once its thread goes idle, freezing the ox daemon that would otherwise
 * finish the session. Inside an orb (`AMP_ORB` set), the plugin ends a
 * thread's ox session shortly before the orb's earliest possible pause by
 * running `ox agent hook SessionEnd`, which uploads the session to the
 * Ledger before it returns. Elsewhere the daemon outlives the agent and
 * finishes sessions on its own, so no end is scheduled there.
 *
 * A coworker can reply in that thread after its session ended
 * (sageox/ox#1318). Nothing else starts recording again then: the model
 * primed once, at the thread's start. So the plugin runs `ox agent prime`
 * itself, with the thread's URL and its output discarded, once the reply's
 * prompt is in the sidecar. ox starts that recording at the prompt's line and
 * links it as continued from the session that ended.
 *
 * The same quiet prime runs on a thread's first prompt (sageox/ox#2247), so a
 * thread whose model never primes is still recorded. On a laptop it is also
 * the only prime sure to know the thread: under `amp -x` the shell does not
 * name it. The ox daemon then follows the sidecar while the thread runs.
 */

import type { PluginAPI } from '@ampcode/plugin';
import { spawn } from 'node:child_process';
import { appendFileSync, chmodSync, existsSync, mkdirSync, readFileSync, rmSync, statSync, writeFileSync } from 'node:fs';
import { homedir } from 'node:os';
import { dirname, join } from 'node:path';

const DIR = join(homedir(), '.cache', 'amp', 'ox-sessions');
mkdirSync(DIR, { recursive: true, mode: 0o700 });
// Native cache content precedes ox's consent/redaction boundary. Restrict
// older installations too, before reading or adding any content on this host.
chmodSync(DIR, 0o700);
const restrictFile = (path: string): void => {
  try {
    chmodSync(path, 0o600);
  } catch (err) {
    if ((err as NodeJS.ErrnoException).code !== 'ENOENT') throw err;
  }
};

// Amp pauses an orb at the later of "agent idle 5 min" and "no interaction
// for 20 min" (https://ampcode.com/docs/orbs/sizes-and-costs). The session
// ends 3 min before the earliest pause, so the upload finishes first.
const ORB_AGENT_IDLE_MS = 5 * 60_000;
const ORB_INTERACTION_IDLE_MS = 20 * 60_000;
const UPLOAD_MARGIN_MS = 3 * 60_000;
// Amp starts the 20-minute interaction clock when the coworker sends the
// message, but the plugin first sees the turn at agent.start, once the orb is
// up. A project orb that built its setup snapshot started its turn about
// 1m40s after the message, and the upload landed only 70 s before the pause
// (sageox/ox#1425). Assume this much of the window is gone by agent.start.
// The agent-idle clock needs no allowance: it starts at agent.end, which the
// plugin sees as it happens.
const ORB_START_ALLOWANCE_MS = 3 * 60_000;
// ox waits up to 3 min for the upload (sessionEndStopWait in
// cmd/ox/session_end_sync.go); wait a minute longer so ox returns first. A
// prime takes seconds; the same bound only stops the plugin waiting on one.
const STOP_TIMEOUT_MS = 4 * 60_000;
// A resume fails while the last stop is still uploading: SessionEnd returns
// after 3 min and leaves a slow stop running. It is tried again when the turn
// ends and on the next prompt, at most this many times per idle end, so a
// prime that cannot record (ox missing, repo not set up) is not rerun on
// every prompt.
const RESUME_ATTEMPTS = 3;
// prime's JSON is a few KB; this only bounds a misbehaving child
const PRIME_OUTPUT_MAX_BYTES = 1 << 20;
// The end of ox's output can arrive after it exits. A daemon that prime
// starts may hold the pipe open, so wait this long for it at most.
const STDOUT_DRAIN_MS = 1_000;

// Appends one line to the thread's sidecar and returns the byte offset it
// starts at. Every line says which workspace the thread ran in: a thread can
// move to another project, and ox keeps those turns out of this one's Ledger.
const append = (cwd: string, tid: string, obj: Record<string, unknown>): number => {
  const path = join(DIR, `${tid}.jsonl`);
  restrictFile(path);
  let offset = 0;
  try {
    offset = statSync(path).size;
  } catch {
    // no sidecar yet: the line starts it
  }
  appendFileSync(path, JSON.stringify({ ...obj, cwd, timestamp: new Date().toISOString() }) + '\n', { mode: 0o600 });
  return offset;
};

// The thread's pending start line, next to its sidecar, for a prime the
// model runs itself: it has no OX_AMP_PROMPT_OFFSET (sageox/ox#2247).
export const writeBoundary = (tid: string, offset: number | undefined): void => {
  const path = join(DIR, `${tid}.prompt-offset`);
  if (offset === undefined) rmSync(path, { force: true });
  else {
    restrictFile(path);
    writeFileSync(path, String(offset), { mode: 0o600 });
  }
};

const str = (v: unknown): string =>
  v == null ? '' : typeof v === 'string' ? v : JSON.stringify(v);

const omittedBlock = '[Amp content omitted: unsupported block type]';
const omittedImage = '[Amp image omitted: attachment capture unavailable]';
const messageID = (id: unknown): id is string | number =>
  (typeof id === 'string' && id.length > 0) || (typeof id === 'number' && Number.isSafeInteger(id));

// Tool identities are shared by live callbacks and completed messages. Message
// identities are typed: legacy numeric 3 and Neo string "3" are different IDs.
function sourceID(obj: Record<string, unknown>): string | undefined {
  const type = obj.type === 'reconciled' ? obj.entry_type : obj.type;
  if ((type === 'tool_use' || type === 'tool_result') && typeof obj.call_id === 'string' && obj.call_id) {
    return JSON.stringify([type, obj.call_id]);
  }
  if (messageID(obj.source_message_id)) {
    return JSON.stringify([type, obj.source_message_id, obj.source_block_index ?? 0]);
  }
}

// Only the explicit public block types are text. In particular, a future or
// thinking block with a `text` property must never become assistant content.
function resultText(output: unknown): string {
  if (!Array.isArray(output)) return str(output);
  return output.map((block) => {
    if (block?.type === 'text' && typeof block.text === 'string') return block.text;
    return block?.type === 'image' ? omittedImage : omittedBlock;
  }).join('\n');
}

function sidecarWriter(cwd: () => string) {
  const threads = new Map<string, Map<string, number>>();
  return (tid: string, obj: Record<string, unknown>, promptID?: string | number | null): number => {
    let seen = threads.get(tid);
    if (!seen) {
      seen = new Map();
      const path = join(DIR, `${tid}.jsonl`);
      let data: Buffer = Buffer.alloc(0);
      try {
        restrictFile(path);
        data = readFileSync(path);
      } catch (err) {
        if ((err as NodeJS.ErrnoException).code !== 'ENOENT') throw err;
      }
      // Preserve a torn tail verbatim, but fence it off from the next record.
      // A valid object missing only its newline is committed before deduping.
      if (data.length && data[data.length - 1] !== 10) {
        appendFileSync(path, '\n');
        data = Buffer.concat([data, Buffer.from('\n')]);
      }
      let offset = 0;
      for (let end = data.indexOf(10, offset); end >= 0; end = data.indexOf(10, offset)) {
        try {
          const row = JSON.parse(data.subarray(offset, end).toString('utf8'));
          const key = sourceID(row);
          if (key !== undefined) seen.set(key, offset);
        } catch {
          // An interrupted native record is not an acknowledged source block.
        }
        // Count source bytes, not decoded replacement characters in a torn
        // UTF-8 sequence, so later prompts retain their exact boundaries.
        offset = end + 1;
      }
      threads.set(tid, seen);
    }
    const key = sourceID(obj);
    const previous = key === undefined ? undefined : seen.get(key);
    if (previous !== undefined) return previous;
    if (promptID !== undefined) {
      // Missing origins fail closed in ox's recording-window check. The
      // window begins at the original prompt even after a plugin reload.
      // Older adapters ignore this type instead of treating a late row as
      // immediate content and losing its recording-window requirement.
      obj = { ...obj, type: 'reconciled', entry_type: obj.type, capture_from: seen.get(JSON.stringify(['user', promptID, 0])) ?? -1 };
    }
    try {
      const offset = append(cwd(), tid, obj);
      if (key !== undefined) seen.set(key, offset);
      return offset;
    } catch (err) {
      // An append can fail after writing a prefix. Re-read on retry, retaining
      // all successfully written blocks rather than trusting the memory cache.
      threads.delete(tid);
      throw err;
    }
  };
}

function reconcileTurn(messages: unknown[], write: (obj: Record<string, unknown>) => void): void {
  for (const value of messages) {
    const m = value as { role?: string; id?: unknown; content?: unknown } | null;
    if (!m || !['assistant', 'user', 'info'].includes(m.role ?? '')) continue;
    // Older Amp versions supplied assistant text as a string.
    const blocks = typeof m.content === 'string' ? [{ type: 'text', text: m.content }] : m.content;
    if (!Array.isArray(blocks)) continue;
    for (const [index, b] of blocks.entries()) {
      const source = messageID(m.id) ? { source_message_id: m.id, source_block_index: index } : {};
      if (b?.type === 'thinking') continue;
      if (b?.type === 'text' && typeof b.text === 'string') {
        // agent.start already wrote the prompt. User messages also contain
        // tool results, so do not discard that role wholesale.
        if (m.role !== 'user' && b.text.trim()) {
          write({ ...source, type: m.role === 'assistant' ? 'assistant' : 'system', content: b.text });
        }
      } else if (b?.type === 'tool_use' && m.role === 'assistant' && typeof b.id === 'string' && typeof b.name === 'string') {
        write({ ...source, type: 'tool_use', tool_name: b.name, tool_input: str(b.input), call_id: b.id });
      } else if (b?.type === 'tool_result' && m.role === 'user' && typeof b.toolUseID === 'string') {
        if (!['done', 'error', 'cancelled'].includes(b.status)) continue;
        write({ ...source, type: 'tool_result', content: resultText(b.output), is_error: b.status !== 'done', call_id: b.toolUseID });
      } else {
        write({ ...source, type: 'system', content: b?.type === 'image' ? omittedImage : omittedBlock });
      }
    }
  }
}

/**
 * How long after a turn ends to end the thread's session: the orb's
 * earliest possible pause, less the upload margin. A prompt counts as the
 * coworker's last known interaction; the plugin can't see the others
 * (Files, Terminal, portals), and they only push the pause later.
 */
export function sessionEndDelay(turnEndedAt: number, lastPromptAt?: number): number {
  const byAgentIdle = turnEndedAt + ORB_AGENT_IDLE_MS;
  const byInteraction =
    lastPromptAt === undefined
      ? byAgentIdle
      : lastPromptAt + ORB_INTERACTION_IDLE_MS - ORB_START_ALLOWANCE_MS;
  return Math.max(byAgentIdle, byInteraction) - UPLOAD_MARGIN_MS - turnEndedAt;
}

type Timer = ReturnType<typeof setTimeout>;

export interface Clock {
  now(): number;
  setTimer(fn: () => void, ms: number): Timer;
  clearTimer(timer: Timer): void;
}

const realClock: Clock = {
  now: () => Date.now(),
  setTimer: (fn, ms) => setTimeout(fn, ms),
  clearTimer: (timer) => clearTimeout(timer),
};

/**
 * Schedules one session end per thread: a turn ending (re)arms it, and the
 * thread's next prompt cancels it. The thread's first prompt starts
 * recording, and the first prompt after an end resumes it. A thread's ends
 * and resumes run one at a time, in order: a prime while the stop still owns
 * the recording would find it live and start nothing, and an end before the
 * resume it follows would end nothing. A resume that fails leaves the thread
 * ended, and is tried again when the turn ends and on the next prompt
 * (RESUME_ATTEMPTS).
 *
 * Without an end (a laptop, where the daemon finishes sessions) nothing is
 * scheduled, and a prime ox declined is final for the thread: recording is
 * manual or the coworker stopped it, and asking again on every prompt would
 * restart what they stopped.
 */
export function createSessionEnder(
  clock: Clock,
  end: ((threadID: string) => Promise<void>) | undefined,
  resume: (threadID: string, promptOffset?: number) => Promise<PrimeResult>,
  // publishes the pending start line so the model's own prime uses it too
  // (sageox/ox#2247); undefined clears it
  boundary: (threadID: string, promptOffset: number | undefined) => void = () => {},
  // whether the published start line is still pending; ox removes it once
  // any prime, the model's included, records the thread, or when recording
  // is off
  boundaryPending: (threadID: string) => boolean = () => true
) {
  function createThread(id: string) {
    let queue = Promise.resolve();
    let timer: Timer | undefined;
    let lastPrompt: number | undefined;
    let from: number | undefined;
    let published = false;
    let recording = false;
    let declined = false;
    let failures = 0;

    function enqueue(step: () => Promise<void>) {
      queue = queue.then(step).catch(() => {});
    }
    function publish(offset: number | undefined) {
      from = offset;
      published = false;
      try {
        boundary(id, offset);
        published = offset !== undefined;
      } catch {
        // The bridge's own prime still carries the offset.
      }
    }
    // A separate model prime can consume a pending line between attempts.
    function consumed() {
      if (!published || boundaryPending(id)) return false;
      published = false;
      from = undefined;
      failures = 0;
      return true;
    }
    async function prime() {
      if (failures >= RESUME_ATTEMPTS) return;
      const result = await resume(id, from).catch(() => false);
      if (result === false) {
        if (!consumed()) failures++;
        return;
      }
      recording = result === true;
      declined = result === 'declined' && end === undefined;
      failures = 0;
      publish(undefined);
    }
    function cancel() {
      if (timer !== undefined) clock.clearTimer(timer);
      timer = undefined;
    }
    return {
      prompt(offset?: number) {
        cancel();
        lastPrompt = clock.now();
        if (recording || declined) return;
        // Publish synchronously for the model. Keep each queued prompt's own
        // line too: the preceding prime may still decline its turn.
        if (from === undefined && offset !== undefined) publish(offset);
        enqueue(async () => {
          if (recording || declined) return;
          const ownLine = from === offset;
          if (consumed() && ownLine) return;
          if (from === undefined && offset !== undefined) publish(offset);
          await prime();
        });
      },
      turnEnded() {
        if (failures) {
          enqueue(async () => {
            if (failures && !consumed()) await prime();
          });
        }
        cancel();
        if (!end) return;
        const idle = clock.setTimer(() => {
          enqueue(async () => {
            if (timer === idle && failures && !consumed()) await prime();
            failures = 0;
            // A new prompt is already in the sidecar. Keep this recording
            // open for its reply rather than draining and replaying it.
            if (timer !== idle) return;
            timer = undefined;
            lastPrompt = undefined;
            recording = false;
            await end(id);
          });
        }, sessionEndDelay(clock.now(), lastPrompt));
        timer = idle;
      },
    };
  }
  const threads = new Map<string, ReturnType<typeof createThread>>();
  function thread(id: string) {
    let state = threads.get(id);
    if (!state) {
      state = createThread(id);
      threads.set(id, state);
    }
    return state;
  }
  return {
    promptStarted: (id: string, offset?: number) => thread(id).prompt(offset),
    turnEnded: (id: string) => thread(id).turnEnded(),
  };
}

/**
 * Runs `ox agent hook SessionEnd` for the thread, holding the orb awake while
 * it uploads. The thread URL is the session id ox keyed the recording by
 * (Amp exports it to the agent's shell as AMP_THREAD_URL).
 */
export async function endSession(amp: PluginAPI, threadID: string): Promise<void> {
  // Freeze the end before awaiting the lease. A follow-up appended during
  // the stop belongs to the next recording, even if this stop reads it.
  const env: Record<string, string> = {};
  const sidecar = join(DIR, `${threadID}.jsonl`);
  const marker = `${sidecar}.ending`;
  let marked = false;
  try {
    // The daemon doesn't inherit the hook's environment. Fence its live
    // reader synchronously, before the next agent.start can append a line.
    if (existsSync(sidecar)) {
      env.OX_AMP_END_OFFSET = `${threadID}:${statSync(sidecar).size}`;
      writeFileSync(marker, '');
      marked = true;
    }
  } catch (err) {
    // The hook can still drain to its snapshot without a live reader fence.
    amp.logger.log(`ox-bridge event=session_end_marker_error thread_id=${threadID} error=${JSON.stringify(String(err))}`);
  }
  const lease = await amp.system.executor.keepAlive().catch(() => undefined);
  try {
    const { code } = await runOx(['agent', 'hook', 'SessionEnd'], {
      cwd: workspaceDir(amp),
      env,
      input: JSON.stringify({ session_id: threadURL(amp, threadID), hook_event_name: 'SessionEnd' }),
    });
    if (code !== 0)
      amp.logger.log(
        `ox-bridge event=session_end_exit thread_id=${threadID} exit_code=${code ?? 'still_running'}`
      );
  } catch (err) {
    amp.logger.log(
      `ox-bridge event=session_end_error thread_id=${threadID} error=${JSON.stringify(String(err))}`
    );
  } finally {
    lease?.unsubscribe();
    if (marked) {
      try {
        rmSync(marker, { force: true });
      } catch (err) {
        // The adapter expires abandoned markers after five minutes.
        amp.logger.log(`ox-bridge event=session_end_cleanup_error thread_id=${threadID} error=${JSON.stringify(String(err))}`);
      }
    }
  }
}

/**
 * Starts recording the thread again after its session ended, the way the
 * model's own prime does: `ox agent prime` with the thread's URL in
 * AMP_THREAD_URL, which keys the AI coworker and the session it continues.
 * Its team context is for the model, which already has it, so only the
 * recording status is read. Resolves whether the thread is recording again.
 */
export async function resumeSession(amp: PluginAPI, threadID: string, promptOffset?: number): Promise<PrimeResult> {
  try {
    const env: Record<string, string> = { AMP_THREAD_URL: threadURL(amp, threadID) };
    // the prompt line the recording starts at (sageox/ox#2247); ox checks it
    if (promptOffset !== undefined) env.OX_AMP_PROMPT_OFFSET = String(promptOffset);
    const { code, stdout } = await runOx(['agent', 'prime', '--format', 'json'], {
      cwd: workspaceDir(amp),
      env,
      captureStdout: true,
    });
    const result = primeResult(stdout);
    if (result !== false) return result;
    amp.logger.log(
      `ox-bridge event=session_resume_not_recording thread_id=${threadID} exit_code=${code ?? 'still_running'}`
    );
    return false;
  } catch (err) {
    amp.logger.log(
      `ox-bridge event=session_resume_error thread_id=${threadID} error=${JSON.stringify(String(err))}`
    );
    return false;
  }
}

// false is retryable (e.g. the last stop is still uploading). A policy
// decline excludes the turn even when the boundary file was never written.
type PrimeResult = boolean | 'declined';

export function primeResult(stdout: string): PrimeResult {
  const start = stdout.search(/^\{/m);
  if (start < 0) return false;
  try {
    const output = JSON.parse(stdout.slice(start)) as { session?: { recording?: unknown; declined?: unknown } };
    if (output.session?.declined === true) return 'declined';
    return output.session?.recording === true;
  } catch {
    return false;
  }
}

// The URL ox keys a thread's recording by: Amp exports it to the agent's
// shell as AMP_THREAD_URL, and agentx rebuilds it in this shape in an orb.
const threadURL = (amp: PluginAPI, threadID: string): string =>
  new URL(`/threads/${threadID}`, amp.system.ampURL).toString();

// Whether the workspace is in a repository set up for SageOx. The plugin
// serves every project on a laptop, and most need no ox process at all.
function usesSageOx(dir: string): boolean {
  for (;;) {
    // a bare .sageox folder is not enough: the home folder can hold one
    if (['config.json', 'config.yaml'].some((f) => existsSync(join(dir, '.sageox', f)))) return true;
    const parent = dirname(dir);
    if (parent === dir) return false;
    dir = parent;
  }
}

const workspaceDir = (amp: PluginAPI): string =>
  amp.system.workspaceRoot ? amp.helpers.filePathFromURI(amp.system.workspaceRoot) : process.cwd();

// Resolves with ox's exit code, or null when ox outlives STOP_TIMEOUT_MS (ox
// keeps running in its own process either way), and what it printed when
// captureStdout is set. Without input, ox's stdin is empty, so a prime reads
// no hook payload.
function runOx(
  args: string[],
  opts: { cwd: string; input?: string; env?: Record<string, string>; captureStdout?: boolean }
): Promise<{ code: number | null; stdout: string }> {
  return new Promise((resolve, reject) => {
    const child = spawn('ox', args, {
      cwd: opts.cwd,
      env: { ...process.env, AGENT_ENV: 'amp', ...opts.env },
      stdio: [opts.input === undefined ? 'ignore' : 'pipe', opts.captureStdout ? 'pipe' : 'ignore', 'ignore'],
    });
    let stdout = '';
    child.stdout?.setEncoding('utf8');
    child.stdout?.on('data', (chunk: string) => {
      if (stdout.length < PRIME_OUTPUT_MAX_BYTES) stdout += chunk;
    });
    const timer = setTimeout(() => resolve({ code: null, stdout }), STOP_TIMEOUT_MS);
    child.on('error', (err) => {
      clearTimeout(timer);
      reject(err);
    });
    child.on('exit', (code) => {
      clearTimeout(timer);
      const out = child.stdout;
      if (!out || out.readableEnded) return resolve({ code, stdout });
      const done = (): void => {
        clearTimeout(drain);
        out.destroy();
        resolve({ code, stdout });
      };
      const drain = setTimeout(done, STDOUT_DRAIN_MS);
      out.once('end', done);
    });
    child.stdin?.on('error', () => {}); // ox missing: 'error' above reports it
    child.stdin?.end(opts.input);
  });
}

export function bridge(amp: PluginAPI, clock: Clock = realClock): void {
  const inOrb = Boolean(process.env.AMP_ORB);
  const write = sidecarWriter(() => workspaceDir(amp));
  let created: ReturnType<typeof createSessionEnder> | undefined;
  // asked on each prompt, because `ox init` can run while Amp is open
  const enderFor = () => {
    if (!created && (inOrb || usesSageOx(workspaceDir(amp)))) {
      created = createSessionEnder(
        clock,
        inOrb ? (threadID) => endSession(amp, threadID) : undefined,
        (threadID, promptOffset) => resumeSession(amp, threadID, promptOffset),
        writeBoundary,
        (threadID) => existsSync(join(DIR, `${threadID}.prompt-offset`))
      );
    }
    return created;
  };

  amp.on('session.start', (e) => {
    if (e.thread?.id) write(e.thread.id, { type: 'session_meta', session_id: e.thread.id });
  });
  amp.on('agent.start', (e) => {
    // The prompt goes in first: a resumed recording starts at its line. The
    // pending end is cancelled even if the write fails.
    let offset: number | undefined;
    try {
      offset = write(e.thread.id, { type: 'user', content: e.message, source_message_id: e.id });
    } finally {
      enderFor()?.promptStarted(e.thread.id, offset);
    }
    return {};
  });
  amp.on('tool.call', (e) => {
    write(e.thread.id, {
      type: 'tool_use',
      tool_name: e.tool,
      tool_input: str(e.input),
      call_id: e.toolUseID,
    });
    return { action: 'allow' as const };
  });
  amp.on('tool.result', (e) =>
    write(e.thread.id, {
      type: 'tool_result',
      content: resultText(e.output ?? e.error ?? ''),
      is_error: e.status !== 'done',
      call_id: e.toolUseID,
    })
  );
  amp.on('agent.end', (e) => {
    // This is the current turn, not a history read: appending older exports
    // here could resurrect paused/deleted work past the recording boundary.
    reconcileTurn(e.messages ?? [], (obj) => { write(e.thread.id, obj, messageID(e.id) ? e.id : null); });
    created?.turnEnded(e.thread.id);
  });
}

export default function (amp: PluginAPI) {
  bridge(amp);
}
