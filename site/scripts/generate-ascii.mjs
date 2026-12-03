#!/usr/bin/env node
/**
 * Deterministic Ghostty-density ASCII art generator for Gojent's HeroTerminal.
 *
 * Uses 2D signed-distance fields (SDF) with monospace aspect-ratio correction,
 * smooth 3D dome lighting, and a calibrated Ghostty character density ramp (` .:-=+*#%$@`).
 *
 * Usage:
 *   node site/scripts/generate-ascii.mjs          # writes site/src/lib/ascii-frames.ts
 *   node site/scripts/generate-ascii.mjs --print  # prints one ANSI frame per mode
 */

import { writeFileSync } from 'node:fs';
import { dirname, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';

const __dirname = dirname(fileURLToPath(import.meta.url));
const OUT_FILE = resolve(__dirname, '../src/lib/ascii-frames.ts');

export const COLS = 64;
export const ROWS = 26;
// Monospace cell height/width ratio so circles render circular on screen.
const CHAR_ASPECT = 1.92;

const RAMP = ' .:-=+*#%$@';

export const TOKEN_CLASSES = {
  '.': '', // empty/space
  t: 'a-t', // deep teal aura (#0e7490)
  c: 'a-c', // bright cyan aura / visor rim (#22d3ee)
  g: 'a-g', // bright glint (#5eead4 / #ffffff)
  s: 'a-s', // shadow silver (#64748b)
  m: 'a-m', // mid silver (#94a3b8)
  w: 'a-w', // crisp white fur & teeth (#eef3f8)
  d: 'a-d', // dark visor lens / suit (#1e293b)
  a: 'a-a', // signal amber (#fbbf24)
  r: 'a-r', // alert red (#f87171)
  k: 'a-k', // ceramic mug cream (#cbd5e1)
};

function clamp(v, lo, hi) {
  return v < lo ? lo : v > hi ? hi : v;
}

function smoothstep(edge0, edge1, x) {
  const t = clamp((x - edge0) / (edge1 - edge0), 0, 1);
  return t * t * (3 - 2 * t);
}

function smin(a, b, k) {
  const h = clamp(0.5 + (0.5 * (b - a)) / k, 0, 1);
  return b * (1 - h) + a * h - k * h * (1 - h);
}

function sdCircle(px, py, cx, cy, r) {
  return Math.hypot(px - cx, py - cy) - r;
}

function sdEllipse(px, py, cx, cy, rx, ry) {
  const nx = (px - cx) / rx;
  const ny = (py - cy) / ry;
  const k0 = Math.hypot(nx, ny);
  if (k0 === 0) return -Math.min(rx, ry);
  const k1 = Math.hypot(nx / rx, ny / ry);
  return (k0 * (k0 - 1)) / k1;
}

function sdRoundBox(px, py, cx, cy, bx, by, r) {
  const dx = Math.abs(px - cx) - bx + r;
  const dy = Math.abs(py - cy) - by + r;
  return Math.hypot(Math.max(dx, 0), Math.max(dy, 0)) + Math.min(Math.max(dx, dy), 0) - r;
}

function sdSegment(px, py, ax, ay, bx, by) {
  const pax = px - ax;
  const pay = py - ay;
  const bax = bx - ax;
  const bay = by - ay;
  const h = clamp((pax * bax + pay * bay) / (bax * bax + bay * bay), 0, 1);
  return Math.hypot(pax - bax * h, pay - bay * h);
}

function toWorld(col, row) {
  const cx = (COLS - 1) / 2;
  const cy = (ROWS - 1) / 2;
  return {
    x: col - cx,
    y: (row - cy) * CHAR_ASPECT,
  };
}

function shadeChar(intensity, minIdx = 1, maxIdx = RAMP.length - 1) {
  const t = clamp(intensity, 0, 1);
  const idx = Math.round(minIdx + t * (maxIdx - minIdx));
  return RAMP[clamp(idx, 1, RAMP.length - 1)];
}

function sampleNormal(sdf, x, y) {
  const eps = 0.25;
  const gx = sdf(x + eps, y) - sdf(x - eps, y);
  const gy = sdf(x, y + eps) - sdf(x, y - eps);
  const len = Math.hypot(gx, gy) || 1;
  return { nx: gx / len, ny: gy / len };
}

/**
 * Compact Secret-Agent Gopher bust centered cleanly inside the outer aura ring.
 */
function gopherBustSDF(x, y) {
  const dome = sdEllipse(x, y, 0, -5.2, 9.6, 8.2);
  const cheeks = sdEllipse(x, y, 0, -0.9, 11.4, 6.6);
  const head = smin(dome, cheeks, 2.4);

  const earL = sdCircle(x, y, -8.4, -12.6, 3.05);
  const earR = sdCircle(x, y, 8.4, -12.6, 3.05);
  const withEars = smin(head, Math.min(earL, earR), 1.0);

  const torso = sdRoundBox(x, y, 0, 10.6, 12.2, 5.4, 4.5);
  const combined = smin(withEars, torso, 2.0);

  const bustMask = sdCircle(x, y, 0, -0.8, 18.2);
  return Math.max(combined, bustMask);
}

function renderGopherFrame(frameIdx, totalFrames, mode) {
  const isAlert = mode === 'alert';
  const phase = (frameIdx / totalFrames) * Math.PI * 2;
  const grid = [];

  for (let row = 0; row < ROWS; row++) {
    const line = [];
    for (let col = 0; col < COLS; col++) {
      const { x, y } = toWorld(col, row);
      const ax = x;
      const ay = y + 0.4;
      const r = Math.hypot(ax, ay);
      const angle = Math.atan2(ay, ax);

      const dBody = gopherBustSDF(x, y);

      // 1. Gopher Bust Foreground
      if (dBody <= 0.15) {
        const depth = clamp(-dBody / 8.0, 0, 1);
        const { nx, ny } = sampleNormal(gopherBustSDF, x, y);
        const nz = Math.sqrt(clamp(1 - (1 - depth) * 0.55, 0.2, 1));
        const light = clamp((-0.42 * nx - 0.55 * ny + 0.62 * nz) * 0.48 + 0.46, 0.12, 0.92);

        // Inner ear cavities
        const innerEarL = sdCircle(x, y, -8.4, -12.6, 1.35);
        const innerEarR = sdCircle(x, y, 8.4, -12.6, 1.35);
        if (Math.min(innerEarL, innerEarR) < 0) {
          line.push({ ch: ':', tok: isAlert ? 'a' : 's' });
          continue;
        }

        // Tactical Spy Sunglasses / Visor aligned to rows 8..11 (center y = -5.76)
        const leftLens = sdRoundBox(x, y, -4.3, -5.76, 3.7, 3.15, 0.9);
        const rightLens = sdRoundBox(x, y, 4.3, -5.76, 3.7, 3.15, 0.9);
        const bridge = sdRoundBox(x, y, 0, -6.72, 1.55, 0.85, 0.2);
        const templeL = sdRoundBox(x, y, -9.0, -6.72, 1.6, 0.65, 0.2);
        const templeR = sdRoundBox(x, y, 9.0, -6.72, 1.6, 0.65, 0.2);
        const visorD = Math.min(leftLens, rightLens, bridge, templeL, templeR);

        if (visorD <= 0.45) {
          // Crisp bright rim around dark lenses (top row 8 + bottom row 11 + sides)
          if (visorD > -0.82) {
            line.push({
              ch: visorD > -0.25 ? '=' : '#',
              tok: isAlert ? 'a' : 'c',
            });
            continue;
          }

          if (isAlert) {
            // Fail-closed red/amber scanner bar inside dark lenses
            const scanY = row === 9 + (frameIdx % 2);
            const centerDivider = Math.abs(x) < 1.1 && row >= 10;
            if (centerDivider) {
              line.push({ ch: '=', tok: 'a' });
            } else if (scanY) {
              line.push({ ch: frameIdx % 2 === 0 ? '@' : '#', tok: 'r' });
            } else {
              line.push({ ch: ':', tok: 'd' });
            }
            continue;
          }

          // Smooth diagonal cyan-white glint sweeping across dark obsidian lenses
          const sweepCenter = -10.5 + (frameIdx / (totalFrames - 1)) * 21.0;
          const diag = x + (y + 5.76) * 0.9 - sweepCenter;
          if (Math.abs(x) < 1.0 && row >= 10) {
            line.push({ ch: ' ', tok: '.' });
          } else if (Math.abs(diag) < 1.15) {
            line.push({ ch: Math.abs(diag) < 0.48 ? '@' : '*', tok: 'g' });
          } else if (Math.abs(diag - 2.1) < 0.65) {
            line.push({ ch: '+', tok: 'c' });
          } else {
            line.push({ ch: '.', tok: 'd' });
          }
          continue;
        }

        // Cute button nose at row 12 (y = -0.96)
        const nose = sdEllipse(x, y, 0, -0.96, 1.85, 0.95);
        if (nose <= 0.1) {
          line.push({
            ch: x < -0.3 && y < -1.0 ? '%' : '@',
            tok: isAlert ? 'r' : 'd',
          });
          continue;
        }

        // Twin signature buck teeth at row 13 (y = +0.96) with crisp 2-col center gap
        const inToothGap = Math.abs(x) < 0.68;
        const toothL = sdRoundBox(x, y, -1.65, 1.0, 0.85, 0.95, 0.2);
        const toothR = sdRoundBox(x, y, 1.65, 1.0, 0.85, 0.95, 0.2);
        const mouthSmile = sdSegment(x, y, -3.4, 0.96, 3.4, 0.96);
        if (!inToothGap && Math.min(toothL, toothR) <= 0.15) {
          line.push({ ch: '@', tok: 'w' });
          continue;
        }
        if (inToothGap && row === 13) {
          line.push({ ch: ':', tok: 's' });
          continue;
        }
        if (mouthSmile < 0.55) {
          line.push({ ch: '_', tok: 's' });
          continue;
        }

        // Tailored Agent Suit, White V-Collar, & Tie on lower bust (y > 3.6)
        if (y > 3.6) {
          const tieKnot = sdRoundBox(x, y, 0, 5.2, 1.25, 1.05, 0.3);
          const tieBlade = sdRoundBox(x, y, 0, 11.2, 0.95 + (y - 6.0) * 0.06, 5.0, 0.2);
          const collarL = sdSegment(x, y, -4.6, 3.8, -1.1, 6.4);
          const collarR = sdSegment(x, y, 4.6, 3.8, 1.1, 6.4);
          const lapelL = sdSegment(x, y, -6.2, 4.6, -1.6, 15.0);
          const lapelR = sdSegment(x, y, 6.2, 4.6, 1.6, 15.0);

          if (Math.min(tieKnot, tieBlade) <= 0.2) {
            line.push({
              ch: tieKnot <= 0.2 ? '@' : '#',
              tok: isAlert ? 'r' : 'c',
            });
            continue;
          }
          if (Math.min(collarL, collarR) < 0.95) {
            line.push({ ch: '@', tok: 'w' });
            continue;
          }
          const insideShirtV = Math.abs(x) < Math.max(0, 4.2 - (y - 4.0) * 0.34) && y < 15.2;
          if (insideShirtV) {
            line.push({ ch: '*', tok: 'w' });
            continue;
          }
          if (Math.min(lapelL, lapelR) < 0.78) {
            line.push({ ch: '%', tok: 'm' });
            continue;
          }
          const isJacketEdge = dBody > -1.35;
          line.push({
            ch: isJacketEdge ? '#' : '+',
            tok: isAlert && isJacketEdge ? 'a' : 'd',
          });
          continue;
        }

        // Gopher fur shading
        const isRim = dBody > -1.1;
        let tok = 'm';
        if (isRim) {
          tok = isAlert ? 'a' : light > 0.55 ? 'c' : 's';
        } else if (light > 0.64) {
          tok = 'w';
        } else if (light > 0.4) {
          tok = 'm';
        } else {
          tok = 's';
        }
        line.push({ ch: shadeChar(light, 2, 8), tok });
        continue;
      }

      // 2. Continuous Pulsing Outer Aura / Alert Perimeter Ring
      const breathe = Math.sin(phase) * 0.4;
      const outerR = 21.8 + breathe;
      const innerR = 19.3 + breathe * 0.4;

      const segWave = 0.5 + 0.5 * Math.cos(angle * 4 - (isAlert ? -phase : phase));
      const dOuter = Math.abs(r - outerR);
      const dInner = Math.abs(r - innerR);

      if (dOuter < 1.15) {
        const strength = (1 - dOuter / 1.15) * (0.45 + 0.55 * segWave);
        if (isAlert) {
          line.push({
            ch: shadeChar(strength, 2, 7),
            tok: segWave > 0.55 ? 'r' : 'a',
          });
        } else {
          line.push({
            ch: shadeChar(strength, 2, 7),
            tok: segWave > 0.55 && strength > 0.45 ? 'c' : 't',
          });
        }
        continue;
      }

      if (dInner < 0.9 && segWave > 0.35) {
        const strength = (1 - dInner / 0.9) * 0.42;
        line.push({
          ch: shadeChar(strength, 1, 4),
          tok: isAlert ? 'a' : 't',
        });
        continue;
      }

      // Crisp cardinal schematic crosshairs outside the ring
      if (Math.abs(ax) < 0.55 && Math.abs(ay) > 23.1 && Math.abs(ay) < 25.0) {
        line.push({ ch: '|', tok: isAlert ? 'a' : 't' });
        continue;
      }
      if (Math.abs(ay) < 0.9 && Math.abs(ax) > 23.8 && Math.abs(ax) < 27.2) {
        line.push({ ch: '-', tok: isAlert ? 'a' : 't' });
        continue;
      }

      line.push({ ch: ' ', tok: '.' });
    }
    grid.push(line);
  }

  return grid;
}

/**
 * Render one frame of the "No YAML" shaded coffee mug with rising animated steam.
 */
function renderCoffeeFrame(frameIdx, totalFrames) {
  const phase = (frameIdx / totalFrames) * Math.PI * 2;
  const grid = [];

  function mugBodySDF(x, y) {
    const body = sdRoundBox(x, y, -2.0, 5.2, 10.2, 9.4, 2.0);
    const handleOuter = sdEllipse(x, y, 9.2, 5.4, 4.6, 5.2);
    const handleInner = sdEllipse(x, y, 9.2, 5.4, 2.3, 2.9);
    const handle = Math.max(handleOuter, -handleInner);
    return Math.min(body, handle);
  }

  const labelRow = 15;
  const labelText = '{ go }';
  const labelStartCol = 27;

  for (let row = 0; row < ROWS; row++) {
    const line = [];
    for (let col = 0; col < COLS; col++) {
      const { x, y } = toWorld(col, row);

      const saucer = sdEllipse(x, y, -1.5, 16.2, 14.2, 1.5);
      const rimOuter = sdEllipse(x, y, -2.0, -3.8, 10.2, 2.6);
      const rimInner = sdEllipse(x, y, -2.0, -3.8, 8.4, 1.75);
      const dMug = mugBodySDF(x, y);

      if (y < -4.5 && y > -22.8) {
        let steamStrength = 0;
        for (const [offsetX, freq, dir] of [
          [-6.0, 0.3, 1],
          [-2.0, 0.26, -1],
          [2.2, 0.32, 1],
        ]) {
          const waveX = offsetX + Math.sin(y * freq + phase * dir) * 1.55;
          const dist = Math.abs(x - waveX);
          const heightFade = smoothstep(-22.8, -13.5, y) * smoothstep(-4.4, -7.2, y);
          const plume = clamp(1 - dist / 1.45, 0, 1) * heightFade;
          steamStrength = Math.max(steamStrength, plume);
        }
        if (steamStrength > 0.16) {
          line.push({
            ch: shadeChar(steamStrength, 1, 6),
            tok: steamStrength > 0.55 ? 'c' : 't',
          });
          continue;
        }
      }

      if (rimInner <= 0) {
        const ripple = Math.sin(Math.hypot(x + 2.0, (y + 3.8) * 2.1) * 0.9 - phase);
        line.push({
          ch: ripple > 0.25 ? '~' : '=',
          tok: ripple > 0.4 ? 'c' : 't',
        });
        continue;
      }

      if (rimOuter <= 0.2 && rimInner > 0) {
        line.push({ ch: '@', tok: 'w' });
        continue;
      }

      if (dMug <= 0.2 && y >= -3.9) {
        if (row === labelRow && col >= labelStartCol && col < labelStartCol + labelText.length) {
          const ch = labelText[col - labelStartCol];
          line.push({
            ch,
            tok: ch === ' ' ? 'd' : 'c',
          });
          continue;
        }
        const badge = sdRoundBox(x, y, -2.0, 4.9, 5.2, 2.35, 0.7);
        if (badge <= 0 && badge > -0.55) {
          line.push({ ch: '#', tok: 't' });
          continue;
        }
        if (badge <= -0.55) {
          line.push({ ch: '=', tok: 'd' });
          continue;
        }

        const cylX = clamp((x + 2.0) / 10.2, -1, 1);
        const light = clamp(0.66 - cylX * 0.4 - (y - 5.2) * 0.014, 0.18, 0.92);
        const isHighlight = cylX < -0.35 && cylX > -0.68;
        line.push({
          ch: shadeChar(light, 2, 8),
          tok: isHighlight ? 'w' : light > 0.5 ? 'k' : 'm',
        });
        continue;
      }

      if (saucer <= 0.2) {
        line.push({ ch: saucer > -0.55 ? '=' : '-', tok: 's' });
        continue;
      }

      if ((row === 1 || row === ROWS - 2) && (col === 2 || col === COLS - 3)) {
        line.push({ ch: '+', tok: 't' });
        continue;
      }

      line.push({ ch: ' ', tok: '.' });
    }
    grid.push(line);
  }

  return grid;
}

function escapeHtml(ch) {
  if (ch === '&') return '&amp;';
  if (ch === '<') return '&lt;';
  if (ch === '>') return '&gt;';
  return ch;
}

function gridToHtml(grid) {
  return grid
    .map((row) => {
      let out = '';
      let runTok = null;
      let runText = '';

      const flush = () => {
        if (!runText) return;
        const cls = TOKEN_CLASSES[runTok];
        if (!cls) {
          out += escapeHtml(runText);
        } else {
          out += `<span class="${cls}">${escapeHtml(runText)}</span>`;
        }
        runText = '';
      };

      for (const cell of row) {
        const tok = cell.ch === ' ' ? '.' : cell.tok;
        if (tok === runTok) {
          runText += cell.ch;
        } else {
          flush();
          runTok = tok;
          runText = cell.ch;
        }
      }
      flush();
      return out;
    })
    .join('\n');
}

function gridToPlain(grid) {
  return grid.map((row) => row.map((c) => c.ch).join('')).join('\n');
}

const ANSI_COLORS = {
  '.': '\x1b[0m',
  t: '\x1b[36m',
  c: '\x1b[96m',
  g: '\x1b[97m',
  s: '\x1b[90m',
  m: '\x1b[37m',
  w: '\x1b[97m',
  d: '\x1b[34m',
  a: '\x1b[33m',
  r: '\x1b[91m',
  k: '\x1b[37m',
};

function gridToAnsi(grid) {
  return grid
    .map(
      (row) =>
        row.map((c) => `${ANSI_COLORS[c.tok] || ''}${c.ch}`).join('') + '\x1b[0m'
    )
    .join('\n');
}

export function buildAllFrames() {
  const TOTAL = 6;
  const gojentFrames = Array.from({ length: TOTAL }, (_, i) =>
    gridToHtml(renderGopherFrame(i, TOTAL, 'gojent'))
  );
  const alertFrames = Array.from({ length: TOTAL }, (_, i) =>
    gridToHtml(renderGopherFrame(i, TOTAL, 'alert'))
  );
  const coffeeFrames = Array.from({ length: TOTAL }, (_, i) =>
    gridToHtml(renderCoffeeFrame(i, TOTAL))
  );

  return {
    cols: COLS,
    rows: ROWS,
    modes: {
      gojent: gojentFrames,
      alert: alertFrames,
      'no-yaml': coffeeFrames,
    },
  };
}

if (process.argv.includes('--print')) {
  console.log('=== MODE: 00-Gojent (frame 2) ===');
  console.log(gridToAnsi(renderGopherFrame(2, 6, 'gojent')));
  console.log('\n=== MODE: rm -rf / (frame 1) ===');
  console.log(gridToAnsi(renderGopherFrame(1, 6, 'alert')));
  console.log('\n=== MODE: No YAML (frame 0) ===');
  console.log(gridToAnsi(renderCoffeeFrame(0, 6)));
  console.log('\n=== PLAIN SYMMETRY CHECK (00-Gojent) ===');
  console.log(gridToPlain(renderGopherFrame(2, 6, 'gojent')));
} else {
  const data = buildAllFrames();
  const output =
    `// Auto-generated by site/scripts/generate-ascii.mjs. Do not edit by hand.\n` +
    `export type HeroMode = 'gojent' | 'alert' | 'no-yaml';\n\n` +
    `export const ASCII_COLS = ${data.cols};\n` +
    `export const ASCII_ROWS = ${data.rows};\n\n` +
    `export const ASCII_FRAMES: Record<HeroMode, readonly string[]> = ${JSON.stringify(data.modes, null, 2)} as const;\n`;
  writeFileSync(OUT_FILE, output, 'utf8');
  console.log(
    `Generated ${OUT_FILE} (${Object.keys(data.modes).length} modes × ${data.modes.gojent.length} frames)`
  );
}
