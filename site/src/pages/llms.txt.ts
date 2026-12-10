import type { APIRoute } from 'astro';
import {
  getDocMarkdownUrl,
  getDocUrl,
  getGroupedDocs,
  getPkgGoDevUrl,
} from '../lib/docs';

export const GET: APIRoute = async ({ site }) => {
  const base = (site?.toString() ?? 'https://gojent.com').replace(/\/+$/, '');
  const sections = await getGroupedDocs();

  const lines: string[] = [
    '# Gojent',
    '',
    '> A small, strongly typed, standard-library-first agent runtime for Go with one streaming-first execution loop, typed tools, provider-neutral messages, and fail-closed tool policies.',
    '',
    'Gojent has zero third-party dependencies in its root module (`core/agent`, `core/llm`, `core/tool`, `core/session`, `compaction`, `tools`, `providers/mockllm`). Model adapters (`providers/google`, `providers/openai`, `providers/anthropic`), durable stores (`stores/sqlite`, `stores/postgres`), the `mcp` client, and `telemetry` (OpenTelemetry GenAI instrumentation) live in independent child Go modules.',
    '',
    'Status: Pre-1.0 beta (`v0.x`). Minor releases before `v1.0.0` may introduce breaking changes; pin explicit module versions in `go.mod` and check `CHANGELOG.md`.',
    '',
  ];

  for (const section of sections) {
    lines.push(`## ${section.label}`, '');
    for (const doc of section.docs) {
      const htmlUrl = `${base}${getDocUrl(doc)}`;
      const mdUrl = `${base}${getDocMarkdownUrl(doc)}`;
      const pkgNote = doc.data.pkg ? ` · pkg: ${getPkgGoDevUrl(doc.data.pkg)}` : '';
      lines.push(
        `- [${doc.data.title}](${htmlUrl}) ([markdown](${mdUrl})): ${doc.data.description}${pkgNote}`
      );
    }
    lines.push('');
  }

  lines.push(
    '## Machine-Readable Endpoints',
    '',
    `- [Full Documentation Corpus](${base}/llms-full.txt): Concatenated canonical Markdown for all Gojent documentation pages.`,
    `- [Documentation Overview](${base}/docs): Human-readable documentation index.`,
    `- [Sitemap](${base}/sitemap-index.xml): XML sitemap for all HTML pages.`,
    `- [Go Package Reference](https://pkg.go.dev/github.com/ijaidev/gojent): Authoritative exported Go symbol reference on pkg.go.dev.`,
    `- [Source Repository](https://github.com/ijaidev/gojent): Apache-2.0 source code on GitHub.`,
    ''
  );

  return new Response(lines.join('\n'), {
    headers: {
      'Content-Type': 'text/plain; charset=utf-8',
    },
  });
};
