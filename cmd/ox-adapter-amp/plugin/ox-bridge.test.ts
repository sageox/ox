// Tests for ox-bridge.ts. Run through TestOxBridgePlugin_BunTests in
// cmd/ox-adapter-amp, or by hand with a throwaway home:
//
//	HOME=$(mktemp -d) bun test
//
// Customer promise (sageox/ox#1314): in an Amp orb, a thread's session is
// ended, and so uploaded, before the orb's earliest pause; a coworker who
// keeps working keeps one session. And (sageox/ox#1318)
// a coworker who replies after that end is recorded again. And (sageox/ox#2247)
// a thread is recorded from its first prompt even when the model never primes,
// on a laptop too, where the daemon ends the session.

import { describe, expect, test } from 'bun:test';
import type { PluginAPI } from '@ampcode/plugin';
import { chmodSync, existsSync, mkdirSync, mkdtempSync, readFileSync, realpathSync, rmSync, writeFileSync } from 'node:fs';
import { homedir, tmpdir } from 'node:os';
import { join } from 'node:path';

// The plugin writes sidecars under the home directory, which Bun fixes at
// startup: setting HOME here would not move them. Refuse to run against a
// real home.
const home = realpathSync(homedir());
if (!home.startsWith(realpathSync(tmpdir()))) {
  throw new Error(`refusing to write Amp sidecars into ${home}: run with HOME=$(mktemp -d) bun test`);
}
const { bridge, createSessionEnder, endSession, primeResult, resumeSession, sessionEndDelay } = await import(
  './ox-bridge.ts'
);
type Clock = Parameters<typeof createSessionEnder>[0];

const MIN = 60_000;

interface FakeTimer {
  fn: () => void;
  at: number;
  cleared: boolean;
  fired: boolean;
}

function fakeClock() {
  let now = 0;
  const timers: FakeTimer[] = [];
  const clock = {
    now: () => now,
    setTimer: (fn: () => void, ms: number) => {
      const timer: FakeTimer = { fn, at: now + ms, cleared: false, fired: false };
      timers.push(timer);
      return timer as unknown as ReturnType<typeof setTimeout>;
    },
    clearTimer: (timer: ReturnType<typeof setTimeout>) => {
      (timer as unknown as FakeTimer).cleared = true;
    },
  } satisfies Clock;
  return {
    clock,
    advanceTo(ms: number) {
      now = ms;
      for (const t of timers) {
        if (!t.cleared && !t.fired && t.at <= now) {
          t.fired = true;
          t.fn();
        }
      }
    },
    pending: () => timers.filter((t) => !t.cleared && !t.fired),
  };
}

function fakeAmp(workspace: string, keepAlive: 'grants' | 'rejects' = 'grants') {
  const handlers = new Map<string, (e: unknown) => unknown>();
  const leases = { taken: 0, released: 0 };
  const logs: string[] = [];
  const amp = {
    on: (event: string, fn: (e: unknown) => unknown) => {
      handlers.set(event, fn);
      return { unsubscribe() {} };
    },
    logger: { log: (...args: unknown[]) => logs.push(args.join(' ')) },
    helpers: { filePathFromURI: (uri: { toString(): string }) => uri.toString().replace('file://', '') },
    system: {
      workspaceRoot: { toString: () => `file://${workspace}` },
      ampURL: new URL('https://ampcode.com/'),
      executor: {
        kind: 'remote',
        keepAlive: async () => {
          if (keepAlive === 'rejects') throw new Error('not running inside an Amp-managed orb');
          leases.taken++;
          return { unsubscribe: () => leases.released++ };
        },
      },
    },
  } as unknown as PluginAPI;
  const fire = (event: string, payload: unknown) => handlers.get(event)?.(payload);
  return { amp, fire, leases, logs };
}

// A fake `ox` on PATH that records how it was called, one log per command
// (`ox agent hook ...` to hook.log, `ox agent prime` to prime.log), written
// whole once the call is done. It also records the thread's last sidecar
// line as the call saw it. A prime prints primeOutput's text, by default a
// prime that is recording.
function fakeOx(): {
  logOf: (command: 'hook' | 'prime') => string;
  primeOutput: (text: string) => void;
  restore: () => void;
} {
  const bin = mkdtempSync(join(tmpdir(), 'ox-bridge-bin-'));
  writeFileSync(
    join(bin, 'ox'),
    `#!/bin/sh
log="${bin}/$2.log"
{
  echo "end_offset=$OX_AMP_END_OFFSET"
  echo "args=$*"; echo "cwd=$(pwd -P)"; echo "agent_env=$AGENT_ENV"; echo "amp_thread_url=$AMP_THREAD_URL"; echo "prompt_offset=$OX_AMP_PROMPT_OFFSET"
  echo "sidecar_tail=$(tail -n 1 "$HOME/.cache/amp/ox-sessions/\${AMP_THREAD_URL##*/}.jsonl" 2>/dev/null)"
  printf 'stdin='; cat; echo
} > "$log.tmp"
mv "$log.tmp" "$log"
[ "$2" = prime ] && cat "${bin}/prime.out"
exit 0
`
  );
  chmodSync(join(bin, 'ox'), 0o755);
  const primeOutput = (text: string) => writeFileSync(join(bin, 'prime.out'), text);
  primeOutput('{\n  "agent_id": "OxAb12",\n  "session": {\n    "recording": true\n  }\n}\n');
  const priorPath = process.env.PATH;
  process.env.PATH = `${bin}:${priorPath}`;
  return {
    logOf: (command) => join(bin, `${command}.log`),
    primeOutput,
    restore: () => (process.env.PATH = priorPath),
  };
}

async function waitFor(check: () => boolean, what: string): Promise<void> {
  for (let i = 0; i < 200; i++) {
    if (check()) return;
    await new Promise((r) => setTimeout(r, 10));
  }
  throw new Error(`timed out waiting for ${what}`);
}

describe('sessionEndDelay', () => {
  test('a long turn ends 2 minutes after it finishes (orb pauses at agent idle + 5 min)', () => {
    expect(sessionEndDelay(30 * MIN, 0)).toBe(2 * MIN);
  });
  test('a quick turn ends inside the 20-minute interaction window, less the orb start allowance and the upload margin', () => {
    expect(sessionEndDelay(1 * MIN, 0)).toBe(13 * MIN);
  });
  test('a turn that starts 1m40s after its message (a snapshot build) still ends 3+ minutes before the pause', () => {
    const sentAt = 0; // Amp's interaction clock; the plugin never sees it
    const startedAt = 100_000; // agent.start once the orb is up
    const endedAt = 130_000;
    const sessionEndAt = endedAt + sessionEndDelay(endedAt, startedAt);
    const pauseAt = Math.max(endedAt + 5 * MIN, sentAt + 20 * MIN);
    expect(pauseAt - sessionEndAt).toBeGreaterThanOrEqual(3 * MIN);
  });
  test('with no prompt seen, only agent idle counts', () => {
    expect(sessionEndDelay(10 * MIN)).toBe(2 * MIN);
  });
});

// lets a test finish a session end when it chooses
function deferred() {
  let resolve!: () => void;
  const promise = new Promise<void>((r) => (resolve = r));
  return { promise, resolve };
}

const flush = () => new Promise((r) => setTimeout(r, 0));

describe('createSessionEnder', () => {
  const noResume = async () => true;

  test('a decline survives a failed boundary write even when recording is enabled mid-turn', async () => {
    const { clock, advanceTo } = fakeClock();
    const ox = fakeOx();
    try {
      const { amp } = fakeAmp(home);
      ox.primeOutput('{"session":{"recording":false,"declined":true}}');
      const offsets: Array<number | undefined> = [];
      const ender = createSessionEnder(clock, async () => {}, async (tid, offset) => {
        const result = await resumeSession(amp, tid, offset);
        offsets.push(offset);
        return result;
      }, () => { throw new Error('EACCES'); }, () => false);
      ender.promptStarted('T-disabled', 120);
      await waitFor(() => offsets.length === 1, 'disabled prime');
      ox.primeOutput('{"session":{"recording":true}}');
      ender.turnEnded('T-disabled');
      advanceTo(14 * MIN);
      await flush();
      ender.promptStarted('T-disabled', 900);
      await waitFor(() => offsets.length > 1, 'next prime');
      expect(offsets).toEqual([120, 900]);
    } finally {
      ox.restore();
    }
  });

  test('a follow-up queued before a decline gets its own policy check', async () => {
    const { clock } = fakeClock();
    const first = deferred();
    const offsets: Array<number | undefined> = [];
    let pending = false;
    const ender = createSessionEnder(clock, async () => {}, async (_, offset) => {
      offsets.push(offset);
      if (offset !== 120) return true;
      await first.promise;
      pending = false;
      return false;
    }, (_, offset) => { pending = offset !== undefined; }, () => pending);
    ender.promptStarted('T', 120);
    await flush();
    ender.turnEnded('T');
    ender.promptStarted('T', 900);
    first.resolve();
    await flush();
    expect(offsets).toEqual([120, 900]);
  });

  test('a follow-up during the final idle retry belongs to one drain only', async () => {
    const { clock, advanceTo } = fakeClock();
    const retry = deferred();
    const lines = [120];
    const uploaded: number[] = [];
    let start: number | undefined;
    let attempts = 0;
    const ender = createSessionEnder(clock, async () => {
      if (start !== undefined) uploaded.push(...lines.filter(line => line >= start!));
      start = undefined;
    }, async (_, offset) => {
      if (++attempts < 3) return false;
      if (attempts === 3) await retry.promise;
      start = offset;
      return true;
    });
    ender.promptStarted('T', 120);
    await flush();
    ender.turnEnded('T');
    await flush();
    advanceTo(14 * MIN);
    await flush();
    expect(attempts).toBe(3);
    lines.push(900);
    ender.promptStarted('T', 900);
    retry.resolve();
    await flush();
    lines.push(950); // the follow-up reply arrives after the retry
    ender.turnEnded('T');
    advanceTo(28 * MIN);
    await flush();
    expect(uploaded).toEqual([120, 900, 950]);
  });

  test('a coworker who keeps prompting keeps one session; idle ends it once', async () => {
    const { clock, advanceTo } = fakeClock();
    const ended: string[] = [];
    const ender = createSessionEnder(clock, async (tid) => void ended.push(tid), noResume);

    ender.promptStarted('T-1');
    advanceTo(1 * MIN);
    ender.turnEnded('T-1'); // ends at 14 min unless Devon replies
    advanceTo(10 * MIN);
    ender.promptStarted('T-1'); // Devon replies: cancelled
    advanceTo(11 * MIN);
    ender.turnEnded('T-1'); // now ends at max(13, 24) = 24 min
    advanceTo(23 * MIN);
    await flush();
    expect(ended).toEqual([]);
    advanceTo(24 * MIN);
    await flush();
    expect(ended).toEqual(['T-1']);
  });

  test('threads end independently', async () => {
    const { clock, advanceTo } = fakeClock();
    const ended: string[] = [];
    const ender = createSessionEnder(clock, async (tid) => void ended.push(tid), noResume);

    ender.turnEnded('T-a'); // 2 min
    advanceTo(1 * MIN);
    ender.turnEnded('T-b'); // 3 min
    advanceTo(2 * MIN);
    await flush();
    expect(ended).toEqual(['T-a']);
    advanceTo(3 * MIN);
    await flush();
    expect(ended).toEqual(['T-a', 'T-b']);
  });

  test('a reply after the idle end resumes recording once, after the end has finished', async () => {
    const { clock, advanceTo } = fakeClock();
    const stop = deferred();
    const resumed: string[] = [];
    const ender = createSessionEnder(clock, () => stop.promise, async (tid) => (resumed.push(tid), true));

    ender.turnEnded('T-1');
    advanceTo(2 * MIN); // idle: the session end starts uploading
    await flush(); // let the queued stop begin before the reply
    ender.promptStarted('T-1'); // Devon replies while it uploads
    await flush();
    expect(resumed).toEqual([]); // the stop still owns the recording

    stop.resolve();
    await flush();
    expect(resumed).toEqual(['T-1']);

    ender.turnEnded('T-1');
    ender.promptStarted('T-1'); // a reply before the next idle end keeps the session
    await flush();
    expect(resumed).toEqual(['T-1']);
  });

  test("a thread's first prompt starts recording once; later prompts before an idle end start nothing (#2247)", async () => {
    const { clock, advanceTo } = fakeClock();
    const resumed: string[] = [];
    const ender = createSessionEnder(clock, async () => {}, async (tid) => (resumed.push(tid), true));

    ender.promptStarted('T-1'); // the model may never prime
    await flush();
    expect(resumed).toEqual(['T-1']);
    advanceTo(1 * MIN);
    ender.turnEnded('T-1');
    advanceTo(10 * MIN);
    ender.promptStarted('T-1');
    ender.promptStarted('T-2'); // another thread's first prompt
    await flush();
    expect(resumed).toEqual(['T-1', 'T-2']);
  });

  test("each resume starts at the first prompt since the thread ended, even when later prompts follow (#2247)", async () => {
    const { clock, advanceTo } = fakeClock();
    const results = [false, true, true];
    const calls: Array<[string, number | undefined]> = [];
    const ender = createSessionEnder(
      clock,
      async () => {},
      async (tid, offset) => (calls.push([tid, offset]), results.shift()!)
    );

    ender.promptStarted('T-1', 0); // the first prime fails
    await flush();
    ender.promptStarted('T-1', 500); // a second prompt: the retry still starts at the first
    await flush();
    expect(calls).toEqual([
      ['T-1', 0],
      ['T-1', 0],
    ]);

    ender.turnEnded('T-1');
    advanceTo(30 * MIN); // idle end
    await flush();
    ender.promptStarted('T-1', 900); // a reply after the end starts at its own line
    await flush();
    expect(calls[2]).toEqual(['T-1', 900]);
  });

  test('a first-prompt prime that fails after its turn ended is retried before the idle end', async () => {
    const { clock, advanceTo } = fakeClock();
    const firstResume = deferred();
    const calls: string[] = [];
    let resumes = 0;
    const ender = createSessionEnder(
      clock,
      async (tid) => void calls.push(`end ${tid}`),
      async (tid) => {
        calls.push(`resume ${tid}`);
        if (resumes++ === 0) {
          await firstResume.promise;
          return false;
        }
        return true;
      }
    );

    ender.promptStarted('T-1'); // first-prompt prime starts, still running
    await flush();
    ender.turnEnded('T-1'); // a one-turn thread: no next prompt will come
    firstResume.resolve(); // the prime fails after the turn ended
    await flush();
    expect(calls).toEqual(['resume T-1']);

    advanceTo(14 * MIN); // idle end
    await flush();
    await flush();
    expect(calls).toEqual(['resume T-1', 'resume T-1', 'end T-1']);
  });

  test("the pending start line is published for the model's prime until a resume or the idle end takes it (#2247)", async () => {
    const { clock, advanceTo } = fakeClock();
    const results = [false, true];
    const published: Array<[string, number | undefined]> = [];
    const ender = createSessionEnder(
      clock,
      async () => {},
      async () => results.shift() ?? true,
      (tid, offset) => published.push([tid, offset])
    );

    ender.promptStarted('T-1', 0); // the bridge's prime fails
    await flush();
    expect(published).toEqual([['T-1', 0]]); // left for the model's prime
    ender.promptStarted('T-1', 500); // a later prompt keeps the first line
    await flush();
    expect(published).toEqual([
      ['T-1', 0],
      ['T-1', undefined], // recording: nothing pending
    ]);

    ender.turnEnded('T-1');
    advanceTo(30 * MIN);
    await flush();
    ender.promptStarted('T-1', 900); // a reply after the end publishes its own line
    expect(published.at(-1)).toEqual(['T-1', 900]);
  });

  test('a follow-up during the idle end keeps the unrecorded first turn, recorded once', async () => {
    const { clock, advanceTo } = fakeClock();
    const secondResume = deferred();
    const calls: Array<[string, number | undefined]> = [];
    let resumes = 0;
    const ender = createSessionEnder(
      clock,
      async (tid) => void calls.push([`end ${tid}`, undefined]),
      async (tid, offset) => {
        calls.push([`resume ${tid}`, offset]);
        resumes++;
        if (resumes === 1) return false;
        if (resumes === 2) {
          await secondResume.promise;
          return false;
        }
        return true;
      }
    );

    ender.promptStarted('T-1', 0);
    await flush();
    ender.turnEnded('T-1');
    advanceTo(14 * MIN); // idle end fires while the retry runs
    ender.promptStarted('T-1', 700); // a follow-up reaches the sidecar
    secondResume.resolve();
    for (let i = 0; i < 5; i++) await flush();
    // no recording holds the first turn, so the follow-up's resume starts at
    // the first prompt and records both turns, once, at the next idle end
    ender.turnEnded('T-1');
    advanceTo(28 * MIN);
    await flush();
    expect(calls).toEqual([
      ['resume T-1', 0],
      ['resume T-1', 0],
      ['resume T-1', 0],
      ['end T-1', undefined],
    ]);
  });

  test("a turn the model's own prime recorded is not repeated after the bridge gives up (#2247)", async () => {
    const { clock, advanceTo } = fakeClock();
    const calls: Array<[string, number | undefined]> = [];
    let pendingLine = true;
    const ender = createSessionEnder(
      clock,
      async (tid) => void calls.push([`end ${tid}`, undefined]),
      async (tid, offset) => (calls.push([`resume ${tid}`, offset]), false), // every bridge prime fails
      (_, offset) => { pendingLine = offset !== undefined; },
      () => pendingLine
    );

    ender.promptStarted('T-1', 0);
    await flush();
    ender.turnEnded('T-1');
    await flush();
    pendingLine = false; // the model's prime recorded the turn; ox removed the line
    advanceTo(14 * MIN); // idle end uploads that recording
    await flush();
    await flush();
    calls.length = 0;
    ender.promptStarted('T-1', 900);
    await flush();
    expect(calls).toEqual([['resume T-1', 900]]); // not 0: those turns are uploaded
  });

  test('a turn ox declined to record is not recorded once recording is turned on (#2247)', async () => {
    const { clock } = fakeClock();
    const calls: Array<[string, number | undefined]> = [];
    let pendingLine = true;
    let recordingOn = false;
    const ender = createSessionEnder(
      clock,
      async (tid) => void calls.push([`end ${tid}`, undefined]),
      async (tid, offset) => {
        calls.push([`resume ${tid}`, offset]);
        if (!recordingOn) pendingLine = false; // ox declines and removes the line
        return recordingOn;
      },
      (_tid, offset) => {
        pendingLine = offset !== undefined;
      },
      () => pendingLine
    );

    ender.promptStarted('T-1', 0);
    await flush();
    ender.turnEnded('T-1');
    await flush();
    recordingOn = true; // the coworker turns recording on
    calls.length = 0;
    ender.promptStarted('T-1', 900);
    await flush();
    expect(calls).toEqual([['resume T-1', 900]]); // not 0: that turn stays unrecorded
  });

  test('a start line that could not be written is still retried at the idle end (#2247)', async () => {
    const { clock, advanceTo } = fakeClock();
    const calls: Array<[string, number | undefined]> = [];
    let resumes = 0;
    const ender = createSessionEnder(
      clock,
      async (tid) => void calls.push([`end ${tid}`, undefined]),
      async (tid, offset) => (calls.push([`resume ${tid}`, offset]), ++resumes === 3), // the idle retry records
      () => {
        throw new Error('EACCES'); // the boundary file cannot be created
      },
      () => false // so it is not on disk
    );

    ender.promptStarted('T-1', 0);
    await flush();
    ender.turnEnded('T-1');
    await flush();
    advanceTo(14 * MIN);
    for (let i = 0; i < 4; i++) await flush();
    expect(calls).toEqual([
      ['resume T-1', 0],
      ['resume T-1', 0],
      ['resume T-1', 0],
      ['end T-1', undefined],
    ]);
  });

  test('a turn ox declined is not retried at its end once recording is turned on (#2247)', async () => {
    const { clock, advanceTo } = fakeClock();
    const calls: Array<[string, number | undefined]> = [];
    let pendingLine = true;
    let recordingOn = false;
    const ender = createSessionEnder(
      clock,
      async (tid) => void calls.push([`end ${tid}`, undefined]),
      async (tid, offset) => {
        calls.push([`resume ${tid}`, offset]);
        if (!recordingOn) pendingLine = false; // ox declines and removes the line
        return recordingOn;
      },
      (_tid, offset) => {
        pendingLine = offset !== undefined;
      },
      () => pendingLine
    );

    ender.promptStarted('T-1', 0);
    await flush();
    recordingOn = true; // turned on before the turn ends
    ender.turnEnded('T-1');
    await flush();
    advanceTo(14 * MIN);
    for (let i = 0; i < 4; i++) await flush();
    ender.promptStarted('T-1', 900);
    await flush();
    expect(calls).toEqual([
      ['resume T-1', 0],
      ['end T-1', undefined],
      ['resume T-1', 900],
    ]);
  });

  test('every turn while recording is off is checked, however many there are (#2247)', async () => {
    const { clock, advanceTo } = fakeClock();
    const calls: Array<[string, number | undefined]> = [];
    let pendingLine = true;
    let recordingOn = false;
    const ender = createSessionEnder(
      clock,
      async (tid) => void calls.push([`end ${tid}`, undefined]),
      async (tid, offset) => {
        calls.push([`resume ${tid}`, offset]);
        if (!recordingOn) pendingLine = false; // ox declines and removes the line
        return recordingOn;
      },
      (_tid, offset) => {
        pendingLine = offset !== undefined;
      },
      () => pendingLine
    );

    for (const offset of [0, 100, 200, 300]) {
      ender.promptStarted('T-1', offset);
      await flush();
      ender.turnEnded('T-1');
      await flush();
    }
    // a decline uses no retry, so the fourth turn is checked too
    expect(calls).toEqual([0, 100, 200, 300].map((o) => ['resume T-1', o]));
    advanceTo(14 * MIN);
    for (let i = 0; i < 4; i++) await flush();
    recordingOn = true;
    calls.length = 0;
    ender.promptStarted('T-1', 900);
    await flush();
    expect(calls).toEqual([['resume T-1', 900]]); // no turn from while it was off
  });

  test('a follow-up during a successful turn-end retry stays in the same recording', async () => {
    const { clock, advanceTo } = fakeClock();
    const secondResume = deferred();
    const calls: Array<[string, number | undefined]> = [];
    let resumes = 0;
    const ender = createSessionEnder(
      clock,
      async (tid) => void calls.push([`end ${tid}`, undefined]),
      async (tid, offset) => {
        calls.push([`resume ${tid}`, offset]);
        resumes++;
        if (resumes === 1) return false;
        if (resumes === 2) {
          await secondResume.promise;
          return true; // the slow retry records the first turn
        }
        return true;
      }
    );

    ender.promptStarted('T-1', 0);
    await flush();
    ender.turnEnded('T-1');
    advanceTo(14 * MIN);
    ender.promptStarted('T-1', 700);
    secondResume.resolve();
    for (let i = 0; i < 5; i++) await flush();
    ender.turnEnded('T-1');
    advanceTo(28 * MIN);
    await flush();
    expect(calls).toEqual([
      ['resume T-1', 0],
      ['resume T-1', 0],
      ['end T-1', undefined],
    ]);
  });

  test('a turn-end prime still running at the idle end is retried after it fails, before the end', async () => {
    const { clock, advanceTo } = fakeClock();
    const secondResume = deferred();
    const calls: string[] = [];
    let resumes = 0;
    const ender = createSessionEnder(
      clock,
      async (tid) => void calls.push(`end ${tid}`),
      async (tid) => {
        calls.push(`resume ${tid}`);
        resumes++;
        if (resumes === 1) return false; // the first-prompt prime fails
        if (resumes === 2) {
          await secondResume.promise; // the turn-end retry outlasts the idle timer
          return false;
        }
        return true;
      }
    );

    ender.promptStarted('T-1');
    await flush();
    ender.turnEnded('T-1');
    advanceTo(14 * MIN); // idle end fires while the retry runs
    await flush();
    secondResume.resolve();
    await flush();
    await flush();
    await flush();
    expect(calls).toEqual(['resume T-1', 'resume T-1', 'resume T-1', 'end T-1']);
  });

  test('a first-prompt prime that cannot record yet is tried again when the turn ends', async () => {
    const { clock } = fakeClock();
    const results = [false, true];
    const resumed: string[] = [];
    const ender = createSessionEnder(clock, async () => {}, async (tid) => (resumed.push(tid), results.shift()!));

    ender.promptStarted('T-1');
    await flush();
    ender.turnEnded('T-1');
    await flush();
    ender.promptStarted('T-1'); // recording: nothing to start
    await flush();
    expect(resumed).toEqual(['T-1', 'T-1']);
  });

  test('a failed end still resumes: the next prime records into whatever it left', async () => {
    const { clock, advanceTo } = fakeClock();
    const resumed: string[] = [];
    const ender = createSessionEnder(
      clock,
      () => Promise.reject(new Error('ox crashed')),
      async (tid) => (resumed.push(tid), true)
    );

    ender.turnEnded('T-1');
    advanceTo(2 * MIN);
    ender.promptStarted('T-1');
    await flush();
    expect(resumed).toEqual(['T-1']);
  });

  test("an end that fires while the last end still uploads waits for the reply's resume", async () => {
    const { clock, advanceTo } = fakeClock();
    const firstStop = deferred();
    const calls: string[] = [];
    let ends = 0;
    const ender = createSessionEnder(
      clock,
      (tid) => {
        calls.push(`end ${tid}`);
        return ends++ === 0 ? firstStop.promise : Promise.resolve();
      },
      async (tid) => (calls.push(`resume ${tid}`), true)
    );

    ender.turnEnded('T-1');
    advanceTo(2 * MIN); // end #1 starts uploading
    await flush();
    ender.promptStarted('T-1'); // Devon replies
    ender.turnEnded('T-1');
    advanceTo(16 * MIN); // end #2 is due before end #1 has returned
    await flush();
    expect(calls).toEqual(['end T-1']);

    firstStop.resolve();
    await flush();
    expect(calls).toEqual(['end T-1', 'resume T-1', 'end T-1']);
  });

  test('a resume that fails while the last stop still uploads is tried again when the turn ends', async () => {
    const { clock, advanceTo } = fakeClock();
    const results = [false, true];
    const resumed: string[] = [];
    const ender = createSessionEnder(clock, async () => {}, async (tid) => (resumed.push(tid), results.shift()!));

    ender.turnEnded('T-1');
    advanceTo(2 * MIN);
    ender.promptStarted('T-1'); // the stop still owns the recording: nothing starts
    await flush();
    ender.turnEnded('T-1'); // tried again, from the same prompt's line
    await flush();
    expect(resumed).toEqual(['T-1', 'T-1']);
    ender.promptStarted('T-1'); // recording: nothing to resume
    await flush();
    expect(resumed).toEqual(['T-1', 'T-1']);
  });

  test('a prime that cannot record is tried at most 3 times per idle end', async () => {
    const { clock, advanceTo } = fakeClock();
    const resumed: string[] = [];
    const ender = createSessionEnder(clock, async () => {}, async (tid) => (resumed.push(tid), false));

    ender.turnEnded('T-1');
    advanceTo(2 * MIN);
    for (let i = 0; i < 4; i++) {
      ender.promptStarted('T-1');
      await flush();
      ender.turnEnded('T-1');
      await flush();
    }
    expect(resumed).toHaveLength(3); // not 8: one per prompt and turn end

    advanceTo(60 * MIN); // the next idle end allows 3 more
    await flush();
    ender.promptStarted('T-1');
    await flush();
    expect(resumed).toHaveLength(4);
  });

  test('a prime that fails is tried again on the next prompt, and only until it works', async () => {
    const { clock, advanceTo } = fakeClock();
    const results = [false, true];
    const resumed: string[] = [];
    const ender = createSessionEnder(clock, async () => {}, async (tid) => (resumed.push(tid), results.shift()!));

    ender.turnEnded('T-1');
    advanceTo(2 * MIN);
    ender.promptStarted('T-1'); // the prime fails
    await flush();
    ender.promptStarted('T-1'); // tried again
    await flush();
    ender.promptStarted('T-1'); // recording: nothing to resume
    await flush();
    expect(resumed).toEqual(['T-1', 'T-1']);
  });
});

describe('bridge', () => {
  const workspace = mkdtempSync(join(tmpdir(), 'ox-bridge-ws-'));

  const laptopWorkspace = mkdtempSync(join(tmpdir(), 'ox-bridge-laptop-'));
  mkdirSync(join(laptopWorkspace, '.sageox'));
  writeFileSync(join(laptopWorkspace, '.sageox', 'config.json'), '{}');
  mkdirSync(join(laptopWorkspace, 'services', 'api'), { recursive: true });
  const countingOx = (ox: ReturnType<typeof fakeOx>, dir: string) => {
    // one line per prime, so a second one shows
    const path = join(ox.logOf('prime'), '..', 'ox');
    writeFileSync(path, readFileSync(path, 'utf8').replace('#!/bin/sh\n', `#!/bin/sh\necho x >> "${dir}/calls"\n`));
    return () => (existsSync(join(dir, 'calls')) ? readFileSync(join(dir, 'calls'), 'utf8').trim().split('\n').length : 0);
  };

  test('on a laptop the first prompt runs `ox agent prime` once, and no session end is scheduled', async () => {
    delete process.env.AMP_ORB;
    const ox = fakeOx();
    const calls = countingOx(ox, mkdtempSync(join(tmpdir(), 'ox-bridge-calls-')));
    try {
      const { clock, pending } = fakeClock();
      const { amp, fire } = fakeAmp(join(laptopWorkspace, 'services', 'api'));
      bridge(amp, clock);

      fire('agent.start', { thread: { id: 'T-laptop' }, message: 'fix the flaky test' });
      await waitFor(() => existsSync(ox.logOf('prime')), 'the first prompt to prime');
      const call = readFileSync(ox.logOf('prime'), 'utf8');
      expect(call).toContain('args=agent prime --format json');
      expect(call).toContain('amp_thread_url=https://ampcode.com/threads/T-laptop');
      expect(call).toContain('prompt_offset=0\n');
      expect(call).toContain('fix the flaky test');
      const line = join(home, '.cache', 'amp', 'ox-sessions', 'T-laptop.prompt-offset');
      await waitFor(() => !existsSync(line), 'the prime to be read');

      fire('agent.end', { thread: { id: 'T-laptop' }, messages: [{ role: 'assistant', content: 'Fixed.' }] });
      fire('agent.start', { thread: { id: 'T-laptop' }, message: 'and the other one' });
      await new Promise((r) => setTimeout(r, 100));
      expect(calls()).toBe(1);
      expect(pending()).toHaveLength(0); // the daemon outlives the agent and finishes the session
      expect(existsSync(ox.logOf('hook'))).toBe(false);
      const sidecar = readFileSync(join(home, '.cache', 'amp', 'ox-sessions', 'T-laptop.jsonl'), 'utf8');
      expect(sidecar).toContain('Fixed.');
      // ox keeps a turn taken in another project out of this one's Ledger by it
      for (const line of sidecar.trim().split('\n')) {
        expect(JSON.parse(line).cwd).toBe(join(laptopWorkspace, 'services', 'api'));
      }
    } finally {
      ox.restore();
    }
  });

  test('on a laptop a prime that fails is tried again when the turn ends', async () => {
    delete process.env.AMP_ORB;
    const ox = fakeOx();
    const calls = countingOx(ox, mkdtempSync(join(tmpdir(), 'ox-bridge-calls-')));
    ox.primeOutput('{"session":{"recording":false}}');
    try {
      const { clock, pending } = fakeClock();
      const { amp, fire, logs } = fakeAmp(laptopWorkspace);
      bridge(amp, clock);

      fire('agent.start', { thread: { id: 'T-retry' }, message: 'fix the flaky test' });
      await waitFor(() => logs.length === 1, 'the failed prime');
      ox.primeOutput('{"session":{"recording":true}}');
      fire('agent.end', { thread: { id: 'T-retry' }, messages: [] });
      await waitFor(() => calls() === 2, 'the retry');
      expect(pending()).toHaveLength(0);
    } finally {
      ox.restore();
    }
  });

  // Recording is manual, or the coworker stopped it: that answer holds for the
  // thread, and a laptop must not run ox on every prompt to hear it again.
  test('on a laptop a prime ox declined is not repeated on later prompts', async () => {
    delete process.env.AMP_ORB;
    const ox = fakeOx();
    const calls = countingOx(ox, mkdtempSync(join(tmpdir(), 'ox-bridge-calls-')));
    ox.primeOutput('{"session":{"recording":false,"declined":true}}');
    try {
      const { amp, fire } = fakeAmp(laptopWorkspace);
      bridge(amp, fakeClock().clock);
      const line = join(home, '.cache', 'amp', 'ox-sessions', 'T-manual.prompt-offset');

      fire('agent.start', { thread: { id: 'T-manual' }, message: 'fix the flaky test' });
      await waitFor(() => calls() === 1 && !existsSync(line), 'the declined prime');
      fire('agent.end', { thread: { id: 'T-manual' }, messages: [] });
      fire('agent.start', { thread: { id: 'T-manual' }, message: 'and the other one' });
      await new Promise((r) => setTimeout(r, 100));
      expect(calls()).toBe(1);
      expect(existsSync(line)).toBe(false);
    } finally {
      ox.restore();
    }
  });

  // The plugin serves every project on the machine.
  test('on a laptop a project without SageOx never runs ox', async () => {
    delete process.env.AMP_ORB;
    const ox = fakeOx();
    mkdirSync(join(workspace, '.sageox'), { recursive: true }); // a cache folder, not a setup
    try {
      const { amp, fire } = fakeAmp(workspace);
      bridge(amp, fakeClock().clock);
      fire('agent.start', { thread: { id: 'T-other' }, message: 'fix the flaky test' });
      fire('agent.end', { thread: { id: 'T-other' }, messages: [] });
      await new Promise((r) => setTimeout(r, 100));
      expect(existsSync(ox.logOf('prime'))).toBe(false);
      expect(existsSync(join(home, '.cache', 'amp', 'ox-sessions', 'T-other.prompt-offset'))).toBe(false);

      // `ox init` while Amp is open: the next prompt is recorded
      writeFileSync(join(workspace, '.sageox', 'config.json'), '{}');
      fire('agent.start', { thread: { id: 'T-after-init' }, message: 'and now with ox' });
      await waitFor(() => existsSync(ox.logOf('prime')), 'the first prompt after ox init to prime');
      rmSync(join(workspace, '.sageox', 'config.json'));
    } finally {
      ox.restore();
    }
  });

  test('in an orb an idle thread runs `ox agent hook SessionEnd` with the orb held awake', async () => {
    process.env.AMP_ORB = '1';
    const ox = fakeOx();
    try {
      const { clock, advanceTo } = fakeClock();
      const { amp, fire, leases } = fakeAmp(workspace);
      bridge(amp, clock);

      fire('agent.start', { thread: { id: 'T-orb' }, message: 'rename the retry helper' });
      advanceTo(30 * MIN);
      fire('agent.end', { thread: { id: 'T-orb' }, messages: [] });
      advanceTo(31 * MIN);
      expect(existsSync(ox.logOf('hook'))).toBe(false);
      advanceTo(32 * MIN);

      await waitFor(() => leases.released === 1, 'the keepAlive lease to be released');
      const call = readFileSync(ox.logOf('hook'), 'utf8');
      expect(call).toContain('args=agent hook SessionEnd');
      const size = readFileSync(join(home, '.cache', 'amp', 'ox-sessions', 'T-orb.jsonl')).length;
      expect(call).toContain(`end_offset=T-orb:${size}\n`);
      expect(call).toContain(`cwd=${realpathSync(workspace)}`);
      expect(call).toContain('agent_env=amp');
      const stdin = JSON.parse(call.split('stdin=')[1]);
      expect(stdin).toEqual({ session_id: 'https://ampcode.com/threads/T-orb', hook_event_name: 'SessionEnd' });
      expect(leases.taken).toBe(1);
    } finally {
      ox.restore();
      delete process.env.AMP_ORB;
    }
  });

  test("in an orb a thread's first prompt runs `ox agent prime` for the thread, once its prompt is on disk (#2247)", async () => {
    process.env.AMP_ORB = '1';
    const ox = fakeOx();
    try {
      const { clock } = fakeClock();
      const { amp, fire } = fakeAmp(workspace);
      bridge(amp, clock);

      fire('agent.start', { thread: { id: 'T-first' }, message: 'audit the open PRs' });

      await waitFor(() => existsSync(ox.logOf('prime')), 'the first-prompt prime');
      const call = readFileSync(ox.logOf('prime'), 'utf8');
      expect(call).toContain('args=agent prime --format json\n');
      expect(call).toContain('amp_thread_url=https://ampcode.com/threads/T-first\n');
      const tail = JSON.parse(call.split('sidecar_tail=')[1].split('\n')[0]);
      expect(tail).toMatchObject({ type: 'user', content: 'audit the open PRs' });
      // the plugin names the prompt's line; it is the sidecar's first line here
      expect(call).toContain('prompt_offset=0\n');
      // the same line is left beside the sidecar for the model's own prime,
      // then cleared once the bridge's prime records
      const boundary = join(home, '.cache', 'amp', 'ox-sessions', 'T-first.prompt-offset');
      await waitFor(() => !existsSync(boundary), 'the boundary to be cleared after recording');
    } finally {
      ox.restore();
      delete process.env.AMP_ORB;
    }
  });

  test('in an orb a reply after the idle end runs `ox agent prime` for the thread, once its prompt is on disk', async () => {
    process.env.AMP_ORB = '1';
    const ox = fakeOx();
    try {
      const { clock, advanceTo } = fakeClock();
      const { amp, fire, leases } = fakeAmp(workspace);
      bridge(amp, clock);

      fire('agent.start', { thread: { id: 'T-reply' }, message: 'rename the retry helper' });
      await waitFor(() => existsSync(ox.logOf('prime')), 'the first-prompt prime');
      rmSync(ox.logOf('prime'));
      advanceTo(30 * MIN);
      fire('agent.end', { thread: { id: 'T-reply' }, messages: [] });
      advanceTo(32 * MIN); // idle: the session ends
      await waitFor(() => leases.released === 1, 'the session end');
      expect(existsSync(ox.logOf('prime'))).toBe(false);

      fire('agent.start', { thread: { id: 'T-reply' }, message: 'now add a unit test' });

      await waitFor(() => existsSync(ox.logOf('prime')), 'the quiet prime');
      const call = readFileSync(ox.logOf('prime'), 'utf8');
      expect(call).toContain('args=agent prime --format json\n');
      expect(call).toContain(`cwd=${realpathSync(workspace)}`);
      expect(call).toContain('agent_env=amp');
      expect(call).toContain('amp_thread_url=https://ampcode.com/threads/T-reply\n');
      // ox starts the new recording at the prompt's line, so it must be there
      const tail = JSON.parse(call.split('sidecar_tail=')[1].split('\n')[0]);
      expect(tail).toMatchObject({ type: 'user', content: 'now add a unit test' });
      expect(call).toEndWith('stdin=\n');
    } finally {
      ox.restore();
      delete process.env.AMP_ORB;
    }
  });
});

describe('primeResult', () => {
  test.each([
    ['recording', '{\n  "session": {\n    "recording": true\n  }\n}\n', true],
    ['a whisper before the JSON', '<whisper from="Avery">rebasing</whisper>\n{\n  "session": {"recording": true}\n}\n', true],
    ['not recording', '{"session": {"recording": false}}', false],
    ['no session', '{"agent_id": "OxAb12"}', false],
    ['nothing printed', '', false],
    ['cut short', '{\n  "session": {"recor', false],
    ['a string, not true', '{"session": {"recording": "true"}}', false],
  ])('%s', (_name, stdout, want) => {
    expect(primeResult(stdout)).toBe(want);
  });
});

describe('endSession', () => {
  const workspace = mkdtempSync(join(tmpdir(), 'ox-bridge-ws-'));

  test('fences live reads before awaiting the lease and releases them after the hook', async () => {
    const ox = fakeOx();
    try {
      const { amp } = fakeAmp(workspace);
      const path = join(home, '.cache', 'amp', 'ox-sessions', 'T-live.jsonl');
      writeFileSync(path, 'first\n');
      const stopped = endSession(amp, 'T-live');
      expect(existsSync(`${path}.ending`)).toBe(true);
      writeFileSync(path, 'next\n', { flag: 'a' });
      await stopped;
      expect(readFileSync(ox.logOf('hook'), 'utf8')).toContain('end_offset=T-live:6\n');
      expect(existsSync(`${path}.ending`)).toBe(false);
    } finally {
      ox.restore();
    }
  });

  test('still uploads through the frozen offset when the live marker cannot be written', async () => {
    const ox = fakeOx();
    try {
      const { amp, logs, leases } = fakeAmp(workspace);
      const path = join(home, '.cache', 'amp', 'ox-sessions', 'T-blocked.jsonl');
      writeFileSync(path, 'first\n');
      mkdirSync(`${path}.ending`);
      await endSession(amp, 'T-blocked');
      expect(readFileSync(ox.logOf('hook'), 'utf8')).toContain('end_offset=T-blocked:6\n');
      expect(logs.join('\n')).toContain('event=session_end_marker_error');
      expect(leases.released).toBe(1);
      expect(existsSync(`${path}.ending`)).toBe(true);
    } finally {
      ox.restore();
    }
  });

  test('ends the session even when keepAlive is unavailable', async () => {
    const ox = fakeOx();
    try {
      const { amp, leases } = fakeAmp(workspace, 'rejects');
      await endSession(amp, 'T-nolease');
      expect(readFileSync(ox.logOf('hook'), 'utf8')).toContain('args=agent hook SessionEnd');
      expect(leases.taken).toBe(0);
    } finally {
      ox.restore();
    }
  });

  test('a prime that reports recording resumes the thread', async () => {
    const ox = fakeOx();
    try {
      const { amp, logs } = fakeAmp(workspace);
      expect(await resumeSession(amp, 'T-rec')).toBe(true);
      expect(readFileSync(ox.logOf('prime'), 'utf8')).toContain('amp_thread_url=https://ampcode.com/threads/T-rec\n');
      expect(logs).toEqual([]);
    } finally {
      ox.restore();
    }
  });

  test('a prime that exits 0 without recording is reported as failed', async () => {
    const ox = fakeOx();
    try {
      // what prime prints while the last stop still owns the recording
      ox.primeOutput('{\n  "agent_id": "OxAb12"\n}\n');
      const { amp, logs } = fakeAmp(workspace);
      expect(await resumeSession(amp, 'T-busy')).toBe(false);
      expect(logs.join('\n')).toContain('ox-bridge event=session_resume_not_recording thread_id=T-busy exit_code=0');
    } finally {
      ox.restore();
    }
  });

  test('a prime without ox on PATH logs and reports that it failed', async () => {
    const priorPath = process.env.PATH;
    process.env.PATH = mkdtempSync(join(tmpdir(), 'ox-bridge-empty-'));
    try {
      const { amp, logs } = fakeAmp(workspace);
      expect(await resumeSession(amp, 'T-noox')).toBe(false);
      expect(logs.join('\n')).toMatch(/^ox-bridge event=session_resume_error thread_id=T-noox error=".*"$/m);
    } finally {
      process.env.PATH = priorPath;
    }
  });

  test('without ox on PATH it logs, releases the lease, and does not throw', async () => {
    const priorPath = process.env.PATH;
    const empty = mkdtempSync(join(tmpdir(), 'ox-bridge-empty-'));
    mkdirSync(empty, { recursive: true });
    process.env.PATH = empty;
    try {
      const { amp, leases, logs } = fakeAmp(workspace);
      await endSession(amp, 'T-noox');
      expect(leases.released).toBe(1);
      expect(logs.join('\n')).toMatch(/^ox-bridge event=session_end_error thread_id=T-noox error=".*"$/m);
    } finally {
      process.env.PATH = priorPath;
    }
  });
});
