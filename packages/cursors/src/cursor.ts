// How another person's cursor behaves once it stops moving, and what its
// label shows. @sageox/plan-review's presence.ts draws with these; nothing
// here touches the page, so every rule is tested without one.
//
// A cursor is the arrow, and a label holding the person's avatar and name.
// While it moves, the name shows. Held still, the name tucks away behind the
// avatar, and comes back when its owner moves or when this reader points
// near it. Held still for longer, the whole cursor fades on other people's
// screens, and blooms back on the next move. A person's own pointer is the
// system's and never fades.

/**
 * Which cursor is drawn. `blend` is the one above. `original` is the cursor
 * @sageox/plan-review shipped through 0.12: the arrow and an always-on name,
 * no avatar and no idle rule. It stays so the new cursor can be turned off in code if it
 * misbehaves; it is deliberately not something a host or a reader can set.
 */
export type CursorStyle = 'blend' | 'original';
export const CURSOR_STYLE: CursorStyle = 'blend';

/** How long a cursor is still before its name tucks away, in ms. */
export const TUCK_AFTER = 3000;
/** The same in a crowd, where names would otherwise cover the plan. */
export const TUCK_AFTER_CROWD = 1200;
/** This many cursors on screen is a crowd. */
export const CROWD = 15;
/** How long a cursor is still before it fades on other people's screens, in ms. */
export const FADE_AFTER = 30000;
/** Pointing within this many pixels of a still cursor's label shows its name again. */
export const NEAR = 36;

/** What a cursor looks like to other people, by how long it has been still. */
export type CursorStage = 'move' | 'still' | 'faded';

/** tuckAfter is how long a cursor is still before its name tucks away, among shown cursors on screen. */
export function tuckAfter(shown: number): number {
  return shown >= CROWD ? TUCK_AFTER_CROWD : TUCK_AFTER;
}

/** stageOf is the stage of a cursor that last moved idle ms ago, among shown cursors on screen. */
export function stageOf(idle: number, style: CursorStyle = CURSOR_STYLE, shown = 1): CursorStage {
  if (style === 'original' || !(idle >= tuckAfter(shown))) return 'move'; // a clock that ran backwards reads as just moved
  return idle < FADE_AFTER ? 'still' : 'faded';
}

/** stageEndsIn is how long until that cursor's stage next changes, in ms; null when it never will without a move. */
export function stageEndsIn(idle: number, style: CursorStyle = CURSOR_STYLE, shown = 1): number | null {
  if (style === 'original') return null;
  const stage = stageOf(idle, style, shown);
  if (stage === 'faded') return null;
  return Math.max(0, (stage === 'move' ? tuckAfter(shown) : FADE_AFTER) - Math.max(0, idle));
}

/** named is whether a cursor shows its name: always while moving, and while still only when pointed near. */
export function named(stage: CursorStage, near: boolean, style: CursorStyle = CURSOR_STYLE): boolean {
  return style === 'original' || stage === 'move' || (stage === 'still' && near);
}

/**
 * isNear is whether a reader pointing at (px, py) is close enough to the
 * cursor at (x, y) to be asking who it is. Measured from the label's avatar,
 * which sits below and right of the arrow's tip, not from the tip itself.
 */
export function isNear(px: number, py: number, x: number, y: number): boolean {
  return Math.hypot(px - (x + 21), py - (y + 25)) < NEAR;
}

/** initialOf is the one character that stands in for a person with no picture: a code point, never half of one. */
export function initialOf(name: string): string {
  return (Array.from(name.trim())[0] || '?').toUpperCase();
}

const MAX_AVATAR = 2048;

/**
 * avatarOf is the picture a presence service named for a person, or null
 * when it named none this page should load: only an https address, since it
 * becomes an image request from a page that holds the reader's sign-in.
 */
export function avatarOf(v: unknown): string | null {
  if (typeof v !== 'string' || !v || v.length > MAX_AVATAR) return null;
  let url: URL;
  try { url = new URL(v); } catch { return null; }
  return url.protocol === 'https:' && !url.username && !url.password ? url.href : null;
}
