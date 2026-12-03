---
name: Gojent
description: Engineering Schematic design system for gojent.com — a Go agent runtime landing and single-source documentation site.
colors:
  canvas-dark: "#0b0e12"
  surface-dark: "#12171e"
  surface-2-dark: "#171e27"
  terminal-dark: "#07090c"
  code-dark: "#0d1218"
  border-dark: "#202a35"
  border-strong-dark: "#314050"
  ink-dark: "#eef3f8"
  ink-2-dark: "#a9b6c5"
  ink-3-dark: "#6c7c8e"
  teal-dark: "#2dd4bf"
  teal-bright-dark: "#5eead4"
  amber-dark: "#fbbf24"
  canvas-light: "#f8f6f1"
  surface-light: "#ffffff"
  surface-2-light: "#efeae0"
  terminal-light: "#0d1117"
  code-light: "#fcfbf8"
  border-light: "#e0dad0"
  border-strong-light: "#c7bfb2"
  ink-light: "#12171d"
  ink-2-light: "#46515e"
  ink-3-light: "#75808d"
  teal-light: "#0f766e"
  teal-bright-light: "#0d9488"
  amber-light: "#b45309"
typography:
  display:
    fontFamily: "'Space Grotesk', ui-sans-serif, system-ui, sans-serif"
    fontSize: "3.5rem"
    fontWeight: 600
    lineHeight: 1.08
    letterSpacing: "-0.025em"
  headline:
    fontFamily: "'Space Grotesk', ui-sans-serif, system-ui, sans-serif"
    fontSize: "2rem"
    fontWeight: 600
    lineHeight: 1.2
    letterSpacing: "-0.02em"
  title:
    fontFamily: "'Space Grotesk', ui-sans-serif, system-ui, sans-serif"
    fontSize: "1.25rem"
    fontWeight: 600
    lineHeight: 1.35
    letterSpacing: "-0.01em"
  body:
    fontFamily: "'DM Sans', ui-sans-serif, system-ui, sans-serif"
    fontSize: "1rem"
    fontWeight: 400
    lineHeight: 1.68
    letterSpacing: "0em"
  code:
    fontFamily: "'JetBrains Mono', ui-monospace, SFMono-Regular, Menlo, monospace"
    fontSize: "0.875rem"
    fontWeight: 400
    lineHeight: 1.6
    letterSpacing: "0em"
rounded:
  none: "0px"
  sm: "4px"
  md: "6px"
  lg: "10px"
  full: "9999px"
spacing:
  xs: "4px"
  sm: "8px"
  md: "16px"
  lg: "24px"
  xl: "32px"
  2xl: "48px"
  3xl: "64px"
  4xl: "96px"
components:
  button-primary:
    backgroundColor: "{colors.teal-dark}"
    textColor: "{colors.canvas-dark}"
    rounded: "{rounded.md}"
    padding: "10px 18px"
  button-secondary:
    backgroundColor: "{colors.surface-dark}"
    textColor: "{colors.ink-dark}"
    rounded: "{rounded.md}"
    padding: "10px 18px"
  terminal-frame:
    backgroundColor: "{colors.terminal-dark}"
    textColor: "{colors.ink-dark}"
    rounded: "{rounded.lg}"
    padding: "20px 24px"
---

# Design System: Gojent

## Overview

**Creative North Star: "Engineering Schematic"**

`gojent.com` is the home and single-source documentation surface for Gojent, a Go agent runtime built around explicit contracts, one-way dependency boundaries, and fail-closed policies. Every visual decision mirrors that architecture: crisp structural hairlines, disciplined contrast, generous breathing room, and zero decorative noise.

The system scales intentionally across two modes while sharing identical top chrome, typography, and semantic tokens:

- **Landing surface (Persuade / Experience):** Anchored by a bold, Ghostty-density interactive ASCII centerpiece rendered directly on the page canvas (white ink on Graphite Slate dark; deep ink on Warm Drafting Paper light; no enclosing card), surrounded by crisp engineering typography and clear module boundaries.
- **Documentation surface (Read):** Calm, ultra-readable long-form precision where typography, code legibility, and clear section rhythm let engineers scan contracts and examples without visual fatigue.

**Key Characteristics:**
- Two calibrated themes sharing identical structure: **Graphite Slate** (dark mode) and **Warm Drafting Paper** (light mode).
- Always-dark terminal containers (`terminal-dark` / `terminal-light`) so ASCII diagrams and CLI output glow cleanly in both light and dark modes.
- Hairline 1px borders and tonal surface steps rather than drop-shadow elevation, SaaS blobs, or gradient decoration.
- Strict color discipline: **Gojent Teal** for primary interactive identity; **Signal Amber** strictly reserved for fail-closed policy/approval gates, `Ask`/`Deny`, and destructive warnings.

## Colors

A high-contrast, low-glare engineering palette: cool graphite surfaces in dark mode and warm archival drafting paper in light mode, unified by Gojent Teal and Signal Amber.

### Primary
- **Gojent Teal (Dark)** (`#2dd4bf`, bright `#5eead4`): Primary links, active navigation indicators, primary action buttons, focus rings, and live status markers on Graphite Slate.
- **Gojent Teal (Light)** (`#0f766e`, bright `#0d9488`): High-contrast primary links, active indicators, and primary actions on Warm Drafting Paper.

### Secondary (Signal & Fail-Closed States)
- **Signal Amber (Dark)** (`#fbbf24`) and **Signal Amber (Light)** (`#b45309`): Strictly reserved for fail-closed policy and approval gates (`Ask` / `Deny`), security boundary callouts, and destructive warnings. Never used for decorative badges, marketing highlights, or generic tags.

### Neutral (Graphite Slate — Dark Mode)
- **Canvas** (`#0b0e12`): Page background.
- **Surface** (`#12171e`): Primary elevated panel, navigation bar, and sidebar background.
- **Surface-2** (`#171e27`): Recessed callouts, hover states, and table headers.
- **Terminal** (`#07090c`): Dedicated frame for the Ghostty-grade ASCII centerpiece and CLI transcripts.
- **Code** (`#0d1218`): Fenced code blocks and inline code backgrounds.
- **Border** (`#202a35`): Standard 1px hairline structural dividers.
- **Strong Border** (`#314050`): Interactive borders, focused controls, and active schematic frames.
- **Ink** (`#eef3f8`): Primary headings and high-emphasis body copy.
- **Ink-2** (`#a9b6c5`): Standard prose and secondary descriptions.
- **Ink-3** (`#6c7c8e`): Muted metadata, captions, and inactive labels.

### Neutral (Warm Drafting Paper — Light Mode)
- **Canvas** (`#f8f6f1`): Warm paper page background.
- **Surface** (`#ffffff`): Crisp white content panels and sticky top chrome.
- **Surface-2** (`#efeae0`): Warm recessed tint for hover states, table headers, and callout fills.
- **Terminal** (`#0d1117`): Stays dark in light mode so ASCII art and ANSI-style telemetry stay crisp.
- **Code** (`#fcfbf8`): Subtle off-paper background for Go code blocks.
- **Border** (`#e0dad0`): Standard 1px structural hairline.
- **Strong Border** (`#c7bfb2`): Focused control borders and schematic callout frames.
- **Ink** (`#12171d`): Primary headings and high-contrast ink.
- **Ink-2** (`#46515e`): Long-form prose and secondary text.
- **Ink-3** (`#75808d`): Muted timestamps, breadcrumbs, and subtle labels.

### Named Rules
**The Signal Amber Rule.** Signal Amber (`#fbbf24` dark / `#b45309` light) is reserved exclusively for fail-closed policy gates, `Ask`/`Deny` semantics, and destructive warnings. Using amber as generic accent decoration violates the visual grammar.

**The Always-Dark Terminal Rule.** Terminal frames (`#07090c` dark / `#0d1117` light) remain dark regardless of active site theme so ASCII diagrams, terminal recordings, and CLI output maintain full contrast.

## Typography

**Display Font:** Space Grotesk (`'Space Grotesk', ui-sans-serif, system-ui, sans-serif`)
**Body Font:** DM Sans (`'DM Sans', ui-sans-serif, system-ui, sans-serif`)
**Mono Font:** JetBrains Mono (`'JetBrains Mono', ui-monospace, SFMono-Regular, Menlo, monospace`)

**Character:** Space Grotesk brings geometric precision to headings without coldness; DM Sans sustains long-form technical reading at generous line heights; JetBrains Mono keeps Go import paths, struct tags, and ASCII diagrams razor-sharp.

### Hierarchy
- **Display** (600, `clamp(2.25rem, 4.5vw, 3.5rem)`, line-height `1.08`, tracking `-0.025em`): Landing hero headline only.
- **Headline** (600, `clamp(1.5rem, 2.5vw, 2rem)`, line-height `1.2`, tracking `-0.02em`): Page titles (`h1` on docs) and major landing section headings (`h2`).
- **Title** (600, `1.25rem`, line-height `1.35`, tracking `-0.01em`): Documentation `h2`/`h3` subsections and architectural block titles.
- **Body** (400, `0.9375rem`–`1rem` / `15px–16px`, line-height `1.65–1.7`): All long-form documentation and narrative copy, constrained to a `68ch` maximum measure.
- **Code / Mono** (400, `0.8125rem`–`0.875rem` / `13px–14px`, line-height `1.6`): Go code blocks, package import paths, struct tags, CLI invocations, and ASCII art.
- **Label / UI** (500, `0.8125rem`–`0.875rem` / `13px–14px`, line-height `1.4`): Navigation links, buttons, table headers, and metadata.

### Named Rules
**The Readable Measure Rule.** Prose paragraphs must run at `15px–16px` (`0.9375rem–1rem`) with `1.65–1.7` line height and never exceed `~68ch` width. Cramped `10px–12px` body text is explicitly forbidden.

**The Honest Mono Rule.** Use JetBrains Mono only for code, package paths, struct tags, CLI commands, tabular numbers, and ASCII schematics—never as decorative styling on prose headings or marketing slogans.

## Layout

The site runs on a unified 1200px–1280px structural frame with shared top chrome across landing and documentation routes:

- **Top Chrome:** Identical single-row header (`56px–64px` height, `1px solid border` bottom hairline) with wordmark, primary nav (`Docs`, `Architecture`, `Reference`, `GitHub`), Pagefind search trigger, and theme toggle.
- **Landing Rhythm:** Generous vertical breathing room (`64px–96px` between major sections; `24px–32px` inside groups). Asymmetric and schematic layouts replace repetitive card grids.
- **Documentation Rhythm:** Three-column desktop grid when space allows (left collapsible section nav `240px–260px`, center `68ch` reading column with generous horizontal padding, right "On this page" anchor rail `200px–220px`), collapsing cleanly on tablet and mobile without horizontal overflow.
- **Heading Spacing:** Always maintain more space above a section heading (`2em–2.5em`) than below it (`0.6em–0.85em`) so headings visually bind to the content they introduce.

## Elevation & Depth

This system is **flat by default** and uses **tonal layering plus 1px hairline borders** (`border` and `border-strong`) instead of drop shadows.

- **Canvas → Surface → Surface-2:** Step depth through subtle surface contrast (`#0b0e12` → `#12171e` → `#171e27` in dark; `#f8f6f1` → `#ffffff` → `#efeae0` in light) framed by `1px` borders.
- **Focus & Interactive Depth:** Keyboard focus uses a crisp `2px` outline in Gojent Teal (`2px` offset), never blurred colored halos.

## Shapes

- **Corners:** Tight, architectural radii (`6px` for buttons, inputs, and inline badges; `10px` for code blocks, callouts, and terminal frames; `0px` for full-bleed schematic dividers).
- **Hairline Frames:** Panels and code containers use `1px solid` borders (`border`, upgrading to `border-strong` on hover/focus).
- **Browser Surfaces:** Theme `::selection`, `:focus-visible`, custom scrollbars, `text-underline-offset: 0.2em`, and `font-variant-numeric: tabular-nums` on telemetry/benchmarks from the palette so browser-native details match the schematic.

## Components

### Buttons
- **Primary:** Solid Gojent Teal fill with inverse canvas ink, `6px` radius, `10px 18px` padding, `500` weight. Hover shifts to `teal-bright`.
- **Secondary / Ghost:** Transparent or `surface` fill with `1px solid border` (shifts to `border-strong` on hover), `6px` radius, `10px 18px` padding.

### Code Blocks & Terminal Frames
- **Code Blocks:** `code` background (`#0d1218` dark / `#fcfbf8` light), `1px solid border`, `10px` radius, `16px 20px` padding, dual-theme Shiki syntax tokens, and a compact top-right copy trigger (`>= 44px` hit target or accessible padding).
- **Terminal / ASCII Centerpiece:** Always uses `terminal` background (`#07090c` dark / `#0d1117` light), `1px solid border-strong`, `10px` radius, crisp `JetBrains Mono` line height (`1.25–1.35` for box-drawing continuity) with horizontal scroll protection on narrow viewports.

### Callouts (Policy & Architecture Notes)
- **Standard / Info Note:** `surface` background, full `1px solid border` (never a one-sided thick accent stripe on a rounded box), leading inline icon and bold title.
- **Fail-Closed / Security Warning:** `surface` background, `1px solid` border tinted with Signal Amber, leading Signal Amber icon and explicit gate label (`Ask`, `Deny`, or `Warning`).

### Navigation & Search
- **Header & Sidebar Links:** Crisp `14px` DM Sans, subtle `surface-2` active pill (`6px` radius) or `teal` active text indicator.
- **Search Trigger:** Keyboard-accessible button (`/` or `⌘K`) opening Pagefind search results styled with `surface` and `border-strong`.

## Do's and Don'ts

### Do
- **Do** keep `15px–16px` (`0.9375rem–1rem`) body prose at `1.65–1.7` line-height inside a `~68ch` measure.
- **Do** use identical top chrome, tokens, and theme switching across the landing page and every documentation page.
- **Do** reserve Signal Amber strictly for fail-closed policy/approval gates, `Ask`/`Deny`, and destructive warnings.
- **Do** keep terminal frames dark in both light and dark modes so ASCII art and CLI output stay crisp.
- **Do** write zero-dependency vanilla/Tailwind CSS + Astro components rather than pulling in third-party UI kits.

### Don't
- **Don't** use purple gradients, glowing SaaS blobs, gradient text, or decorative background noise.
- **Don't** add eyebrow/kicker labels above headings, decorative `01 / 02 / 03` section numbers, or uniform icon+heading+text card grids.
- **Don't** place a thick one-sided colored bar down the edge of a rounded callout box; use a full hairline border and leading icon/label.
- **Don't** ship cramped `10px–12px` body text or wide unmeasured prose columns (`> 75ch`).
- **Don't** pull in third-party UI component libraries (Bootstrap, DaisyUI, MUI, Chakra, shadcn kits).

## SEO, AEO & Single-Source Architecture

- **Clean extensionless URLs:** `trailingSlash: 'never'` and `build.format: 'directory'` so every route resolves cleanly without `.html` extensions (e.g. `/docs/getting-started`, `/docs/core/agent`).
- **Definition-first lead paragraphs:** Every documentation page must begin directly after the `h1` with a concise, self-contained 1–3 sentence definition paragraph that answers "what is this and when do you use it?" for both engineers and answer engines.
- **AI-readable endpoints:** Ship `/llms.txt` (curated index with descriptions and links), `/llms-full.txt` (concatenated canonical corpus), and raw `.md` mirrors for documentation pages.
- **Single canonical corpus in `docs/`:** All documentation Markdown lives once under `docs/` at the repository root and is consumed directly by Astro Content Collections—never duplicate docs prose inside `site/src/pages/`.
- **CI-verified Go snippets & `pkg.go.dev`:** Reference or embed real Go code verified by `go test`/`go build` in CI rather than maintaining uncompiled snippets; link to `https://pkg.go.dev/github.com/ijaidev/gojent` for exhaustive exported symbol references instead of duplicating godoc tables.
