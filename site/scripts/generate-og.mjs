import { deflateSync } from 'node:zlib';
import { writeFileSync, mkdirSync } from 'node:fs';
import { dirname, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';

const __dirname = dirname(fileURLToPath(import.meta.url));
const OUT_PATH = resolve(__dirname, '../public/og-default.png');

const WIDTH = 1200;
const HEIGHT = 630;

// Graphite Slate Engineering Schematic palette (DESIGN.md)
const C = {
  canvas: [0x0b, 0x0e, 0x12],
  surface: [0x12, 0x17, 0x1e],
  surface2: [0x17, 0x1e, 0x27],
  terminal: [0x07, 0x09, 0x0c],
  border: [0x20, 0x2a, 0x35],
  borderStrong: [0x31, 0x40, 0x50],
  ink: [0xee, 0xf3, 0xf8],
  ink2: [0xa9, 0xb6, 0xc5],
  ink3: [0x6c, 0x7c, 0x8e],
  teal: [0x2d, 0xd4, 0xbf],
  tealBright: [0x5e, 0xea, 0xd4],
  amber: [0xfb, 0xbf, 0x24],
};

// RGBA buffer
const buf = Buffer.alloc(WIDTH * HEIGHT * 4);

function setPixel(x, y, rgb, alpha = 255) {
  const ix = Math.round(x);
  const iy = Math.round(y);
  if (ix < 0 || ix >= WIDTH || iy < 0 || iy >= HEIGHT) return;
  const idx = (iy * WIDTH + ix) * 4;
  if (alpha >= 255) {
    buf[idx] = rgb[0];
    buf[idx + 1] = rgb[1];
    buf[idx + 2] = rgb[2];
    buf[idx + 3] = 255;
  } else if (alpha > 0) {
    const a = alpha / 255;
    const inv = 1 - a;
    buf[idx] = Math.round(rgb[0] * a + buf[idx] * inv);
    buf[idx + 1] = Math.round(rgb[1] * a + buf[idx + 1] * inv);
    buf[idx + 2] = Math.round(rgb[2] * a + buf[idx + 2] * inv);
    buf[idx + 3] = 255;
  }
}

function fillRect(x, y, w, h, rgb, alpha = 255) {
  const x0 = Math.max(0, Math.floor(x));
  const y0 = Math.max(0, Math.floor(y));
  const x1 = Math.min(WIDTH, Math.ceil(x + w));
  const y1 = Math.min(HEIGHT, Math.ceil(y + h));
  for (let py = y0; py < y1; py++) {
    for (let px = x0; px < x1; px++) {
      setPixel(px, py, rgb, alpha);
    }
  }
}

function strokeRect(x, y, w, h, thickness, rgb, alpha = 255) {
  fillRect(x, y, w, thickness, rgb, alpha);
  fillRect(x, y + h - thickness, w, thickness, rgb, alpha);
  fillRect(x, y, thickness, h, rgb, alpha);
  fillRect(x + w - thickness, y, thickness, h, rgb, alpha);
}

// 5x7 crisp bitmap font (ASCII uppercase, lowercase mapped or uppercase-only cleanly)
const FONT_5X7 = {
  A: ['01110', '10001', '10001', '11111', '10001', '10001', '10001'],
  B: ['11110', '10001', '10001', '11110', '10001', '10001', '11110'],
  C: ['01111', '10000', '10000', '10000', '10000', '10000', '01111'],
  D: ['11110', '10001', '10001', '10001', '10001', '10001', '11110'],
  E: ['11111', '10000', '10000', '11110', '10000', '10000', '11111'],
  F: ['11111', '10000', '10000', '11110', '10000', '10000', '10000'],
  G: ['01111', '10000', '10000', '10111', '10001', '10001', '01110'],
  H: ['10001', '10001', '10001', '11111', '10001', '10001', '10001'],
  I: ['01110', '00100', '00100', '00100', '00100', '00100', '01110'],
  J: ['00111', '00010', '00010', '00010', '10010', '10010', '01100'],
  K: ['10001', '10010', '10100', '11000', '10100', '10010', '10001'],
  L: ['10000', '10000', '10000', '10000', '10000', '10000', '11111'],
  M: ['10001', '11011', '10101', '10101', '10001', '10001', '10001'],
  N: ['10001', '11001', '10101', '10011', '10001', '10001', '10001'],
  O: ['01110', '10001', '10001', '10001', '10001', '10001', '01110'],
  P: ['11110', '10001', '10001', '11110', '10000', '10000', '10000'],
  Q: ['01110', '10001', '10001', '10001', '10101', '10010', '01101'],
  R: ['11110', '10001', '10001', '11110', '10100', '10010', '10001'],
  S: ['01111', '10000', '10000', '01110', '00001', '00001', '11110'],
  T: ['11111', '00100', '00100', '00100', '00100', '00100', '00100'],
  U: ['10001', '10001', '10001', '10001', '10001', '10001', '01110'],
  V: ['10001', '10001', '10001', '10001', '10001', '01010', '00100'],
  W: ['10001', '10001', '10001', '10101', '10101', '11011', '10001'],
  X: ['10001', '10001', '01010', '00100', '01010', '10001', '10001'],
  Y: ['10001', '10001', '01010', '00100', '00100', '00100', '00100'],
  Z: ['11111', '00001', '00010', '00100', '01000', '10000', '11111'],
  '0': ['01110', '10011', '10101', '10101', '11001', '10001', '01110'],
  '1': ['00100', '01100', '00100', '00100', '00100', '00100', '01110'],
  '2': ['01110', '10001', '00001', '00110', '01000', '10000', '11111'],
  '3': ['11110', '00001', '00001', '01110', '00001', '00001', '11110'],
  '4': ['00010', '00110', '01010', '10010', '11111', '00010', '00010'],
  '5': ['11111', '10000', '11110', '00001', '00001', '10001', '01110'],
  '6': ['01110', '10000', '10000', '11110', '10001', '10001', '01110'],
  '7': ['11111', '00001', '00010', '00100', '01000', '01000', '01000'],
  '8': ['01110', '10001', '10001', '01110', '10001', '10001', '01110'],
  '9': ['01110', '10001', '10001', '01111', '00001', '00001', '01110'],
  '.': ['00000', '00000', '00000', '00000', '00000', '00100', '00100'],
  ',': ['00000', '00000', '00000', '00000', '00100', '00100', '01000'],
  ':': ['00000', '00100', '00100', '00000', '00100', '00100', '00000'],
  '/': ['00001', '00010', '00010', '00100', '01000', '01000', '10000'],
  '-': ['00000', '00000', '00000', '11111', '00000', '00000', '00000'],
  '_': ['00000', '00000', '00000', '00000', '00000', '00000', '11111'],
  '@': ['01110', '10001', '10111', '10101', '10111', '10000', '01110'],
  '$': ['00100', '01111', '10100', '01110', '00101', '11110', '00100'],
  '>': ['10000', '01000', '00100', '00010', '00100', '01000', '10000'],
  '<': ['00001', '00010', '00100', '01000', '00100', '00010', '00001'],
  '[': ['01110', '01000', '01000', '01000', '01000', '01000', '01110'],
  ']': ['01110', '00010', '00010', '00010', '00010', '00010', '01110'],
  '|': ['00100', '00100', '00100', '00100', '00100', '00100', '00100'],
  '·': ['00000', '00000', '00000', '00100', '00000', '00000', '00000'],
  ' ': ['00000', '00000', '00000', '00000', '00000', '00000', '00000'],
};

function drawText(text, x, y, scale, rgb, letterSpacing = 1) {
  let cursorX = x;
  const upper = text.toUpperCase();
  for (const ch of upper) {
    const glyph = FONT_5X7[ch] ?? FONT_5X7[' '];
    for (let row = 0; row < 7; row++) {
      for (let col = 0; col < 5; col++) {
        if (glyph[row][col] === '1') {
          fillRect(cursorX + col * scale, y + row * scale, scale, scale, rgb);
        }
      }
    }
    cursorX += (5 + letterSpacing) * scale;
  }
  return cursorX;
}

function measureText(text, scale, letterSpacing = 1) {
  if (!text.length) return 0;
  return (text.length * (5 + letterSpacing) - letterSpacing) * scale;
}

// 1. Canvas background
fillRect(0, 0, WIDTH, HEIGHT, C.canvas);

// 2. Subtle engineering drafting ticks along outer margin
for (let gx = 48; gx <= WIDTH - 48; gx += 48) {
  fillRect(gx, 24, 1, 8, C.border);
  fillRect(gx, HEIGHT - 32, 1, 8, C.border);
}
for (let gy = 48; gy <= HEIGHT - 48; gy += 48) {
  fillRect(24, gy, 8, 1, C.border);
  fillRect(WIDTH - 32, gy, 8, 1, C.border);
}

// 3. Outer schematic frame
const fx = 56;
const fy = 52;
const fw = WIDTH - 112;
const fh = HEIGHT - 104;
fillRect(fx, fy, fw, fh, C.surface);
strokeRect(fx, fy, fw, fh, 2, C.border);

// Corner registration marks
fillRect(fx - 4, fy - 4, 10, 2, C.borderStrong);
fillRect(fx - 4, fy - 4, 2, 10, C.borderStrong);
fillRect(fx + fw - 6, fy - 4, 10, 2, C.borderStrong);
fillRect(fx + fw + 2, fy - 4, 2, 10, C.borderStrong);
fillRect(fx - 4, fy + fh + 2, 10, 2, C.borderStrong);
fillRect(fx - 4, fy + fh - 6, 2, 10, C.borderStrong);
fillRect(fx + fw - 6, fy + fh + 2, 10, 2, C.borderStrong);
fillRect(fx + fw + 2, fy + fh - 6, 2, 10, C.borderStrong);

// 4. Header bar inside card
const padX = fx + 48;
const topY = fy + 44;

// Geometric Gojent mark (48x48)
fillRect(padX, topY, 48, 48, C.canvas);
strokeRect(padX, topY, 48, 48, 2, C.borderStrong);
// Inner geometric G path
fillRect(padX + 12, topY + 12, 22, 4, C.teal);
fillRect(padX + 12, topY + 12, 4, 24, C.teal);
fillRect(padX + 12, topY + 32, 24, 4, C.teal);
fillRect(padX + 32, topY + 22, 4, 14, C.teal);
fillRect(padX + 22, topY + 22, 14, 4, C.teal);
fillRect(padX + 32, topY + 10, 6, 6, C.ink);

// Brand wordmark
drawText('GOJENT', padX + 68, topY + 10, 4, C.ink, 1.5);

// Domain on right
const domainText = 'GOJENT.COM';
const domainW = measureText(domainText, 3, 1.2);
drawText(domainText, fx + fw - 48 - domainW, topY + 14, 3, C.teal, 1.2);

// Divider hairline
fillRect(padX, topY + 72, fw - 96, 1, C.border);

// 5. Headline & subtitle
const titleY = topY + 102;
drawText('TYPED GO AGENT RUNTIME', padX, titleY, 6, C.ink, 1.3);
drawText('EXPLICIT CONTRACTS · ONE-WAY BOUNDARIES · FAIL-CLOSED', padX, titleY + 62, 2.5, C.ink2, 1.2);

// 6. Always-dark terminal frame with schematic pipeline
const termX = padX;
const termY = titleY + 114;
const termW = fw - 96;
const termH = 216;
fillRect(termX, termY, termW, termH, C.terminal);
strokeRect(termX, termY, termW, termH, 2, C.borderStrong);

// Terminal top bar
fillRect(termX + 2, termY + 2, termW - 4, 34, C.surface2);
fillRect(termX + 2, termY + 36, termW - 4, 1, C.border);
fillRect(termX + 18, termY + 15, 8, 8, C.borderStrong);
fillRect(termX + 32, termY + 15, 8, 8, C.borderStrong);
fillRect(termX + 46, termY + 15, 8, 8, C.teal);
drawText('RUNTIME SCHEMATIC · STDLIB CORE', termX + 70, termY + 12, 2, C.ink3, 1);

// Install line
drawText('$ GO GET GITHUB.COM/IJAIDEV/GOJENT@LATEST', termX + 24, termY + 58, 2.5, C.tealBright, 1);

// 4 module boxes in a crisp schematic row
const modules = [
  { name: 'CORE/AGENT', sub: 'LOOP', accent: C.teal },
  { name: 'CORE/LLM', sub: 'MODEL', accent: C.teal },
  { name: 'CORE/TOOL', sub: 'SCHEMA', accent: C.teal },
  { name: 'POLICY', sub: 'ASK/DENY', accent: C.amber },
];

const boxW = 216;
const boxH = 74;
const gap = 34;
const startBX = termX + 24;
const boxY = termY + 108;

modules.forEach((mod, i) => {
  const bx = startBX + i * (boxW + gap);
  fillRect(bx, boxY, boxW, boxH, C.surface);
  strokeRect(bx, boxY, boxW, boxH, 2, i === 3 ? C.amber : C.borderStrong);

  // Small status square inside box
  fillRect(bx + 14, boxY + 16, 8, 8, mod.accent);
  drawText(mod.name, bx + 30, boxY + 13, 2, C.ink, 1);
  drawText(mod.sub, bx + 30, boxY + 42, 2, mod.accent, 1);

  // Connector arrow to next box
  if (i < modules.length - 1) {
    const ax = bx + boxW;
    const ay = boxY + Math.floor(boxH / 2);
    fillRect(ax, ay - 1, gap - 6, 2, C.borderStrong);
    drawText('>', ax + gap - 14, ay - 7, 2, C.teal, 0);
  }
});

// Encode PNG (RGBA, colorType 6, bitDepth 8)
function crc32(bytes) {
  let c = 0xffffffff;
  for (let i = 0; i < bytes.length; i++) {
    c ^= bytes[i];
    for (let k = 0; k < 8; k++) {
      c = (c >>> 1) ^ (c & 1 ? 0xedb88320 : 0);
    }
  }
  return (c ^ 0xffffffff) >>> 0;
}

function pngChunk(type, data) {
  const typeBuf = Buffer.from(type, 'ascii');
  const lenBuf = Buffer.alloc(4);
  lenBuf.writeUInt32BE(data.length, 0);
  const crcBuf = Buffer.alloc(4);
  const combined = Buffer.concat([typeBuf, data]);
  crcBuf.writeUInt32BE(crc32(combined), 0);
  return Buffer.concat([lenBuf, typeBuf, data, crcBuf]);
}

const ihdr = Buffer.alloc(13);
ihdr.writeUInt32BE(WIDTH, 0);
ihdr.writeUInt32BE(HEIGHT, 4);
ihdr[8] = 8; // bit depth
ihdr[9] = 6; // RGBA
ihdr[10] = 0;
ihdr[11] = 0;
ihdr[12] = 0;

// Add filter byte 0 per scanline
const raw = Buffer.alloc((WIDTH * 4 + 1) * HEIGHT);
for (let y = 0; y < HEIGHT; y++) {
  const rowStart = y * (WIDTH * 4 + 1);
  raw[rowStart] = 0;
  buf.copy(raw, rowStart + 1, y * WIDTH * 4, (y + 1) * WIDTH * 4);
}

const idat = deflateSync(raw, { level: 9 });
const png = Buffer.concat([
  Buffer.from([137, 80, 78, 71, 13, 10, 26, 10]),
  pngChunk('IHDR', ihdr),
  pngChunk('IDAT', idat),
  pngChunk('IEND', Buffer.alloc(0)),
]);

mkdirSync(dirname(OUT_PATH), { recursive: true });
writeFileSync(OUT_PATH, png);
console.log(`Generated ${OUT_PATH} (${png.length} bytes, ${WIDTH}x${HEIGHT})`);
