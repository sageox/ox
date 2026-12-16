import { fnv1a } from './hash.js';

/** How many peer colors there are: `.rev-c0` … `.rev-c7` in cursor.css. */
export const COLORS = 8;

/** The color a person gets, 0 to COLORS - 1: stable, so every surface and tab shows them the same. */
export function colorOf(user: string): number {
  return parseInt(fnv1a(user), 16) % COLORS;
}
