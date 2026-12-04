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
		hasTestFiles   bool
		hasLLMTestRun  bool
		usesHTTPHeader bool
	}
	type storeInfo struct {
		hasTestFiles      bool
		hasSessionTestRun bool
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
						providers[name] = &providerInfo{}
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
				providers[name] = &providerInfo{}
			}
			if isTest {
				providers[name].hasTestFiles = true
			}
		}
		if strings.HasPrefix(from, "store:") {
			name := strings.TrimPrefix(from, "store:")
			if stores[name] == nil {
				stores[name] = &storeInfo{}
			}
			if isTest {
				stores[name].hasTestFiles = true
			}
		}

		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			return fmt.Errorf("parse %s: %w", rel, err)
		}

		var fmtAliases = map[string]bool{}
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
					alias := "fmt"
					if spec.Name != nil {
						alias = spec.Name.Name
					}
					if alias != "_" && alias != "." {
						fmtAliases[alias] = true
					}
				}
			}

			if strings.HasPrefix(from, "provider:") && !isTest && importPath == modulePath+"/providers/internal/httpheader" {
				name := strings.TrimPrefix(from, "provider:")
				providers[name].usesHTTPHeader = true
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

		// Check AST invariants: no fmt.Print* in core, snake_case JSON tags in core/tools,
		// and conformance suite calls in providers/stores tests.
		checkJSONTags := !isTest && (from == "core" || from == "tools") &&
			!strings.HasPrefix(rel, "core/llm/llmtest/") &&
			!strings.HasPrefix(rel, "core/session/sessiontest/")

		if (from == "core" && !isTest && len(fmtAliases) > 0) || checkJSONTags ||
			(isTest && (strings.HasPrefix(from, "provider:") || strings.HasPrefix(from, "store:"))) {
			ast.Inspect(file, func(n ast.Node) bool {
				switch node := n.(type) {
				case *ast.CallExpr:
					sel, ok := node.Fun.(*ast.SelectorExpr)
					if !ok {
						return true
					}
					ident, ok := sel.X.(*ast.Ident)
					if !ok {
						return true
					}
					if from == "core" && !isTest && fmtAliases[ident.Name] {
						switch sel.Sel.Name {
						case "Print", "Printf", "Println":
							violations = append(violations, violation{
								file:       rel,
								line:       fset.Position(sel.Pos()).Line,
								from:       from,
								importPath: ident.Name + "." + sel.Sel.Name,
								reason:     "core must not write directly to stdout; return errors or emit events",
							})
						}
					}
					if isTest && strings.HasPrefix(from, "provider:") && ident.Name == "llmtest" && sel.Sel.Name == "Run" {
						providers[strings.TrimPrefix(from, "provider:")].hasLLMTestRun = true
					}
					if isTest && strings.HasPrefix(from, "store:") && ident.Name == "sessiontest" && sel.Sel.Name == "Run" {
						stores[strings.TrimPrefix(from, "store:")].hasSessionTestRun = true
					}
				case *ast.StructType:
					if !checkJSONTags || node.Fields == nil {
						return true
					}
					for _, field := range node.Fields.List {
						if field.Tag == nil || len(field.Names) == 0 {
							continue
						}
						exported := false
						for _, name := range field.Names {
							if name.IsExported() {
								exported = true
								break
							}
						}
						if !exported {
							continue
						}
						rawTag, uErr := strconv.Unquote(field.Tag.Value)
						if uErr != nil {
							continue
						}
						jsonTag := reflect.StructTag(rawTag).Get("json")
						if jsonTag == "" {
							continue
						}
						name := strings.Split(jsonTag, ",")[0]
						if name == "" || name == "-" {
							continue
						}
						if !snakeCaseTagRe.MatchString(name) {
							violations = append(violations, violation{
								file:       rel,
								line:       fset.Position(field.Tag.Pos()).Line,
								from:       from,
								importPath: fmt.Sprintf("json:%q", name),
								reason:     "public JSON struct tags in core and tools must use snake_case",
							})
						}
					}
				}
				return true
			})
		}

		return nil
	})
	if err != nil {
		return nil, err
	}

	// Enforce conformance test suites and shared httpheader in real provider/store trees.
	for name, info := range providers {
		if info.hasTestFiles && !info.hasLLMTestRun {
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
		if info.hasTestFiles && !info.hasSessionTestRun {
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
	case strings.HasPrefix(rel, "mcp/"):
		return "mcp"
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
	case rest == "mcp" || strings.HasPrefix(rest, "mcp/"):
		return "mcp", true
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
	case "mcp":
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
	case "core", "tools", "root", "providers/internal", "provider:mockllm", "codjent/acp":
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
		if strings.Contains(raw, "github.com/stretchr/testify") {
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

	m := justModulesRe.FindSubmatch(data)
	if m == nil {
		return nil, nil
	}
	listed := map[string]bool{}
	for _, field := range strings.Fields(string(m[1])) {
		listed[field] = true
	}

	var violations []violation
	actual := map[string]bool{}
	for _, dir := range subModules {
		actual[dir] = true
		if !listed[dir] {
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
			re := regexp.MustCompile(`(?m)^` + regexp.QuoteMeta(recipe) + `\s*:`)
			if !re.MatchString(modJustStr) {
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
