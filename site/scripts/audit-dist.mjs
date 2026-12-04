import { existsSync, readdirSync, readFileSync, statSync } from 'node:fs';
import { dirname, join, relative, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';

const __dirname = dirname(fileURLToPath(import.meta.url));
const SITE_DIR = resolve(__dirname, '..');
const SRC_DIR = resolve(SITE_DIR, 'src');
const DIST_DIR = resolve(SITE_DIR, 'dist');
const DOCS_SRC_DIR = resolve(SITE_DIR, '../docs');

const failures = [];

function fail(msg) {
  failures.push(msg);
}

function walkFiles(dir, extFilter = null) {
  if (!existsSync(dir)) return [];
  const results = [];
  for (const entry of readdirSync(dir)) {
    const full = join(dir, entry);
    const st = statSync(full);
    if (st.isDirectory()) {
      results.push(...walkFiles(full, extFilter));
    } else if (!extFilter || extFilter(full)) {
      results.push(full);
    }
  }
  return results;
}

if (!existsSync(DIST_DIR)) {
  console.error(`FAIL: dist directory does not exist at ${DIST_DIR}`);
  process.exit(1);
}

// 1. Required root/output files
const requiredFiles = [
  'sitemap-index.xml',
  'robots.txt',
  'llms.txt',
  'llms-full.txt',
  'og-default.png',
  '_headers',
  'pagefind/pagefind.js',
];

for (const rel of requiredFiles) {
  const full = join(DIST_DIR, rel);
  if (!existsSync(full)) {
    fail(`Missing required build artifact: dist/${rel}`);
  } else if (statSync(full).size === 0) {
    fail(`Required build artifact is empty: dist/${rel}`);
  }
}

const wranglerConfigPath = join(SITE_DIR, 'wrangler.jsonc');
if (!existsSync(wranglerConfigPath)) {
  fail('Missing required Cloudflare static assets config: site/wrangler.jsonc');
} else {
  const wranglerConfig = readFileSync(wranglerConfigPath, 'utf8');
  if (!wranglerConfig.includes('"drop-trailing-slash"')) {
    fail('site/wrangler.jsonc must set assets.html_handling to "drop-trailing-slash"');
  }
}

// 1b. Source & design-system invariants (single-source docs, URL config, no UI kits/purple gradients, tokens)
const astroConfigPath = join(SITE_DIR, 'astro.config.mjs');
if (!existsSync(astroConfigPath)) {
  fail('Missing site/astro.config.mjs');
} else {
  const astroConfig = readFileSync(astroConfigPath, 'utf8');
  if (!/trailingSlash:\s*['"]never['"]/.test(astroConfig)) {
    fail("site/astro.config.mjs must set trailingSlash: 'never'");
  }
  if (!/format:\s*['"]directory['"]/.test(astroConfig)) {
    fail("site/astro.config.mjs must set build.format: 'directory'");
  }
}

const pageMarkdownFiles = walkFiles(join(SRC_DIR, 'pages'), (f) => /\.(md|mdx)$/i.test(f));
for (const mdFile of pageMarkdownFiles) {
  fail(`Duplicate doc prose under site/src/pages: ${relative(SITE_DIR, mdFile)} (single-source docs live in ../docs/)`);
}

const pkgJsonPath = join(SITE_DIR, 'package.json');
if (existsSync(pkgJsonPath)) {
  const pkg = JSON.parse(readFileSync(pkgJsonPath, 'utf8'));
  const allDeps = { ...(pkg.dependencies ?? {}), ...(pkg.devDependencies ?? {}) };
  const bannedUIKits = [
    'bootstrap',
    'daisyui',
    '@mui/',
    '@chakra-ui/',
    'shadcn',
    'antd',
    '@radix-ui/',
    '@headlessui/',
    'flowbite',
    'mantine',
    'primevue',
    'vuetify',
  ];
  for (const dep of Object.keys(allDeps)) {
    if (bannedUIKits.some((b) => dep === b || dep.startsWith(b))) {
      fail(`site/package.json includes banned third-party UI kit "${dep}"`);
    }
  }
}

const bannedStyleRe =
  /\b(?:from|via|to)-(?:purple|violet|fuchsia|indigo)-\d+|\bbg-clip-text\b|\b(?:shadow-(?:sm|md|lg|xl|2xl)|drop-shadow-[^\s"'`]+|bg-gradient-[^\s"'`]+|bg-linear-[^\s"'`]+)/i;
for (const srcFile of walkFiles(SRC_DIR, (f) => /\.(astro|css|ts|tsx|js|jsx|html)$/i.test(f))) {
  const srcText = readFileSync(srcFile, 'utf8');
  const m = srcText.match(bannedStyleRe);
  if (m) {
    fail(`${relative(SITE_DIR, srcFile)}: forbidden decorative style "${m[0]}" (flat 1px hairlines only; no drop shadows, gradients, or purple accents)`);
  }
}

function hexLuminance(hex) {
  const h = hex.replace('#', '');
  const r = parseInt(h.slice(0, 2), 16) / 255;
  const g = parseInt(h.slice(2, 4), 16) / 255;
  const b = parseInt(h.slice(4, 6), 16) / 255;
  const lin = (c) => (c <= 0.03928 ? c / 12.92 : ((c + 0.055) / 1.055) ** 2.4);
  return 0.2126 * lin(r) + 0.7152 * lin(g) + 0.0722 * lin(b);
}

const globalCssPath = join(SRC_DIR, 'styles', 'global.css');
if (!existsSync(globalCssPath)) {
  fail('Missing site/src/styles/global.css');
} else {
  const css = readFileSync(globalCssPath, 'utf8');
  const requiredTokens = [
    '--color-canvas',
    '--color-surface',
    '--color-surface-2',
    '--color-terminal',
    '--color-code',
    '--color-border',
    '--color-border-strong',
    '--color-ink',
    '--color-ink-2',
    '--color-ink-3',
    '--color-teal',
    '--color-teal-bright',
    '--color-amber',
  ];
  for (const tok of requiredTokens) {
    if (!css.includes(`${tok}:`)) {
      fail(`site/src/styles/global.css missing required design token "${tok}"`);
    }
  }
  for (const font of ['Space Grotesk', 'DM Sans', 'JetBrains Mono']) {
    if (!css.includes(font)) {
      fail(`site/src/styles/global.css missing required typography family "${font}"`);
    }
  }
  const terminalMatches = [...css.matchAll(/--color-terminal:\s*(#[0-9a-fA-F]{6})\b/g)];
  if (terminalMatches.length < 2) {
    fail('site/src/styles/global.css must define --color-terminal hex values for both light and dark themes');
  }
  for (const [, hex] of terminalMatches) {
    if (hexLuminance(hex) >= 0.05) {
      fail(`site/src/styles/global.css --color-terminal (${hex}) must stay dark in all themes`);
    }
  }
  const proseBlock = css.match(/\.prose-gojent\s*\{([^}]*)\}/);
  if (!proseBlock) {
    fail('site/src/styles/global.css missing .prose-gojent container rule');
  } else {
    const measureMatch = proseBlock[1].match(/max-width:\s*(\d+(?:\.\d+)?)ch/);
    if (!measureMatch || Number(measureMatch[1]) > 75) {
      fail('site/src/styles/global.css .prose-gojent must enforce readable measure (max-width <= 75ch)');
    }
    const fontSizeMatch = proseBlock[1].match(/font-size:\s*(\d+(?:\.\d+)?)(rem|px)/);
    if (!fontSizeMatch) {
      fail('site/src/styles/global.css .prose-gojent must set an explicit font-size (>= 15px / 0.9375rem)');
    } else {
      const px = fontSizeMatch[2] === 'rem' ? Number(fontSizeMatch[1]) * 16 : Number(fontSizeMatch[1]);
      if (px < 15) {
        fail(`site/src/styles/global.css .prose-gojent font-size (${fontSizeMatch[1]}${fontSizeMatch[2]}) must be >= 15px`);
      }
    }
  }
}

// 2. Audit all HTML files
const htmlFiles = walkFiles(DIST_DIR, (f) => f.endsWith('.html'));
if (htmlFiles.length === 0) {
  fail('No HTML files found in dist/');
}

const forbiddenTrackers = [
  'googletagmanager',
  'google-analytics',
  'plausible.io',
  'posthog.com',
  'cdn.segment.com',
  'segment.io',
];

const leakedPaths = ['/root/', '/Users/'];

for (const htmlFile of htmlFiles) {
  const relPath = relative(DIST_DIR, htmlFile);
  const html = readFileSync(htmlFile, 'utf8');

  // Metadata checks
  if (!/<title>[^<]+<\/title>/i.test(html)) {
    fail(`${relPath}: missing non-empty <title>`);
  }
  if (!/<meta[^>]+name=["']description["'][^>]+content=["'][^"']+["'][^>]*>/i.test(html)) {
    fail(`${relPath}: missing <meta name="description">`);
  }
  const canonicalMatch = html.match(/<link[^>]+rel=["']canonical["'][^>]+href=["']([^"']+)["'][^>]*>/i)
    ?? html.match(/<link[^>]+href=["']([^"']+)["'][^>]+rel=["']canonical["'][^>]*>/i);
  if (!canonicalMatch) {
    fail(`${relPath}: missing <link rel="canonical">`);
  } else {
    const canonicalHref = canonicalMatch[1];
    if (/\.html(?:$|[?#])/i.test(canonicalHref)) {
      fail(`${relPath}: canonical URL contains .html (${canonicalHref})`);
    }
    try {
      const u = new URL(canonicalHref);
      if (u.pathname !== '/' && u.pathname.endsWith('/')) {
        fail(`${relPath}: canonical URL has trailing slash (${canonicalHref})`);
      }
    } catch {
      fail(`${relPath}: invalid canonical URL (${canonicalHref})`);
    }
  }

  if (!/<meta[^>]+property=["']og:image["'][^>]+content=["'][^"']+["'][^>]*>/i.test(html)) {
    fail(`${relPath}: missing og:image meta tag`);
  }
  if (!/<script[^>]+type=["']application\/ld\+json["'][^>]*>/i.test(html)) {
    fail(`${relPath}: missing application/ld+json structured data`);
  }

  // Check internal <a href> links for .html and verify they resolve in dist/
  const hrefRegex = /<a\b[^>]*\bhref=["']([^"']+)["'][^>]*>/gi;
  let match;
  while ((match = hrefRegex.exec(html)) !== null) {
    const href = match[1];
    const isInternal =
      href.startsWith('/') ||
      href.startsWith('https://gojent.com') ||
      href.startsWith('http://gojent.com');
    if (!isInternal) continue;
    if (/\.html(?:$|[?#])/i.test(href)) {
      fail(`${relPath}: internal link contains .html (${href})`);
      continue;
    }

    let pathname = href;
    if (pathname.startsWith('https://gojent.com') || pathname.startsWith('http://gojent.com')) {
      pathname = new URL(pathname).pathname;
    } else {
      pathname = pathname.split(/[?#]/)[0];
    }
    if (!pathname || pathname === '/') {
      if (!existsSync(join(DIST_DIR, 'index.html'))) {
        fail(`${relPath}: internal link target missing in dist/ (${href})`);
      }
      continue;
    }

    const cleanRel = pathname.replace(/^\/+|\/+$/g, '');
    const asDirectFile = join(DIST_DIR, cleanRel);
    const asDirIndex = join(DIST_DIR, cleanRel, 'index.html');
    const directExists = existsSync(asDirectFile) && statSync(asDirectFile).isFile();
    const indexExists = existsSync(asDirIndex) && statSync(asDirIndex).isFile();
    if (!directExists && !indexExists) {
      fail(`${relPath}: broken internal link "${href}" (expected dist/${cleanRel} or dist/${cleanRel}/index.html)`);
    }
  }

  // Trackers & leaked local paths
  const lowerHtml = html.toLowerCase();
  for (const tracker of forbiddenTrackers) {
    if (lowerHtml.includes(tracker)) {
      fail(`${relPath}: contains forbidden analytics tracker token "${tracker}"`);
    }
  }
  for (const leaked of leakedPaths) {
    if (html.includes(leaked)) {
      fail(`${relPath}: contains leaked local filesystem path "${leaked}"`);
    }
  }

  // Doc page checks: matching .md mirror + JS-free readability
  const isDocPage =
    relPath.startsWith('docs/') &&
    relPath !== 'docs/index.html' &&
    relPath.endsWith('/index.html');

  if (isDocPage) {
    const docSlug = relPath.slice('docs/'.length, -'/index.html'.length);
    const mdMirrorPath = join(DIST_DIR, 'docs', `${docSlug}.md`);
    if (!existsSync(mdMirrorPath)) {
      fail(`${relPath}: missing matching Markdown mirror at dist/docs/${docSlug}.md`);
    } else if (readFileSync(mdMirrorPath, 'utf8').trim().length < 20) {
      fail(`dist/docs/${docSlug}.md: Markdown mirror is unexpectedly empty`);
    }

    if (!/<main\b[^>]*>/i.test(html)) {
      fail(`${relPath}: missing <main> landmark`);
    }
    if (!/<h1\b[^>]*>[\s\S]+?<\/h1>/i.test(html)) {
      fail(`${relPath}: missing non-empty <h1>`);
    } else {
      const leadMatch = html.match(/<h1\b[^>]*>[\s\S]*?<\/h1>\s*<([a-z0-9]+)\b[^>]*>([\s\S]*?)<\/\1>/i);
      if (!leadMatch || leadMatch[1].toLowerCase() !== 'p') {
        fail(`${relPath}: doc page must begin immediately after <h1> with a definition-first <p> paragraph`);
      } else {
        const leadText = leadMatch[2].replace(/<[^>]+>/g, ' ').replace(/\s+/g, ' ').trim();
        if (leadText.length < 40) {
          fail(`${relPath}: definition-first paragraph after <h1> is too short (${leadText.length} chars)`);
        }
      }
    }

    const mainMatch = html.match(/<main\b[^>]*>([\s\S]*?)<\/main>/i);
    if (!mainMatch) {
      fail(`${relPath}: could not extract <main> body for JS-free readability check`);
    } else {
      const proseOnly = mainMatch[1]
        .replace(/<script\b[^>]*>[\s\S]*?<\/script>/gi, ' ')
        .replace(/<style\b[^>]*>[\s\S]*?<\/style>/gi, ' ')
        .replace(/<[^>]+>/g, ' ')
        .replace(/\s+/g, ' ')
        .trim();
      if (proseOnly.length < 100) {
        fail(`${relPath}: <main> has insufficient JS-free readable prose (${proseOnly.length} chars)`);
      }
    }
  }
}

// 3. Verify every non-draft source doc in ../docs has HTML + .md output
const srcDocFiles = walkFiles(DOCS_SRC_DIR, (f) => /\.(md|mdx)$/i.test(f));
for (const srcFile of srcDocFiles) {
  const raw = readFileSync(srcFile, 'utf8');
  if (/^draft:\s*true\b/m.test(raw)) continue;
  const slug = relative(DOCS_SRC_DIR, srcFile).replace(/\.(md|mdx)$/i, '');
  const htmlOut = join(DIST_DIR, 'docs', slug, 'index.html');
  const mdOut = join(DIST_DIR, 'docs', `${slug}.md`);
  if (!existsSync(htmlOut)) {
    fail(`Source doc ${slug} missing HTML build output at dist/docs/${slug}/index.html`);
  }
  if (!existsSync(mdOut)) {
    fail(`Source doc ${slug} missing Markdown mirror at dist/docs/${slug}.md`);
  }
}

if (failures.length > 0) {
  console.error(`Audit failed with ${failures.length} error(s):`);
  for (const err of failures) {
    console.error(`  - ${err}`);
  }
  process.exit(1);
}

console.log(
  `Audit passed: ${htmlFiles.length} HTML page(s), ${srcDocFiles.length} doc source(s), and all SEO/AEO/Cloudflare artifacts verified.`
);
