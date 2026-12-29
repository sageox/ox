// Source pins for review behaviors whose real proof is the real-Chrome tests in
// cmd/ox (build tag `browser`), which CI does not run; these are the guard CI
// sees. Each string names the line that carries a behavior a reviewer relies on.
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { test } from 'node:test';
import { load } from './load.mjs';

const src = (f) => readFileSync(new URL('../src/' + f, import.meta.url), 'utf8');
function pins(file, want) {
  const s = src(file);
  for (const w of want) assert.ok(s.includes(w), `${file} lost ${JSON.stringify(w)}`);
}

// Failure prevented: re-clicking a marked item computes a different anchor and
// creates an unreachable duplicate mark instead of editing the existing one.
test('an anchor ignores the glyph painted into its element', () => {
  pins('anchor.ts', ["clone.querySelectorAll('.rev-glyph, style, script')", 'contentAnchor(headingOf(el), anchorText(el))']);
});

// Failure prevented: a reviewer keeps marking up a dead page believing their
// feedback is reaching the agent (TestBrowser_UnsentMarkSurvivesReconnect).
test('a dead server is detected, said plainly, and recovered from', () => {
  pins('local.ts', [
    'es.onerror = () => { controls.setOffline(true); watch(); }', // SSE drop detection
    'es.onopen = back', // recovery detection
    "'/healthz'", // recovery probe endpoint
    "'ox plan review ' + slug", // copyable restart command
    'serviceWorker', // offline shell registration
    "if (!r) return { state: 'offline' };", // a POST that cannot reach the server…
  ]);
  pins('host-controls.ts', [
    "setOffline(r.state === 'offline');", // …flips the page offline, and any answer back
    'NOT reaching it', // the banner says it plainly
    'rev-offline-bar', // sticky banner element
    'unsent mark(s) restored', // restored-marks notice after reconnect
    'your feedback is queued in this browser', // an unreachable server leaves it queued, and says so
  ]);
});

// Failure prevented: a reviewer clicks Review, sees only a green button, and
// has no visible way back — or every agent fix drops them out of review mode
// (TestBrowser_ReviewModeExitIsVisibleAndEscapable, …SurvivesLiveReload,
// TestBrowser_ReviewKeysWorkOnAuthoredPlan).
test('review mode announces itself, keeps its exit in view, and survives a reload', () => {
  pins('host-controls.ts', [
    "on ? 'Exit review' : 'Review'", // the button becomes the exit
    'Esc or Exit review to leave', // the entry toast names both exits
    'if (e.defaultPrevented) return;', // a key the page already handled is left alone
    'if (pop) { closePop(); return true; }', // Esc: the note first…
    'if (on) { setReview(false); return true; }', // …then the mode…
    "if (e.key === 'Escape') { if (escape()) e.preventDefault(); return; }", // …marked handled
    "if (m.key === 'Escape') escape();", // a framed document's Esc too
    "if (e.key === 'r' && !typing(e)", // r toggles, not from a text field
    "sessionStorage.setItem(ON_SLOT, '1')", // kept per tab, not per browser
    'if (!on && sessionStorage.getItem(ON_SLOT)) setReview(true, true);', // restored silently after a reload
    'if (t.closest && t.closest(CHROME) && (on || pop)) closePop();', // a click on the controls dismisses a note
    "case 'dismiss':\n        if ((on || pop) && !held()) closePop();", // so does a click on nothing markable, unless the reviewer opened the note from the rail or typed in it
    'if (toastEl === el) toastEl = null;', // a toast timer removes only its own toast
  ]);
  pins('document-tools.ts', [
    "if (el0.closest && el0.closest(CHROME + ', .rev-pop, .rev-ink')) return;", // the controls, and the ink a stroke ends on, are never a target
    "if (!el) { port.send({ type: 'dismiss' }); return; }", // click-away
  ]);
});

// Failure prevented: the rail covers plan text with no way to read what is
// behind it, or a live reload pops it back open (TestBrowser_CommentsRailMinimizes).
test('the comments rail hides to a Show button that survives a reload', () => {
  pins('host-controls.ts', [
    `'<button class="rev-rail-hide"`, // the open rail's way out…
    `'<button class="rev-rail-show"`, // …and the hidden rail's way back
    'BUBBLE + rows.length', // including an explicit zero-comment count
    "sessionStorage.setItem(MIN_SLOT, '1')", // hidden is kept per tab…
    'railMin = !!sessionStorage.getItem(MIN_SLOT)', // …and read back after a reload
    "classList.toggle('rev-rail-min', railMin)", // the class the stylesheet keys on
  ]);
  pins('host.css', [
    '.rev-rail.rev-rail-min{width:fit-content', // hidden, the rail shrinks off the plan
    '.rev-rail-hide{',
    '.rev-rail-show{',
    'margin:24px 16px 72px', // in flow, it ends above the review bar
  ]);
});

// Failure prevented: highlighting a phrase opens a whole-section note, the agent
// receives the comment without the words it is about, or an addressed highlight
// whose words were rewritten can no longer be accepted
// (TestBrowser_HighlightCommentsOnExactWords, …LeftoverSelectionDoesNotHijackAClick,
// …HighlightStopsAtElementEdges).
test('a highlight comments on exactly its words', () => {
  pins('document-tools.ts', [
    '(madeSelection(ev) && selectionTarget()) || highlightAt(ev)', // this click's selection wins over the element
    'qRanges[a].range.getClientRects()', // a click opens a highlight only on its own words
    "(/^\\w/.test(q) ? '(^|\\\\W)' : '()')", // word edges match only at word boundaries…
    "if (prev && (brk || !inlineBetween(prev, t))) text += '\\n';", // …and text split by more than inline markup stays apart
    "if (n > 1) return { refuse: 'repeated'", // a repeated phrase names no one place
    'rect: t.rect || { left: ev.clientX, bottom: ev.clientY }', // the note opens below, never over
    "if (!on) { port.send({ type: 'dismiss' }); return; }", // a click elsewhere closes it, even outside review mode
  ]);
  pins('host-controls.ts', [
    'if (t.quote) m.quote = t.quote;', // the words travel with the mark
    'if (!row.at || DRAWING.test(row.a)) { openPop({ a: row.a, section: row.section, label: row.label, quote: row.quote }', // a comment whose text is gone, or a drawing, opens from its row
  ]);
  pins('document.css', ['sage', 'amber', 'red', 'gold', 'faint', 'focus'].map((t) => '::highlight(rev-q-' + t + '){'));
  pins('host.css', ['.rev-pop .rev-quote{', '.rev-rail-quote{']);
});

// Failure prevented: review mode is invisible until a hover, or the comments
// rail looks like a mark-up target.
test('review mode is styled, and the controls are never styled as targets', () => {
  pins('document.css', ['body.rev-on{cursor:crosshair}']);
  pins('host.css', ['body.rev-on .rev-rail li:hover{outline:none;cursor:pointer}', 'body.rev-on .rev-orphans li:hover{outline:none;cursor:auto}']);
});

// Failure prevented: a status or state read back from the Ledger, which no
// reader validates, closes the rail's attribute and adds a script handler
// that runs on the review server's origin, where the page holds its token.
test('text from the Ledger cannot close an attribute', async () => {
  const { esc } = await load('host-controls.ts');
  const hostile = 'flag" onmouseover="fetch(\'/approve\')';
  assert.ok(!esc(hostile).includes('"'));
  assert.ok(!/['<>]/.test(esc("'><img>")));
  // a state names a class only through STATE_TAG, never as Ledger text
  pins('host-controls.ts', ['data-status="\' + esc(row.status)', 'rev-rail-tag \' + STATE_TAG[row.state]']);
});

// Failure prevented: the controls stay dark on a light host, or set their
// labels in mono instead of the host's body face.
test('the controls follow the host theme and use its body face', () => {
  pins('host.css', [
    'html[data-theme="light"]{--rev-d-bg:#ffffff', // a light host gets the light ramp…
    '@media (prefers-color-scheme:light){html:not([data-theme]){', // …and an unthemed one follows the OS
    '.rev-bar,.rev-pop,.rev-orphans,.rev-hint,.rev-rail,.rev-original,.rev-offline-bar,.rev-toast,.rev-sync{--rev-bg:var(--bg, var(--rev-d-bg))', // host tokens resolve on controls so body-scoped colors win
    'clamp(.18, (.57 - l) * 1000, 1)', // WCAG 4.5:1 crossover keeps dark text on midtone/pale accents
    '@supports (color:contrast-color(red))', // native contrast-color() where supported
    '--rev-font:var(--font-sans, Inter, system-ui, sans-serif)',
  ]);
  assert.doesNotMatch(src('host.css'), /monospace|Spline Sans Mono/);

  // Verify the L=0.57 OKLCH threshold meets >= 4.5:1 contrast for light defaults,
  // dark defaults, and midtone host overrides (e.g. #888, #767676).
  const lin = (c) => (c <= 0.04045 ? c / 12.92 : ((c + 0.055) / 1.055) ** 2.4);
  const rgb = (h) => [1, 3, 5].map((i) => lin(parseInt(h.slice(i, i + 2), 16) / 255));
  const lum = ([r, g, b]) => 0.2126 * r + 0.7152 * g + 0.0722 * b;
  const okL = ([r, g, b]) =>
    0.2104542553 * Math.cbrt(0.4122214708 * r + 0.5363325363 * g + 0.0514459929 * b) +
    0.7936177850 * Math.cbrt(0.2119034982 * r + 0.6806995451 * g + 0.1073969566 * b) -
    0.0040720468 * Math.cbrt(0.0883024619 * r + 0.2817188376 * g + 0.6299787005 * b);
  const cr = (a, b) => (Math.max(a, b) + 0.05) / (Math.min(a, b) + 0.05);
  for (const hex of ['#3d643b', '#836726', '#644f1e', '#99c693', '#d9b654', '#c6a23c', '#888888', '#767676']) {
    const c = rgb(hex);
    const fgLum = okL(c) < 0.57 ? 1 : lum(rgb('#111411'));
    assert.ok(cr(lum(c), fgLum) >= 4.5, `${hex} contrast ${cr(lum(c), fgLum).toFixed(2)} < 4.5`);
  }
});
