// Package harness implements Codjent's open-standard repository context
// loaders: AGENTS.md instructions (startup hierarchy + lazy nested attachment)
// and agentskills.io progressive-disclosure skills.
package harness

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"
)

const (
	// DefaultProjectDocMaxBytes is the default combined byte budget across all
	// loaded AGENTS.md / AGENTS.override.md instruction files for a session.
	DefaultProjectDocMaxBytes = 32 << 10 // 32 KiB

	userAgentsDirName      = ".agents"
	agentsFileName         = "AGENTS.md"
	agentsOverrideFileName = "AGENTS.override.md"
	truncationSuffix       = "\n[truncated]"
)

// InstructionsConfig configures open-standard AGENTS.md instruction discovery.
type InstructionsConfig struct {
	Cwd            string
	AdditionalDirs []string
	// UserHome optionally overrides os.UserHomeDir for deterministic testing.
	UserHome string
	// MaxBytes bounds the combined content bytes across all loaded instruction
	// files. Zero or negative uses DefaultProjectDocMaxBytes.
	MaxBytes int
}

// InstructionDoc is one loaded AGENTS.md or AGENTS.override.md document.
type InstructionDoc struct {
	Source      string
	ResolvedDir string
	Content     string
}

// InstructionBundle holds the startup instruction documents and tracking state
// needed for lazy nested directory loading within the shared byte budget.
type InstructionBundle struct {
	Docs       []InstructionDoc
	LoadedDirs map[string]struct{}
	UsedBytes  int
	MaxBytes   int

	primaryCwd   string
	allowedRoots []string
}

// Format renders startup instructions as deterministic XML-tagged sections, or
// an empty string when no instruction files were discovered.
func (b InstructionBundle) Format() string {
	if len(b.Docs) == 0 {
		return ""
	}
	var out strings.Builder
	for i, doc := range b.Docs {
		if i > 0 {
			out.WriteString("\n\n")
		}
		fmt.Fprintf(&out, "<instructions path=%q>\n%s\n</instructions>", doc.Source, doc.Content)
	}
	return out.String()
}

// NewScopedTracker constructs a concurrency-safe lazy loader for nested
// subdirectory AGENTS.md / AGENTS.override.md files sharing the bundle's
// remaining byte budget and already-loaded directory set.
func (b InstructionBundle) NewScopedTracker() *ScopedInstructionsTracker {
	loaded := make(map[string]struct{}, len(b.LoadedDirs))
	for dir := range b.LoadedDirs {
		loaded[dir] = struct{}{}
	}
	maxBytes := b.MaxBytes
	if maxBytes <= 0 {
		maxBytes = DefaultProjectDocMaxBytes
	}
	return &ScopedInstructionsTracker{
		primaryCwd:   b.primaryCwd,
		allowedRoots: slices.Clone(b.allowedRoots),
		loadedDirs:   loaded,
		usedBytes:    b.UsedBytes,
		maxBytes:     maxBytes,
	}
}

// LoadStartupInstructions discovers and loads open-standard AGENTS.override.md
// and AGENTS.md files in deterministic order:
//  1. User global (~/.agents/)
//  2. Git repository root down to session cwd (inclusive)
//  3. Root-level instruction files in sorted additional workspace directories
//
// Non-standard filenames (such as CLAUDE.md), non-UTF-8 files, and symlinks
// escaping their containing root are strictly ignored.
func LoadStartupInstructions(cfg InstructionsConfig) InstructionBundle {
	maxBytes := cfg.MaxBytes
	if maxBytes <= 0 {
		maxBytes = DefaultProjectDocMaxBytes
	}

	bundle := InstructionBundle{
		LoadedDirs: make(map[string]struct{}),
		MaxBytes:   maxBytes,
	}

	remaining := func() int {
		if bundle.UsedBytes >= bundle.MaxBytes {
			return 0
		}
		return bundle.MaxBytes - bundle.UsedBytes
	}

	addDoc := func(source, resolvedDir, content string) {
		rem := remaining()
		if rem <= 0 {
			return
		}
		trimmed := strings.TrimSpace(content)
		if trimmed == "" {
			return
		}
		final := truncateToBudget(trimmed, rem)
		if final == "" {
			return
		}
		bundle.Docs = append(bundle.Docs, InstructionDoc{
			Source:      source,
			ResolvedDir: resolvedDir,
			Content:     final,
		})
		bundle.UsedBytes += len(final)
	}

	// 1. User-global ~/.agents/
	userHome := resolveUserHome(cfg.UserHome)
	if userHome != "" {
		userAgentsDir := filepath.Join(userHome, userAgentsDirName)
		if resolvedUserAgents, err := resolveDir(userAgentsDir); err == nil {
			bundle.LoadedDirs[resolvedUserAgents] = struct{}{}
			if rem := remaining(); rem > 0 {
				if name, content, ok := readDirInstructions(resolvedUserAgents, resolvedUserAgents, rem); ok {
					addDoc("~/.agents/"+name, resolvedUserAgents, content)
				}
			}
		}
	}

	// 2. Git root -> cwd ancestor chain
	resolvedCwd, err := resolveDir(cfg.Cwd)
	var gitRoot string
	if err == nil && resolvedCwd != "" {
		bundle.primaryCwd = resolvedCwd
		gitRoot = findGitRoot(resolvedCwd)
		if gitRoot == "" {
			gitRoot = resolvedCwd
		}
		bundle.allowedRoots = append(bundle.allowedRoots, gitRoot)
		if gitRoot != resolvedCwd {
			bundle.allowedRoots = append(bundle.allowedRoots, resolvedCwd)
		}

		chain := dirChain(gitRoot, resolvedCwd)
		for _, dir := range chain {
			bundle.LoadedDirs[dir] = struct{}{}
			if rem := remaining(); rem > 0 {
				if name, content, ok := readDirInstructions(gitRoot, dir, rem); ok {
					addDoc(displayInstructionPath(gitRoot, dir, name), dir, content)
				}
			}
		}
	}

	// 3. Sorted additional workspace roots
	additionalRoots := resolveSortedUniqueDirs(cfg.AdditionalDirs, gitRoot, resolvedCwd)
	for _, root := range additionalRoots {
		bundle.allowedRoots = append(bundle.allowedRoots, root)
		bundle.LoadedDirs[root] = struct{}{}
		if rem := remaining(); rem > 0 {
			if name, content, ok := readDirInstructions(root, root, rem); ok {
				addDoc(filepath.ToSlash(filepath.Join(root, name)), root, content)
			}
		}
	}

	return bundle
}

// ScopedInstructionsTracker lazily discovers and formats nested subdirectory
// AGENTS.md / AGENTS.override.md files the first time a session touches a file
// inside those subdirectories, without mutating startup system instructions.
type ScopedInstructionsTracker struct {
	mu           sync.Mutex
	primaryCwd   string
	allowedRoots []string
	loadedDirs   map[string]struct{}
	usedBytes    int
	maxBytes     int
}

// ForFile resolves filePath against the session's workspace roots and returns
// formatted `<scoped_instructions>` blocks for any previously unloaded
// subdirectory AGENTS.md / AGENTS.override.md files along the path to the
// file's parent directory. Subsequent calls for the same directory return "".
func (t *ScopedInstructionsTracker) ForFile(filePath string) string {
	if t == nil {
		return ""
	}
	filePath = strings.TrimSpace(filePath)
	if filePath == "" {
		return ""
	}

	candidate := filePath
	if !filepath.IsAbs(candidate) {
		if t.primaryCwd == "" {
			return ""
		}
		candidate = filepath.Join(t.primaryCwd, candidate)
	}
	candidate = filepath.Clean(candidate)

	targetDir := resolveTargetParentDir(candidate)
	if targetDir == "" {
		return ""
	}

	root := bestContainingRoot(t.allowedRoots, targetDir)
	if root == "" {
		return ""
	}

	chain := dirChain(root, targetDir)
	if len(chain) == 0 {
		return ""
	}

	t.mu.Lock()
	defer t.mu.Unlock()

	var docs []InstructionDoc
	for _, dir := range chain {
		if _, seen := t.loadedDirs[dir]; seen {
			continue
		}
		t.loadedDirs[dir] = struct{}{}
		rem := t.maxBytes - t.usedBytes
		if rem <= 0 {
			continue
		}
		name, content, ok := readDirInstructions(root, dir, rem)
		if !ok {
			continue
		}
		final := truncateToBudget(strings.TrimSpace(content), rem)
		if final == "" {
			continue
		}
		t.usedBytes += len(final)
		docs = append(docs, InstructionDoc{
			Source:      displayInstructionPath(root, dir, name),
			ResolvedDir: dir,
			Content:     final,
		})
	}
	if len(docs) == 0 {
		return ""
	}

	var out strings.Builder
	for i, doc := range docs {
		if i > 0 {
			out.WriteString("\n\n")
		}
		fmt.Fprintf(&out, "<scoped_instructions path=%q>\n%s\n</scoped_instructions>", doc.Source, doc.Content)
	}
	return out.String()
}

// readDirInstructions checks AGENTS.override.md first, then AGENTS.md inside
// dir. Only regular, non-empty, valid UTF-8 files whose resolved symlink target
// stays within containingRoot are accepted.
func readDirInstructions(containingRoot, dir string, maxRead int) (fileName, content string, ok bool) {
	if maxRead <= 0 {
		return "", "", false
	}
	// Read slightly more than maxRead so truncation can cleanly signal when a
	// file exceeded the remaining budget, while still capping single-file reads.
	readCap := int64(maxRead) + 4096
	if readCap < 8192 {
		readCap = 8192
	}
	if readCap > 256<<10 {
		readCap = 256 << 10
	}

	for _, candidate := range []string{agentsOverrideFileName, agentsFileName} {
		path := filepath.Join(dir, candidate)
		resolved, contained := containedPath([]string{containingRoot}, path)
		if !contained {
			continue
		}
		info, err := os.Stat(resolved)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		data, truncatedRead, err := readBoundedPrefix(resolved, readCap)
		if err != nil {
			continue
		}
		if !utf8.Valid(data) {
			if truncatedRead {
				data = trimInvalidTrailingUTF8(data)
			}
			if !utf8.Valid(data) {
				continue
			}
		}
		text := strings.TrimSpace(string(data))
		if text == "" {
			continue
		}
		return candidate, text, true
	}
	return "", "", false
}

func readBoundedPrefix(path string, limit int64) (data []byte, truncated bool, err error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = file.Close() }()

	buf, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil {
		return nil, false, err
	}
	if int64(len(buf)) > limit {
		return buf[:limit], true, nil
	}
	return buf, false, nil
}

func trimInvalidTrailingUTF8(data []byte) []byte {
	for i := 0; i < utf8.UTFMax && len(data) > 0; i++ {
		if utf8.Valid(data) {
			return data
		}
		data = data[:len(data)-1]
	}
	return data
}

func truncateToBudget(text string, budget int) string {
	if budget <= 0 || text == "" {
		return ""
	}
	if len(text) <= budget {
		return text
	}
	if budget <= len(truncationSuffix) {
		return truncateText(text, budget)
	}
	prefix := truncateText(text, budget-len(truncationSuffix))
	if prefix == "" {
		return ""
	}
	return prefix + truncationSuffix
}

func resolveUserHome(override string) string {
	if trimmed := strings.TrimSpace(override); trimmed != "" {
		if abs, err := filepath.Abs(trimmed); err == nil {
			return filepath.Clean(abs)
		}
		return filepath.Clean(trimmed)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Clean(home)
}

func resolveDir(dir string) (string, error) {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return "", errors.New("empty directory")
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(resolved)
	if err != nil || !info.IsDir() {
		return "", errors.New("not a directory")
	}
	return filepath.Clean(resolved), nil
}

// resolveTargetParentDir resolves the directory containing targetPath. When
// targetPath does not exist yet (for example, write_file creating a new file in
// a new or existing subdirectory), it resolves the deepest existing ancestor.
func resolveTargetParentDir(targetPath string) string {
	parent := filepath.Dir(targetPath)
	if resolved, err := resolveDir(parent); err == nil {
		return resolved
	}
	cur := parent
	for {
		next := filepath.Dir(cur)
		if next == cur {
			return ""
		}
		if resolved, err := resolveDir(next); err == nil {
			return resolved
		}
		cur = next
	}
}

// findGitRoot walks upward from resolvedDir looking for a .git directory or
// file (git worktree pointer). Returns "" if none is found.
func findGitRoot(resolvedDir string) string {
	cur := resolvedDir
	for {
		gitPath := filepath.Join(cur, ".git")
		if _, err := os.Stat(gitPath); err == nil {
			return cur
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return ""
		}
		cur = parent
	}
}

// dirChain returns the inclusive path of directories from root down to leaf.
func dirChain(root, leaf string) []string {
	if !pathWithin(root, leaf) {
		return nil
	}
	rel, err := filepath.Rel(root, leaf)
	if err != nil {
		return nil
	}
	chain := []string{root}
	if rel == "." {
		return chain
	}
	parts := strings.Split(rel, string(filepath.Separator))
	cur := root
	for _, part := range parts {
		if part == "" || part == "." {
			continue
		}
		cur = filepath.Join(cur, part)
		chain = append(chain, cur)
	}
	return chain
}

func resolveSortedUniqueDirs(dirs []string, exclude ...string) []string {
	if len(dirs) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(dirs)+len(exclude))
	for _, item := range exclude {
		if item != "" {
			seen[item] = struct{}{}
		}
	}
	out := make([]string, 0, len(dirs))
	for _, raw := range dirs {
		resolved, err := resolveDir(raw)
		if err != nil {
			continue
		}
		if _, dup := seen[resolved]; dup {
			continue
		}
		seen[resolved] = struct{}{}
		out = append(out, resolved)
	}
	slices.Sort(out)
	return out
}

func bestContainingRoot(roots []string, targetDir string) string {
	best := ""
	for _, root := range roots {
		if root == "" {
			continue
		}
		if pathWithin(root, targetDir) && len(root) > len(best) {
			best = root
		}
	}
	return best
}

func displayInstructionPath(root, dir, fileName string) string {
	rel, err := filepath.Rel(root, filepath.Join(dir, fileName))
	if err != nil || strings.HasPrefix(rel, "..") {
		return filepath.ToSlash(filepath.Join(dir, fileName))
	}
	return filepath.ToSlash(rel)
}

// containedPath resolves path and reports whether its target stays within one
// of the already resolved roots.
func containedPath(roots []string, path string) (string, bool) {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", false
	}
	resolved = filepath.Clean(resolved)
	for _, root := range roots {
		if root != "" && pathWithin(root, resolved) {
			return resolved, true
		}
	}
	return "", false
}

// pathWithin reports whether path is root itself or lies beneath it. Both
// values must already be cleaned and resolved to the same form.
func pathWithin(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

// truncateText cuts text at or below limit bytes without splitting a UTF-8 rune.
func truncateText(text string, limit int) string {
	text = strings.TrimSpace(text)
	if limit <= 0 || text == "" {
		return ""
	}
	if len(text) <= limit {
		return text
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(text[cut]) {
		cut--
	}
	return strings.TrimSpace(text[:cut])
}
