// Command releaseplan validates per-module Keep-a-Changelog files against git
// tags and go.mod requirements, and emits any pending module releases whose
// top dated changelog version does not yet have a corresponding git tag.
//
// Run from the repository root:
//
//	go run ./scripts/releaseplan
//	go run ./scripts/releaseplan -format json
package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

const (
	rootModulePath = "github.com/ijaidev/gojent"
	repoURL        = "https://github.com/ijaidev/gojent"
)

type pendingRelease struct {
	Dir        string `json:"dir"`
	ModulePath string `json:"module_path"`
	Tag        string `json:"tag"`
	Version    string `json:"version"`
	Changelog  string `json:"changelog"`
	Latest     bool   `json:"latest"`
	Prerelease bool   `json:"prerelease"`
}

type violation struct {
	File   string
	Line   int
	Reason string
}

func (v violation) String() string {
	if v.Line > 0 {
		return fmt.Sprintf("%s:%d: %s", v.File, v.Line, v.Reason)
	}
	return fmt.Sprintf("%s: %s", v.File, v.Reason)
}

type moduleSpec struct {
	dir        string
	modulePath string
	goMod      string
	changelog  string
}

type semver struct {
	raw        string
	major      string
	minor      string
	patch      string
	prerelease string
}

type changelogSection struct {
	versionRaw string
	ver        semver
	date       string
	line       int
	body       string
}

type changelogDoc struct {
	unreleasedLine int
	sections       []changelogSection
	links          map[string]string
}

type goModRequire struct {
	modulePath string
	version    string
	line       int
}

var (
	headingRe     = regexp.MustCompile(`^## \[([^\]]+)\](.*)$`)
	datedSuffixRe = regexp.MustCompile(`^ - (\d{4}-\d{2}-\d{2})$`)
	linkRefRe     = regexp.MustCompile(`^\[([^\]]+)\]:\s*(\S+)\s*$`)
	semverRe      = regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(?:-([0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*))?$`)
	numericIDRe   = regexp.MustCompile(`^\d+$`)
)

func main() {
	root := flag.String("root", ".", "repository root")
	format := flag.String("format", "text", "output format: text or json")
	tagsFlag := flag.String("tags", "", "optional comma-separated list of existing tags (defaults to git tag --list)")
	latestRootTag := flag.String("is-latest-root", "", "print true if this tag is the highest stable root release among existing tags, else false")
	flag.Parse()

	if *format != "text" && *format != "json" {
		_, _ = fmt.Fprintf(os.Stderr, "releaseplan: unsupported -format %q (want text or json)\n", *format)
		os.Exit(2)
	}

	var (
		tags []string
		err  error
	)
	if flagWasSet("tags") {
		tags = splitTags(*tagsFlag)
	} else {
		tags, err = gitTags(*root)
		if err != nil {
			_, _ = fmt.Fprintf(os.Stderr, "releaseplan: %v\n", err)
			os.Exit(2)
		}
	}

	if *latestRootTag != "" {
		if isLatestStableRootTag(*latestRootTag, tags) {
			_, _ = fmt.Println("true")
		} else {
			_, _ = fmt.Println("false")
		}
		return
	}

	pending, violations, err := run(*root, tags)
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "releaseplan: %v\n", err)
		os.Exit(2)
	}

	if len(violations) > 0 {
		for _, v := range violations {
			_, _ = fmt.Fprintln(os.Stderr, v)
		}
		_, _ = fmt.Fprintf(os.Stderr, "releaseplan: %d violation(s)\n", len(violations))
		os.Exit(1)
	}

	switch *format {
	case "json":
		if pending == nil {
			pending = []pendingRelease{}
		}
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(pending); err != nil {
			_, _ = fmt.Fprintf(os.Stderr, "releaseplan: encode json: %v\n", err)
			os.Exit(2)
		}
	case "text":
		if len(pending) == 0 {
			_, _ = fmt.Println("releaseplan: changelogs valid, no pending releases")
			return
		}
		for _, p := range pending {
			_, _ = fmt.Fprintf(os.Stdout, "pending release: %s (%s, latest=%t, prerelease=%t)\n", p.Tag, p.Changelog, p.Latest, p.Prerelease)
		}
	}
}

func flagWasSet(name string) bool {
	found := false
	flag.Visit(func(f *flag.Flag) {
		if f.Name == name {
			found = true
		}
	})
	return found
}

func splitTags(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if t := strings.TrimSpace(p); t != "" {
			out = append(out, t)
		}
	}
	return out
}

func gitTags(root string) ([]string, error) {
	cmd := exec.Command("git", "-C", root, "tag", "--list")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("git tag --list: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	var tags []string
	sc := bufio.NewScanner(strings.NewReader(string(out)))
	for sc.Scan() {
		if line := strings.TrimSpace(sc.Text()); line != "" {
			tags = append(tags, line)
		}
	}
	return tags, sc.Err()
}

func run(root string, existingTags []string) ([]pendingRelease, []violation, error) {
	mods, err := discoverReleasableModules(root)
	if err != nil {
		return nil, nil, err
	}

	allTagSet := make(map[string]bool, len(existingTags))
	for _, t := range existingTags {
		allTagSet[t] = true
	}

	var (
		pending    []pendingRelease
		violations []violation
	)

	for _, mod := range mods {
		changelogPath := filepath.Join(root, filepath.FromSlash(mod.changelog))
		data, err := os.ReadFile(changelogPath)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				violations = append(violations, violation{
					File:   mod.changelog,
					Line:   1,
					Reason: "missing CHANGELOG.md for releasable Go module",
				})
				continue
			}
			return nil, nil, fmt.Errorf("read %s: %w", mod.changelog, err)
		}

		doc, parseViolations := parseChangelog(mod.changelog, string(data))
		violations = append(violations, parseViolations...)
		if len(parseViolations) > 0 {
			continue
		}

		modTags := moduleTagSemvers(mod.dir, existingTags)
		var maxTag semver
		hasMaxTag := len(modTags) > 0
		if hasMaxTag {
			maxTag = modTags[len(modTags)-1]
		}

		if len(doc.sections) == 0 {
			if hasMaxTag {
				violations = append(violations, violation{
					File:   mod.changelog,
					Line:   1,
					Reason: fmt.Sprintf("changelog has no released sections, but git tag %q exists", tagFor(mod.dir, maxTag.raw)),
				})
			}
			continue
		}

		top := doc.sections[0]
		topTag := tagFor(mod.dir, top.versionRaw)

		// Verify compare/tag reference links at the bottom of the changelog.
		wantUnreleased := fmt.Sprintf("%s/compare/%s...HEAD", repoURL, topTag)
		if got := doc.links["Unreleased"]; got != wantUnreleased {
			violations = append(violations, violation{
				File:   mod.changelog,
				Line:   top.line,
				Reason: fmt.Sprintf("[Unreleased] reference link must be %q (got %q)", wantUnreleased, got),
			})
		}
		for i := range doc.sections {
			sec := &doc.sections[i]
			secTag := tagFor(mod.dir, sec.versionRaw)
			wantLink := fmt.Sprintf("%s/releases/tag/%s", repoURL, secTag)
			if got := doc.links[sec.versionRaw]; got != wantLink {
				violations = append(violations, violation{
					File:   mod.changelog,
					Line:   sec.line,
					Reason: fmt.Sprintf("[%s] reference link must be %q (got %q)", sec.versionRaw, wantLink, got),
				})
			}
		}

		// Every older section below the top entry must already have a git tag.
		for i := 1; i < len(doc.sections); i++ {
			older := &doc.sections[i]
			olderTag := tagFor(mod.dir, older.versionRaw)
			if !allTagSet[olderTag] {
				hint := ""
				if len(existingTags) == 0 {
					hint = " (no git tags found; fetch tags with 'git fetch --tags')"
				}
				violations = append(violations, violation{
					File:   mod.changelog,
					Line:   older.line,
					Reason: fmt.Sprintf("older changelog version %s has no git tag %q; only the top version may be unreleased%s", older.versionRaw, olderTag, hint),
				})
			}
		}

		if allTagSet[topTag] {
			if hasMaxTag && compareSemver(top.ver, maxTag) < 0 {
				violations = append(violations, violation{
					File:   mod.changelog,
					Line:   top.line,
					Reason: fmt.Sprintf("top changelog version %s is behind latest git tag %q", top.versionRaw, tagFor(mod.dir, maxTag.raw)),
				})
			}
			continue
		}

		// Top section is untagged -> pending release candidate.
		if hasMaxTag && compareSemver(top.ver, maxTag) <= 0 {
			violations = append(violations, violation{
				File:   mod.changelog,
				Line:   top.line,
				Reason: fmt.Sprintf("pending release %q must be strictly newer than latest git tag %q", topTag, tagFor(mod.dir, maxTag.raw)),
			})
			continue
		}

		if mod.dir != "." {
			reqs, err := parseGoModRequires(filepath.Join(root, filepath.FromSlash(mod.goMod)))
			if err != nil {
				return nil, nil, fmt.Errorf("read %s: %w", mod.goMod, err)
			}
			depViolations := checkInternalModuleDeps(mod.goMod, reqs, allTagSet)
			violations = append(violations, depViolations...)
			if len(depViolations) > 0 {
				continue
			}
		}

		pending = append(pending, pendingRelease{
			Dir:        mod.dir,
			ModulePath: mod.modulePath,
			Tag:        topTag,
			Version:    top.versionRaw,
			Changelog:  mod.changelog,
			Latest:     mod.dir == "." && top.ver.prerelease == "",
			Prerelease: top.ver.prerelease != "",
		})
	}

	sort.Slice(violations, func(i, j int) bool {
		if violations[i].File != violations[j].File {
			return violations[i].File < violations[j].File
		}
		if violations[i].Line != violations[j].Line {
			return violations[i].Line < violations[j].Line
		}
		return violations[i].Reason < violations[j].Reason
	})

	return pending, violations, nil
}

func discoverReleasableModules(root string) ([]moduleSpec, error) {
	var mods []moduleSpec
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			if path == root {
				return nil
			}
			name := entry.Name()
			if strings.HasPrefix(name, ".") || name == "examples" || name == "site" || name == "node_modules" || name == "vendor" || name == "testdata" {
				return filepath.SkipDir
			}
			return nil
		}
		if entry.Name() != "go.mod" {
			return nil
		}

		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		dir := filepath.ToSlash(filepath.Dir(rel))

		modPath, err := parseGoModModulePath(path)
		if err != nil {
			return fmt.Errorf("parse %s: %w", rel, err)
		}

		changelog := "CHANGELOG.md"
		if dir != "." {
			changelog = dir + "/CHANGELOG.md"
		}
		mods = append(mods, moduleSpec{
			dir:        dir,
			modulePath: modPath,
			goMod:      rel,
			changelog:  changelog,
		})
		return nil
	})
	if err != nil {
		return nil, err
	}

	sort.Slice(mods, func(i, j int) bool {
		if mods[i].dir == "." {
			return mods[j].dir != "."
		}
		if mods[j].dir == "." {
			return false
		}
		return mods[i].dir < mods[j].dir
	})
	return mods, nil
}

func parseGoModModulePath(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	sc := bufio.NewScanner(strings.NewReader(string(data)))
	for sc.Scan() {
		line := stripGoModComment(sc.Text())
		if fields := strings.Fields(line); len(fields) >= 2 && fields[0] == "module" {
			return fields[1], nil
		}
	}
	if err := sc.Err(); err != nil {
		return "", err
	}
	return "", errors.New("missing module directive")
}

func parseGoModRequires(path string) ([]goModRequire, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var reqs []goModRequire
	inBlock := false
	sc := bufio.NewScanner(strings.NewReader(string(data)))
	lineNo := 0
	for sc.Scan() {
		lineNo++
		line := stripGoModComment(sc.Text())
		if line == "" {
			continue
		}
		if inBlock {
			if line == ")" {
				inBlock = false
				continue
			}
			fields := strings.Fields(line)
			if len(fields) >= 2 {
				reqs = append(reqs, goModRequire{
					modulePath: fields[0],
					version:    fields[1],
					line:       lineNo,
				})
			}
			continue
		}
		fields := strings.Fields(line)
		if len(fields) == 0 || fields[0] != "require" {
			continue
		}
		if len(fields) >= 2 && fields[1] == "(" {
			inBlock = true
			continue
		}
		if len(fields) >= 3 {
			reqs = append(reqs, goModRequire{
				modulePath: fields[1],
				version:    fields[2],
				line:       lineNo,
			})
		}
	}
	return reqs, sc.Err()
}

func stripGoModComment(line string) string {
	if idx := strings.Index(line, "//"); idx >= 0 {
		line = line[:idx]
	}
	return strings.TrimSpace(line)
}

func checkInternalModuleDeps(goModRel string, reqs []goModRequire, allTagSet map[string]bool) []violation {
	var violations []violation
	for _, req := range reqs {
		var reqTag string
		switch {
		case req.modulePath == rootModulePath:
			reqTag = req.version
		case strings.HasPrefix(req.modulePath, rootModulePath+"/"):
			sub := strings.TrimPrefix(req.modulePath, rootModulePath+"/")
			reqTag = sub + "/" + req.version
		default:
			continue
		}
		if !allTagSet[reqTag] {
			violations = append(violations, violation{
				File:   goModRel,
				Line:   req.line,
				Reason: fmt.Sprintf("requires %s %s, whose git tag %q does not exist yet; release that module first", req.modulePath, req.version, reqTag),
			})
		}
	}
	return violations
}

func parseChangelog(file, content string) (*changelogDoc, []violation) {
	doc := &changelogDoc{
		links: map[string]string{},
	}
	var violations []violation
	seenVersions := map[string]int{}

	lines := strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n")
	var fenceChar byte
	fenceLen := 0
	currentIdx := -1
	var bodyLines []string

	flushSection := func() {
		if currentIdx < 0 {
			return
		}
		doc.sections[currentIdx].body = strings.TrimSpace(strings.Join(bodyLines, "\n"))
		currentIdx = -1
		bodyLines = nil
	}

	for i, line := range lines {
		lineNo := i + 1
		if fenceLen > 0 {
			if currentIdx >= 0 {
				bodyLines = append(bodyLines, line)
			}
			if isClosingFence(line, fenceChar, fenceLen) {
				fenceChar = 0
				fenceLen = 0
			}
			continue
		}
		if ch, n := openingFence(line); n > 0 {
			fenceChar = ch
			fenceLen = n
			if currentIdx >= 0 {
				bodyLines = append(bodyLines, line)
			}
			continue
		}

		if m := headingRe.FindStringSubmatch(line); m != nil {
			flushSection()
			label := m[1]
			suffix := m[2]
			if label == "Unreleased" {
				if strings.TrimSpace(suffix) != "" {
					violations = append(violations, violation{
						File:   file,
						Line:   lineNo,
						Reason: "## [Unreleased] heading must not include trailing text",
					})
				}
				if doc.unreleasedLine > 0 {
					violations = append(violations, violation{
						File:   file,
						Line:   lineNo,
						Reason: fmt.Sprintf("duplicate ## [Unreleased] heading (first seen at line %d)", doc.unreleasedLine),
					})
				} else if len(doc.sections) > 0 {
					violations = append(violations, violation{
						File:   file,
						Line:   lineNo,
						Reason: "## [Unreleased] heading must appear above released versions",
					})
				}
				doc.unreleasedLine = lineNo
				continue
			}

			dm := datedSuffixRe.FindStringSubmatch(suffix)
			if dm == nil {
				violations = append(violations, violation{
					File:   file,
					Line:   lineNo,
					Reason: fmt.Sprintf("release heading %q must match '## [x.y.z] - YYYY-MM-DD'", line),
				})
				continue
			}
			ver, err := parseSemver(label)
			if err != nil {
				violations = append(violations, violation{
					File:   file,
					Line:   lineNo,
					Reason: fmt.Sprintf("invalid release version %q: %v", label, err),
				})
				continue
			}
			dateStr := dm[1]
			if _, err := time.Parse("2006-01-02", dateStr); err != nil {
				violations = append(violations, violation{
					File:   file,
					Line:   lineNo,
					Reason: fmt.Sprintf("invalid release date %q: %v", dateStr, err),
				})
				continue
			}
			if prevLine, dup := seenVersions[label]; dup {
				violations = append(violations, violation{
					File:   file,
					Line:   lineNo,
					Reason: fmt.Sprintf("duplicate release version %s (first seen at line %d)", label, prevLine),
				})
				continue
			}
			seenVersions[label] = lineNo

			if len(doc.sections) > 0 {
				prev := doc.sections[len(doc.sections)-1]
				if compareSemver(prev.ver, ver) <= 0 {
					violations = append(violations, violation{
						File:   file,
						Line:   lineNo,
						Reason: fmt.Sprintf("versions must be in descending order (%s appears below %s)", label, prev.versionRaw),
					})
				}
			}

			doc.sections = append(doc.sections, changelogSection{
				versionRaw: label,
				ver:        ver,
				date:       dateStr,
				line:       lineNo,
			})
			currentIdx = len(doc.sections) - 1
			continue
		}

		if m := linkRefRe.FindStringSubmatch(line); m != nil {
			flushSection()
			doc.links[m[1]] = m[2]
			continue
		}

		if currentIdx >= 0 {
			bodyLines = append(bodyLines, line)
		}
	}
	flushSection()

	if doc.unreleasedLine == 0 {
		violations = append(violations, violation{
			File:   file,
			Line:   1,
			Reason: "missing required ## [Unreleased] heading",
		})
	}

	for i := range doc.sections {
		sec := &doc.sections[i]
		if sec.body == "" {
			violations = append(violations, violation{
				File:   file,
				Line:   sec.line,
				Reason: fmt.Sprintf("release section [%s] has empty notes", sec.versionRaw),
			})
		}
	}

	return doc, violations
}

func openingFence(line string) (fenceChar byte, fenceLen int) {
	trimmed := strings.TrimLeft(line, " \t")
	if len(trimmed) < 3 {
		return 0, 0
	}
	ch := trimmed[0]
	if ch != '`' && ch != '~' {
		return 0, 0
	}
	n := 0
	for n < len(trimmed) && trimmed[n] == ch {
		n++
	}
	if n < 3 {
		return 0, 0
	}
	// CommonMark: backtick info strings cannot contain backticks.
	if ch == '`' && strings.ContainsRune(trimmed[n:], '`') {
		return 0, 0
	}
	return ch, n
}

func isClosingFence(line string, fenceChar byte, minLen int) bool {
	trimmed := strings.TrimLeft(line, " \t")
	n := 0
	for n < len(trimmed) && trimmed[n] == fenceChar {
		n++
	}
	if n < minLen {
		return false
	}
	return strings.TrimSpace(trimmed[n:]) == ""
}

func tagFor(dir, version string) string {
	if dir == "." {
		return "v" + version
	}
	return dir + "/v" + version
}

func moduleTagSemvers(dir string, tags []string) []semver {
	prefix := "v"
	if dir != "." {
		prefix = dir + "/v"
	}
	var out []semver
	for _, t := range tags {
		if !strings.HasPrefix(t, prefix) {
			continue
		}
		rest := strings.TrimPrefix(t, prefix)
		if strings.Contains(rest, "/") {
			continue
		}
		v, err := parseSemver(rest)
		if err != nil {
			continue
		}
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool {
		return compareSemver(out[i], out[j]) < 0
	})
	return out
}

func isLatestStableRootTag(tag string, existingTags []string) bool {
	if !strings.HasPrefix(tag, "v") || strings.Contains(tag, "/") {
		return false
	}
	candidate, err := parseSemver(strings.TrimPrefix(tag, "v"))
	if err != nil || candidate.prerelease != "" {
		return false
	}
	for _, existing := range moduleTagSemvers(".", existingTags) {
		if existing.prerelease != "" {
			continue
		}
		if compareSemver(candidate, existing) < 0 {
			return false
		}
	}
	return true
}

func parseSemver(raw string) (semver, error) {
	m := semverRe.FindStringSubmatch(raw)
	if m == nil {
		return semver{}, errors.New("expected semver X.Y.Z or X.Y.Z-prerelease without leading v")
	}
	if m[4] != "" {
		for _, id := range strings.Split(m[4], ".") {
			if numericIDRe.MatchString(id) && len(id) > 1 && strings.HasPrefix(id, "0") {
				return semver{}, fmt.Errorf("numeric prerelease identifier %q must not have leading zeros", id)
			}
		}
	}
	return semver{
		raw:        raw,
		major:      m[1],
		minor:      m[2],
		patch:      m[3],
		prerelease: m[4],
	}, nil
}

func compareSemver(a, b semver) int {
	if c := compareNumeric(a.major, b.major); c != 0 {
		return c
	}
	if c := compareNumeric(a.minor, b.minor); c != 0 {
		return c
	}
	if c := compareNumeric(a.patch, b.patch); c != 0 {
		return c
	}
	if a.prerelease == b.prerelease {
		return 0
	}
	if a.prerelease == "" {
		return 1
	}
	if b.prerelease == "" {
		return -1
	}
	ap := strings.Split(a.prerelease, ".")
	bp := strings.Split(b.prerelease, ".")
	for i := 0; i < len(ap) && i < len(bp); i++ {
		if ap[i] == bp[i] {
			continue
		}
		aNum := numericIDRe.MatchString(ap[i])
		bNum := numericIDRe.MatchString(bp[i])
		switch {
		case aNum && bNum:
			return compareNumeric(ap[i], bp[i])
		case aNum:
			return -1
		case bNum:
			return 1
		default:
			return strings.Compare(ap[i], bp[i])
		}
	}
	return cmpInt(len(ap), len(bp))
}

func compareNumeric(a, b string) int {
	if len(a) != len(b) {
		return cmpInt(len(a), len(b))
	}
	return strings.Compare(a, b)
}

func cmpInt(a, b int) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	default:
		return 0
	}
}
