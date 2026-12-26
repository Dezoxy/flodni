import test from 'node:test';
import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';

const css = await readFile(new URL('../web/style.css', import.meta.url), 'utf8');
const app = await readFile(new URL('../web/app.mjs', import.meta.url), 'utf8');

test('the mobile drawer and sidebar change at the same width as the shell', () => {
  const breakpoint = app.match(/matchMedia\('\(max-width: (\d+px)\)'\)/)[1];
  const mobile = css.split('@media (max-width: ' + breakpoint + ')')[1].split('@media')[0];
  assert.match(mobile, /body > #sidebar\s*\{[^}]*display:\s*none/);
  assert.match(mobile, /#open\s*\{[^}]*display:\s*grid/);
  assert.match(mobile, /#shortcuts\s*\{[^}]*display:\s*grid/);
  assert.match(mobile, /#search-toggle\s*\{[^}]*display:\s*grid/);
});

test('bottom shortcuts reserve space for the last row, keyboard focus and the safe area', () => {
  assert.match(css, /--bar-height:[^;]+env\(safe-area-inset-bottom/);
  assert.match(css, /scroll-padding-bottom:[^;]+var\(--bar-height\)/);
  assert.match(css, /#workspace\s*\{[^}]*padding-bottom:[^;]*var\(--bar-height\)/);
  assert.match(css, /#shortcuts\s*\{[^}]*height:[^;]*var\(--bar-height\)/);
});

test('compact layout keeps check times visible and lets panel headings wrap', () => {
  assert.doesNotMatch(css, /\.checks[^{}]*\{[^}]*display:\s*none/);
  assert.match(css, /^\.panel-head\s*\{[^}]*flex-wrap:\s*wrap/m);
});

test('the refresh spinner only runs when motion is allowed', () => {
  const block = css.match(/@media \(prefers-reduced-motion: no-preference\)\s*\{([\s\S]*?)\n\}/)[0];
  assert.match(block, /#refresh\[aria-disabled\] svg\s*\{[^}]*animation: spin/);
  assert.doesNotMatch(css.replace(block, ''), /animation: spin/);
});

function luminance(hex) {
  const digits = hex.length === 4 ? hex.slice(1).replace(/./g, '$&$&') : hex.slice(1);
  const rgb = digits.match(/../g).map(pair => {
    const n = parseInt(pair, 16) / 255;
    return n <= 0.04045 ? n / 12.92 : ((n + 0.055) / 1.055) ** 2.4;
  });
  return 0.2126 * rgb[0] + 0.7152 * rgb[1] + 0.0722 * rgb[2];
}

for (const [index, theme] of ['light', 'dark'].entries()) {
  test(theme + ' theme keeps status text, focus and control borders legible', () => {
    const colors = {};
    for (const [, key, light, dark] of css.matchAll(/--(\w+): light-dark\((#\w+), (#\w+)\)/g)) {
      colors[key] = luminance(index ? dark : light);
    }
    function check(foreground, background, minimum) {
      const a = colors[foreground], b = colors[background];
      const ratio = (Math.max(a, b) + 0.05) / (Math.min(a, b) + 0.05);
      assert.ok(ratio >= minimum, foreground + ' on ' + background + ': ' + ratio.toFixed(2));
    }
    for (const background of ['surface', 'canvas', 'toolbar', 'input']) {
      for (const foreground of ['ink', 'muted', 'good', 'bad', 'focus']) check(foreground, background, 4.5);
      check('edge', background, 3);
    }
    check('contrast', 'active', 4.5);
    for (const background of ['surface', 'canvas', 'tint']) check('accent', background, 4.5);
    check('focus', 'tint', 3);
  });
}

test('dense desktop layouts preserve touch targets and scale with the reader’s font preference', async () => {
  const desktop = '@media (min-width: 1100px) and (pointer: fine)';
  const shell = css.split(desktop)[1];
  assert.ok(shell, 'compact sizing needs a wide screen and a fine primary pointer');
  assert.match(shell, /:root\s*\{[^}]*font-size:\s*87\.5%/);
  assert.match(shell, /\.toolbar\s*\{[^}]*min-height:\s*64px/);
  assert.match(shell, /\.view-link\s*\{[^}]*min-height:\s*40px/);
  for (const view of ['overview', 'live-network', 'playback', 'reliability', 'cache', 'usenet', 'trends', 'imports', 'movies-tv']) {
    const sheet = await readFile(new URL('../web/' + view + '.css', import.meta.url), 'utf8');
    assert.ok(sheet.includes(desktop), view + ' compact layout must leave touch screens unchanged');
  }
});
