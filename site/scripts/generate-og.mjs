import { execFileSync } from 'node:child_process';
import { existsSync, mkdirSync, mkdtempSync, rmSync, statSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { dirname, join, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';
import { renderLogoSvg } from './brand-mark.mjs';

const __dirname = dirname(fileURLToPath(import.meta.url));
const OUT_PATH = resolve(__dirname, '../public/og-default.png');

const WIDTH = 1200;
const HEIGHT = 630;

function findChromeBinary() {
  const candidates = [
    process.env.CHROME_PATH,
    'google-chrome',
    'google-chrome-stable',
    'chromium',
    'chromium-browser',
    '/Applications/Google Chrome.app/Contents/MacOS/Google Chrome',
    '/Applications/Chromium.app/Contents/MacOS/Chromium',
  ].filter(Boolean);

  for (const bin of candidates) {
    if (bin.startsWith('/')) {
      if (existsSync(bin)) return bin;
      continue;
    }
    try {
      const resolved = execFileSync('which', [bin], {
        encoding: 'utf8',
        stdio: ['ignore', 'pipe', 'ignore'],
      }).trim();
      if (resolved) return resolved;
    } catch {
      // Try next candidate
    }
  }
  throw new Error(
    'Could not find Chrome/Chromium binary. Install Google Chrome/Chromium or set CHROME_PATH.'
  );
}

// Deterministic Ghostty-density SDF ASCII renderer matching HeroAscii.astro (A1 "00-Go Visor" mascot)
function buildAsciiScript() {
  return `
    (() => {
      const canvas = document.getElementById('mascot');
      const ctx = canvas.getContext('2d');
      const W = 480;
      const H = 390;
      const DPR = 2;
      canvas.width = W * DPR;
      canvas.height = H * DPR;
      ctx.setTransform(DPR, 0, 0, DPR, 0, 0);

      const COLS = 66;
      const ROWS = 30;
      const CHAR_RATIO = 0.59;
      const SCALE_X = (COLS * CHAR_RATIO) / ROWS;

      function sdCircle(x, y, cx, cy, r) {
        return Math.hypot(x - cx, y - cy) - r;
      }

      function sdRoundedBox(x, y, cx, cy, hx, hy, r) {
        const qx = Math.abs(x - cx) - hx + r;
        const qy = Math.abs(y - cy) - hy + r;
        return Math.hypot(Math.max(qx, 0), Math.max(qy, 0)) + Math.min(Math.max(qx, qy), 0) - r;
      }

      function sdHead(x, y) {
        const topDome = sdCircle(x * 0.92, (y + 0.08) * 1.14, 0, 0, 0.51);
        const lowerBox = sdRoundedBox(x, y - 0.16, 0, 0, 0.52, 0.41, 0.24);
        const k = 0.12;
        const h = Math.max(k - Math.abs(topDome - lowerBox), 0) / k;
        return Math.min(topDome, lowerBox) - h * h * k * 0.25;
      }

      function sdMascot(x, y) {
        const head = sdHead(x, y);
        const leftEar = sdCircle(x, y, -0.42, -0.45, 0.185);
        const rightEar = sdCircle(x, y, 0.42, -0.45, 0.185);
        return Math.min(head, leftEar, rightEar);
      }

      const AURA_STRONG = ['+', '=', '*', '=', '+', 'x', ':', '='];
      const AURA_SOFT = ['+', ':', '~', '-', '·', '+', ':', '-'];

      function render() {
        ctx.clearRect(0, 0, W, H);
        const cellW = W / COLS;
        const cellH = H / ROWS;
        const fontSize = Math.min(cellH * 0.96, (cellW / CHAR_RATIO) * 0.96);
        const gridW = cellW * COLS;
        const gridH = cellH * ROWS;
        const offsetX = (W - gridW) / 2;
        const offsetY = (H - gridH) / 2;

        ctx.font = '600 ' + fontSize.toFixed(2) + 'px "JetBrains Mono", ui-monospace, Menlo, monospace';
        ctx.textAlign = 'center';
        ctx.textBaseline = 'middle';

        for (let row = 0; row < ROWS; row++) {
          const y = ((row + 0.5) / ROWS) * 2 - 1;
          const py = offsetY + (row + 0.5) * cellH;
          for (let col = 0; col < COLS; col++) {
            const x = (((col + 0.5) / COLS) * 2 - 1) * SCALE_X;
            const px = offsetX + (col + 0.5) * cellW;

            const d = sdMascot(x, y);
            const innerEarD = Math.min(
              sdCircle(x, y, -0.42, -0.45, 0.082),
              sdCircle(x, y, 0.42, -0.45, 0.082)
            );
            const frameL = sdRoundedBox(x, y, -0.245, -0.06, 0.205, 0.145, 0.055);
            const frameR = sdRoundedBox(x, y, 0.245, -0.06, 0.205, 0.145, 0.055);
            const bridge = sdRoundedBox(x, y, 0, -0.07, 0.085, 0.042, 0.02);
            const frameD = Math.min(frameL, frameR, bridge);
            const noseD = sdRoundedBox(x, y, 0, 0.22, 0.105, 0.052, 0.042);
            const toothD = Math.min(
              sdRoundedBox(x, y, -0.062, 0.365, 0.032, 0.06, 0.012),
              sdRoundedBox(x, y, 0.062, 0.365, 0.032, 0.06, 0.012)
            );
            const lensL = sdRoundedBox(x, y, -0.245, -0.06, 0.125, 0.064, 0.028);
            const lensR = sdRoundedBox(x, y, 0.245, -0.06, 0.125, 0.064, 0.028);

            let ch = '';
            let color = '#eef3f8';
            let alpha = 1;

            if (lensL < 0 || lensR < 0) {
              const localX = lensL < 0 ? x + 0.245 : x - 0.245;
              const diag = localX + (y + 0.06) * 0.72 + 0.045;
              const isGlint = Math.abs(diag) < 0.042;
              if (isGlint) {
                ch = '/';
                color = '#ccfbf1';
              } else {
                ch = lensL < -0.024 || lensR < -0.024 ? '#' : '=';
                color = '#2dd4bf';
              }
            } else if (frameD < 0 || innerEarD < 0 || noseD < 0) {
              continue;
            } else if (toothD < 0) {
              ch = toothD < -0.014 ? '@' : '#';
              color = '#7b8c9f';
            } else if (d < 0) {
              const edgeDist = Math.min(-d, frameD, innerEarD, noseD);
              if (edgeDist > 0.062) {
                ch = '$';
                color = '#eef3f8';
              } else if (edgeDist > 0.032) {
                ch = '@';
                color = '#eef3f8';
              } else if (edgeDist > 0.012) {
                ch = '%';
                color = '#a9b6c5';
              } else {
                ch = '·';
                color = '#6c7c8e';
              }
            } else {
              const angle = Math.atan2(y, x);
              const wave = Math.sin(angle * 4 - 0.35) * 0.014;
              const ringDist = Math.abs(d - (0.145 + wave));
              const outerShimmer = Math.abs(d - (0.235 - wave));

              if (ringDist < 0.045) {
                const idx = Math.abs(Math.floor((angle * 4 + col * 0.35 + row * 0.35 + 100) * 1.4));
                ch = AURA_STRONG[idx % AURA_STRONG.length];
                color = '#2dd4bf';
                alpha = 0.7;
              } else if (outerShimmer < 0.024) {
                const pulseMask = Math.sin(angle * 6 + 0.5);
                if (pulseMask > -0.1) {
                  const idx = Math.abs(Math.floor((angle * 3 + col * 0.25 + 100) * 1.2));
                  ch = AURA_SOFT[idx % AURA_SOFT.length];
                  color = '#148f82';
                  alpha = 0.48;
                }
              }
            }

            if (!ch) continue;
            ctx.globalAlpha = alpha;
            ctx.fillStyle = color;
            ctx.fillText(ch, px, py);
          }
        }
        ctx.globalAlpha = 1;
      }

      if (document.fonts && document.fonts.ready) {
        document.fonts.ready.then(render);
      } else {
        render();
      }
    })();
  `;
}

function buildHtml() {
  const logoSvg = renderLogoSvg(40).trim();

  return `<!doctype html>
<html lang="en">
<head>
  <meta charset="utf-8" />
  <link rel="preconnect" href="https://fonts.googleapis.com" />
  <link rel="preconnect" href="https://fonts.gstatic.com" crossorigin />
  <link
    href="https://fonts.googleapis.com/css2?family=DM+Sans:opsz,wght@9..40,400;9..40,500&family=JetBrains+Mono:wght@400;500;600&family=Space+Grotesk:wght@600;700&display=swap"
    rel="stylesheet"
  />
  <style>
    *, *::before, *::after {
      box-sizing: border-box;
      margin: 0;
      padding: 0;
    }

    html, body {
      width: ${WIDTH}px;
      height: ${HEIGHT}px;
      overflow: hidden;
      background: #0b0e12;
      color: #eef3f8;
      -webkit-font-smoothing: antialiased;
      text-rendering: geometricPrecision;
    }

    .card {
      position: relative;
      width: ${WIDTH}px;
      height: ${HEIGHT}px;
      background:
        radial-gradient(640px 520px at 78% 45%, rgba(45, 212, 191, 0.068) 0%, rgba(11, 14, 18, 0) 68%),
        #0b0e12;
      display: flex;
      flex-direction: column;
      justify-content: space-between;
      padding: 60px 76px 52px;
    }

    /* Subtle schematic corner registration marks */
    .reg {
      position: absolute;
      width: 14px;
      height: 14px;
      pointer-events: none;
    }
    .reg::before, .reg::after {
      content: '';
      position: absolute;
      background: #283543;
    }
    .reg-tl { top: 26px; left: 26px; }
    .reg-tl::before { top: 0; left: 0; width: 14px; height: 1px; }
    .reg-tl::after  { top: 0; left: 0; width: 1px; height: 14px; }

    .reg-tr { top: 26px; right: 26px; }
    .reg-tr::before { top: 0; right: 0; width: 14px; height: 1px; }
    .reg-tr::after  { top: 0; right: 0; width: 1px; height: 14px; }

    .reg-bl { bottom: 26px; left: 26px; }
    .reg-bl::before { bottom: 0; left: 0; width: 14px; height: 1px; }
    .reg-bl::after  { bottom: 0; left: 0; width: 1px; height: 14px; }

    .reg-br { bottom: 26px; right: 26px; }
    .reg-br::before { bottom: 0; right: 0; width: 14px; height: 1px; }
    .reg-br::after  { bottom: 0; right: 0; width: 1px; height: 14px; }

    /* Asymmetric editorial split */
    .main {
      display: flex;
      align-items: center;
      justify-content: space-between;
      gap: 24px;
      flex: 1;
      min-height: 0;
    }

    .copy {
      display: flex;
      flex-direction: column;
      justify-content: space-between;
      height: 100%;
      max-width: 610px;
      padding: 4px 0 18px;
    }

    .brand {
      display: inline-flex;
      align-items: center;
      gap: 14px;
    }

    .brand svg {
      display: block;
      width: 40px;
      height: 40px;
      flex-shrink: 0;
    }

    .wordmark {
      font-family: 'Space Grotesk', system-ui, sans-serif;
      font-size: 28px;
      font-weight: 600;
      letter-spacing: -0.025em;
      color: #eef3f8;
      line-height: 1;
    }

    .headline-block {
      margin-top: auto;
      margin-bottom: auto;
      padding-top: 10px;
    }

    h1 {
      font-family: 'Space Grotesk', system-ui, sans-serif;
      font-size: 68px;
      font-weight: 600;
      line-height: 1.04;
      letter-spacing: -0.032em;
      color: #eef3f8;
    }

    h1 .accent-dot {
      color: #2dd4bf;
    }

    .subline {
      margin-top: 22px;
      font-family: 'DM Sans', system-ui, sans-serif;
      font-size: 23px;
      font-weight: 400;
      line-height: 1.45;
      color: #a9b6c5;
      white-space: nowrap;
    }

    .visual {
      display: flex;
      align-items: center;
      justify-content: center;
      width: 480px;
      height: 390px;
      flex-shrink: 0;
      margin-right: -24px;
      margin-top: -6px;
    }

    #mascot {
      width: 480px;
      height: 390px;
      display: block;
    }

    /* Minimal hairline footer rail */
    .footer {
      display: flex;
      align-items: center;
      justify-content: space-between;
      border-top: 1px solid #202a35;
      padding-top: 20px;
    }

    .domain {
      font-family: 'JetBrains Mono', ui-monospace, monospace;
      font-size: 20px;
      font-weight: 500;
      letter-spacing: -0.01em;
      color: #2dd4bf;
    }

    .meta {
      font-family: 'JetBrains Mono', ui-monospace, monospace;
      font-size: 17px;
      font-weight: 400;
      color: #8494a6;
      display: inline-flex;
      align-items: center;
      gap: 14px;
    }

    .meta-sep {
      color: #314050;
    }
  </style>
</head>
<body>
  <div class="card">
    <span class="reg reg-tl"></span>
    <span class="reg reg-tr"></span>
    <span class="reg reg-bl"></span>
    <span class="reg reg-br"></span>

    <div class="main">
      <div class="copy">
        <div class="brand">
          ${logoSvg}
          <span class="wordmark">gojent</span>
        </div>

        <div class="headline-block">
          <h1>Agents as<br />ordinary Go code<span class="accent-dot">.</span></h1>
          <p class="subline">Stdlib-only core. Typed tools. Fail-closed policies.</p>
        </div>
      </div>

      <div class="visual">
        <canvas id="mascot" width="960" height="780"></canvas>
      </div>
    </div>

    <div class="footer">
      <span class="domain">gojent.com</span>
      <span class="meta">
        <span>github.com/ijaidev/gojent</span>
        <span class="meta-sep">/</span>
        <span>Apache-2.0</span>
      </span>
    </div>
  </div>
  <script>${buildAsciiScript()}</script>
</body>
</html>`;
}

const chromeBin = findChromeBinary();
const workDir = mkdtempSync(join(tmpdir(), 'gojent-og-'));
const htmlPath = join(workDir, 'og.html');

try {
  writeFileSync(htmlPath, buildHtml(), 'utf8');
  mkdirSync(dirname(OUT_PATH), { recursive: true });

  execFileSync(
    chromeBin,
    [
      '--headless=new',
      '--no-sandbox',
      '--disable-setuid-sandbox',
      '--disable-dev-shm-usage',
      '--disable-gpu',
      '--hide-scrollbars',
      '--force-device-scale-factor=1',
      `--window-size=${WIDTH},${HEIGHT}`,
      '--virtual-time-budget=6000',
      `--screenshot=${OUT_PATH}`,
      `file://${htmlPath}`,
    ],
    { stdio: ['ignore', 'pipe', 'pipe'] }
  );

  const bytes = statSync(OUT_PATH).size;
  console.log(`Generated ${OUT_PATH} (${bytes} bytes, ${WIDTH}x${HEIGHT})`);
} finally {
  rmSync(workDir, { recursive: true, force: true });
}
