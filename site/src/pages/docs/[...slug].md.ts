import type { APIRoute, GetStaticPaths } from 'astro';
import {
  getOrderedDocs,
  normalizeDocSlug,
  renderCanonicalMarkdown,
  type DocEntry,
} from '../../lib/docs';

export const getStaticPaths: GetStaticPaths = async () => {
  const docs = await getOrderedDocs();
  return docs.map((entry) => ({
    params: { slug: normalizeDocSlug(entry.id) },
    props: { entry },
  }));
};

export const GET: APIRoute = ({ props }) => {
  const { entry } = props as { entry: DocEntry };
  return new Response(renderCanonicalMarkdown(entry), {
    headers: {
      'Content-Type': 'text/markdown; charset=utf-8',
    },
  });
};
