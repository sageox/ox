// @sageox/presence: the multiplayer pieces more than one SageOx surface draws,
// so another person's cursor moves, rests and is colored the same way
// everywhere. Shipped compiled (dist/), never as TypeScript; see README.md.

export { track, arrive, play, record, encode, decode, PLAYOUT, TRAIL_KEEP, TRAIL_GAP, TRAIL_MAX, TRAIL_AGE_MAX } from './pointer-playout.js';
export type { Sample, Track, Played, PlayoutOptions, WireTrail } from './pointer-playout.js';
export { CURSOR_STYLE, TUCK_AFTER, TUCK_AFTER_CROWD, CROWD, FADE_AFTER, NEAR, tuckAfter, stageOf, stageEndsIn, named, isNear, initialOf, avatarOf } from './cursor.js';
export type { CursorStyle, CursorStage } from './cursor.js';
export { fnv1a } from './hash.js';
export { COLORS, colorOf } from './color.js';
