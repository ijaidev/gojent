// Command archcheck enforces Gojent's module boundaries and static repo invariants.
//
// It parses Go ASTs without type-checking or loading external packages, so it is
// fast, works without a Go workspace, and never downloads modules. Run it from
// the repository root:
//
//	go run ./scripts/archcheck
package main

import (
	"flag"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

const modulePath = "github.com/ijaidev/gojent"

var snakeCaseTagRe = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)

var requiredModuleRecipes = []string{"test", "vet", "build", "lint", "tidy", "tidy-check"}

var requiredRecipeRegexes = func() map[string]*regexp.Regexp {
	m := make(map[string]*regexp.Regexp, len(requiredModuleRecipes))
	for _, recipe := range requiredModuleRecipes {
		// Match a zero-argument Just recipe header (optional @ prefix,
		// followed by ":" that is not ":=" variable assignment).
		m[recipe] = regexp.MustCompile(`(?m)^@?` + regexp.QuoteMeta(recipe) + `[ \t]*:(?:[^=\r\n]|$)`)
	}
	return m
}()

type testCallGraph struct {
	entries map[string]bool
	direct  map[string]bool
	calls   map[string][]string
}

func newTestCallGraph() *testCallGraph {
	return &testCallGraph{
		entries: map[string]bool{},
		direct:  map[string]bool{},
		calls:   map[string][]string{},
	}
}

func (g *testCallGraph) hasReachableConformance() bool {
	if g == nil || len(g.entries) == 0 || len(g.direct) == 0 {
		return false
	}
	visited := make(map[string]bool, len(g.entries))
	queue := make([]string, 0, len(g.entries))
	for entry := range g.entries {
		visited[entry] = true
		queue = append(queue, entry)
	}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		if g.direct[cur] {
			return true
		}
		for _, next := range g.calls[cur] {
			if !visited[next] {
				visited[next] = true
				queue = append(queue, next)
			}
		}
	}
	return false
}

type violation struct {
	file       string
	line       int
	from       string
	importPath string
	reason     string
}

func (v violation) String() string {
	return fmt.Sprintf("%s:%d: %s imports %q: %s", v.file, v.line, v.from, v.importPath, v.reason)
}

func main() {
	root := flag.String("root", ".", "repository root")
	flag.Parse()

	violations, err := run(*root)
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "archcheck: %v\n", err)
		os.Exit(2)
	}
	for _, v := range violations {
		_, _ = fmt.Fprintln(os.Stderr, v)
	}
	if len(violations) > 0 {
		_, _ = fmt.Fprintf(os.Stderr, "archcheck: %d violation(s)\n", len(violations))
		os.Exit(1)
	}
	_, _ = fmt.Println("archcheck: dependency boundaries are clean")
}

// run walks root, parses each Go file's AST, and returns every boundary and
// repo-invariant violation it finds. It does not execute or type-check the code.
func run(root string) ([]violation, error) {
	var violations []violation

	requires, line, err := rootGoModRequires(root)
	if err != nil {
		return nil, err
	}
	if requires {
		violations = append(violations, violation{
			file:       "go.mod",
			line:       line,
			from:       "root",
			importPath: "third-party module",
			reason:     "the root module must remain standard-library only",
		})
	}

	type providerInfo struct {
		hasGoMod       bool
		hasGoFiles     bool
		usesHTTPHeader bool
		tests          *testCallGraph
	}
	type storeInfo struct {
		hasGoFiles bool
		tests      *testCallGraph
	}

	providers := map[string]*providerInfo{}
	stores := map[string]*storeInfo{}
	var subModules []string

	err = filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			if skipDir(path, entry) {
				return filepath.SkipDir
			}
			return nil
		}

		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)

		if entry.Name() == "go.mod" {
			if rel != "go.mod" {
				modDir := filepath.ToSlash(filepath.Dir(rel))
				subModules = append(subModules, modDir)
				if strings.HasPrefix(modDir, "providers/") && !strings.HasPrefix(modDir, "providers/internal") {
					name := pathSegment(modDir+"/", "providers/")
					if providers[name] == nil {
						providers[name] = &providerInfo{tests: newTestCallGraph()}
					}
					providers[name].hasGoMod = true
				}
			}
			if line, found, err := goModContainsTestify(path); err != nil {
				return err
			} else if found {
				violations = append(violations, violation{
					file:       rel,
					line:       line,
					from:       areaFor(rel),
					importPath: "github.com/stretchr/testify",
					reason:     "testify is forbidden; use standard library testing",
				})
			}
			if line, found, err := goModContainsReplace(path); err != nil {
				return err
			} else if found {
				violations = append(violations, violation{
					file:       rel,
					line:       line,
					from:       areaFor(rel),
					importPath: "replace",
					reason:     "replace directives in go.mod are forbidden; require released module versions instead",
				})
			}
			return nil
		}

		if !strings.HasSuffix(path, ".go") {
			return nil
		}

		from := areaFor(rel)
		isTest := strings.HasSuffix(rel, "_test.go")

		if strings.HasPrefix(from, "provider:") {
			name := strings.TrimPrefix(from, "provider:")
			if providers[name] == nil {
				providers[name] = &providerInfo{tests: newTestCallGraph()}
			}
			providers[name].hasGoFiles = true
		}
		if strings.HasPrefix(from, "store:") {
			name := strings.TrimPrefix(from, "store:")
			if stores[name] == nil {
				stores[name] = &storeInfo{tests: newTestCallGraph()}
			}
			stores[name].hasGoFiles = true
		}

		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			return fmt.Errorf("parse %s: %w", rel, err)
		}

		var (
			fmtAliases          = map[string]bool{}
			fmtDotImport        bool
			osAliases           = map[string]bool{}
			osDotImport         bool
			httpHeaderAliases   = map[string]bool{}
			httpHeaderDotImport bool
			testingAliases      = map[string]bool{}
			testingDotImport    bool
			llmTestAliases      = map[string]bool{}
			llmTestDotImport    bool
			sessionTestAliases  = map[string]bool{}
			sessionTestDot      bool
		)
		for _, spec := range file.Imports {
			importPath, err := strconv.Unquote(spec.Path.Value)
			if err != nil {
				return fmt.Errorf("%s: unquote import %s: %w", rel, spec.Path.Value, err)
			}
			impLine := fset.Position(spec.Pos()).Line

			if importPath == "github.com/stretchr/testify" || strings.HasPrefix(importPath, "github.com/stretchr/testify/") {
				violations = append(violations, violation{
					file:       rel,
					line:       impLine,
					from:       from,
					importPath: importPath,
					reason:     "testify is forbidden; use standard library testing",
				})
			}

			if from == "core" && !isTest {
				if importPath == "log" || importPath == "log/slog" {
					violations = append(violations, violation{
						file:       rel,
						line:       impLine,
						from:       from,
						importPath: importPath,
						reason:     "core must not log; return package-prefixed errors or emit events",
					})
				}
				if importPath == "fmt" {
					recordImportAlias(spec, "fmt", fmtAliases, &fmtDotImport)
				}
				if importPath == "os" {
					recordImportAlias(spec, "os", osAliases, &osDotImport)
				}
			}

			if strings.HasPrefix(from, "provider:") && !isTest && importPath == modulePath+"/providers/internal/httpheader" {
				recordImportAlias(spec, "httpheader", httpHeaderAliases, &httpHeaderDotImport)
			}
			if isTest && (strings.HasPrefix(from, "provider:") || strings.HasPrefix(from, "store:")) && importPath == "testing" {
				recordImportAlias(spec, "testing", testingAliases, &testingDotImport)
			}
			if isTest && strings.HasPrefix(from, "provider:") && importPath == modulePath+"/core/llm/llmtest" {
				recordImportAlias(spec, "llmtest", llmTestAliases, &llmTestDotImport)
			}
			if isTest && strings.HasPrefix(from, "store:") && importPath == modulePath+"/core/session/sessiontest" {
				recordImportAlias(spec, "sessiontest", sessionTestAliases, &sessionTestDot)
			}

			if from == "telemetry" && !isTest && isForbiddenTelemetryImport(importPath) {
				violations = append(violations, violation{
					file:       rel,
					line:       impLine,
					from:       from,
					importPath: importPath,
					reason:     "telemetry non-test code must stay instrumentation-only and not import OpenTelemetry SDK or exporters",
				})
			}

			if isThirdParty(importPath) {
				if stdlibOnly(from) {
					violations = append(violations, violation{
						file:       rel,
						line:       impLine,
						from:       from,
						importPath: importPath,
						reason:     "this package must stay standard-library only",
					})
				}
				continue
			}
			to, ok := importArea(importPath)
			if !ok || allowed(from, to) {
				continue
			}
			violations = append(violations, violation{
				file:       rel,
				line:       impLine,
				from:       from,
				importPath: importPath,
				reason:     fmt.Sprintf("dependency direction %s -> %s is not allowed", from, to),
			})
		}

		// Check AST invariants: no fmt stdout writes in core, snake_case JSON tags in core/tools/compaction,
		// httpheader.Merge usage in external providers, and reachable conformance suite calls in tests.
		checkJSONTags := !isTest && (from == "core" || from == "tools" || from == "compaction") &&
			!strings.HasPrefix(rel, "core/llm/llmtest/") &&
			!strings.HasPrefix(rel, "core/session/sessiontest/")
		checkCoreFmt := from == "core" && !isTest && (len(fmtAliases) > 0 || fmtDotImport)
		checkHTTPHeader := strings.HasPrefix(from, "provider:") && !isTest && (len(httpHeaderAliases) > 0 || httpHeaderDotImport)

		if checkCoreFmt || checkJSONTags || checkHTTPHeader {
			ast.Inspect(file, func(n ast.Node) bool {
				switch node := n.(type) {
				case *ast.CallExpr:
					if checkCoreFmt {
						if v, ok := checkCoreFmtCall(node, fset, rel, from, fmtAliases, fmtDotImport, osAliases, osDotImport); ok {
							violations = append(violations, v)
						}
					}
					if checkHTTPHeader && isPkgFuncCall(node, httpHeaderAliases, httpHeaderDotImport, "Merge", nil) {
						providers[strings.TrimPrefix(from, "provider:")].usesHTTPHeader = true
					}
				case *ast.StructType:
					if checkJSONTags {
						violations = append(violations, checkStructJSONTags(node, fset, rel, from)...)
					}
				}
				return true
			})
		}

		if isTest && strings.HasPrefix(from, "provider:") {
			name := strings.TrimPrefix(from, "provider:")
			recordConformanceCalls(filepath.ToSlash(filepath.Dir(rel)), file, providers[name].tests, testingAliases, testingDotImport, llmTestAliases, llmTestDotImport)
		}
		if isTest && strings.HasPrefix(from, "store:") {
			name := strings.TrimPrefix(from, "store:")
			recordConformanceCalls(filepath.ToSlash(filepath.Dir(rel)), file, stores[name].tests, testingAliases, testingDotImport, sessionTestAliases, sessionTestDot)
		}

		return nil
	})
	if err != nil {
		return nil, err
	}

	// Enforce conformance test suites and shared httpheader in provider/store trees.
	for name, info := range providers {
		if info.hasGoFiles && !info.tests.hasReachableConformance() {
			violations = append(violations, violation{
				file:       "providers/" + name,
				line:       1,
				from:       "provider:" + name,
				importPath: modulePath + "/core/llm/llmtest",
				reason:     "every provider must run llmtest.Run in its test suite",
			})
		}
		if info.hasGoMod && !info.usesHTTPHeader {
			violations = append(violations, violation{
				file:       "providers/" + name,
				line:       1,
				from:       "provider:" + name,
				importPath: modulePath + "/providers/internal/httpheader",
				reason:     "external providers must validate custom HTTP headers with providers/internal/httpheader",
			})
		}
	}
	for name, info := range stores {
		if info.hasGoFiles && !info.tests.hasReachableConformance() {
			violations = append(violations, violation{
				file:       "stores/" + name,
				line:       1,
				from:       "store:" + name,
				importPath: modulePath + "/core/session/sessiontest",
				reason:     "every session store must run sessiontest.Run in its test suite",
			})
		}
	}

	// Enforce root justfile module registry and per-module standard recipes when justfile exists.
	justViolations, err := checkJustfiles(root, subModules)
	if err != nil {
		return nil, err
	}
	violations = append(violations, justViolations...)

	sort.Slice(violations, func(i, j int) bool {
		if violations[i].file != violations[j].file {
			return violations[i].file < violations[j].file
		}
		if violations[i].line != violations[j].line {
			return violations[i].line < violations[j].line
		}
		return violations[i].reason < violations[j].reason
	})
	return violations, nil
}

// skipDir keeps vendored, generated, and fixture trees out of the scan.
func skipDir(_ string, entry fs.DirEntry) bool {
	switch entry.Name() {
	case ".git", ".agents", "node_modules", "vendor", ".local", "testdata":
		return true
	}
	return false
}

// areaFor maps a repository-relative file path to the boundary it belongs to.
func areaFor(rel string) string {
	switch {
	case strings.HasPrefix(rel, "core/"):
		return "core"
	case strings.HasPrefix(rel, "providers/internal/"):
		return "providers/internal"
	case strings.HasPrefix(rel, "providers/"):
		return "provider:" + pathSegment(rel, "providers/")
	case strings.HasPrefix(rel, "stores/"):
		return "store:" + pathSegment(rel, "stores/")
	case strings.HasPrefix(rel, "tools/"):
		return "tools"
	case strings.HasPrefix(rel, "compaction/"):
		return "compaction"
	case strings.HasPrefix(rel, "mcp/"):
		return "mcp"
	case strings.HasPrefix(rel, "telemetry/"):
		return "telemetry"
	case strings.HasPrefix(rel, "codjent/internal/app/"):
		return "codjent/app"
	case strings.HasPrefix(rel, "codjent/internal/acp/"):
		return "codjent/acp"
	case strings.HasPrefix(rel, "codjent/internal/tui/"):
		return "codjent/tui"
	case strings.HasPrefix(rel, "codjent/internal/provider/"):
		return "codjent/provider"
	case strings.HasPrefix(rel, "codjent/internal/store/"):
		return "codjent/store"
	case strings.HasPrefix(rel, "codjent/cmd/"):
		return "codjent/cmd"
	case strings.HasPrefix(rel, "codjent/"):
		return "codjent/other"
	case strings.HasPrefix(rel, "examples/"):
		return "example"
	default:
		return "root"
	}
}

// importArea maps a module import path to the boundary it belongs to. The bool
// is false for imports outside this repository.
func importArea(importPath string) (string, bool) {
	if importPath == modulePath {
		return "root", true
	}
	if !strings.HasPrefix(importPath, modulePath+"/") {
		return "", false
	}

	rest := strings.TrimPrefix(importPath, modulePath+"/")
	switch {
	case rest == "core" || strings.HasPrefix(rest, "core/"):
		return "core", true
	case rest == "providers":
		return "providers", true
	case strings.HasPrefix(rest, "providers/internal/"):
		return "providers/internal", true
	case strings.HasPrefix(rest, "providers/"):
		return "provider:" + firstSegment(strings.TrimPrefix(rest, "providers/")), true
	case rest == "stores":
		return "stores", true
	case strings.HasPrefix(rest, "stores/"):
		return "store:" + firstSegment(strings.TrimPrefix(rest, "stores/")), true
	case rest == "tools" || strings.HasPrefix(rest, "tools/"):
		return "tools", true
	case rest == "compaction" || strings.HasPrefix(rest, "compaction/"):
		return "compaction", true
	case rest == "mcp" || strings.HasPrefix(rest, "mcp/"):
		return "mcp", true
	case rest == "telemetry" || strings.HasPrefix(rest, "telemetry/"):
		return "telemetry", true
	case rest == "codjent/internal/app" || strings.HasPrefix(rest, "codjent/internal/app/"):
		return "codjent/app", true
	case rest == "codjent/internal/acp" || strings.HasPrefix(rest, "codjent/internal/acp/"):
		return "codjent/acp", true
	case rest == "codjent/internal/tui" || strings.HasPrefix(rest, "codjent/internal/tui/"):
		return "codjent/tui", true
	case rest == "codjent/internal/provider" || strings.HasPrefix(rest, "codjent/internal/provider/"):
		return "codjent/provider", true
	case rest == "codjent/internal/store" || strings.HasPrefix(rest, "codjent/internal/store/"):
		return "codjent/store", true
	case rest == "codjent/cmd" || strings.HasPrefix(rest, "codjent/cmd/"):
		return "codjent/cmd", true
	case rest == "codjent" || strings.HasPrefix(rest, "codjent/"):
		return "codjent/other", true
	case rest == "examples" || strings.HasPrefix(rest, "examples/"):
		return "example", true
	default:
		return "root", true
	}
}

// allowed reports whether an import from one boundary to another is permitted.
// Third-party imports are handled separately by stdlibOnly.
func allowed(from, to string) bool {
	if from == to {
		return true
	}
	if strings.HasPrefix(from, "provider:") {
		return to == "core" || to == "providers/internal"
	}
	if strings.HasPrefix(from, "store:") {
		return to == "core"
	}

	switch from {
	case "core":
		return to == "core"
	case "tools":
		return to == "core"
	case "compaction":
		return to == "core"
	case "mcp":
		return to == "core"
	case "telemetry":
		return to == "core"
	case "providers/internal":
		return to == "core" || to == "providers/internal"
	case "codjent/app":
		return to != "codjent/tui" && to != "codjent/acp" && to != "codjent/cmd"
	case "codjent/acp":
		return to != "codjent/tui" && to != "codjent/cmd"
	case "codjent/tui":
		return to != "codjent/acp" && to != "codjent/cmd"
	case "codjent/provider", "codjent/store":
		// Concrete stores and provider catalogs may import app types and the
		// app.Store surface they implement. They must not reach upward into
		// TUI, ACP, or the command root.
		return to != "codjent/tui" && to != "codjent/acp" && to != "codjent/cmd"
	case "codjent/cmd", "codjent/other", "example", "root":
		return true
	default:
		return false
	}
}

// stdlibOnly reports whether the boundary may import third-party modules.
// providers/mockllm is the only provider that lives in the root module.
func stdlibOnly(area string) bool {
	switch area {
	case "core", "tools", "compaction", "root", "providers/internal", "provider:mockllm", "codjent/acp":
		return true
	default:
		return false
	}
}

func isThirdParty(importPath string) bool {
	if importPath == modulePath || strings.HasPrefix(importPath, modulePath+"/") {
		return false
	}
	return strings.Contains(firstSegment(importPath), ".")
}

func isForbiddenTelemetryImport(importPath string) bool {
	return importPath == "go.opentelemetry.io/otel/sdk" ||
		strings.HasPrefix(importPath, "go.opentelemetry.io/otel/sdk/") ||
		importPath == "go.opentelemetry.io/otel/exporters" ||
		strings.HasPrefix(importPath, "go.opentelemetry.io/otel/exporters/")
}

// rootGoModRequires reports whether the root go.mod declares a require block.
func rootGoModRequires(root string) (required bool, line int, err error) {
	path := filepath.Join(root, "go.mod")
	data, err := os.ReadFile(path)
	if err != nil {
		return false, 0, fmt.Errorf("read %s: %w", path, err)
	}
	for index, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "require") {
			return true, index + 1, nil
		}
	}
	return false, 0, nil
}

func pathSegment(rel, prefix string) string {
	return firstSegment(strings.TrimPrefix(rel, prefix))
}

func firstSegment(value string) string {
	if index := strings.IndexByte(value, '/'); index >= 0 {
		return value[:index]
	}
	return value
}

func goModContainsTestify(path string) (line int, found bool, err error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, false, fmt.Errorf("read %s: %w", path, err)
	}
	for i, raw := range strings.Split(string(data), "\n") {
		code, _, _ := strings.Cut(raw, "//")
		if strings.Contains(code, "github.com/stretchr/testify") {
			return i + 1, true, nil
		}
	}
	return 0, false, nil
}

func goModContainsReplace(path string) (line int, found bool, err error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, false, fmt.Errorf("read %s: %w", path, err)
	}
	for i, raw := range strings.Split(string(data), "\n") {
		code, _, _ := strings.Cut(raw, "//")
		trimmed := strings.TrimSpace(code)
		if trimmed == "replace" ||
			strings.HasPrefix(trimmed, "replace ") ||
			strings.HasPrefix(trimmed, "replace\t") ||
			strings.HasPrefix(trimmed, "replace(") {
			return i + 1, true, nil
		}
	}
	return 0, false, nil
}

var justModulesRe = regexp.MustCompile(`(?m)^modules\s*:=\s*"([^"]*)"`)

func checkJustfiles(root string, subModules []string) ([]violation, error) {
	rootJustPath := filepath.Join(root, "justfile")
	data, err := os.ReadFile(rootJustPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read %s: %w", rootJustPath, err)
	}

	var violations []violation
	listed := map[string]bool{}
	m := justModulesRe.FindSubmatch(data)
	if m == nil {
		violations = append(violations, violation{
			file:       "justfile",
			line:       1,
			from:       "root",
			importPath: "modules",
			reason:     "root justfile must declare modules := \"...\" listing every non-root Go module",
		})
	} else {
		for _, field := range strings.Fields(string(m[1])) {
			listed[field] = true
		}
	}

	actual := map[string]bool{}
	for _, dir := range subModules {
		actual[dir] = true
		if m != nil && !listed[dir] {
			violations = append(violations, violation{
				file:       "justfile",
				line:       1,
				from:       "root",
				importPath: dir,
				reason:     "non-root Go module must be listed in root justfile modules",
			})
		}

		modJustPath := filepath.Join(root, filepath.FromSlash(dir), "justfile")
		modJust, err := os.ReadFile(modJustPath)
		if err != nil {
			if os.IsNotExist(err) {
				violations = append(violations, violation{
					file:       dir + "/justfile",
					line:       1,
					from:       areaFor(dir + "/go.mod"),
					importPath: "justfile",
					reason:     "every non-root Go module must have a justfile with standard recipes",
				})
				continue
			}
			return nil, fmt.Errorf("read %s: %w", modJustPath, err)
		}
		modJustStr := string(modJust)
		for _, recipe := range requiredModuleRecipes {
			if !requiredRecipeRegexes[recipe].MatchString(modJustStr) {
				violations = append(violations, violation{
					file:       dir + "/justfile",
					line:       1,
					from:       areaFor(dir + "/go.mod"),
					importPath: recipe,
					reason:     fmt.Sprintf("module justfile is missing required %q recipe", recipe),
				})
			}
		}
	}

	for dir := range listed {
		if !actual[dir] {
			violations = append(violations, violation{
				file:       "justfile",
				line:       1,
				from:       "root",
				importPath: dir,
				reason:     "root justfile modules lists a directory without a go.mod",
			})
		}
	}
	return violations, nil
}

func recordImportAlias(spec *ast.ImportSpec, defaultName string, aliases map[string]bool, dotImport *bool) {
	if spec.Name == nil {
		aliases[defaultName] = true
		return
	}
	switch spec.Name.Name {
	case "_":
		return
	case ".":
		*dotImport = true
	default:
		aliases[spec.Name.Name] = true
	}
}

func checkCoreFmtCall(
	call *ast.CallExpr,
	fset *token.FileSet,
	rel, from string,
	fmtAliases map[string]bool,
	fmtDotImport bool,
	osAliases map[string]bool,
	osDotImport bool,
) (violation, bool) {
	var calleeName, display string
	switch fn := call.Fun.(type) {
	case *ast.SelectorExpr:
		ident, ok := fn.X.(*ast.Ident)
		if !ok || !fmtAliases[ident.Name] {
			return violation{}, false
		}
		calleeName = fn.Sel.Name
		display = ident.Name + "." + fn.Sel.Name
	case *ast.Ident:
		if !fmtDotImport {
			return violation{}, false
		}
		calleeName = fn.Name
		display = "fmt." + fn.Name
	default:
		return violation{}, false
	}

	switch calleeName {
	case "Print", "Printf", "Println":
		return violation{
			file:       rel,
			line:       fset.Position(call.Fun.Pos()).Line,
			from:       from,
			importPath: display,
			reason:     "core must not write directly to stdout; return errors or emit events",
		}, true
	case "Fprint", "Fprintf", "Fprintln":
		if len(call.Args) > 0 && isStdStreamExpr(call.Args[0], osAliases, osDotImport) {
			return violation{
				file:       rel,
				line:       fset.Position(call.Fun.Pos()).Line,
				from:       from,
				importPath: display,
				reason:     "core must not write directly to stdout/stderr; return errors or emit events",
			}, true
		}
	}
	return violation{}, false
}

func isStdStreamExpr(arg ast.Expr, osAliases map[string]bool, osDotImport bool) bool {
	switch expr := arg.(type) {
	case *ast.SelectorExpr:
		ident, ok := expr.X.(*ast.Ident)
		return ok && osAliases[ident.Name] && (expr.Sel.Name == "Stdout" || expr.Sel.Name == "Stderr")
	case *ast.Ident:
		return osDotImport && (expr.Name == "Stdout" || expr.Name == "Stderr")
	default:
		return false
	}
}

func isPkgFuncCall(call *ast.CallExpr, aliases map[string]bool, dotImport bool, funcName string, shadowed map[string]bool) bool {
	switch fn := call.Fun.(type) {
	case *ast.SelectorExpr:
		ident, ok := fn.X.(*ast.Ident)
		return ok && aliases[ident.Name] && !shadowed[ident.Name] && fn.Sel.Name == funcName
	case *ast.Ident:
		return dotImport && !shadowed[funcName] && fn.Name == funcName
	default:
		return false
	}
}

func recordConformanceCalls(
	dir string,
	file *ast.File,
	graph *testCallGraph,
	testingAliases map[string]bool,
	testingDotImport bool,
	pkgAliases map[string]bool,
	pkgDotImport bool,
) {
	pkgName := ""
	if file.Name != nil {
		pkgName = file.Name.Name
	}
	pkgPrefix := dir + ":" + pkgName + "."
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Recv != nil || fn.Body == nil || fn.Name == nil {
			continue
		}
		key := pkgPrefix + fn.Name.Name
		if isTestEntryFunc(fn, testingAliases, testingDotImport) {
			graph.entries[key] = true
		}
		shadowed := collectLocalNames(fn)
		testingTParams := collectTestingTParams(fn, testingAliases, testingDotImport)
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			if (len(pkgAliases) > 0 || pkgDotImport) && isPkgFuncCall(call, pkgAliases, pkgDotImport, "Run", shadowed) {
				graph.direct[key] = true
				return true
			}
			if ident, ok := call.Fun.(*ast.Ident); ok && !shadowed[ident.Name] {
				graph.calls[key] = append(graph.calls[key], pkgPrefix+ident.Name)
			}
			// Capture helper functions passed directly to a *testing.T subtest: t.Run("name", helperFn).
			if sel, ok := call.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "Run" && len(call.Args) == 2 {
				if recv, ok := sel.X.(*ast.Ident); ok && testingTParams[recv.Name] {
					if ident, ok := call.Args[1].(*ast.Ident); ok && !shadowed[ident.Name] {
						graph.calls[key] = append(graph.calls[key], pkgPrefix+ident.Name)
					}
				}
			}
			return true
		})
	}
}

func isTestEntryFunc(fn *ast.FuncDecl, testingAliases map[string]bool, testingDotImport bool) bool {
	if fn.Recv != nil || fn.Body == nil || fn.Name == nil || fn.Type == nil {
		return false
	}
	name := fn.Name.Name
	if !strings.HasPrefix(name, "Test") {
		return false
	}
	if len(name) > 4 {
		next := name[4]
		if next >= 'a' && next <= 'z' {
			return false
		}
	}
	if fn.Type.Results != nil && len(fn.Type.Results.List) > 0 {
		return false
	}
	if fn.Type.Params == nil || len(fn.Type.Params.List) != 1 {
		return false
	}
	param := fn.Type.Params.List[0]
	if len(param.Names) > 1 {
		return false
	}
	return isTestingTType(param.Type, testingAliases, testingDotImport)
}

func isTestingTType(expr ast.Expr, testingAliases map[string]bool, testingDotImport bool) bool {
	star, ok := expr.(*ast.StarExpr)
	if !ok {
		return false
	}
	switch x := star.X.(type) {
	case *ast.SelectorExpr:
		ident, ok := x.X.(*ast.Ident)
		return ok && testingAliases[ident.Name] && x.Sel.Name == "T"
	case *ast.Ident:
		return testingDotImport && x.Name == "T"
	default:
		return false
	}
}

func collectTestingTParams(fn *ast.FuncDecl, testingAliases map[string]bool, testingDotImport bool) map[string]bool {
	params := map[string]bool{}
	if fn.Type == nil || fn.Type.Params == nil {
		return params
	}
	for _, field := range fn.Type.Params.List {
		if !isTestingTType(field.Type, testingAliases, testingDotImport) {
			continue
		}
		for _, name := range field.Names {
			if name != nil && name.Name != "" && name.Name != "_" {
				params[name.Name] = true
			}
		}
	}
	return params
}

func collectLocalNames(fn *ast.FuncDecl) map[string]bool {
	names := map[string]bool{}
	record := func(ident *ast.Ident) {
		if ident != nil && ident.Name != "" && ident.Name != "_" {
			names[ident.Name] = true
		}
	}
	if fn.Type != nil && fn.Type.Params != nil {
		for _, field := range fn.Type.Params.List {
			for _, name := range field.Names {
				record(name)
			}
		}
	}
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.ValueSpec:
			for _, name := range node.Names {
				record(name)
			}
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
	return names
}

func checkStructJSONTags(node *ast.StructType, fset *token.FileSet, rel, from string) []violation {
	if node.Fields == nil {
		return nil
	}
	structHasJSONTag := false
	for _, field := range node.Fields.List {
		if field.Tag == nil {
			continue
		}
		rawTag, err := strconv.Unquote(field.Tag.Value)
		if err != nil {
			continue
		}
		if _, ok := reflect.StructTag(rawTag).Lookup("json"); ok {
			structHasJSONTag = true
			break
		}
	}

	var violations []violation
	for _, field := range node.Fields.List {
		var exportedNames []string
		isAnonymous := len(field.Names) == 0
		if isAnonymous {
			typeName := embeddedFieldTypeName(field.Type)
			if typeName != "" && ast.IsExported(typeName) {
				exportedNames = append(exportedNames, typeName)
			}
		} else {
			for _, name := range field.Names {
				if name.IsExported() {
					exportedNames = append(exportedNames, name.Name)
				}
			}
		}
		if len(exportedNames) == 0 {
			continue
		}

		var (
			jsonTag string
			hasTag  bool
		)
		if field.Tag != nil {
			if rawTag, err := strconv.Unquote(field.Tag.Value); err == nil {
				jsonTag, hasTag = reflect.StructTag(rawTag).Lookup("json")
			}
		}

		if hasTag {
			if jsonTag == "-" {
				continue
			}
			key := strings.Split(jsonTag, ",")[0]
			if key == "" {
				violations = append(violations, violation{
					file:       rel,
					line:       fset.Position(field.Tag.Pos()).Line,
					from:       from,
					importPath: fmt.Sprintf("json:%q", jsonTag),
					reason:     "public JSON struct tags in core, tools, and compaction must declare an explicit snake_case name",
				})
				continue
			}
			if !snakeCaseTagRe.MatchString(key) {
				violations = append(violations, violation{
					file:       rel,
					line:       fset.Position(field.Tag.Pos()).Line,
					from:       from,
					importPath: fmt.Sprintf("json:%q", key),
					reason:     "public JSON struct tags in core, tools, and compaction must use snake_case",
				})
			}
			continue
		}

		// Inside a JSON-tagged struct, an untagged exported named field falls back
		// to its Go field name (which starts with an uppercase letter and violates snake_case).
		if structHasJSONTag && !isAnonymous {
			violations = append(violations, violation{
				file:       rel,
				line:       fset.Position(field.Pos()).Line,
				from:       from,
				importPath: exportedNames[0],
				reason:     "exported fields in JSON-tagged core/tools/compaction structs must declare a snake_case json tag or json:\"-\"",
			})
		}
	}
	return violations
}

func embeddedFieldTypeName(expr ast.Expr) string {
	switch t := expr.(type) {
	case *ast.Ident:
		return t.Name
	case *ast.StarExpr:
		return embeddedFieldTypeName(t.X)
	case *ast.SelectorExpr:
		return t.Sel.Name
	case *ast.IndexExpr:
		return embeddedFieldTypeName(t.X)
	case *ast.IndexListExpr:
		return embeddedFieldTypeName(t.X)
	default:
		return ""
	}
}
