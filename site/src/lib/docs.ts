import { getCollection, type CollectionEntry } from 'astro:content';

export type DocEntry = CollectionEntry<'docs'>;
export type DocSectionId = DocEntry['data']['section'];

export interface DocSectionMeta {
  id: DocSectionId;
  label: string;
  description: string;
}

export const DOC_SECTIONS: readonly DocSectionMeta[] = [
  {
    id: 'start',
    label: 'Getting Started',
    description: 'Installation, zero-key mockllm quickstart, and first typed tools.',
  },
  {
    id: 'core',
    label: 'Core Runtime',
    description: 'Execution loop, canonical LLM contracts, typed tools, policies, compaction, and sessions.',
  },
  {
    id: 'modules',
    label: 'Modules',
    description: 'Model providers, durable stores, ready-made tools, MCP client, and OpenTelemetry instrumentation.',
  },
  {
    id: 'guides',
    label: 'Guides',
    description: 'Testing, observability, middleware seams, and production patterns.',
  },
] as const;

const SECTION_ORDER = new Map<DocSectionId, number>(
  DOC_SECTIONS.map((section, index) => [section.id, index])
);

const SECTION_LABELS = new Map<DocSectionId, string>(
  DOC_SECTIONS.map((section) => [section.id, section.label])
);

export function getSectionLabel(section: DocSectionId): string {
  return SECTION_LABELS.get(section) ?? section;
}

export function normalizeDocSlug(id: string): string {
  return id.replace(/\.(md|mdx)$/i, '').replace(/^\/+|\/+$/g, '');
}

export function getDocUrl(entryOrSlug: DocEntry | string): string {
  const slug =
    typeof entryOrSlug === 'string'
      ? normalizeDocSlug(entryOrSlug)
      : normalizeDocSlug(entryOrSlug.id);
  return `/docs/${slug}`;
}

export function getDocMarkdownUrl(entryOrSlug: DocEntry | string): string {
  return `${getDocUrl(entryOrSlug)}.md`;
}

export function getPkgGoDevUrl(pkg?: string): string {
  if (!pkg || pkg === '.') {
    return 'https://pkg.go.dev/github.com/ijaidev/gojent';
  }
  const cleanPkg = pkg.replace(/^\/+|\/+$/g, '');
  return `https://pkg.go.dev/github.com/ijaidev/gojent/${cleanPkg}`;
}

export async function getOrderedDocs(): Promise<DocEntry[]> {
  const entries = await getCollection('docs', ({ data }) => !data.draft);
  return [...entries].sort((a, b) => {
    const sectionDiff =
      (SECTION_ORDER.get(a.data.section) ?? 99) -
      (SECTION_ORDER.get(b.data.section) ?? 99);
    if (sectionDiff !== 0) return sectionDiff;

    const orderDiff = a.data.order - b.data.order;
    if (orderDiff !== 0) return orderDiff;

    return a.data.title.localeCompare(b.data.title);
  });
}

export interface GroupedDocsSection extends DocSectionMeta {
  docs: DocEntry[];
}

export async function getGroupedDocs(): Promise<GroupedDocsSection[]> {
  const docs = await getOrderedDocs();
  return DOC_SECTIONS.map((section) => ({
    ...section,
    docs: docs.filter((doc) => doc.data.section === section.id),
  })).filter((group) => group.docs.length > 0);
}

export function getPrevNextDocs(
  docs: DocEntry[],
  currentId: string
): { prev: DocEntry | null; next: DocEntry | null } {
  const currentSlug = normalizeDocSlug(currentId);
  const index = docs.findIndex((doc) => normalizeDocSlug(doc.id) === currentSlug);
  if (index === -1) {
    return { prev: null, next: null };
  }
  return {
    prev: index > 0 ? docs[index - 1] : null,
    next: index < docs.length - 1 ? docs[index + 1] : null,
  };
}

export function renderCanonicalMarkdown(entry: DocEntry): string {
  const body = (entry.body ?? '').trim();
  const hasLeadingH1 = /^#\s+/.test(body);
  const header = hasLeadingH1 ? '' : `# ${entry.data.title}\n\n`;
  return `${header}${body}\n`;
}
