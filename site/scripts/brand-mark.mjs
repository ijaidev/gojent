// Single source of truth for the Gojent A1 "00-Go Visor" brand mark (64x64 space).
// Used to generate favicon.svg, favicon.ico, apple-touch-icon.png, and og-default.png.

export const BRAND_COLORS = {
  bg: [0x0b, 0x0e, 0x12],
  border: [0x31, 0x40, 0x50],
  ink: [0xee, 0xf3, 0xf8],
  ink3: [0x6c, 0x7c, 0x8e],
  teal: [0x2d, 0xd4, 0xbf],
  glint: [0xa7, 0xf3, 0xd0],
};

export function renderLogoSvg(size = 64) {
  return `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 64 64" width="${size}" height="${size}" fill="none">
  <rect x="2" y="2" width="60" height="60" rx="14" fill="#0b0e12" stroke="#314050" stroke-width="2.5"/>
  <circle cx="19" cy="18.5" r="5.5" fill="#eef3f8"/>
  <circle cx="45" cy="18.5" r="5.5" fill="#eef3f8"/>
  <circle cx="19" cy="18.5" r="2.2" fill="#0b0e12"/>
  <circle cx="45" cy="18.5" r="2.2" fill="#0b0e12"/>
  <path d="M15 29C15 20.5 22 15.5 32 15.5C42 15.5 49 20.5 49 29V43.5C49 48.2 45.2 52 40.5 52H23.5C18.8 52 15 48.2 15 43.5V29Z" fill="#eef3f8"/>
  <rect x="13" y="24.5" width="16.5" height="10.5" rx="3.2" fill="#0b0e12"/>
  <rect x="34.5" y="24.5" width="16.5" height="10.5" rx="3.2" fill="#0b0e12"/>
  <rect x="28.5" y="27.5" width="7" height="3.8" rx="1" fill="#0b0e12"/>
  <rect x="16" y="27.5" width="10.5" height="4.2" rx="1.8" fill="#2dd4bf"/>
  <rect x="37.5" y="27.5" width="10.5" height="4.2" rx="1.8" fill="#2dd4bf"/>
  <path d="M18.2 27.5H20.8L19.4 31.7H16.8L18.2 27.5Z" fill="#a7f3d0" opacity="0.85"/>
  <path d="M39.7 27.5H42.3L40.9 31.7H38.3L39.7 27.5Z" fill="#a7f3d0" opacity="0.85"/>
  <rect x="28" y="38.5" width="8" height="4" rx="2" fill="#0b0e12"/>
  <rect x="28.6" y="43.5" width="2.8" height="4.2" rx="0.9" fill="#6c7c8e"/>
  <rect x="32.6" y="43.5" width="2.8" height="4.2" rx="0.9" fill="#6c7c8e"/>
</svg>
`;
}

function inCircle(x, y, cx, cy, r) {
  const dx = x - cx;
  const dy = y - cy;
  return dx * dx + dy * dy <= r * r;
}

function inRoundedRect(x, y, rx0, ry0, w, h, r) {
  if (x < rx0 || x > rx0 + w || y < ry0 || y > ry0 + h) return false;
  const cx = rx0 + w / 2;
  const cy = ry0 + h / 2;
  const dx = Math.max(0, Math.abs(x - cx) - (w / 2 - r));
  const dy = Math.max(0, Math.abs(y - cy) - (h / 2 - r));
  return dx * dx + dy * dy <= r * r;
}

function inHead(x, y) {
  if (x < 15 || x > 49 || y < 15.5 || y > 52) return false;
  if (y < 29) {
    // Upper dome ellipse matching M15 29 C15 20.5 22 15.5 32 15.5 C42 15.5 49 20.5 49 29
    const nx = (x - 32) / 17;
    const ny = (y - 29) / 13.5;
    return nx * nx + ny * ny <= 1;
  }
  return inRoundedRect(x, y, 15, 20, 34, 32, 8.5);
}

function inSlantedStripe(x, y, xTopLeft, width, yTop, yBot, slant) {
  if (y < yTop || y > yBot) return false;
  const t = (y - yTop) / (yBot - yTop);
  const left = xTopLeft - t * slant;
  return x >= left && x <= left + width;
}

function samplePoint(x, y) {
  // Outer rounded badge: rect x=2..62 y=2..62 rx=14 with stroke-width 2.5 (outer 0.75..63.25)
  const inOuter = inRoundedRect(x, y, 0.75, 0.75, 62.5, 62.5, 15.25);
  if (!inOuter) return [0, 0, 0, 0];

  const inInner = inRoundedRect(x, y, 3.25, 3.25, 57.5, 57.5, 12.75);
  if (!inInner) return [...BRAND_COLORS.border, 255];

  let r = BRAND_COLORS.bg[0];
  let g = BRAND_COLORS.bg[1];
  let b = BRAND_COLORS.bg[2];

  // Ears
  if (inCircle(x, y, 19, 18.5, 5.5) || inCircle(x, y, 45, 18.5, 5.5)) {
    [r, g, b] = BRAND_COLORS.ink;
  }
  if (inCircle(x, y, 19, 18.5, 2.2) || inCircle(x, y, 45, 18.5, 2.2)) {
    [r, g, b] = BRAND_COLORS.bg;
  }

  // Head silhouette
  if (inHead(x, y)) {
    [r, g, b] = BRAND_COLORS.ink;
  }

  // Tactical sunglasses frame + bridge
  if (
    inRoundedRect(x, y, 13, 24.5, 16.5, 10.5, 3.2) ||
    inRoundedRect(x, y, 34.5, 24.5, 16.5, 10.5, 3.2) ||
    inRoundedRect(x, y, 28.5, 27.5, 7, 3.8, 1)
  ) {
    [r, g, b] = BRAND_COLORS.bg;
  }

  // Teal visor lenses + subtle diagonal glint
  const inLeftLens = inRoundedRect(x, y, 16, 27.5, 10.5, 4.2, 1.8);
  const inRightLens = inRoundedRect(x, y, 37.5, 27.5, 10.5, 4.2, 1.8);
  if (inLeftLens || inRightLens) {
    [r, g, b] = BRAND_COLORS.teal;
    if (
      (inLeftLens && inSlantedStripe(x, y, 18.2, 2.6, 27.5, 31.7, 1.4)) ||
      (inRightLens && inSlantedStripe(x, y, 39.7, 2.6, 27.5, 31.7, 1.4))
    ) {
      r = Math.round(BRAND_COLORS.glint[0] * 0.85 + r * 0.15);
      g = Math.round(BRAND_COLORS.glint[1] * 0.85 + g * 0.15);
      b = Math.round(BRAND_COLORS.glint[2] * 0.85 + b * 0.15);
    }
  }

  // Nose + twin buck teeth
  if (inRoundedRect(x, y, 28, 38.5, 8, 4, 2)) {
    [r, g, b] = BRAND_COLORS.bg;
  }
  if (
    inRoundedRect(x, y, 28.6, 43.5, 2.8, 4.2, 0.9) ||
    inRoundedRect(x, y, 32.6, 43.5, 2.8, 4.2, 0.9)
  ) {
    [r, g, b] = BRAND_COLORS.ink3;
  }

  return [r, g, b, 255];
}

// Rasterizes the A1 mark with 4x4 supersampling into an RGBA buffer.
export function rasterizeLogoIntoRGBA(buf, bufWidth, bufHeight, dstX, dstY, size, samples = 4) {
  const total = samples * samples;
  for (let py = 0; py < size; py++) {
    const outY = Math.round(dstY + py);
    if (outY < 0 || outY >= bufHeight) continue;
    for (let px = 0; px < size; px++) {
      const outX = Math.round(dstX + px);
      if (outX < 0 || outX >= bufWidth) continue;

      let rr = 0;
      let gg = 0;
      let bb = 0;
      let aa = 0;
      for (let sy = 0; sy < samples; sy++) {
        const v = ((py + (sy + 0.5) / samples) / size) * 64;
        for (let sx = 0; sx < samples; sx++) {
          const u = ((px + (sx + 0.5) / samples) / size) * 64;
          const [sr, sg, sb, sa] = samplePoint(u, v);
          if (sa > 0) {
            const w = sa / 255;
            rr += sr * w;
            gg += sg * w;
            bb += sb * w;
            aa += sa;
          }
        }
      }

      const avgA = Math.round(aa / total);
      if (avgA === 0) continue;
      const weightSum = aa / 255;
      const srcR = Math.round(rr / weightSum);
      const srcG = Math.round(gg / weightSum);
      const srcB = Math.round(bb / weightSum);

      const idx = (outY * bufWidth + outX) * 4;
      const dstA = buf[idx + 3];
      if (dstA === 0 || avgA >= 255) {
        buf[idx] = srcR;
        buf[idx + 1] = srcG;
        buf[idx + 2] = srcB;
        buf[idx + 3] = avgA;
      } else {
        const a = avgA / 255;
        const inv = 1 - a;
        buf[idx] = Math.round(srcR * a + buf[idx] * inv);
        buf[idx + 1] = Math.round(srcG * a + buf[idx + 1] * inv);
        buf[idx + 2] = Math.round(srcB * a + buf[idx + 2] * inv);
        buf[idx + 3] = Math.min(255, Math.round(avgA + dstA * inv));
      }
    }
  }
}
