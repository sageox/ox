# @sageox/presence

**You don't need this to use SageOx: install the ox CLI.** This package is a
building block of SageOx's own apps and plan pages.

Everything multiplayer that more than one SageOx surface draws, so another
person's cursor moves, rests and is colored the same way wherever it is shown.

| Part | What it does |
|---|---|
| Playback | `track`, `arrive`, `play`: plays a remote pointer back smoothly from timestamped samples |
| Sending | `record`, `encode`: keeps the sender's last half second and puts it on the wire |
| Receiving | `decode`: checks a trail from the wire and turns it back into samples |
| Resting | `stageOf`, `stageEndsIn`, `named`, `isNear`: when a still cursor tucks its name away and fades |
| Labels | `initialOf`, `avatarOf`: the initial drawn without a picture, and which picture addresses a page may load |
| Color | `colorOf`, `COLORS`, `fnv1a`: one of eight peer colors per person, the same on every surface |
| Look | `@sageox/presence/cursor.css`: the cursor, its label and the eight `.rev-c0` … `.rev-c7` colors |

Pure functions and constants: no DOM, timers or clock, and no dependencies.

## Compiled, importable anywhere

- **Compiled ESM plus types.** `exports` points at `dist/`, so Node, Vite and
  Next.js import it as it is, with no TypeScript step.
- **Strict as it ships:** checked under `strict`, `noUncheckedIndexedAccess`
  and `exactOptionalPropertyTypes`.
- **Import it, never copy it.** A copy drifts, and two surfaces whose cursors
  move differently are the bug this package exists to prevent.
- **Another language** replays `test/pointer-playout.vectors.json` and must
  draw the same frames.
- **Colors are a wire format.** `colorOf` and `fnv1a` must keep returning what
  they returned, or a person changes color between surfaces.

## Install

Published to GitHub Packages under the `@sageox` scope, like
`@sageox/plan-review`.

```ini
# .npmrc
@sageox:registry=https://npm.pkg.github.com
//npm.pkg.github.com/:_authToken=${NODE_AUTH_TOKEN}
```

```sh
npm install @sageox/presence
```

```ts
import '@sageox/presence/cursor.css';
import { colorOf } from '@sageox/presence';

el.className = 'rev-cursor rev-c' + colorOf(user.id);
```

## The playback model

A pointer arrives in bursts: a 5 Hz send, a coalescing relay and a lossy
network bunch its positions together. Drawn as they land, a cursor jumps,
stalls and jumps.

```mermaid
flowchart LR
  hand[Sender samples every move] -->|record, encode| wire[t and trail on each send]
  wire -->|decode, arrive| track[One track per peer]
  track -->|play, every frame| cursor[Cursor follows the hand, slightly behind]
```

- **On the sender's clock.** A track plays one peer a little behind real time,
  so a burst comes out as the motion the hand made. No clock sync is needed.
- **Adaptive delay.** How far behind follows recent lateness, plus a margin,
  and never more than `delayMax` (150 ms by default). A sample later than the
  cap is a brief hold, then a catch-up, never a step back. Pass your own
  `delayMax` to `track` to trade lag for stalls (a screen people talk over
  wants a small one).
- **Never a jump back.** Playback catches up by running slightly faster or
  slower, never by jumping back or stopping.
- **At rest, it says so.** `play` returns `moving: false` once it reaches the
  newest sample, so a frame loop can stop.
- **Reduced motion.** Under `prefers-reduced-motion: reduce`, draw the newest
  sample and skip playback.

```ts
import { arrive, decode, play, track } from '@sageox/presence';

let tr = track(); // one per peer, new when its frame of reference changes
let stamped = true;
// on every message:
const samples = decode(msg.x, msg.y, msg.t, msg.trail);
if (samples) {
  // the sender's clock and this page's differ by far more than a frame: never mix them in one track
  if (!stamped) tr = track();
  stamped = true;
  arrive(tr, samples, performance.now());
} else {
  // an older peer sends no t: draw x, y as they are, with no playback
  stamped = false;
  tr = track();
  draw(msg.x, msg.y);
}
// every animation frame, while the peer sends stamps:
const p = play(tr, performance.now()); // {x, y, moving} or null
```

## The wire trail

A pointer message keeps its `x` and `y`, the newest sample, and adds two
optional fields beside them:

| Field | Meaning |
|---|---|
| `t` | When `x`, `y` was sampled, in ms on the sender's clock, to 0.1 ms |
| `trail` | Older samples, oldest first, each `[x, y, ago]`: the same units and frame as `x`, `y`, `ago` ms before `t` (above 0) |

- **Bounded.** At most `TRAIL_MAX` (24) entries: the last `TRAIL_KEEP` (500)
  ms, samples at least `TRAIL_GAP` (22) ms apart. One dropped send loses no
  motion: the next carries it.
- **One frame per trail.** Every entry shares the message's frame of
  reference (an anchor, a window, a canvas). The sender clears its trail
  when that changes.
- **Additive.** A reader that knows neither field draws `x`, `y` as before. A
  message without `t` is drawn as it lands, never mixed into a stamped track.
- **Relayed, never kept.** A server checks the shape and size and relays both
  untouched. It never stores or logs a position.

```ts
import { encode, record, type Sample } from '@sageox/presence';

const trail: Sample[] = [];
addEventListener('pointermove', (e) => {
  for (const c of e.getCoalescedEvents?.() ?? [e]) record(trail, { x: c.clientX, y: c.clientY, t: performance.timeOrigin + c.timeStamp });
});
// with each send: { x, y, ...encode(trail) }
```

## Developing

- `make presence-check` is what CI runs: a strict type-check, the build, the
  tests (including one that loads the built `dist/index.js`) and a pack check
  that installs the tarball into an empty project.
- `npm run build && npm test` runs the tests alone, after `npm ci`.
- `@sageox/plan-review` bundles this package. After a change here, run
  `make plan-review` so the ox CLI's committed review assets match.

## Releasing

1. Raise `version` in `package.json` and merge it.
2. Tag that commit `packages/presence/v<version>` and push the tag.
3. Run the **Publish @sageox/presence** workflow on the tag:
   `gh workflow run "Publish @sageox/presence" --ref packages/presence/v<version>`.

<details>
<summary>What the workflow checks</summary>

- **Build job (read-only):** refuses a tag whose commit is not on `main` or
  whose version differs from `package.json`, runs `make presence-check`, and
  packs the tarball.
- **Publish job:** runs none of the package's code. It checks the tarball's
  SHA-256, attests it, and publishes it with no lifecycle scripts.

</details>

## License

MIT
