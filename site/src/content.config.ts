import { defineCollection, z } from 'astro:content';
import { glob } from 'astro/loaders';

const docs = defineCollection({
  loader: glob({ pattern: '**/*.{md,mdx}', base: '../docs' }),
  schema: z.object({
    title: z.string(),
    description: z.string(),
    section: z.enum(['start', 'core', 'modules', 'guides']),
    order: z.number(),
    pkg: z.string().optional(),
    draft: z.boolean().default(false),
  }),
});

export const collections = { docs };
