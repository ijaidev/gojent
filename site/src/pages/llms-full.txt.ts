import type { APIRoute } from 'astro';
import {
  getDocMarkdownUrl,
  getDocUrl,
  getOrderedDocs,
  getPkgGoDevUrl,
  getSectionLabel,
  renderCanonicalMarkdown,
} from '../lib/docs';

export const GET: APIRoute = async ({ site }) => {
  const base = (site?.toString() ?? 'https://gojent.com').replace(/\/+$/, '');
  const docs = await getOrderedDocs();

  const header = [
    '# Gojent — Complete Documentation Corpus',
    '',
    '> Strongly typed, streaming-first Go agent runtime with zero third-party dependencies in the root module.',
    `> Index: ${base}/llms.txt`,
    `> Go Reference: https://pkg.go.dev/github.com/ijaidev/gojent`,
    '',
  ].join('\n');

  const chunks = docs.map((doc) => {
    const htmlUrl = `${base}${getDocUrl(doc)}`;
    const mdUrl = `${base}${getDocMarkdownUrl(doc)}`;
    const metaLines = [
      '---',
      `Source: ${htmlUrl}`,
      `Markdown: ${mdUrl}`,
      `Section: ${getSectionLabel(doc.data.section)}`,
      ...(doc.data.pkg ? [`Package: ${getPkgGoDevUrl(doc.data.pkg)}`] : []),
      '---',
      '',
    ];
    return `${metaLines.join('\n')}${renderCanonicalMarkdown(doc).trim()}\n`;
  });

  return new Response(`${header}\n${chunks.join('\n')}`, {
    headers: {
      'Content-Type': 'text/plain; charset=utf-8',
    },
  });
};
