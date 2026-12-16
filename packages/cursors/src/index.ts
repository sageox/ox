// @sageox/cursors: other people's cursors, shared by every SageOx surface that
// draws them, so a cursor moves and rests the same way everywhere. Shipped as
// TypeScript source for a bundler to compile; see README.md.

export { track, arrive, play, record, encode, decode, PLAYOUT, TRAIL_KEEP, TRAIL_GAP, TRAIL_MAX, TRAIL_AGE_MAX } from './pointer-playout.js';
export type { Sample, Track, Played, PlayoutOptions, WireTrail } from './pointer-playout.js';
export { CURSOR_STYLE, TUCK_AFTER, TUCK_AFTER_CROWD, CROWD, FADE_AFTER, NEAR, tuckAfter, stageOf, stageEndsIn, named, isNear, initialOf, avatarOf } from './cursor.js';
export type { CursorStyle, CursorStage } from './cursor.js';
