// Command doccheck extracts fenced Go code blocks from README.md and docs/ and
// verifies that they compile against the local repository modules.
//
// Usage:
//
//	go run ./scripts/doccheck
//
// Fenced blocks tagged with "no-compile" (for example ```go no-compile) are
// skipped; use that tag only for pure interface or type declaration excerpts.
package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

type codeBlock struct {
	file       string
	blockIndex int
	startLine  int // 1-based line number of the first code line inside the fence
	noCompile  bool
	code       string
}

type compiledBlock struct {
	block    codeBlock
	dirName  string
	fileName string
	isTest   bool
	lineMap  []int // optional 1-based generated line -> 1-based snippet line
}

type compileFailure struct {
	block   codeBlock
	message string
}

var knownImports = map[string]string{
	// Standard library packages commonly used in Gojent docs.
	"bytes":    "bytes",
	"cmp":      "cmp",
	"context":  "context",
	"errors":   "errors",
	"fmt":      "fmt",
	"http":     "net/http",
	"io":       "io",
	"log":      "log",
	"os":       "os",
	"filepath": "path/filepath",
	"slices":   "slices",
	"strconv":  "strconv",
	"strings":  "strings",
	"sync":     "sync",
	"testing":  "testing",
	"time":     "time",
	"url":      "net/url",

	// Gojent root and child modules.
	"agent":       "github.com/ijaidev/gojent/core/agent",
	"llm":         "github.com/ijaidev/gojent/core/llm",
	"llmtest":     "github.com/ijaidev/gojent/core/llm/llmtest",
	"session":     "github.com/ijaidev/gojent/core/session",
	"sessiontest": "github.com/ijaidev/gojent/core/session/sessiontest",
	"tool":        "github.com/ijaidev/gojent/core/tool",
	"tools":       "github.com/ijaidev/gojent/tools",
	"exec":        "github.com/ijaidev/gojent/tools/exec",
	"fs":          "github.com/ijaidev/gojent/tools/fs",
	"task":        "github.com/ijaidev/gojent/tools/task",
	"web":         "github.com/ijaidev/gojent/tools/web",
	"mockllm":     "github.com/ijaidev/gojent/providers/mockllm",
	"anthropic":   "github.com/ijaidev/gojent/providers/anthropic",
	"google":      "github.com/ijaidev/gojent/providers/google",
	"openai":      "github.com/ijaidev/gojent/providers/openai",
	"sqlite":      "github.com/ijaidev/gojent/stores/sqlite",
	"postgres":    "github.com/ijaidev/gojent/stores/postgres",
	"mcp":         "github.com/ijaidev/gojent/mcp",
	"telemetry":   "github.com/ijaidev/gojent/telemetry",
}

type summary struct {
	files    int
	compiled int
	skipped  int
}

func main() {
	root := flag.String("root", ".", "repository root")
	flag.Parse()

	res, failures, err := run(*root)
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "doccheck: %v\n", err)
		os.Exit(2)
	}
	for _, f := range failures {
		_, _ = fmt.Fprintf(os.Stderr, "%s:%d (block #%d):\n%s\n", f.block.file, f.block.startLine, f.block.blockIndex, f.message)
	}
	if len(failures) > 0 {
		_, _ = fmt.Fprintf(os.Stderr, "doccheck: %d snippet(s) failed to compile\n", len(failures))
		os.Exit(1)
	}
	_, _ = fmt.Printf("doccheck: compiled %d Go snippet(s) across %d file(s) (%d no-compile skipped)\n", res.compiled, res.files, res.skipped)
}

func run(root string) (summary, []compileFailure, error) {
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return summary{}, nil, fmt.Errorf("resolve root: %w", err)
	}

	files, err := collectMarkdownFiles(absRoot)
	if err != nil {
		return summary{}, nil, err
	}

	var blocks []codeBlock
	var refFailures []compileFailure
	var skipped int
	for _, rel := range files {
		content, err := os.ReadFile(filepath.Join(absRoot, filepath.FromSlash(rel)))
		if err != nil {
			return summary{}, nil, fmt.Errorf("read %s: %w", rel, err)
		}
		text := string(content)
		refFailures = append(refFailures, checkJustfileRefs(absRoot, rel, text)...)
		extracted, err := extractGoBlocks(rel, text)
		if err != nil {
			return summary{}, nil, err
		}
		for _, b := range extracted {
			if b.noCompile {
				skipped++
				continue
			}
			blocks = append(blocks, b)
		}
	}

	res := summary{
		files:    len(files),
		compiled: len(blocks),
		skipped:  skipped,
	}
	if len(blocks) == 0 {
		return res, refFailures, nil
	}

	failures, err := compileBlocks(absRoot, blocks)
	if err != nil {
		return res, nil, err
	}
	failures = append(failures, refFailures...)
	sort.Slice(failures, func(i, j int) bool {
		if failures[i].block.file != failures[j].block.file {
			return failures[i].block.file < failures[j].block.file
		}
		return failures[i].block.startLine < failures[j].block.startLine
	})
	return res, failures, nil
}

var justfileRefRe = regexp.MustCompile(`just\s+--justfile(?:\s+|=)(?:"([^"]+)"|'([^']+)'|((?:\\.|[^\s"'` + "`" + `])+))`)

func checkJustfileRefs(repoRoot, file, content string) []compileFailure {
	var failures []compileFailure
	for idx, line := range strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n") {
		for _, m := range justfileRefRe.FindAllStringSubmatch(line, -1) {
			ref := m[1]
			if ref == "" {
				ref = m[2]
			}
			if ref == "" {
				ref = unescapeShellArg(m[3])
			}
			if ref == "" || strings.ContainsAny(ref, "<>$*{}") {
				continue
			}
			target := filepath.Join(repoRoot, filepath.FromSlash(ref))
			if info, err := os.Stat(target); err != nil || info.IsDir() {
				failures = append(failures, compileFailure{
					block: codeBlock{
						file:      file,
						startLine: idx + 1,
					},
					message: fmt.Sprintf("  referenced justfile %q does not exist", ref),
				})
			}
		}
	}
	return failures
}

func unescapeShellArg(s string) string {
	if !strings.ContainsRune(s, '\\') {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			i++
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func collectMarkdownFiles(root string) ([]string, error) {
	var files []string

	readme := filepath.Join(root, "README.md")
	if info, err := os.Stat(readme); err == nil && !info.IsDir() {
		files = append(files, "README.md")
	}

	docsDir := filepath.Join(root, "docs")
	if info, err := os.Stat(docsDir); err == nil && info.IsDir() {
		err := filepath.WalkDir(docsDir, func(path string, entry fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if entry.IsDir() {
				name := entry.Name()
				if strings.HasPrefix(name, ".") || name == "node_modules" {
					return filepath.SkipDir
				}
				return nil
			}
			ext := strings.ToLower(filepath.Ext(path))
			if ext != ".md" && ext != ".mdx" {
				return nil
			}
			rel, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			files = append(files, filepath.ToSlash(rel))
			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("walk docs: %w", err)
		}
	}

	sort.Strings(files)
	return files, nil
}

func extractGoBlocks(file, content string) ([]codeBlock, error) {
	normalized := strings.ReplaceAll(content, "\r\n", "\n")
	lines := strings.Split(normalized, "\n")

	var blocks []codeBlock
	inFence := false
	var fenceChar byte
	var fenceLen int
	var isGo bool
	var noCompile bool
	var startLine int
	var buf []string
	blockIndex := 0

	for idx, line := range lines {
		lineNum := idx + 1
		if !inFence {
			char, length, info, ok := parseOpeningFence(line)
			if !ok {
				continue
			}
			inFence = true
			fenceChar = char
			fenceLen = length
			isGo, noCompile = parseGoInfo(info)
			startLine = lineNum + 1
			buf = buf[:0]
			continue
		}

		if isClosingFence(line, fenceChar, fenceLen) {
			if isGo {
				blockIndex++
				blocks = append(blocks, codeBlock{
					file:       file,
					blockIndex: blockIndex,
					startLine:  startLine,
					noCompile:  noCompile,
					code:       strings.Join(buf, "\n"),
				})
			}
			inFence = false
			isGo = false
			noCompile = false
			buf = buf[:0]
			continue
		}

		if isGo {
			buf = append(buf, line)
		}
	}

	if inFence && isGo {
		return nil, fmt.Errorf("%s:%d: unterminated Go code fence", file, startLine-1)
	}

	return blocks, nil
}

func parseOpeningFence(line string) (char byte, length int, info string, ok bool) {
	trimmed := trimLeadingIndent(line, 3)
	if len(trimmed) < 3 {
		return 0, 0, "", false
	}
	ch := trimmed[0]
	if ch != '`' && ch != '~' {
		return 0, 0, "", false
	}
	n := 0
	for n < len(trimmed) && trimmed[n] == ch {
		n++
	}
	if n < 3 {
		return 0, 0, "", false
	}
	rest := trimmed[n:]
	// CommonMark forbids backticks in info strings for backtick fences.
	if ch == '`' && strings.ContainsRune(rest, '`') {
		return 0, 0, "", false
	}
	return ch, n, strings.TrimSpace(rest), true
}

func isClosingFence(line string, char byte, minLen int) bool {
	trimmed := trimLeadingIndent(line, 3)
	if len(trimmed) < minLen || trimmed[0] != char {
		return false
	}
	n := 0
	for n < len(trimmed) && trimmed[n] == char {
		n++
	}
	if n < minLen {
		return false
	}
	return strings.TrimSpace(trimmed[n:]) == ""
}

func trimLeadingIndent(s string, maxSpaces int) string {
	i := 0
	for i < len(s) && i < maxSpaces && s[i] == ' ' {
		i++
	}
	return s[i:]
}

func parseGoInfo(info string) (isGo, noCompile bool) {
	if info == "" {
		return false, false
	}
	tokens := strings.FieldsFunc(info, func(r rune) bool {
		return r == ' ' || r == '\t' || r == ','
	})
	if len(tokens) == 0 {
		return false, false
	}
	lang := strings.ToLower(tokens[0])
	if lang != "go" && lang != "golang" {
		return false, false
	}
	for _, tok := range tokens[1:] {
		if strings.EqualFold(tok, "no-compile") {
			noCompile = true
		}
	}
	return true, noCompile
}

func compileBlocks(repoRoot string, blocks []codeBlock) ([]compileFailure, error) {
	tmpRoot, err := os.MkdirTemp("", "gojent-doccheck-*")
	if err != nil {
		return nil, fmt.Errorf("create temp dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(tmpRoot) }()

	goVersion := readGoVersion(filepath.Join(repoRoot, "go.mod"))
	snippetsDir := filepath.Join(tmpRoot, "snippets")
	if err := os.MkdirAll(snippetsDir, 0o755); err != nil {
		return nil, fmt.Errorf("create snippets dir: %w", err)
	}
	if err := os.WriteFile(filepath.Join(snippetsDir, "go.mod"), []byte(fmt.Sprintf("module example.com/doccheck\n\ngo %s\n", goVersion)), 0o644); err != nil {
		return nil, fmt.Errorf("write snippets go.mod: %w", err)
	}

	modDirs, err := discoverGoModules(repoRoot)
	if err != nil {
		return nil, err
	}
	var workBuf strings.Builder
	fmt.Fprintf(&workBuf, "go %s\n\nuse (\n", goVersion)
	for _, dir := range modDirs {
		fmt.Fprintf(&workBuf, "\t%s\n", strconv.Quote(dir))
	}
	fmt.Fprintf(&workBuf, "\t%s\n)\n", strconv.Quote(snippetsDir))
	goWorkPath := filepath.Join(tmpRoot, "go.work")
	if err := os.WriteFile(goWorkPath, []byte(workBuf.String()), 0o644); err != nil {
		return nil, fmt.Errorf("write go.work: %w", err)
	}

	var failures []compileFailure
	var nonTest []compiledBlock
	var testBlocks []compiledBlock

	for i, b := range blocks {
		if strings.TrimSpace(b.code) == "" {
			failures = append(failures, compileFailure{
				block:   b,
				message: "empty go code block",
			})
			continue
		}
		dirName := fmt.Sprintf("b%04d", i+1)
		pkgDir := filepath.Join(snippetsDir, dirName)
		if err := os.MkdirAll(pkgDir, 0o755); err != nil {
			return nil, fmt.Errorf("mkdir %s: %w", pkgDir, err)
		}

		src, lineMap, isTest := prepareSource(b.code)
		fileName := "snippet.go"
		if isTest {
			fileName = "snippet_test.go"
		}
		if err := os.WriteFile(filepath.Join(pkgDir, fileName), []byte(src), 0o644); err != nil {
			return nil, fmt.Errorf("write snippet %s: %w", dirName, err)
		}

		cb := compiledBlock{
			block:    b,
			dirName:  dirName,
			fileName: fileName,
			isTest:   isTest,
			lineMap:  lineMap,
		}
		if isTest {
			testBlocks = append(testBlocks, cb)
		} else {
			nonTest = append(nonTest, cb)
		}
	}

	if len(nonTest) > 0 {
		targets := make([]string, 0, len(nonTest))
		for _, cb := range nonTest {
			targets = append(targets, "./"+cb.dirName)
		}
		args := append([]string{"build"}, targets...)
		if _, err := runGo(snippetsDir, goWorkPath, args...); err != nil {
			// Batch failed: run per-block so every failing snippet is reported cleanly.
			for _, cb := range nonTest {
				out, bErr := runGo(snippetsDir, goWorkPath, "build", "-o", os.DevNull, "./"+cb.dirName)
				if bErr != nil {
					failures = append(failures, compileFailure{
						block:   cb.block,
						message: formatDiagnostics(out, cb),
					})
				}
			}
		}
	}

	for _, cb := range testBlocks {
		out, err := runGo(snippetsDir, goWorkPath, "test", "-count=1", "./"+cb.dirName)
		if err != nil {
			failures = append(failures, compileFailure{
				block:   cb.block,
				message: formatDiagnostics(out, cb),
			})
		}
	}

	sort.Slice(failures, func(i, j int) bool {
		if failures[i].block.file != failures[j].block.file {
			return failures[i].block.file < failures[j].block.file
		}
		return failures[i].block.blockIndex < failures[j].block.blockIndex
	})

	return failures, nil
}

func runGo(dir, goWorkPath string, args ...string) (string, error) {
	cmd := exec.Command("go", args...)
	cmd.Dir = dir
	env := make([]string, 0, len(os.Environ())+1)
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "GOWORK=") {
			continue
		}
		env = append(env, kv)
	}
	env = append(env, "GOWORK="+goWorkPath)
	cmd.Env = env

	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	err := cmd.Run()
	return out.String(), err
}

func discoverGoModules(root string) ([]string, error) {
	var dirs []string
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			switch entry.Name() {
			case ".git", ".agents", "node_modules", "vendor", ".local", "testdata", "site":
				return filepath.SkipDir
			}
			return nil
		}
		if entry.Name() == "go.mod" {
			dirs = append(dirs, filepath.Dir(path))
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("discover modules: %w", err)
	}
	sort.Strings(dirs)
	return dirs, nil
}

func readGoVersion(goModPath string) string {
	data, err := os.ReadFile(goModPath)
	if err != nil {
		return "1.25.5"
	}
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[0] == "go" {
			return fields[1]
		}
	}
	return "1.25.5"
}

var packageDeclRe = regexp.MustCompile(`(?m)^\s*package\s+[A-Za-z_][A-Za-z0-9_]*\b`)

func prepareSource(code string) (source string, lineMap []int, isTest bool) {
	if packageDeclRe.MatchString(code) {
		return code + "\n", nil, hasTestFunc(code)
	}

	rawLines := strings.Split(code, "\n")
	leadingBlank := 0
	for leadingBlank < len(rawLines) && strings.TrimSpace(rawLines[leadingBlank]) == "" {
		leadingBlank++
	}
	trimmed := strings.TrimRight(strings.Join(rawLines[leadingBlank:], "\n"), " \t\r\n")

	importsSection, body := splitLeadingImports(trimmed)
	var impLines []string
	if importsSection != "" {
		impLines = strings.Split(importsSection, "\n")
	}
	bodyLines := strings.Split(body, "\n")

	// Try parsing body as package-level declarations first.
	pkgLevelPrefix := "package snippet\n"
	if importsSection != "" {
		pkgLevelPrefix += importsSection + "\n"
	}
	fset := token.NewFileSet()
	wrapInFunc := false
	if _, err := parser.ParseFile(fset, "snippet.go", pkgLevelPrefix+body+"\n", 0); err != nil {
		wrapInFunc = true
	}

	candidate := body + "\n"
	prefix := pkgLevelPrefix
	if wrapInFunc {
		prefix = pkgLevelPrefix + "func _() {\n"
		candidate = body + "\n}\n"
	}

	full := prefix + candidate
	missing := detectMissingImports(full)

	var out strings.Builder
	// lineMap is 1-indexed by generated line number -> 1-based line number in code.
	lineMap = []int{0}
	appendMapped := func(line string, origLine int) {
		out.WriteString(line)
		out.WriteByte('\n')
		lineMap = append(lineMap, origLine)
	}

	origImpStart := leadingBlank + 1
	origBodyStart := leadingBlank + len(impLines) + 1

	appendMapped("package snippet", 1)
	if len(missing) > 0 {
		appendMapped("import (", 1)
		for _, path := range missing {
			appendMapped(fmt.Sprintf("\t%q", path), 1)
		}
		appendMapped(")", 1)
	}
	for i, line := range impLines {
		appendMapped(line, origImpStart+i)
	}
	if wrapInFunc {
		appendMapped("func _() {", origBodyStart)
	}
	for i, line := range bodyLines {
		appendMapped(line, origBodyStart+i)
	}
	if wrapInFunc {
		appendMapped("}", origBodyStart+len(bodyLines)-1)
	}

	finalSrc := out.String()
	return finalSrc, lineMap, hasTestFunc(finalSrc)
}

func splitLeadingImports(code string) (importsSection, body string) {
	lines := strings.Split(code, "\n")
	var impLines []string
	i := 0
	inBlock := false
	for i < len(lines) {
		trimmed := strings.TrimSpace(lines[i])
		if inBlock {
			impLines = append(impLines, lines[i])
			if trimmed == ")" {
				inBlock = false
			}
			i++
			continue
		}
		if trimmed == "" || strings.HasPrefix(trimmed, "//") {
			if len(impLines) == 0 {
				// Keep leading comments with body unless imports follow.
				j := i
				for j < len(lines) {
					t := strings.TrimSpace(lines[j])
					if t == "" || strings.HasPrefix(t, "//") {
						j++
						continue
					}
					if strings.HasPrefix(t, "import ") || strings.HasPrefix(t, "import(") {
						break
					}
					return "", code
				}
				if j >= len(lines) {
					return "", code
				}
			}
			impLines = append(impLines, lines[i])
			i++
			continue
		}
		if strings.HasPrefix(trimmed, "import ") || strings.HasPrefix(trimmed, "import(") {
			impLines = append(impLines, lines[i])
			if strings.Contains(trimmed, "(") && !strings.Contains(trimmed, ")") {
				inBlock = true
			}
			i++
			continue
		}
		break
	}
	if len(impLines) == 0 {
		return "", code
	}
	return strings.Join(impLines, "\n"), strings.Join(lines[i:], "\n")
}

func detectMissingImports(src string) []string {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "snippet.go", src, 0)
	if err != nil && file == nil {
		return nil
	}

	alreadyImported := make(map[string]bool)
	for _, spec := range file.Imports {
		path, uErr := strconv.Unquote(spec.Path.Value)
		if uErr != nil {
			continue
		}
		name := filepath.Base(path)
		if spec.Name != nil {
			name = spec.Name.Name
		}
		alreadyImported[name] = true
	}

	declared := collectDeclaredIdents(file)

	needed := make(map[string]string)
	ast.Inspect(file, func(n ast.Node) bool {
		sel, ok := n.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		ident, ok := sel.X.(*ast.Ident)
		if !ok || declared[ident.Name] {
			return true
		}
		if alreadyImported[ident.Name] {
			return true
		}
		if pkgPath, exists := knownImports[ident.Name]; exists {
			needed[pkgPath] = pkgPath
		}
		return true
	})

	paths := make([]string, 0, len(needed))
	for p := range needed {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	return paths
}

func collectDeclaredIdents(file *ast.File) map[string]bool {
	declared := make(map[string]bool)
	record := func(ident *ast.Ident) {
		if ident != nil && ident.Name != "" && ident.Name != "_" {
			declared[ident.Name] = true
		}
	}
	recordFields := func(fl *ast.FieldList) {
		if fl == nil {
			return
		}
		for _, field := range fl.List {
			for _, name := range field.Names {
				record(name)
			}
		}
	}
	ast.Inspect(file, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.FuncDecl:
			record(node.Name)
			recordFields(node.Recv)
			if node.Type != nil {
				recordFields(node.Type.Params)
				recordFields(node.Type.Results)
			}
		case *ast.FuncLit:
			if node.Type != nil {
				recordFields(node.Type.Params)
				recordFields(node.Type.Results)
			}
		case *ast.ValueSpec:
			for _, name := range node.Names {
				record(name)
			}
		case *ast.TypeSpec:
			record(node.Name)
		case *ast.AssignStmt:
			if node.Tok == token.DEFINE {
				for _, lhs := range node.Lhs {
					if ident, ok := lhs.(*ast.Ident); ok {
						record(ident)
					}
				}
			}
		case *ast.RangeStmt:
			if node.Tok == token.DEFINE {
				if ident, ok := node.Key.(*ast.Ident); ok {
					record(ident)
				}
				if ident, ok := node.Value.(*ast.Ident); ok {
					record(ident)
				}
			}
		}
		return true
	})
	return declared
}

var testFuncRe = regexp.MustCompile(`(?m)^func\s+(Test|Benchmark|Example)[A-Za-z0-9_]*\s*\(`)

func hasTestFunc(src string) bool {
	return testFuncRe.MatchString(src)
}

var diagLineRe = regexp.MustCompile(`^(?:(?:\./)?(?:[A-Za-z0-9_.-]+/)*(?:snippet(?:_test)?\.go)):(\d+):(\d+:)?\s*(.*)$`)

func formatDiagnostics(raw string, cb compiledBlock) string {
	lines := strings.Split(strings.TrimSpace(raw), "\n")
	var out []string
	for _, line := range lines {
		if strings.HasPrefix(line, "# ") {
			continue
		}
		if m := diagLineRe.FindStringSubmatch(line); m != nil {
			compLine, err := strconv.Atoi(m[1])
			if err == nil {
				docLine := cb.block.startLine + compLine - 1
				if cb.lineMap != nil {
					if compLine >= 1 && compLine < len(cb.lineMap) {
						docLine = cb.block.startLine + cb.lineMap[compLine] - 1
					} else {
						docLine = cb.block.startLine
					}
				}
				if docLine < cb.block.startLine {
					docLine = cb.block.startLine
				}
				col := m[2]
				msg := m[3]
				out = append(out, fmt.Sprintf("  %s:%d:%s %s", cb.block.file, docLine, col, msg))
				continue
			}
		}
		if strings.TrimSpace(line) != "" {
			out = append(out, "  "+line)
		}
	}
	if len(out) == 0 {
		return errors.New(strings.TrimSpace(raw)).Error()
	}
	return strings.Join(out, "\n")
}
