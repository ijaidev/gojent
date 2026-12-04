# site/AGENTS.md

Design tokens live in `site/src/styles/global.css`. Single-source docs (`docs/`), extensionless URLs, definition-first lead paragraphs, readable prose (`>=15px`, `<=75ch`), dark terminals, and no-UI-kit / no-shadow / no-gradient / no-purple rules are enforced by `just --justfile site/justfile check`.

## Visual restraint (Engineering Schematic)

- **Signal Amber (`--color-amber`)** is strictly reserved for fail-closed policy/approval gates (`Ask`/`Deny`), security boundaries, and destructive warnings—never use amber for decorative badges, feature highlights, or generic tags.
- **Flat hairline framing:** Use tonal surface steps (`canvas` / `surface` / `surface-2`) and `1px` hairlines (`border` / `border-strong`) with existing semantic tokens—no eyebrow/kicker labels above headings, no decorative `01 / 02 / 03` numbering, no decorative icons/pill-chip strips, no card-in-card grids duplicating the docs grid, and no marketing hype. Match sibling `h2` scale and placement.
- **Reference docs:** Keep Go snippets CI-verified via `just doc-check` and link to `https://pkg.go.dev/github.com/ijaidev/gojent` rather than duplicating godoc tables.
