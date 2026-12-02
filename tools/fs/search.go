package fs

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	pathpkg "path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/ijaidev/gojent/core/tool"
)

const (
	// defaultSearchResults bounds glob_files and grep_files output.
	defaultSearchResults = 200
	// maxSearchResults caps a caller-provided result bound.
	maxSearchResults = 10_000
	// maxGrepFileBytes skips files too large to search cheaply.
	maxGrepFileBytes = 1 << 20
	// maxGrepMatchBytes bounds the text retained by one grep_files result.
	maxGrepMatchBytes = 4 << 20
)

func searchResultLimit(requested int) int {
	switch {
	case requested <= 0:
		return defaultSearchResults
	case requested > maxSearchResults:
		return maxSearchResults
	default:
		return requested
	}
}

// searchScope is the set of directories and files a search may read. Every
// entry is symlink-resolved and contained by the configured roots.
type searchScope struct {
	// base is the resolved BaseDir, used to render relative result paths.
	base string
	// dirs are resolved directories that are walked recursively.
	dirs []string
	// files are resolved regular files supplied as an explicit start.
	files []string
}

func newSearchScope(cfg Config, start string) (searchScope, error) {
	roots, err := configuredRoots(cfg)
	if err != nil {
		return searchScope{}, err
	}

	scope := searchScope{}
	if cfg.BaseDir != "" {
		base, err := baseRoot(cfg)
		if err != nil {
			return searchScope{}, err
		}
		// An unreadable base only costs relative display paths; additional
		// roots may still be searchable.
		if resolvedBase, err := evalSymlinksAllowMissing(base); err == nil {
			scope.base = resolvedBase
		}
	}

	if start != "" {
		target, err := resolvePath(cfg, start)
		if err != nil {
			return searchScope{}, err
		}
		resolved, err := evalSymlinksAllowMissing(target)
		if err != nil {
			return searchScope{}, fmt.Errorf("fs: cannot resolve path %q: %w", start, err)
		}
		info, err := os.Stat(resolved)
		if err != nil {
			return searchScope{}, fmt.Errorf("fs: cannot open %q: %w", start, err)
		}
		switch {
		case info.IsDir():
			scope.dirs = []string{resolved}
		case info.Mode().IsRegular():
			scope.files = []string{resolved}
		default:
			return searchScope{}, fmt.Errorf("fs: path %q is not a regular file or directory", start)
		}
		return scope, nil
	}

	if len(roots) == 0 {
		cwd, err := os.Getwd()
		if err != nil {
			return searchScope{}, fmt.Errorf("fs: cannot resolve working directory: %w", err)
		}
		resolved, err := evalSymlinksAllowMissing(cwd)
		if err != nil {
			return searchScope{}, fmt.Errorf("fs: cannot resolve working directory: %w", err)
		}
		scope.dirs = []string{resolved}
		if scope.base == "" {
			scope.base = resolved
		}
		return scope, nil
	}

	var rootErr error
	for _, root := range roots {
		resolved, err := evalSymlinksAllowMissing(root)
		if err != nil {
			// Keep searching accessible roots instead of failing the search.
			rootErr = fmt.Errorf("fs: cannot resolve directory %q: %w", root, err)
			continue
		}
		info, err := os.Stat(resolved)
		if err != nil {
			if !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, fs.ErrPermission) {
				rootErr = fmt.Errorf("fs: cannot open directory %q: %w", root, err)
			}
			continue
		}
		if !info.IsDir() {
			continue
		}
		scope.dirs = append(scope.dirs, resolved)
	}
	if len(scope.dirs) == 0 {
		if rootErr != nil {
			return searchScope{}, fmt.Errorf("fs: no accessible configured directories: %w", rootErr)
		}
		return searchScope{}, fmt.Errorf("fs: no configured directories exist")
	}
	return scope, nil
}

// resultPath renders file for results. Paths inside BaseDir are relative so
// they resolve like any other tool argument; everything else stays absolute.
func (s searchScope) resultPath(file string) string {
	if s.base == "" {
		return file
	}
	rel, err := filepath.Rel(s.base, file)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return file
	}
	return rel
}

// walkFiles visits every regular, non-symlink file the scope may contain.
// Relative paths are slash-separated and rooted at the walked directory.
// Returning stop from fn ends the walk without an error.
func (s searchScope) walkFiles(ctx context.Context, fn func(file, rel string, d fs.DirEntry) (stop bool, err error)) error {
	for _, file := range s.files {
		if err := ctx.Err(); err != nil {
			return err
		}
		info, err := os.Stat(file)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return err
		}
		d := fs.FileInfoToDirEntry(info)
		stop, err := fn(file, d.Name(), d)
		if err != nil {
			return err
		}
		if stop {
			return nil
		}
	}

	for _, dir := range s.dirs {
		err := filepath.WalkDir(dir, func(file string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				if errors.Is(walkErr, fs.ErrPermission) {
					if d != nil && d.IsDir() {
						return fs.SkipDir
					}
					return nil
				}
				return walkErr
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			if d.IsDir() || d.Type()&fs.ModeSymlink != 0 || !d.Type().IsRegular() {
				return nil
			}
			rel, err := filepath.Rel(dir, file)
			if err != nil {
				return err
			}
			stop, err := fn(file, filepath.ToSlash(rel), d)
			if err != nil {
				return err
			}
			if stop {
				return fs.SkipAll
			}
			return nil
		})
		if errors.Is(err, fs.SkipAll) {
			return nil
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// globPattern is a compiled glob. A pattern without separators is matched
// against file names at any depth; otherwise it is matched against the path
// relative to the walked directory.
type globPattern struct {
	segments []string
	basename bool
}

func compileGlob(pattern string) (globPattern, error) {
	trimmed := strings.TrimSpace(pattern)
	if trimmed == "" {
		return globPattern{}, fmt.Errorf("%w: pattern is required", tool.ErrInvalidInput)
	}
	normalized := filepath.ToSlash(trimmed)
	for strings.HasPrefix(normalized, "./") {
		normalized = strings.TrimPrefix(normalized, "./")
	}
	normalized = strings.TrimPrefix(normalized, "/")
	normalized = strings.TrimSuffix(normalized, "/")
	if normalized == "" {
		return globPattern{}, fmt.Errorf("%w: invalid glob pattern %q", tool.ErrInvalidInput, pattern)
	}

	segments := make([]string, 0, strings.Count(normalized, "/")+1)
	for _, segment := range strings.Split(normalized, "/") {
		if segment == "" {
			continue
		}
		if segment != "**" {
			if err := validateGlobSegment(segment); err != nil {
				return globPattern{}, fmt.Errorf("%w: invalid glob pattern %q: %w", tool.ErrInvalidInput, pattern, err)
			}
			if _, err := pathpkg.Match(segment, ""); err != nil {
				return globPattern{}, fmt.Errorf("%w: invalid glob pattern %q: %w", tool.ErrInvalidInput, pattern, err)
			}
		}
		segments = append(segments, segment)
	}
	if len(segments) == 0 {
		return globPattern{}, fmt.Errorf("%w: pattern is required", tool.ErrInvalidInput)
	}
	return globPattern{
		segments: segments,
		basename: !strings.Contains(normalized, "/") && segments[0] != "**",
	}, nil
}

// validateGlobSegment rejects the malformed classes that path.Match reports as
// ErrBadPattern, plus descending character ranges such as [z-a], which
// path.Match accepts but never matches.
func validateGlobSegment(segment string) error {
	for i := 0; i < len(segment); i++ {
		switch segment[i] {
		case '\\':
			if i+1 >= len(segment) {
				return errors.New("trailing escape")
			}
			i++
		case '[':
			end, err := validateGlobClass(segment, i)
			if err != nil {
				return err
			}
			i = end
		}
	}
	return nil
}

// validateGlobClass validates the character class starting at start and returns
// the index of its closing bracket.
func validateGlobClass(segment string, start int) (int, error) {
	i := start + 1
	if i < len(segment) && segment[i] == '^' {
		i++
	}
	count := 0
	for i < len(segment) && segment[i] != ']' {
		low, next, err := globClassChar(segment, i)
		if err != nil {
			return 0, err
		}
		i = next
		if i < len(segment) && segment[i] == '-' {
			if i+1 >= len(segment) || segment[i+1] == ']' {
				return 0, errors.New("unterminated character range")
			}
			high, next, err := globClassChar(segment, i+1)
			if err != nil {
				return 0, err
			}
			if high < low {
				return 0, fmt.Errorf("invalid character range %q-%q", low, high)
			}
			i = next
		}
		count++
	}
	if i >= len(segment) {
		return 0, errors.New("unterminated character class")
	}
	if count == 0 {
		return 0, errors.New("empty character class")
	}
	return i, nil
}

func globClassChar(segment string, i int) (value rune, next int, err error) {
	if segment[i] == '\\' {
		if i+1 >= len(segment) {
			return 0, 0, errors.New("trailing escape")
		}
		r, size := utf8.DecodeRuneInString(segment[i+1:])
		return r, i + 1 + size, nil
	}
	r, size := utf8.DecodeRuneInString(segment[i:])
	return r, i + size, nil
}

// Match reports whether the file matches the compiled glob. rel is the
// slash-separated path relative to the walked directory.
func (g globPattern) Match(rel, name string) bool {
	if g.basename {
		return matchGlobName(g.segments[0], name)
	}
	return matchGlobSegments(g.segments, strings.Split(rel, "/"))
}

func matchGlobName(pattern, name string) bool {
	ok, err := pathpkg.Match(pattern, name)
	return err == nil && ok
}

func matchGlobSegments(pattern, name []string) bool {
	// memo values: 0 unknown, 1 match, 2 no match.
	memo := make([][]int8, len(pattern)+1)
	for i := range memo {
		memo[i] = make([]int8, len(name)+1)
	}
	var match func(pi, ni int) bool
	match = func(pi, ni int) bool {
		if memo[pi][ni] != 0 {
			return memo[pi][ni] == 1
		}
		result := false
		switch {
		case pi == len(pattern):
			result = ni == len(name)
		case pattern[pi] == "**":
			result = match(pi+1, ni) || (ni < len(name) && match(pi, ni+1))
		case ni == len(name):
			result = false
		default:
			result = matchGlobName(pattern[pi], name[ni]) && match(pi+1, ni+1)
		}
		if result {
			memo[pi][ni] = 1
		} else {
			memo[pi][ni] = 2
		}
		return result
	}
	return match(0, 0)
}

// GlobFilesInput defines the parameters for finding files by glob pattern.
type GlobFilesInput struct {
	Pattern    string `json:"pattern" description:"Glob pattern; ** matches recursively and patterns without a separator match file names at any depth"`
	Path       string `json:"path,omitempty" description:"Optional directory or file to search from (defaults to all configured roots)"`
	MaxResults int    `json:"max_results,omitempty" description:"Maximum number of paths to return (defaults to 200)"`
}

// GlobFilesOutput lists matching paths and whether the result was truncated.
type GlobFilesOutput struct {
	Matches   []string `json:"matches"`
	Total     int      `json:"total"`
	Truncated bool     `json:"truncated"`
}

// NewGlobFilesTool creates a Tool that finds files whose paths match a glob.
func NewGlobFilesTool(cfg ...Config) (tool.Tool, error) {
	config, err := captureConfig(cfg...)
	if err != nil {
		return nil, err
	}
	return tool.New(tool.Config[GlobFilesInput, GlobFilesOutput]{
		ID:          "glob_files",
		Description: "Find files whose paths match a glob pattern. Supports ** for recursive matching; patterns without a separator match file names at any depth. Results are bounded and report truncation.",
		Annotations: tool.Annotations{
			ReadOnly:   true,
			Idempotent: true,
		},
		Execute: func(ctx context.Context, in GlobFilesInput) (GlobFilesOutput, error) {
			return globFiles(ctx, config, in)
		},
	})
}

func globFiles(ctx context.Context, cfg Config, in GlobFilesInput) (GlobFilesOutput, error) {
	pattern, err := compileGlob(in.Pattern)
	if err != nil {
		return GlobFilesOutput{}, fmt.Errorf("glob_files: %w", err)
	}
	scope, err := newSearchScope(cfg, in.Path)
	if err != nil {
		return GlobFilesOutput{}, fmt.Errorf("glob_files: %w", err)
	}

	limit := searchResultLimit(in.MaxResults)
	matches := make([]string, 0, limit)
	seen := make(map[string]struct{})
	truncated := false
	err = scope.walkFiles(ctx, func(file, rel string, d fs.DirEntry) (bool, error) {
		if !pattern.Match(rel, d.Name()) {
			return false, nil
		}
		if _, ok := seen[file]; ok {
			return false, nil
		}
		if len(matches) >= limit {
			truncated = true
			return true, nil
		}
		seen[file] = struct{}{}
		matches = append(matches, scope.resultPath(file))
		return false, nil
	})
	if err != nil {
		return GlobFilesOutput{}, fmt.Errorf("glob_files: %w", err)
	}
	sort.Strings(matches)
	return GlobFilesOutput{Matches: matches, Total: len(matches), Truncated: truncated}, nil
}

// GrepFilesInput defines the parameters for searching file contents.
type GrepFilesInput struct {
	Query      string `json:"query" description:"Literal text or regular expression to search for"`
	Path       string `json:"path,omitempty" description:"Optional directory or file to search from (defaults to all configured roots)"`
	Glob       string `json:"glob,omitempty" description:"Optional glob filter for file names or root-relative paths"`
	Regex      bool   `json:"regex,omitempty" description:"Treat query as a Go regular expression instead of literal text"`
	IgnoreCase bool   `json:"ignore_case,omitempty" description:"Match case-insensitively"`
	MaxResults int    `json:"max_results,omitempty" description:"Maximum number of matches to return (defaults to 200)"`
}

// GrepMatch is a single matching line.
type GrepMatch struct {
	Path string `json:"path"`
	Line int    `json:"line"`
	Text string `json:"text"`
}

// GrepFilesOutput lists matching lines and whether the result was truncated.
type GrepFilesOutput struct {
	Matches   []GrepMatch `json:"matches"`
	Total     int         `json:"total"`
	Truncated bool        `json:"truncated"`
}

// NewGrepFilesTool creates a Tool that searches file contents for literal text
// or a regular expression.
func NewGrepFilesTool(cfg ...Config) (tool.Tool, error) {
	config, err := captureConfig(cfg...)
	if err != nil {
		return nil, err
	}
	return tool.New(tool.Config[GrepFilesInput, GrepFilesOutput]{
		ID:          "grep_files",
		Description: "Search text files for literal text or a regular expression. Skips binary files and files larger than 1 MiB, and returns bounded matches with path, 1-based line number, and line text.",
		Annotations: tool.Annotations{
			ReadOnly:   true,
			Idempotent: true,
		},
		Execute: func(ctx context.Context, in GrepFilesInput) (GrepFilesOutput, error) {
			return grepFiles(ctx, config, in)
		},
	})
}

func grepFiles(ctx context.Context, cfg Config, in GrepFilesInput) (GrepFilesOutput, error) {
	matcher, err := newLineMatcher(in)
	if err != nil {
		return GrepFilesOutput{}, fmt.Errorf("grep_files: %w", err)
	}
	var filter *globPattern
	if strings.TrimSpace(in.Glob) != "" {
		compiled, err := compileGlob(in.Glob)
		if err != nil {
			return GrepFilesOutput{}, fmt.Errorf("grep_files: %w", err)
		}
		filter = &compiled
	}
	scope, err := newSearchScope(cfg, in.Path)
	if err != nil {
		return GrepFilesOutput{}, fmt.Errorf("grep_files: %w", err)
	}

	limit := searchResultLimit(in.MaxResults)
	matches := make([]GrepMatch, 0, limit)
	seen := make(map[string]struct{})
	retained := 0
	truncated := false
	err = scope.walkFiles(ctx, func(file, rel string, d fs.DirEntry) (bool, error) {
		if filter != nil && !filter.Match(rel, d.Name()) {
			return false, nil
		}
		if _, ok := seen[file]; ok {
			return false, nil
		}
		seen[file] = struct{}{}
		info, err := d.Info()
		if err != nil {
			return false, fmt.Errorf("inspect %q: %w", rel, err)
		}
		if info.Size() > maxGrepFileBytes {
			return false, nil
		}
		data, oversized, err := readBoundedGrepFile(file)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) || errors.Is(err, fs.ErrPermission) {
				return false, nil
			}
			return false, fmt.Errorf("read %q: %w", rel, err)
		}
		if oversized {
			return false, nil
		}
		if bytes.IndexByte(data, 0) >= 0 {
			return false, nil
		}
		resultPath := scope.resultPath(file)
		for i, line := range searchLines(data) {
			if err := ctx.Err(); err != nil {
				return false, err
			}
			if !matcher.Match(line) {
				continue
			}
			if len(matches) >= limit || retained+len(line) > maxGrepMatchBytes {
				truncated = true
				return true, nil
			}
			// Clone so a retained match does not pin the whole file buffer.
			text := strings.Clone(line)
			matches = append(matches, GrepMatch{Path: resultPath, Line: i + 1, Text: text})
			retained += len(text)
		}
		return false, nil
	})
	if err != nil {
		return GrepFilesOutput{}, fmt.Errorf("grep_files: %w", err)
	}
	sort.Slice(matches, func(i, j int) bool {
		if matches[i].Path != matches[j].Path {
			return matches[i].Path < matches[j].Path
		}
		return matches[i].Line < matches[j].Line
	})
	return GrepFilesOutput{Matches: matches, Total: len(matches), Truncated: truncated}, nil
}

func readBoundedGrepFile(file string) (data []byte, oversized bool, err error) {
	f, err := os.Open(file)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = f.Close() }()

	data, err = io.ReadAll(io.LimitReader(f, maxGrepFileBytes+1))
	if err != nil {
		return nil, false, err
	}
	if len(data) > maxGrepFileBytes {
		return nil, true, nil
	}
	return data, false, nil
}

// lineMatcher matches a single line against a literal query or a compiled
// regular expression.
type lineMatcher struct {
	literal    string
	expression *regexp.Regexp
	ignoreCase bool
}

func newLineMatcher(in GrepFilesInput) (lineMatcher, error) {
	if in.Query == "" {
		return lineMatcher{}, fmt.Errorf("%w: query is required", tool.ErrInvalidInput)
	}
	matcher := lineMatcher{ignoreCase: in.IgnoreCase}
	if in.Regex {
		pattern := in.Query
		if in.IgnoreCase {
			pattern = "(?i)" + pattern
		}
		expression, err := regexp.Compile(pattern)
		if err != nil {
			return lineMatcher{}, fmt.Errorf("%w: invalid regular expression %q: %w", tool.ErrInvalidInput, in.Query, err)
		}
		matcher.expression = expression
		return matcher, nil
	}
	matcher.literal = in.Query
	if in.IgnoreCase {
		matcher.literal = strings.ToLower(matcher.literal)
	}
	return matcher, nil
}

func (m lineMatcher) Match(line string) bool {
	if m.expression != nil {
		return m.expression.MatchString(line)
	}
	if m.ignoreCase {
		line = strings.ToLower(line)
	}
	return strings.Contains(line, m.literal)
}

// searchLines splits file content into lines, dropping the final empty line
// produced by a trailing newline and normalizing CRLF.
func searchLines(data []byte) []string {
	lines := strings.Split(string(data), "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	for i := range lines {
		lines[i] = strings.TrimSuffix(lines[i], "\r")
	}
	return lines
}
