// FNV-1a over UTF-16 code units, as 8 lowercase hex digits. It is a wire
// format: ledgers hold anchors computed with it, and a Go copy recomputes
// them, so the arithmetic must not change. `(h * 0x01000193) >>> 0` rounds
// through a float64 once the product passes 2^53, and Math.imul would give
// other answers and orphan every existing anchor and peer color.
export function fnv1a(s: string): string {
  let h = 0x811c9dc5;
  for (let i = 0; i < s.length; i++) {
    h ^= s.charCodeAt(i);
    h = (h * 0x01000193) >>> 0;
  }
  return ('0000000' + h.toString(16)).slice(-8);
}
