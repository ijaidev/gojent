package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestExtractGoBlocks(t *testing.T) {
	t.Parallel()

	md := `# Title

` + "```bash\n" + `go test ./...
` + "```\n\n" + "```go\n" + `package main

func main() {}
` + "```\n\n" + "```go no-compile\n" + `type Policy interface {
	Allow() bool
}
` + "```\n\n" + "~~~~go,no-compile\n" + `type Store interface {}
~~~~
`
	blocks, err := extractGoBlocks("docs/sample.md", md)
	if err != nil {
		t.Fatalf("extractGoBlocks() error = %v", err)
	}
	if len(blocks) != 3 {
		t.Fatalf("extractGoBlocks() = %d blocks, want 3", len(blocks))
	}
	if blocks[0].noCompile || blocks[0].blockIndex != 1 || blocks[0].startLine != 8 {
		t.Errorf("block 0 = %+v, want noCompile=false blockIndex=1 startLine=8", blocks[0])
	}
	if !blocks[1].noCompile || blocks[1].blockIndex != 2 {
		t.Errorf("block 1 = %+v, want noCompile=true blockIndex=2", blocks[1])
	}
	if !blocks[2].noCompile || blocks[2].blockIndex != 3 {
		t.Errorf("block 2 = %+v, want noCompile=true blockIndex=3", blocks[2])
	}
}

func TestRunCompilesValidGojentSnippetsOffline(t *testing.T) {
	t.Setenv("GOPROXY", "off")

	root := newSyntheticGojentRepo(t)
	writeDocFile(t, root, "README.md", "# Gojent\n\n"+
		"```go\n"+
		"package main\n\n"+
		"import (\n"+
		"\t\"context\"\n"+
		"\t\"fmt\"\n\n"+
		"\t\"github.com/ijaidev/gojent/core/agent\"\n"+
		")\n\n"+
		"func main() {\n"+
		"\ta := agent.New(agent.Config{Name: \"demo\"})\n"+
		"\tfmt.Println(a.Run(context.Background()))\n"+
		"}\n"+
		"```\n")

	writeDocFile(t, root, "docs/core/example.md", "---\ntitle: Example\n---\n\n"+
		"```go\n"+
		"a := agent.New(agent.Config{Name: \"fragment\"})\n"+
		"fmt.Println(a.Run(context.Background()))\n"+
		"```\n\n"+
		"```go\n"+
		"func TestAgent(t *testing.T) {\n"+
		"\ta := agent.New(agent.Config{Name: \"test\"})\n"+
		"\tif a.Run(context.Background()) == \"\" {\n"+
		"\t\tt.Fatal(\"empty\")\n"+
		"\t}\n"+
		"}\n"+
		"```\n")

	res, failures, err := run(root)
	if err != nil {
		t.Fatalf("run() error = %v", err)
	}
	if len(failures) != 0 {
		t.Fatalf("run() reported %d failure(s):\n%s", len(failures), joinFailures(failures))
	}
	if res.files != 2 || res.compiled != 3 || res.skipped != 0 {
		t.Fatalf("summary = %+v, want {files:2 compiled:3 skipped:0}", res)
	}
}

func TestRunReportsInvalidAPICallAndTypeMismatch(t *testing.T) {
	t.Setenv("GOPROXY", "off")

	root := newSyntheticGojentRepo(t)
	writeDocFile(t, root, "docs/broken.md", "# Broken\n\n"+
		"```go\n"+
		"package main\n\n"+
		"import \"github.com/ijaidev/gojent/core/agent\"\n\n"+
		"func main() {\n"+
		"\ta := agent.New(agent.Config{Name: \"ok\"})\n"+
		"\t_ = a\n"+
		"}\n"+
		"```\n\n"+
		"```go\n"+
		"package main\n\n"+
		"import \"github.com/ijaidev/gojent/core/agent\"\n\n"+
		"func main() {\n"+
		"\t_ = agent.DoesNotExist()\n"+
		"}\n"+
		"```\n\n"+
		"```go\n"+
		"a := agent.New(agent.Config{Name: 123})\n"+
		"_ = a\n"+
		"```\n")

	res, failures, err := run(root)
	if err != nil {
		t.Fatalf("run() error = %v", err)
	}
	if res.compiled != 3 {
		t.Fatalf("compiled = %d, want 3", res.compiled)
	}
	if len(failures) != 2 {
		t.Fatalf("failures = %d, want 2:\n%s", len(failures), joinFailures(failures))
	}

	if failures[0].block.file != "docs/broken.md" || failures[0].block.blockIndex != 2 || failures[0].block.startLine != 15 {
		t.Errorf("failure[0] block = %+v, want file=docs/broken.md blockIndex=2 startLine=15", failures[0].block)
	}
	if !strings.Contains(failures[0].message, "DoesNotExist") {
		t.Errorf("failure[0] message = %q, want mention of DoesNotExist", failures[0].message)
	}

	if failures[1].block.file != "docs/broken.md" || failures[1].block.blockIndex != 3 || failures[1].block.startLine != 25 {
		t.Errorf("failure[1] block = %+v, want file=docs/broken.md blockIndex=3 startLine=25", failures[1].block)
	}
	if !strings.Contains(failures[1].message, "docs/broken.md:25:") {
		t.Errorf("failure[1] message = %q, want mapped docs/broken.md:25: line number", failures[1].message)
	}
}

func TestRunSkipsNoCompileBlocks(t *testing.T) {
	t.Setenv("GOPROXY", "off")

	root := newSyntheticGojentRepo(t)
	writeDocFile(t, root, "docs/contracts.md", "# Contracts\n\n"+
		"```go no-compile\n"+
		"type Policy interface {\n"+
		"\tBeforeTool(ctx context.Context, req *ToolRequest) (Decision, error)\n"+
		"}\n"+
		"```\n\n"+
		"```go\n"+
		"a := agent.New(agent.Config{Name: \"valid\"})\n"+
		"_ = a\n"+
		"```\n")

	res, failures, err := run(root)
	if err != nil {
		t.Fatalf("run() error = %v", err)
	}
	if len(failures) != 0 {
		t.Fatalf("failures = %d, want 0:\n%s", len(failures), joinFailures(failures))
	}
	if res.compiled != 1 || res.skipped != 1 {
		t.Fatalf("summary = %+v, want compiled=1 skipped=1", res)
	}
}

func TestExtractGoBlocksRejectsUnterminatedGoFence(t *testing.T) {
	t.Parallel()

	md := "# Title\n\n```go\npackage main\nfunc main() {}\n"
	_, err := extractGoBlocks("docs/unterminated.md", md)
	if err == nil {
		t.Fatal("extractGoBlocks() error = nil, want unterminated fence error")
	}
	if !strings.Contains(err.Error(), "docs/unterminated.md:3:") {
		t.Errorf("error = %q, want file and opening fence line", err.Error())
	}
}

func TestRunMapsDiagnosticsForFragmentWithImports(t *testing.T) {
	t.Setenv("GOPROXY", "off")

	root := newSyntheticGojentRepo(t)
	writeDocFile(t, root, "docs/imports.md", "# Fragment\n\n"+
		"```go\n"+
		"import \"github.com/ijaidev/gojent/core/agent\"\n"+
		"\n"+
		"a := agent.New(agent.Config{Name: 123})\n"+
		"_ = a\n"+
		"```\n")

	_, failures, err := run(root)
	if err != nil {
		t.Fatalf("run() error = %v", err)
	}
	if len(failures) != 1 {
		t.Fatalf("failures = %d, want 1:\n%s", len(failures), joinFailures(failures))
	}
	// Line 1: # Fragment, 2: blank, 3: ```go, 4: import, 5: blank, 6: bad call.
	if !strings.Contains(failures[0].message, "docs/imports.md:6:") {
		t.Errorf("message = %q, want mapped docs/imports.md:6:", failures[0].message)
	}
}

func TestRunHandlesPathsWithSpaces(t *testing.T) {
	t.Setenv("GOPROXY", "off")

	root := filepath.Join(t.TempDir(), "Go Projects", "gojent")
	writeDocFile(t, root, "go.mod", "module github.com/ijaidev/gojent\n\ngo 1.25.5\n")
	writeDocFile(t, root, "core/agent/agent.go", "package agent\n\ntype Config struct{ Name string }\nfunc New(c Config) string { return c.Name }\n")
	writeDocFile(t, root, "README.md", "```go\n_ = agent.New(agent.Config{Name: \"space-safe\"})\n```\n")

	res, failures, err := run(root)
	if err != nil {
		t.Fatalf("run() error = %v", err)
	}
	if len(failures) != 0 {
		t.Fatalf("run() failures = %d:\n%s", len(failures), joinFailures(failures))
	}
	if res.compiled != 1 {
		t.Fatalf("compiled = %d, want 1", res.compiled)
	}
}

func TestRunExecutesTestSnippetsAndChecksJustfileRefs(t *testing.T) {
	t.Setenv("GOPROXY", "off")

	root := newSyntheticGojentRepo(t)
	writeDocFile(t, root, "my dir/justfile", "test:\n\t@true\n")
	writeDocFile(t, root, "docs/failing_test.md", "# Broken Test\n\n"+
		"Run `just --justfile providers/missing/justfile test`.\n"+
		"Run `just --justfile \"providers/quoted missing/justfile\" test`.\n"+
		"Run `just --justfile 'my dir/justfile' test`.\n"+
		"Run `just --justfile my\\ dir/justfile test`.\n"+
		"Run `just --justfile \"<module>/justfile\" test`.\n\n"+
		"```go\n"+
		"func TestFailsAtRuntime(t *testing.T) {\n"+
		"\tt.Fatal(\"assertion failed\")\n"+
		"}\n"+
		"```\n")

	_, failures, err := run(root)
	if err != nil {
		t.Fatalf("run() error = %v", err)
	}
	if len(failures) != 3 {
		t.Fatalf("failures = %d, want 3:\n%s", len(failures), joinFailures(failures))
	}
	joined := joinFailures(failures)
	if !strings.Contains(joined, "providers/missing/justfile") {
		t.Errorf("failures missing broken justfile ref:\n%s", joined)
	}
	if !strings.Contains(joined, "providers/quoted missing/justfile") {
		t.Errorf("failures missing broken quoted justfile ref:\n%s", joined)
	}
	if !strings.Contains(joined, "assertion failed") {
		t.Errorf("failures missing runtime test failure:\n%s", joined)
	}
}

func newSyntheticGojentRepo(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	writeDocFile(t, root, "go.mod", "module github.com/ijaidev/gojent\n\ngo 1.25.5\n")
	writeDocFile(t, root, "core/agent/agent.go", `package agent

import "context"

type Config struct {
	Name string
}

type Agent struct {
	name string
}

func New(cfg Config) *Agent {
	return &Agent{name: cfg.Name}
}

func (a *Agent) Run(_ context.Context) string {
	return a.name
}
`)
	return root
}

func writeDocFile(t *testing.T, root, rel, content string) {
	t.Helper()
	path := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func joinFailures(failures []compileFailure) string {
	lines := make([]string, 0, len(failures))
	for _, f := range failures {
		lines = append(lines, f.block.file+":"+f.message)
	}
	return strings.Join(lines, "\n")
}
