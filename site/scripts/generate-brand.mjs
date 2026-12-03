import { deflateSync } from 'node:zlib';
import { writeFileSync } from 'node:fs';
import { dirname, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';
import { rasterizeLogoIntoRGBA, renderLogoSvg } from './brand-mark.mjs';

const __dirname = dirname(fileURLToPath(import.meta.url));
const PUBLIC_DIR = resolve(__dirname, '../public');

const crcTable = new Uint32Array(256);
for (let n = 0; n < 256; n++) {
  let c = n;
  for (let k = 0; k < 8; k++) {
    c = c & 1 ? 0xedb88320 ^ (c >>> 1) : c >>> 1;
  }
  crcTable[n] = c >>> 0;
}

function crc32(data) {
  let c = 0xffffffff;
  for (let i = 0; i < data.length; i++) {
    c = crcTable[(c ^ data[i]) & 0xff] ^ (c >>> 8);
  }
  return (c ^ 0xffffffff) >>> 0;
}

function pngChunk(type, data) {
  const len = Buffer.alloc(4);
  len.writeUInt32BE(data.length, 0);
  const typeBuf = Buffer.from(type, 'ascii');
  const crc = Buffer.alloc(4);
  crc.writeUInt32BE(crc32(Buffer.concat([typeBuf, data])), 0);
  return Buffer.concat([len, typeBuf, data, crc]);
}

function encodeRgbaPng(rgba, width, height) {
  const stride = width * 4;
  const raw = Buffer.alloc((stride + 1) * height);
  for (let y = 0; y < height; y++) {
    const rowStart = y * (stride + 1);
    raw[rowStart] = 0;
    rgba.copy(raw, rowStart + 1, y * stride, (y + 1) * stride);
  }
  const ihdr = Buffer.alloc(13);
  ihdr.writeUInt32BE(width, 0);
  ihdr.writeUInt32BE(height, 4);
  ihdr[8] = 8;
  ihdr[9] = 6; // RGBA
  return Buffer.concat([
    Buffer.from([137, 80, 78, 71, 13, 10, 26, 10]),
    pngChunk('IHDR', ihdr),
    pngChunk('IDAT', deflateSync(raw, { level: 9 })),
    pngChunk('IEND', Buffer.alloc(0)),
  ]);
}

function renderLogoPng(size, samples = 4) {
  const rgba = Buffer.alloc(size * size * 4);
  rasterizeLogoIntoRGBA(rgba, size, size, 0, 0, size, samples);
  return encodeRgbaPng(rgba, size, size);
}

function encodeIco(pngEntries) {
  const header = Buffer.alloc(6);
  header.writeUInt16LE(0, 0);
  header.writeUInt16LE(1, 2);
  header.writeUInt16LE(pngEntries.length, 4);

  const dirEntries = [];
  let offset = 6 + pngEntries.length * 16;
  for (const { size, png } of pngEntries) {
    const entry = Buffer.alloc(16);
    entry[0] = size >= 256 ? 0 : size;
    entry[1] = size >= 256 ? 0 : size;
    entry[2] = 0;
    entry[3] = 0;
    entry.writeUInt16LE(1, 4);
    entry.writeUInt16LE(32, 6);
    entry.writeUInt32LE(png.length, 8);
    entry.writeUInt32LE(offset, 12);
    dirEntries.push(entry);
    offset += png.length;
  }

  return Buffer.concat([header, ...dirEntries, ...pngEntries.map((e) => e.png)]);
}

// 1. Canonical favicon.svg (also imported by LogoMark.astro)
const svgPath = resolve(PUBLIC_DIR, 'favicon.svg');
writeFileSync(svgPath, renderLogoSvg(64), 'utf8');

// 2. Multi-size favicon.ico (16x16 + 32x32 PNG-in-ICO from identical geometry)
const icoPath = resolve(PUBLIC_DIR, 'favicon.ico');
const icoBuf = encodeIco([
  { size: 16, png: renderLogoPng(16, 6) },
  { size: 32, png: renderLogoPng(32, 5) },
]);
writeFileSync(icoPath, icoBuf);

// 3. Apple touch icon (180x180 PNG)
const touchPath = resolve(PUBLIC_DIR, 'apple-touch-icon.png');
const touchBuf = renderLogoPng(180, 4);
writeFileSync(touchPath, touchBuf);

console.log(
  `Generated unified brand assets: favicon.svg, favicon.ico (${icoBuf.length}B), apple-touch-icon.png (${touchBuf.length}B)`
);
