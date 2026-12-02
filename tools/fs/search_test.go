package fs_test

import (
	"context"
	"encoding/json"
	"errors"
	iofs "io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ijaidev/gojent/core/tool"
	"github.com/ijaidev/gojent/tools/fs"
)

func newReadTool(t *testing.T, cfg fs.Config) tool.Tool {
	t.Helper()
	tl, err := fs.NewReadFileTool(cfg)
	if err != nil {
		t.Fatalf("failed to create read_file tool: %v", err)
	}
	return tl
}

func newWriteTool(t *testing.T, cfg fs.Config) tool.Tool {
	t.Helper()
	tl, err := fs.NewWriteFileTool(cfg)
	if err != nil {
		t.Fatalf("failed to create write_file tool: %v", err)
	}
	return tl
}

func newEditTool(t *testing.T, cfg fs.Config) tool.Tool {
	t.Helper()
	tl, err := fs.NewEditFileTool(cfg)
	if err != nil {
		t.Fatalf("failed to create edit_file tool: %v", err)
	}
	return tl
}

func newListTool(t *testing.T, cfg fs.Config) tool.Tool {
	t.Helper()
	tl, err := fs.NewListFilesTool(cfg)
	if err != nil {
		t.Fatalf("failed to create list_files tool: %v", err)
	}
	return tl
}

func newGlobTool(t *testing.T, cfg fs.Config) tool.Tool {
	t.Helper()
	tl, err := fs.NewGlobFilesTool(cfg)
	if err != nil {
		t.Fatalf("failed to create glob_files tool: %v", err)
	}
	return tl
}

func newGrepTool(t *testing.T, cfg fs.Config) tool.Tool {
	t.Helper()
	tl, err := fs.NewGrepFilesTool(cfg)
	if err != nil {
		t.Fatalf("failed to create grep_files tool: %v", err)
	}
	return tl
}

func executeTool(t *testing.T, tl tool.Tool, input any) (tool.Result, error) {
	t.Helper()
	arguments, err := json.Marshal(input)
	if err != nil {
		t.Fatalf("failed to marshal tool input: %v", err)
	}
	return tl.Execute(context.Background(), tool.Call{Arguments: arguments})
}

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("failed to create parent directories for %s: %v", path, err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("failed to write %s: %v", path, err)
	}
}

func readFileOutput(t *testing.T, tl tool.Tool, path string) fs.ReadFileOutput {
	t.Helper()
	result, err := executeTool(t, tl, fs.ReadFileInput{Path: path})
	if err != nil {
		t.Fatalf("read_file(%q) failed: %v", path, err)
	}
	out, ok := result.Data.(fs.ReadFileOutput)
	if !ok {
		t.Fatalf("read_file returned %T, want fs.ReadFileOutput", result.Data)
	}
	return out
}

func globResults(t *testing.T, tl tool.Tool, input fs.GlobFilesInput) fs.GlobFilesOutput {
	t.Helper()
	result, err := executeTool(t, tl, input)
	if err != nil {
		t.Fatalf("glob_files(%+v) failed: %v", input, err)
	}
	out, ok := result.Data.(fs.GlobFilesOutput)
	if !ok {
		t.Fatalf("glob_files returned %T, want fs.GlobFilesOutput", result.Data)
	}
	return out
}

func grepResults(t *testing.T, tl tool.Tool, input fs.GrepFilesInput) fs.GrepFilesOutput {
	t.Helper()
	result, err := executeTool(t, tl, input)
	if err != nil {
		t.Fatalf("grep_files(%+v) failed: %v", input, err)
	}
	out, ok := result.Data.(fs.GrepFilesOutput)
	if !ok {
		t.Fatalf("grep_files returned %T, want fs.GrepFilesOutput", result.Data)
	}
	return out
}

func TestFSTools_AdditionalDirsContainment(t *testing.T) {
	baseDir := t.TempDir()
	extraDir := t.TempDir()
	outsideDir := t.TempDir()
	cfg := fs.Config{BaseDir: baseDir, AdditionalDirs: []string{extraDir}}

	writeTestFile(t, filepath.Join(baseDir, "base.txt"), "base content")
	writeTestFile(t, filepath.Join(extraDir, "extra.txt"), "extra content")
	writeTestFile(t, filepath.Join(outsideDir, "outside.txt"), "outside content")

	readTool := newReadTool(t, cfg)
	writeTool := newWriteTool(t, cfg)

	if got := readFileOutput(t, readTool, "base.txt"); got.Content != "base content" {
		t.Errorf("relative path content = %q, want %q", got.Content, "base content")
	}
	if got := readFileOutput(t, readTool, filepath.Join(extraDir, "extra.txt")); got.Content != "extra content" {
		t.Errorf("additional directory content = %q, want %q", got.Content, "extra content")
	}

	if _, err := executeTool(t, readTool, fs.ReadFileInput{Path: filepath.Join(outsideDir, "outside.txt")}); err == nil {
		t.Error("expected an absolute path outside the roots to fail")
	}
	if _, err := executeTool(t, readTool, fs.ReadFileInput{Path: "../outside.txt"}); err == nil {
		t.Error("expected a relative escaping path to fail")
	}

	if err := os.Symlink(outsideDir, filepath.Join(baseDir, "escape")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if _, err := executeTool(t, readTool, fs.ReadFileInput{Path: "escape/outside.txt"}); err == nil {
		t.Error("expected a symlink to a directory outside the roots to fail")
	}

	if err := os.Symlink(extraDir, filepath.Join(baseDir, "extra-link")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if got := readFileOutput(t, readTool, "extra-link/extra.txt"); got.Content != "extra content" {
		t.Errorf("symlink to an additional directory content = %q, want %q", got.Content, "extra content")
	}

	writeTestFile(t, filepath.Join(baseDir, "sub", "inner.txt"), "inner content")
	if err := os.Symlink(filepath.Join(baseDir, "sub"), filepath.Join(baseDir, "inner-link")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if got := readFileOutput(t, readTool, "inner-link/inner.txt"); got.Content != "inner content" {
		t.Errorf("in-root symlink content = %q, want %q", got.Content, "inner content")
	}

	if _, err := executeTool(t, writeTool, fs.WriteFileInput{
		Path:    filepath.Join(extraDir, "new.txt"),
		Content: "written",
	}); err != nil {
		t.Fatalf("write to an additional directory failed: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(extraDir, "new.txt"))
	if err != nil {
		t.Fatalf("failed to read the written file: %v", err)
	}
	if string(data) != "written" {
		t.Errorf("written content = %q, want %q", string(data), "written")
	}

	listTool := newListTool(t, cfg)
	listResult, err := executeTool(t, listTool, fs.ListFilesInput{Path: extraDir})
	if err != nil {
		t.Fatalf("list_files in an additional directory failed: %v", err)
	}
	listOutput, ok := listResult.Data.(fs.ListFilesOutput)
	if !ok {
		t.Fatalf("list_files returned %T, want fs.ListFilesOutput", listResult.Data)
	}
	if !slices.ContainsFunc(listOutput.Files, func(entry fs.FileEntry) bool {
		return entry.Path == "extra.txt"
	}) {
		t.Errorf("list_files in additional directory missing extra.txt: %+v", listOutput.Files)
	}
}

func TestFSTools_AdditionalDirsWithoutBaseDir(t *testing.T) {
	extraDir := t.TempDir()
	outsideDir := t.TempDir()
	writeTestFile(t, filepath.Join(extraDir, "extra.txt"), "extra content")
	writeTestFile(t, filepath.Join(outsideDir, "outside.txt"), "outside content")

	readTool := newReadTool(t, fs.Config{AdditionalDirs: []string{extraDir}})

	if got := readFileOutput(t, readTool, filepath.Join(extraDir, "extra.txt")); got.Content != "extra content" {
		t.Errorf("additional directory content = %q, want %q", got.Content, "extra content")
	}
	if _, err := executeTool(t, readTool, fs.ReadFileInput{Path: filepath.Join(outsideDir, "outside.txt")}); err == nil {
		t.Error("expected an absolute path outside the additional directories to fail")
	}
	if _, err := executeTool(t, readTool, fs.ReadFileInput{Path: "outside.txt"}); err == nil {
		t.Error("expected a relative path outside the additional directories to fail")
	}

	listTool := newListTool(t, fs.Config{AdditionalDirs: []string{extraDir}})
	if _, err := executeTool(t, listTool, fs.ListFilesInput{Path: outsideDir}); err == nil {
		t.Error("expected list_files outside the additional directories to fail")
	}
}

func TestFSTools_Annotations(t *testing.T) {
	cfg := fs.Config{BaseDir: t.TempDir()}
	cases := []struct {
		name        string
		tool        tool.Tool
		readOnly    bool
		destructive bool
	}{
		{name: "read_file", tool: newReadTool(t, cfg), readOnly: true},
		{name: "list_files", tool: newListTool(t, cfg), readOnly: true},
		{name: "glob_files", tool: newGlobTool(t, cfg), readOnly: true},
		{name: "grep_files", tool: newGrepTool(t, cfg), readOnly: true},
		{name: "write_file", tool: newWriteTool(t, cfg), destructive: true},
		{name: "edit_file", tool: newEditTool(t, cfg), destructive: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spec := tc.tool.Spec()
			if spec.Name != tc.name {
				t.Errorf("tool name = %q, want %q", spec.Name, tc.name)
			}
			if spec.Annotations.ReadOnly != tc.readOnly {
				t.Errorf("ReadOnly = %v, want %v", spec.Annotations.ReadOnly, tc.readOnly)
			}
			if spec.Annotations.Destructive != tc.destructive {
				t.Errorf("Destructive = %v, want %v", spec.Annotations.Destructive, tc.destructive)
			}
			if tc.readOnly && !spec.Annotations.Idempotent {
				t.Error("read-only tool is not marked idempotent")
			}
		})
	}
}

func TestGlobFiles(t *testing.T) {
	baseDir := t.TempDir()
	outsideDir := t.TempDir()
	writeTestFile(t, filepath.Join(baseDir, "a.txt"), "a")
	writeTestFile(t, filepath.Join(baseDir, "sub", "b.txt"), "b")
	writeTestFile(t, filepath.Join(baseDir, "sub", "deep", "c.go"), "package deep")
	writeTestFile(t, filepath.Join(outsideDir, "secret.txt"), "secret")

	if err := os.Symlink(outsideDir, filepath.Join(baseDir, "escape-dir")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if err := os.Symlink(filepath.Join(outsideDir, "secret.txt"), filepath.Join(baseDir, "escape.txt")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	globTool := newGlobTool(t, fs.Config{BaseDir: baseDir})

	recursive := globResults(t, globTool, fs.GlobFilesInput{Pattern: "**/*.txt"})
	wantRecursive := []string{"a.txt", filepath.Join("sub", "b.txt")}
	if !slices.Equal(recursive.Matches, wantRecursive) {
		t.Errorf("recursive matches = %v, want %v", recursive.Matches, wantRecursive)
	}
	if recursive.Total != len(wantRecursive) || recursive.Truncated {
		t.Errorf("recursive total/truncated = %d/%v, want %d/false", recursive.Total, recursive.Truncated, len(wantRecursive))
	}
	for _, match := range recursive.Matches {
		if strings.Contains(match, "escape") {
			t.Errorf("escaping symlink target appeared in results: %q", match)
		}
	}

	bounded := globResults(t, globTool, fs.GlobFilesInput{Pattern: "**/*.txt", MaxResults: 1})
	if len(bounded.Matches) != 1 || !bounded.Truncated {
		t.Errorf("bounded matches/truncated = %v/%v, want 1/true", bounded.Matches, bounded.Truncated)
	}
	if !slices.Equal(bounded.Matches, []string{"a.txt"}) {
		t.Errorf("bounded match = %v, want [a.txt]", bounded.Matches)
	}

	byName := globResults(t, globTool, fs.GlobFilesInput{Pattern: "*.go"})
	wantByName := []string{filepath.Join("sub", "deep", "c.go")}
	if !slices.Equal(byName.Matches, wantByName) {
		t.Errorf("basename matches = %v, want %v", byName.Matches, wantByName)
	}

	fromSub := globResults(t, globTool, fs.GlobFilesInput{Pattern: "**/*.txt", Path: "sub"})
	wantFromSub := []string{filepath.Join("sub", "b.txt")}
	if !slices.Equal(fromSub.Matches, wantFromSub) {
		t.Errorf("matches from sub = %v, want %v", fromSub.Matches, wantFromSub)
	}

	singleFile := globResults(t, globTool, fs.GlobFilesInput{Pattern: "*.txt", Path: "a.txt"})
	if !slices.Equal(singleFile.Matches, []string{"a.txt"}) {
		t.Errorf("single-file matches = %v, want [a.txt]", singleFile.Matches)
	}

	if _, err := executeTool(t, globTool, fs.GlobFilesInput{
		Pattern: "**",
		Path:    filepath.Join(outsideDir, "secret.txt"),
	}); err == nil {
		t.Error("expected glob_files with an escaping start path to fail")
	}
	if _, err := executeTool(t, globTool, fs.GlobFilesInput{Pattern: "[z-a]"}); !errors.Is(err, tool.ErrInvalidInput) {
		t.Errorf("descending glob range error = %v, want tool.ErrInvalidInput", err)
	}

	duplicateRoot := newGlobTool(t, fs.Config{BaseDir: baseDir, AdditionalDirs: []string{baseDir}})
	deduped := globResults(t, duplicateRoot, fs.GlobFilesInput{Pattern: "**/*.txt"})
	if !slices.Equal(deduped.Matches, wantRecursive) {
		t.Errorf("duplicate-root matches = %v, want %v", deduped.Matches, wantRecursive)
	}
}

func TestGrepFiles(t *testing.T) {
	baseDir := t.TempDir()
	outsideDir := t.TempDir()
	writeTestFile(t, filepath.Join(baseDir, "a.txt"), "Hello world\nneedle here\n")
	writeTestFile(t, filepath.Join(baseDir, "sub", "b.md"), "needle again\nnothing\n")
	writeTestFile(t, filepath.Join(baseDir, "sub", "c.go"), "package sub\n\nfunc needle() {}\n")
	writeTestFile(t, filepath.Join(baseDir, "binary.bin"), "needle\x00binary\n")
	writeTestFile(t, filepath.Join(baseDir, "huge.txt"), strings.Repeat("x", (1<<20)+1)+"\nneedle\n")
	writeTestFile(t, filepath.Join(outsideDir, "secret.txt"), "needle\n")

	if err := os.Symlink(outsideDir, filepath.Join(baseDir, "escape-dir")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if err := os.Symlink(filepath.Join(outsideDir, "secret.txt"), filepath.Join(baseDir, "escape.txt")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	grepTool := newGrepTool(t, fs.Config{BaseDir: baseDir})

	literal := grepResults(t, grepTool, fs.GrepFilesInput{Query: "needle"})
	wantLiteral := []fs.GrepMatch{
		{Path: "a.txt", Line: 2, Text: "needle here"},
		{Path: filepath.Join("sub", "b.md"), Line: 1, Text: "needle again"},
		{Path: filepath.Join("sub", "c.go"), Line: 3, Text: "func needle() {}"},
	}
	if !slices.Equal(literal.Matches, wantLiteral) {
		t.Errorf("literal matches = %+v, want %+v", literal.Matches, wantLiteral)
	}
	if literal.Total != len(wantLiteral) || literal.Truncated {
		t.Errorf("literal total/truncated = %d/%v, want %d/false", literal.Total, literal.Truncated, len(wantLiteral))
	}

	regex := grepResults(t, grepTool, fs.GrepFilesInput{Query: "H.llo w[a-z]+d", Regex: true})
	wantRegex := []fs.GrepMatch{{Path: "a.txt", Line: 1, Text: "Hello world"}}
	if !slices.Equal(regex.Matches, wantRegex) {
		t.Errorf("regex matches = %+v, want %+v", regex.Matches, wantRegex)
	}

	literalDot := grepResults(t, grepTool, fs.GrepFilesInput{Query: "H.llo"})
	if len(literalDot.Matches) != 0 {
		t.Errorf("literal query matched a regex wildcard: %+v", literalDot.Matches)
	}

	if _, err := executeTool(t, grepTool, fs.GrepFilesInput{Query: "(", Regex: true}); !errors.Is(err, tool.ErrInvalidInput) {
		t.Errorf("invalid regex error = %v, want tool.ErrInvalidInput", err)
	}

	caseSensitive := grepResults(t, grepTool, fs.GrepFilesInput{Query: "HELLO"})
	if len(caseSensitive.Matches) != 0 {
		t.Errorf("case-sensitive query matched: %+v", caseSensitive.Matches)
	}
	caseInsensitive := grepResults(t, grepTool, fs.GrepFilesInput{Query: "HELLO", IgnoreCase: true})
	wantInsensitive := []fs.GrepMatch{{Path: "a.txt", Line: 1, Text: "Hello world"}}
	if !slices.Equal(caseInsensitive.Matches, wantInsensitive) {
		t.Errorf("case-insensitive matches = %+v, want %+v", caseInsensitive.Matches, wantInsensitive)
	}

	markdown := grepResults(t, grepTool, fs.GrepFilesInput{Query: "needle", Glob: "*.md"})
	wantMarkdown := []fs.GrepMatch{{Path: filepath.Join("sub", "b.md"), Line: 1, Text: "needle again"}}
	if !slices.Equal(markdown.Matches, wantMarkdown) {
		t.Errorf("glob-filtered matches = %+v, want %+v", markdown.Matches, wantMarkdown)
	}

	nested := grepResults(t, grepTool, fs.GrepFilesInput{Query: "needle", Glob: "sub/**"})
	wantNested := []fs.GrepMatch{
		{Path: filepath.Join("sub", "b.md"), Line: 1, Text: "needle again"},
		{Path: filepath.Join("sub", "c.go"), Line: 3, Text: "func needle() {}"},
	}
	if !slices.Equal(nested.Matches, wantNested) {
		t.Errorf("nested glob matches = %+v, want %+v", nested.Matches, wantNested)
	}

	fromSub := grepResults(t, grepTool, fs.GrepFilesInput{Query: "needle", Path: "sub"})
	if !slices.Equal(fromSub.Matches, wantNested) {
		t.Errorf("matches from sub = %+v, want %+v", fromSub.Matches, wantNested)
	}

	singleFile := grepResults(t, grepTool, fs.GrepFilesInput{Query: "needle", Path: "a.txt"})
	wantSingle := []fs.GrepMatch{{Path: "a.txt", Line: 2, Text: "needle here"}}
	if !slices.Equal(singleFile.Matches, wantSingle) {
		t.Errorf("single-file matches = %+v, want %+v", singleFile.Matches, wantSingle)
	}

	bounded := grepResults(t, grepTool, fs.GrepFilesInput{Query: "needle", MaxResults: 1})
	wantBounded := []fs.GrepMatch{{Path: "a.txt", Line: 2, Text: "needle here"}}
	if !slices.Equal(bounded.Matches, wantBounded) || !bounded.Truncated {
		t.Errorf("bounded matches/truncated = %+v/%v, want %+v/true", bounded.Matches, bounded.Truncated, wantBounded)
	}
	exact := grepResults(t, grepTool, fs.GrepFilesInput{Query: "H.llo w[a-z]+d", Regex: true, MaxResults: 1})
	if len(exact.Matches) != 1 || exact.Truncated {
		t.Errorf("exact-limit matches/truncated = %+v/%v, want 1/false", exact.Matches, exact.Truncated)
	}

	if _, err := executeTool(t, grepTool, fs.GrepFilesInput{
		Query: "needle",
		Path:  filepath.Join(outsideDir, "secret.txt"),
	}); err == nil {
		t.Error("expected grep_files with an escaping start path to fail")
	}
	if _, err := executeTool(t, grepTool, fs.GrepFilesInput{Query: "needle", Glob: "["}); !errors.Is(err, tool.ErrInvalidInput) {
		t.Errorf("invalid glob error = %v, want tool.ErrInvalidInput", err)
	}
	if _, err := executeTool(t, grepTool, fs.GrepFilesInput{Query: "needle", Glob: "[z-a]"}); !errors.Is(err, tool.ErrInvalidInput) {
		t.Errorf("descending glob range error = %v, want tool.ErrInvalidInput", err)
	}
	for _, regex := range []bool{false, true} {
		if _, err := executeTool(t, grepTool, fs.GrepFilesInput{Query: "", Regex: regex}); !errors.Is(err, tool.ErrInvalidInput) {
			t.Errorf("empty query (regex=%v) error = %v, want tool.ErrInvalidInput", regex, err)
		}
	}
}

func TestFSTools_DanglingSymlinkContainment(t *testing.T) {
	baseDir := t.TempDir()
	outsideDir := t.TempDir()
	writeTool := newWriteTool(t, fs.Config{BaseDir: baseDir})

	if err := os.Symlink(filepath.Join(outsideDir, "pwned.txt"), filepath.Join(baseDir, "dangling.txt")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if _, err := executeTool(t, writeTool, fs.WriteFileInput{Path: "dangling.txt", Content: "escaped"}); err == nil {
		t.Fatal("expected a dangling symlink outside the roots to fail")
	}
	if _, err := os.Stat(filepath.Join(outsideDir, "pwned.txt")); !errors.Is(err, iofs.ErrNotExist) {
		t.Fatalf("write escaped through a dangling symlink: stat error = %v", err)
	}

	// A dangling symlink whose target stays inside the root remains writable.
	if err := os.MkdirAll(filepath.Join(baseDir, "sub"), 0o755); err != nil {
		t.Fatalf("failed to create sub directory: %v", err)
	}
	if err := os.Symlink(filepath.Join("sub", "created.txt"), filepath.Join(baseDir, "inside-link.txt")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if _, err := executeTool(t, writeTool, fs.WriteFileInput{Path: "inside-link.txt", Content: "inside"}); err != nil {
		t.Fatalf("write through an in-root dangling symlink failed: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(baseDir, "sub", "created.txt"))
	if err != nil {
		t.Fatalf("failed to read the symlink target: %v", err)
	}
	if string(data) != "inside" {
		t.Errorf("symlink target content = %q, want %q", string(data), "inside")
	}
}

func TestFSTools_ConfigValidationAndClone(t *testing.T) {
	if _, err := fs.NewReadFileTool(fs.Config{AdditionalDirs: []string{"", "   "}}); err == nil {
		t.Error("expected blank additional directories to be rejected")
	}
	if _, err := fs.NewGlobFilesTool(fs.Config{AdditionalDirs: []string{""}}); err == nil {
		t.Error("expected a blank additional directory to be rejected by glob_files")
	}
	if _, err := fs.NewReadFileTool(fs.Config{BaseDir: "   "}); err == nil {
		t.Error("expected a blank base directory to be rejected")
	}

	baseDir := t.TempDir()
	extraDir := t.TempDir()
	outsideDir := t.TempDir()
	writeTestFile(t, filepath.Join(extraDir, "extra.txt"), "extra content")
	writeTestFile(t, filepath.Join(outsideDir, "secret.txt"), "secret content")

	dirs := []string{extraDir}
	readTool, err := fs.NewReadFileTool(fs.Config{BaseDir: baseDir, AdditionalDirs: dirs})
	if err != nil {
		t.Fatalf("failed to create read_file tool: %v", err)
	}
	dirs[0] = outsideDir

	if _, err := executeTool(t, readTool, fs.ReadFileInput{Path: filepath.Join(outsideDir, "secret.txt")}); err == nil {
		t.Error("mutating AdditionalDirs after construction widened the sandbox")
	}
	if got := readFileOutput(t, readTool, filepath.Join(extraDir, "extra.txt")); got.Content != "extra content" {
		t.Errorf("cloned additional directory content = %q, want %q", got.Content, "extra content")
	}
}

func TestGlobFiles_NestedRoots(t *testing.T) {
	baseDir := t.TempDir()
	writeTestFile(t, filepath.Join(baseDir, "root.txt"), "root")
	writeTestFile(t, filepath.Join(baseDir, "sub", "nested", "n.txt"), "nested")

	globTool := newGlobTool(t, fs.Config{
		BaseDir:        baseDir,
		AdditionalDirs: []string{filepath.Join(baseDir, "sub")},
	})

	nested := globResults(t, globTool, fs.GlobFilesInput{Pattern: "nested/*.txt"})
	wantNested := []string{filepath.Join("sub", "nested", "n.txt")}
	if !slices.Equal(nested.Matches, wantNested) {
		t.Errorf("nested-root matches = %v, want %v", nested.Matches, wantNested)
	}

	// A file reachable through both roots is emitted once.
	all := globResults(t, globTool, fs.GlobFilesInput{Pattern: "**/*.txt"})
	wantAll := []string{"root.txt", filepath.Join("sub", "nested", "n.txt")}
	if !slices.Equal(all.Matches, wantAll) {
		t.Errorf("nested-root dedup matches = %v, want %v", all.Matches, wantAll)
	}
}

func TestFSTools_UnreadableRootStillSearches(t *testing.T) {
	extraDir := t.TempDir()
	writeTestFile(t, filepath.Join(extraDir, "extra.txt"), "needle")

	badParent := t.TempDir()
	badRoot := filepath.Join(badParent, "noperm")
	if err := os.Mkdir(badRoot, 0o755); err != nil {
		t.Fatalf("failed to create unreadable root: %v", err)
	}
	if err := os.Chmod(badParent, 0o000); err != nil {
		t.Fatalf("failed to make root unreadable: %v", err)
	}
	t.Cleanup(func() {
		_ = os.Chmod(badParent, 0o755)
	})

	readTool, err := fs.NewReadFileTool(fs.Config{AdditionalDirs: []string{badRoot, extraDir}})
	if err != nil {
		t.Fatalf("failed to create read_file tool: %v", err)
	}
	if got := readFileOutput(t, readTool, filepath.Join(extraDir, "extra.txt")); got.Content != "needle" {
		t.Errorf("accessible root content = %q, want %q", got.Content, "needle")
	}

	globTool := newGlobTool(t, fs.Config{BaseDir: extraDir, AdditionalDirs: []string{badRoot}})
	matches := globResults(t, globTool, fs.GlobFilesInput{Pattern: "*.txt"})
	if !slices.Equal(matches.Matches, []string{"extra.txt"}) {
		t.Errorf("accessible-root matches = %v, want [extra.txt]", matches.Matches)
	}
}

func TestFSTools_ReviewRegressions(t *testing.T) {
	t.Run("dangling symlink with missing parent traversal is rejected", func(t *testing.T) {
		root := t.TempDir()
		outside := t.TempDir()
		writeTestFile(t, filepath.Join(outside, "secret.txt"), "top-secret")
		if err := os.Symlink(outside, filepath.Join(root, "escape")); err != nil {
			t.Fatalf("symlink escape: %v", err)
		}
		if err := os.Symlink("missing/../escape/secret.txt", filepath.Join(root, "trick")); err != nil {
			t.Fatalf("symlink trick: %v", err)
		}

		grepTool := newGrepTool(t, fs.Config{BaseDir: root})
		raw, _ := json.Marshal(fs.GrepFilesInput{Query: "top-secret", Path: "trick"})
		if _, err := grepTool.Execute(context.Background(), tool.Call{ID: "1", Name: "grep_files", Arguments: raw}); err == nil {
			t.Fatal("expected error resolving dangling missing/../escape symlink")
		}
	})

	t.Run("recursive list_files follows approved symlink to additional root", func(t *testing.T) {
		base := t.TempDir()
		extra := t.TempDir()
		writeTestFile(t, filepath.Join(extra, "sub", "item.txt"), "hello")
		if err := os.Symlink(extra, filepath.Join(base, "extra-link")); err != nil {
			t.Fatalf("symlink extra: %v", err)
		}

		listTool, err := fs.NewListFilesTool(fs.Config{BaseDir: base, AdditionalDirs: []string{extra}})
		if err != nil {
			t.Fatalf("NewListFilesTool: %v", err)
		}
		raw, _ := json.Marshal(fs.ListFilesInput{Path: "extra-link", Recursive: true})
		result, err := listTool.Execute(context.Background(), tool.Call{ID: "2", Name: "list_files", Arguments: raw})
		if err != nil {
			t.Fatalf("list_files recursive: %v", err)
		}
		out := result.Data.(fs.ListFilesOutput)
		if out.Total == 0 {
			t.Fatalf("recursive list_files via approved symlink returned 0 entries")
		}
	})

	t.Run("descending unicode glob range is rejected", func(t *testing.T) {
		root := t.TempDir()
		globTool := newGlobTool(t, fs.Config{BaseDir: root})
		raw, _ := json.Marshal(fs.GlobFilesInput{Pattern: "[ê-é].txt"})
		if _, err := globTool.Execute(context.Background(), tool.Call{ID: "3", Name: "glob_files", Arguments: raw}); !errors.Is(err, tool.ErrInvalidInput) {
			t.Fatalf("err = %v, want tool.ErrInvalidInput", err)
		}
	})

	t.Run("grep explicit file honors pre-canceled context", func(t *testing.T) {
		root := t.TempDir()
		writeTestFile(t, filepath.Join(root, "empty.txt"), "")
		grepTool := newGrepTool(t, fs.Config{BaseDir: root})
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		raw, _ := json.Marshal(fs.GrepFilesInput{Query: "x", Path: "empty.txt"})
		if _, err := grepTool.Execute(ctx, tool.Call{ID: "4", Name: "grep_files", Arguments: raw}); !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
	})
}
