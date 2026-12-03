import { existsSync, readdirSync, readFileSync, statSync } from 'node:fs';
import { dirname, join, relative, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';

const __dirname = dirname(fileURLToPath(import.meta.url));
const SITE_DIR = resolve(__dirname, '..');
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
