package main

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func writeFile(t *testing.T, root, rel, content string) {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", rel, err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", rel, err)
	}
}

func TestRunDetectsPendingRootAndSubmoduleReleases(t *testing.T) {
	root := t.TempDir()

	writeFile(t, root, "go.mod", "module github.com/ijaidev/gojent\n\ngo 1.25.5\n")
	writeFile(t, root, "CHANGELOG.md", `# Changelog

## [Unreleased]

## [0.6.0] - 2026-12-09

### Added

- New root feature.

## [0.5.0] - 2026-12-08

### Added

- Existing root feature.

[Unreleased]: https://github.com/ijaidev/gojent/compare/v0.6.0...HEAD
[0.6.0]: https://github.com/ijaidev/gojent/releases/tag/v0.6.0
[0.5.0]: https://github.com/ijaidev/gojent/releases/tag/v0.5.0
`)

	writeFile(t, root, "telemetry/go.mod", `module github.com/ijaidev/gojent/telemetry

go 1.25.5

require (
	github.com/ijaidev/gojent v0.5.0
)
`)
	writeFile(t, root, "telemetry/CHANGELOG.md", `# Changelog

## [Unreleased]

## [0.2.0-rc.1] - 2026-12-09

### Added

- Prerelease metric.

## [0.1.0] - 2026-12-08

### Added

- Initial telemetry release.

[Unreleased]: https://github.com/ijaidev/gojent/compare/telemetry/v0.2.0-rc.1...HEAD
[0.2.0-rc.1]: https://github.com/ijaidev/gojent/releases/tag/telemetry/v0.2.0-rc.1
[0.1.0]: https://github.com/ijaidev/gojent/releases/tag/telemetry/v0.1.0
`)

	// Examples modules are ignored and do not require changelogs.
	writeFile(t, root, "examples/google/go.mod", "module github.com/ijaidev/gojent/examples/google\n\ngo 1.25.5\n")

	// Unreleased brand-new module with no dated sections or tags is valid.
	writeFile(t, root, "mcp/go.mod", "module github.com/ijaidev/gojent/mcp\n\ngo 1.25.5\n")
	writeFile(t, root, "mcp/CHANGELOG.md", "# Changelog\n\n## [Unreleased]\n\n- Upcoming work.\n")

	pending, violations, err := run(root, []string{"v0.5.0", "telemetry/v0.1.0"})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if len(violations) != 0 {
		t.Fatalf("unexpected violations: %v", violations)
	}

	want := []pendingRelease{
		{
			Dir:        ".",
			ModulePath: "github.com/ijaidev/gojent",
			Tag:        "v0.6.0",
			Version:    "0.6.0",
			Changelog:  "CHANGELOG.md",
			Latest:     true,
			Prerelease: false,
		},
		{
			Dir:        "telemetry",
			ModulePath: "github.com/ijaidev/gojent/telemetry",
			Tag:        "telemetry/v0.2.0-rc.1",
			Version:    "0.2.0-rc.1",
			Changelog:  "telemetry/CHANGELOG.md",
			Latest:     false,
			Prerelease: true,
		},
	}
	if !reflect.DeepEqual(pending, want) {
		t.Fatalf("pending = %#v, want %#v", pending, want)
	}
}

func TestRunRejectsInvalidChangelogsAndUnreleasedDeps(t *testing.T) {
	tests := []struct {
		name       string
		setup      func(t *testing.T, root string)
		tags       []string
		wantSubstr string
	}{
		{
			name: "missing changelog for releasable module",
			setup: func(t *testing.T, root string) {
				writeFile(t, root, "go.mod", "module github.com/ijaidev/gojent\n")
			},
			wantSubstr: "missing CHANGELOG.md",
		},
		{
			name: "submodule requires unreleased root version",
			setup: func(t *testing.T, root string) {
				writeFile(t, root, "go.mod", "module github.com/ijaidev/gojent\n")
				writeFile(t, root, "CHANGELOG.md", "# Changelog\n\n## [Unreleased]\n")
				writeFile(t, root, "mcp/go.mod", "module github.com/ijaidev/gojent/mcp\n\nrequire github.com/ijaidev/gojent v0.6.0\n")
				writeFile(t, root, "mcp/CHANGELOG.md", `# Changelog

## [Unreleased]

## [0.1.0] - 2026-12-09

### Added

- Initial release.

[Unreleased]: https://github.com/ijaidev/gojent/compare/mcp/v0.1.0...HEAD
[0.1.0]: https://github.com/ijaidev/gojent/releases/tag/mcp/v0.1.0
`)
			},
			tags:       []string{"v0.5.0"},
			wantSubstr: `whose git tag "v0.6.0" does not exist yet`,
		},
		{
			name: "pending version lower than latest tag",
			setup: func(t *testing.T, root string) {
				writeFile(t, root, "go.mod", "module github.com/ijaidev/gojent\n")
				writeFile(t, root, "CHANGELOG.md", `# Changelog

## [Unreleased]

## [0.4.1] - 2026-12-09

### Fixed

- Patch.

## [0.4.0] - 2026-12-08

### Added

- Base.

[Unreleased]: https://github.com/ijaidev/gojent/compare/v0.4.1...HEAD
[0.4.1]: https://github.com/ijaidev/gojent/releases/tag/v0.4.1
[0.4.0]: https://github.com/ijaidev/gojent/releases/tag/v0.4.0
`)
			},
			tags:       []string{"v0.4.0", "v0.5.0"},
			wantSubstr: `must be strictly newer than latest git tag "v0.5.0"`,
		},
		{
			name: "older untagged changelog section",
			setup: func(t *testing.T, root string) {
				writeFile(t, root, "go.mod", "module github.com/ijaidev/gojent\n")
				writeFile(t, root, "CHANGELOG.md", `# Changelog

## [Unreleased]

## [0.6.0] - 2026-12-09

### Added

- Latest.

## [0.5.1] - 2026-12-09

### Fixed

- Forgot to tag.

[Unreleased]: https://github.com/ijaidev/gojent/compare/v0.6.0...HEAD
[0.6.0]: https://github.com/ijaidev/gojent/releases/tag/v0.6.0
[0.5.1]: https://github.com/ijaidev/gojent/releases/tag/v0.5.1
`)
			},
			tags:       []string{"v0.5.0"},
			wantSubstr: `older changelog version 0.5.1 has no git tag "v0.5.1"`,
		},
		{
			name: "wrong unreleased compare link",
			setup: func(t *testing.T, root string) {
				writeFile(t, root, "go.mod", "module github.com/ijaidev/gojent\n")
				writeFile(t, root, "CHANGELOG.md", `# Changelog

## [Unreleased]

## [0.6.0] - 2026-12-09

### Added

- New.

[Unreleased]: https://github.com/ijaidev/gojent/compare/v0.5.0...HEAD
[0.6.0]: https://github.com/ijaidev/gojent/releases/tag/v0.6.0
`)
			},
			tags:       []string{"v0.5.0"},
			wantSubstr: `[Unreleased] reference link must be "https://github.com/ijaidev/gojent/compare/v0.6.0...HEAD"`,
		},
		{
			name: "empty release notes",
			setup: func(t *testing.T, root string) {
				writeFile(t, root, "go.mod", "module github.com/ijaidev/gojent\n")
				writeFile(t, root, "CHANGELOG.md", `# Changelog

## [Unreleased]

## [0.6.0] - 2026-12-09

[Unreleased]: https://github.com/ijaidev/gojent/compare/v0.6.0...HEAD
[0.6.0]: https://github.com/ijaidev/gojent/releases/tag/v0.6.0
`)
			},
			tags:       []string{"v0.5.0"},
			wantSubstr: "release section [0.6.0] has empty notes",
		},
		{
			name: "leading v in heading rejected",
			setup: func(t *testing.T, root string) {
				writeFile(t, root, "go.mod", "module github.com/ijaidev/gojent\n")
				writeFile(t, root, "CHANGELOG.md", `# Changelog

## [Unreleased]

## [v0.6.0] - 2026-12-09

### Added

- Oops leading v.
`)
			},
			wantSubstr: `invalid release version "v0.6.0"`,
		},
		{
			name: "invalid calendar date rejected",
			setup: func(t *testing.T, root string) {
				writeFile(t, root, "go.mod", "module github.com/ijaidev/gojent\n")
				writeFile(t, root, "CHANGELOG.md", `# Changelog

## [Unreleased]

## [0.6.0] - 2026-02-30

### Added

- Invalid date.
`)
			},
			wantSubstr: `invalid release date "2026-02-30"`,
		},
		{
			name: "missing unreleased heading rejected",
			setup: func(t *testing.T, root string) {
				writeFile(t, root, "go.mod", "module github.com/ijaidev/gojent\n")
				writeFile(t, root, "CHANGELOG.md", `# Changelog

## [0.6.0] - 2026-12-09

### Added

- Missing unreleased heading.

[Unreleased]: https://github.com/ijaidev/gojent/compare/v0.6.0...HEAD
[0.6.0]: https://github.com/ijaidev/gojent/releases/tag/v0.6.0
`)
			},
			tags:       []string{"v0.5.0"},
			wantSubstr: "missing required ## [Unreleased] heading",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			tc.setup(t, root)
			_, violations, err := run(root, tc.tags)
			if err != nil {
				t.Fatalf("run: %v", err)
			}
			if len(violations) == 0 {
				t.Fatalf("expected violation containing %q, got none", tc.wantSubstr)
			}
			found := false
			for _, v := range violations {
				if strings.Contains(v.String(), tc.wantSubstr) {
					found = true
					break
				}
			}
			if !found {
				t.Fatalf("violations %v do not contain %q", violations, tc.wantSubstr)
			}
		})
	}
}

func TestCompareSemver(t *testing.T) {
	ordered := []string{
		"0.1.0-alpha",
		"0.1.0-alpha.1",
		"0.1.0-alpha.2",
		"0.1.0-alpha.10",
		"0.1.0-alpha.99999999999999999999999999999",
		"0.1.0-alpha.100000000000000000000000000000",
		"0.1.0-alpha.beta",
		"0.1.0-beta",
		"0.1.0-rc.1",
		"0.1.0",
		"0.1.1",
		"0.2.0",
		"1.0.0",
		"99999999999999999999999999999.0.0",
		"100000000000000000000000000000.0.0",
	}
	for i := 0; i < len(ordered); i++ {
		a, err := parseSemver(ordered[i])
		if err != nil {
			t.Fatalf("parseSemver(%q): %v", ordered[i], err)
		}
		if compareSemver(a, a) != 0 {
			t.Fatalf("compareSemver(%s, %s) != 0", a.raw, a.raw)
		}
		for j := i + 1; j < len(ordered); j++ {
			b, err := parseSemver(ordered[j])
			if err != nil {
				t.Fatalf("parseSemver(%q): %v", ordered[j], err)
			}
			if got := compareSemver(a, b); got >= 0 {
				t.Fatalf("compareSemver(%s, %s) = %d, want < 0", a.raw, b.raw, got)
			}
			if got := compareSemver(b, a); got <= 0 {
				t.Fatalf("compareSemver(%s, %s) = %d, want > 0", b.raw, a.raw, got)
			}
		}
	}
}

func TestIsLatestStableRootTag(t *testing.T) {
	tags := []string{"v0.4.0", "v0.5.0", "v0.6.0-rc.1", "telemetry/v0.1.0", "codjent/v0.5.0"}
	tests := []struct {
		tag  string
		want bool
	}{
		{tag: "v0.6.0", want: true},
		{tag: "v0.5.0", want: true},
		{tag: "v0.4.1", want: false},
		{tag: "v0.6.0-rc.2", want: false},
		{tag: "telemetry/v0.2.0", want: false},
		{tag: "codjent/v0.6.0", want: false},
		{tag: "invalid", want: false},
	}
	for _, tc := range tests {
		if got := isLatestStableRootTag(tc.tag, tags); got != tc.want {
			t.Errorf("isLatestStableRootTag(%q) = %v, want %v", tc.tag, got, tc.want)
		}
	}
}

func TestParseChangelogNestedFences(t *testing.T) {
	content := "# Changelog\n\n## [Unreleased]\n\n## [0.6.0] - 2026-12-09\n\n````markdown\n```go\nfmt.Println(\"hi\")\n```\n## [0.0.1] - 2026-01-01\n````\n\n## [0.5.0] - 2026-12-08\n\n- Previous.\n"
	doc, violations := parseChangelog("CHANGELOG.md", content)
	if len(violations) != 0 {
		t.Fatalf("unexpected violations: %v", violations)
	}
	if len(doc.sections) != 2 {
		t.Fatalf("got %d sections, want 2", len(doc.sections))
	}
	if doc.sections[0].versionRaw != "0.6.0" || doc.sections[1].versionRaw != "0.5.0" {
		t.Fatalf("sections = %+v", doc.sections)
	}
}
