# AGENTS.md

Root `AGENTS.md` applies. This file covers both `docs/` (canonical single-source documentation) and `site/` (the `gojent.com` Astro + Tailwind CSS v4 static site).

## Required reads before editing `docs/` or `site/`

1. Read `site/DESIGN.md` first—it is the strict source of truth for typography, Graphite Slate / Warm Drafting Paper hex tokens, Signal Amber policy semantics, spacing, and SEO/AEO rules.
2. Explicitly read the relevant nested skills under `site/.agents/skills/` before authoring or reviewing pages, styles, or copy (nested skills are not auto-discovered from repo root):
   - `site/.agents/skills/impeccable/SKILL.md` (craft floor, visual restraint, layout discipline)
   - `site/.agents/skills/astro/SKILL.md` (Astro static build, content collections, MDX)
   - `site/.agents/skills/tailwind-design-system/SKILL.md` (Tailwind v4 `@theme` and token layering)
   - `site/.agents/skills/web-design-guidelines/SKILL.md` (accessibility and web UI review)
   - `site/.agents/skills/ai-seo/SKILL.md` (AEO, definition-first structure, `/llms.txt`)
   - `site/.agents/skills/web-quality-audit/SKILL.md` (performance, Core Web Vitals, SEO/a11y checks)

## Commands

From `site/` (or `just --justfile site/justfile <recipe>` from repo root):
- Install deps: `just install` (`npm ci`)
- Dev server: `just dev`
- Build + Pagefind index: `just build` (`astro build && npx pagefind --site dist`)
- Type/template check + build: `just check`

## Rules & invariants

- **Single-source docs:** Write all documentation Markdown once in `docs/`. Never duplicate documentation prose inside `site/src/pages/`.
- **Clean URLs & AEO:** Keep `trailingSlash: 'never'` and `build.format: 'directory'` (zero `.html` URLs). Lead every doc page after `h1` with a concise definition-first paragraph; maintain `/llms.txt`, `/llms-full.txt`, and `.md` mirrors.
- **Verified code & symbols:** Use CI-verified Go snippets rather than hand-copied drift, and link to `pkg.go.dev` for exhaustive symbol reference.
- **Design boundaries:** Keep `site/src/styles/global.css` aligned with `site/DESIGN.md`. Never install third-party UI kits, add purple gradients or SaaS blobs, drop prose below `15px`, or use Signal Amber outside fail-closed policy/approval gates (`Ask`/`Deny`) and destructive warnings.
- **Do not hand-edit `site/.agents/skills/` or `site/skills-lock.json`:** Update nested skills only via `npx skills`.
