package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAreaFor(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		path string
		want string
	}{
		{name: "core", path: "core/llm/llm.go", want: "core"},
		{name: "tools", path: "tools/fs/fs.go", want: "tools"},
		{name: "compaction", path: "compaction/compaction.go", want: "compaction"},
		{name: "compaction subpackage", path: "compaction/internal/helper.go", want: "compaction"},
		{name: "root mock provider", path: "providers/mockllm/mockllm.go", want: "provider:mockllm"},
		{name: "shared provider helper", path: "providers/internal/httpheader/httpheader.go", want: "providers/internal"},
		{name: "external provider", path: "providers/anthropic/anthropic.go", want: "provider:anthropic"},
		{name: "store", path: "stores/sqlite/sqlite.go", want: "store:sqlite"},
		{name: "telemetry", path: "telemetry/telemetry.go", want: "telemetry"},
		{name: "telemetry subpackage", path: "telemetry/internal/conv.go", want: "telemetry"},
		{name: "codjent app", path: "codjent/internal/app/app.go", want: "codjent/app"},
		{name: "codjent acp", path: "codjent/internal/acp/server.go", want: "codjent/acp"},
		{name: "codjent tui", path: "codjent/internal/tui/tui.go", want: "codjent/tui"},
		{name: "codjent provider", path: "codjent/internal/provider/provider.go", want: "codjent/provider"},
		{name: "codjent store", path: "codjent/internal/store/sqlite/store.go", want: "codjent/store"},
		{name: "codjent command", path: "codjent/cmd/codjent/main.go", want: "codjent/cmd"},
		{name: "codjent config", path: "codjent/internal/config/config.go", want: "codjent/other"},
		{name: "example", path: "examples/google/main.go", want: "example"},
		{name: "repository script", path: "scripts/archcheck/main.go", want: "root"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := areaFor(tt.path); got != tt.want {
				t.Errorf("areaFor(%q) = %q, want %q", tt.path, got, tt.want)
			}
		})
	}
}

func TestImportArea(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		importPath string
		want       string
		wantOK     bool
	}{
		{name: "core", importPath: "github.com/ijaidev/gojent/core/llm", want: "core", wantOK: true},
		{name: "provider", importPath: "github.com/ijaidev/gojent/providers/anthropic", want: "provider:anthropic", wantOK: true},
		{name: "shared provider helper", importPath: "github.com/ijaidev/gojent/providers/internal/httpheader", want: "providers/internal", wantOK: true},
		{name: "store", importPath: "github.com/ijaidev/gojent/stores/sqlite", want: "store:sqlite", wantOK: true},
		{name: "tools", importPath: "github.com/ijaidev/gojent/tools/fs", want: "tools", wantOK: true},
		{name: "compaction", importPath: "github.com/ijaidev/gojent/compaction", want: "compaction", wantOK: true},
		{name: "compaction subpackage", importPath: "github.com/ijaidev/gojent/compaction/internal", want: "compaction", wantOK: true},
		{name: "telemetry", importPath: "github.com/ijaidev/gojent/telemetry", want: "telemetry", wantOK: true},
		{name: "telemetry subpackage", importPath: "github.com/ijaidev/gojent/telemetry/internal", want: "telemetry", wantOK: true},
		{name: "codjent app", importPath: "github.com/ijaidev/gojent/codjent/internal/app", want: "codjent/app", wantOK: true},
		{name: "codjent acp", importPath: "github.com/ijaidev/gojent/codjent/internal/acp", want: "codjent/acp", wantOK: true},
		{name: "codjent command", importPath: "github.com/ijaidev/gojent/codjent/cmd/codjent", want: "codjent/cmd", wantOK: true},
		{name: "example", importPath: "github.com/ijaidev/gojent/examples/google", want: "example", wantOK: true},
		{name: "standard library", importPath: "net/http", want: "", wantOK: false},
		{name: "third party", importPath: "github.com/stretchr/testify/assert", want: "", wantOK: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, ok := importArea(tt.importPath)
			if got != tt.want || ok != tt.wantOK {
				t.Errorf("importArea(%q) = (%q, %t), want (%q, %t)", tt.importPath, got, ok, tt.want, tt.wantOK)
			}
		})
	}
}

func TestAllowed(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		from string
		to   string
		want bool
	}{
		{name: "core may import core", from: "core", to: "core", want: true},
		{name: "core may not import tools", from: "core", to: "tools", want: false},
		{name: "tools may import core", from: "tools", to: "core", want: true},
		{name: "tools may not import a provider", from: "tools", to: "provider:mockllm", want: false},
		{name: "compaction may import core", from: "compaction", to: "core", want: true},
		{name: "compaction may import itself", from: "compaction", to: "compaction", want: true},
		{name: "core may not import compaction", from: "core", to: "compaction", want: false},
		{name: "tools may not import compaction", from: "tools", to: "compaction", want: false},
		{name: "compaction may not import tools", from: "compaction", to: "tools", want: false},
		{name: "compaction may not import a provider", from: "compaction", to: "provider:mockllm", want: false},
		{name: "compaction may not import a store", from: "compaction", to: "store:sqlite", want: false},
		{name: "compaction may not import telemetry", from: "compaction", to: "telemetry", want: false},
		{name: "provider may import core", from: "provider:openai", to: "core", want: true},
		{name: "provider may import shared helpers", from: "provider:openai", to: "providers/internal", want: true},
		{name: "provider may import itself", from: "provider:openai", to: "provider:openai", want: true},
		{name: "provider may not import another provider", from: "provider:openai", to: "provider:anthropic", want: false},
		{name: "store may import core", from: "store:sqlite", to: "core", want: true},
		{name: "store may not import another store", from: "store:sqlite", to: "store:postgres", want: false},
		{name: "shared helpers may import core", from: "providers/internal", to: "core", want: true},
		{name: "telemetry may import core", from: "telemetry", to: "core", want: true},
		{name: "telemetry may import itself", from: "telemetry", to: "telemetry", want: true},
		{name: "telemetry may not import a provider", from: "telemetry", to: "provider:openai", want: false},
		{name: "telemetry may not import a store", from: "telemetry", to: "store:sqlite", want: false},
		{name: "telemetry may not import tools", from: "telemetry", to: "tools", want: false},
		{name: "telemetry may not import mcp", from: "telemetry", to: "mcp", want: false},
		{name: "core may not import telemetry", from: "core", to: "telemetry", want: false},
		{name: "tools may not import telemetry", from: "tools", to: "telemetry", want: false},
		{name: "mcp may not import telemetry", from: "mcp", to: "telemetry", want: false},
		{name: "provider may not import telemetry", from: "provider:openai", to: "telemetry", want: false},
		{name: "store may not import telemetry", from: "store:sqlite", to: "telemetry", want: false},
		{name: "app may not import tui", from: "codjent/app", to: "codjent/tui", want: false},
		{name: "app may import provider", from: "codjent/app", to: "codjent/provider", want: true},
		{name: "app may import tools", from: "codjent/app", to: "tools", want: true},
		{name: "app may not import acp", from: "codjent/app", to: "codjent/acp", want: false},
		{name: "acp may import app", from: "codjent/acp", to: "codjent/app", want: true},
		{name: "acp may not import tui", from: "codjent/acp", to: "codjent/tui", want: false},
		{name: "acp may not import cmd", from: "codjent/acp", to: "codjent/cmd", want: false},
		{name: "tui may import provider", from: "codjent/tui", to: "codjent/provider", want: true},
		{name: "tui may not import acp", from: "codjent/tui", to: "codjent/acp", want: false},
		{name: "tui may not import cmd", from: "codjent/tui", to: "codjent/cmd", want: false},
		{name: "provider may import app types", from: "codjent/provider", to: "codjent/app", want: true},
		{name: "provider may not import tui", from: "codjent/provider", to: "codjent/tui", want: false},
		{name: "store may import app types", from: "codjent/store", to: "codjent/app", want: true},
		{name: "store may not import cmd", from: "codjent/store", to: "codjent/cmd", want: false},
		{name: "cmd may import tui", from: "codjent/cmd", to: "codjent/tui", want: true},
		{name: "example may import a provider", from: "example", to: "provider:openai", want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := allowed(tt.from, tt.to); got != tt.want {
				t.Errorf("allowed(%q, %q) = %t, want %t", tt.from, tt.to, got, tt.want)
			}
		})
	}
}

func TestStdlibOnly(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		area string
		want bool
	}{
		{name: "core", area: "core", want: true},
		{name: "tools", area: "tools", want: true},
		{name: "compaction", area: "compaction", want: true},
		{name: "root", area: "root", want: true},
		{name: "shared provider helpers", area: "providers/internal", want: true},
		{name: "root mock provider", area: "provider:mockllm", want: true},
		{name: "external provider", area: "provider:openai", want: false},
		{name: "store", area: "store:sqlite", want: false},
		{name: "telemetry", area: "telemetry", want: false},
		{name: "codjent app", area: "codjent/app", want: false},
		{name: "codjent acp", area: "codjent/acp", want: true},
		{name: "example", area: "example", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := stdlibOnly(tt.area); got != tt.want {
				t.Errorf("stdlibOnly(%q) = %t, want %t", tt.area, got, tt.want)
			}
		})
	}
}

func TestIsThirdParty(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		importPath string
		want       bool
	}{
		{name: "standard library", importPath: "net/http", want: false},
		{name: "context", importPath: "context", want: false},
		{name: "this module", importPath: "github.com/ijaidev/gojent/core/llm", want: false},
		{name: "provider SDK", importPath: "github.com/openai/openai-go", want: true},
		{name: "golang.org module", importPath: "golang.org/x/sync/errgroup", want: true},
		{name: "other module", importPath: "example.com/foo", want: true},
		{name: "cgo", importPath: "C", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := isThirdParty(tt.importPath); got != tt.want {
				t.Errorf("isThirdParty(%q) = %t, want %t", tt.importPath, got, tt.want)
			}
		})
	}
}

func TestRunAcceptsCleanTree(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	writeFile(t, root, "go.mod", "module github.com/ijaidev/gojent\n\ngo 1.25.5\n")
	writeFile(t, root, "core/llm/llm.go", "package llm\n")
	writeFile(t, root, "core/tool/tool.go", `package tool
import _ "github.com/ijaidev/gojent/core/llm"
`)
	writeFile(t, root, "core/agent/agent.go", `package agent
import (
	_ "github.com/ijaidev/gojent/core/llm"
	_ "github.com/ijaidev/gojent/core/session"
	_ "github.com/ijaidev/gojent/core/tool"
)
`)
	writeFile(t, root, "tools/fs/fs.go", `package fs
import _ "github.com/ijaidev/gojent/core/tool"
`)
	writeFile(t, root, "compaction/compaction.go", `package compaction
import (
	_ "github.com/ijaidev/gojent/core/agent"
	_ "github.com/ijaidev/gojent/core/llm"
)
`)
	writeFile(t, root, "providers/internal/httpheader/httpheader.go", "package httpheader\n")
	writeFile(t, root, "providers/mockllm/mockllm.go", `package mockllm
import _ "github.com/ijaidev/gojent/core/llm"
`)
	writeFile(t, root, "providers/mockllm/conformance_test.go", `package mockllm_test
import (
	"testing"
	"github.com/ijaidev/gojent/core/llm/llmtest"
)
func TestConformance(t *testing.T) { llmtest.Run(t, nil) }
`)
	writeFile(t, root, "providers/openai/openai.go", `package openai
import (
	_ "github.com/ijaidev/gojent/core/llm"
	_ "github.com/openai/openai-go"
)
`)
	writeFile(t, root, "providers/openai/conformance_test.go", `package openai_test
import (
	"testing"
	conf "github.com/ijaidev/gojent/core/llm/llmtest"
)
func TestConformance(t *testing.T) { runHelper(t) }
func runHelper(t *testing.T) { conf.Run(t, nil) }
`)
	writeFile(t, root, "stores/sqlite/sqlite.go", `package sqlite
import (
	_ "github.com/ijaidev/gojent/core/session"
	_ "github.com/mattn/go-sqlite3"
)
`)
	writeFile(t, root, "stores/sqlite/conformance_test.go", `package sqlite_test
import (
	"testing"
	st "github.com/ijaidev/gojent/core/session/sessiontest"
)
func TestConformance(t *testing.T) { st.Run(t, nil) }
`)
	writeFile(t, root, "codjent/internal/app/app.go", `package app
import (
	_ "github.com/ijaidev/gojent/codjent/internal/provider"
	_ "github.com/ijaidev/gojent/core/llm"
	_ "github.com/ijaidev/gojent/tools/fs"
)
`)
	writeFile(t, root, "codjent/internal/provider/provider.go", `package provider
import (
	_ "github.com/ijaidev/gojent/core/llm"
	_ "github.com/ijaidev/gojent/providers/openai"
)
`)
	writeFile(t, root, "codjent/internal/tui/tui.go", `package tui
import (
	_ "github.com/charmbracelet/bubbletea"
	_ "github.com/ijaidev/gojent/codjent/internal/provider"
)
`)
	writeFile(t, root, "codjent/internal/acp/server.go", `package acp
import _ "github.com/ijaidev/gojent/codjent/internal/app"
`)
	writeFile(t, root, "codjent/cmd/codjent/main.go", `package main
import (
	_ "github.com/ijaidev/gojent/codjent/internal/acp"
	_ "github.com/ijaidev/gojent/codjent/internal/app"
	_ "github.com/ijaidev/gojent/codjent/internal/tui"
)
`)
	writeFile(t, root, "examples/google/main.go", `package main
import _ "github.com/ijaidev/gojent/providers/google"
`)
	writeFile(t, root, "telemetry/telemetry.go", `package telemetry
import (
	_ "github.com/ijaidev/gojent/core/agent"
	_ "go.opentelemetry.io/otel"
)
`)
	writeFile(t, root, "telemetry/telemetry_test.go", `package telemetry
import _ "go.opentelemetry.io/otel/sdk/trace"
`)

	violations, err := run(root)
	if err != nil {
		t.Fatalf("run() error = %v", err)
	}
	if len(violations) != 0 {
		t.Fatalf("run() violations = %d, want 0:\n%s", len(violations), joinViolations(violations))
	}
}

func TestRunReportsImportViolations(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	writeFile(t, root, "go.mod", "module github.com/ijaidev/gojent\n\ngo 1.25.5\n")
	writeFile(t, root, "core/bad.go", `package core
import _ "github.com/ijaidev/gojent/providers/openai"
`)
	writeFile(t, root, "core/third_party.go", `package core
import _ "github.com/example/thirdparty"
`)
	writeFile(t, root, "tools/bad.go", `package tools
import _ "github.com/ijaidev/gojent/stores/sqlite"
`)
	writeFile(t, root, "providers/openai/bad.go", `package openai
import _ "github.com/ijaidev/gojent/providers/anthropic"
`)
	writeFile(t, root, "providers/openai/conformance_test.go", `package openai_test
import (
	"testing"
	"github.com/ijaidev/gojent/core/llm/llmtest"
)
func TestConformance(t *testing.T) { llmtest.Run(t, nil) }
`)
	writeFile(t, root, "codjent/internal/app/bad.go", `package app
import _ "github.com/ijaidev/gojent/codjent/internal/tui"
`)
	writeFile(t, root, "codjent/internal/tui/bad.go", `package tui
import _ "github.com/ijaidev/gojent/codjent/cmd"
`)
	writeFile(t, root, "codjent/internal/store/bad.go", `package store
import _ "github.com/ijaidev/gojent/codjent/internal/tui"
`)

	violations, err := run(root)
	if err != nil {
		t.Fatalf("run() error = %v", err)
	}
	if len(violations) != 7 {
		t.Fatalf("run() violations = %d, want 7:\n%s", len(violations), joinViolations(violations))
	}
	joined := joinViolations(violations)
	for _, want := range []string{
		"core/bad.go",
		"core/third_party.go",
		"tools/bad.go",
		"providers/openai/bad.go",
		"codjent/internal/app/bad.go",
		"codjent/internal/tui/bad.go",
		"codjent/internal/store/bad.go",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("violations do not mention %s:\n%s", want, joined)
		}
	}
}

func TestRunReportsRootRequire(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	writeFile(t, root, "go.mod", `module github.com/ijaidev/gojent

go 1.25.5

require github.com/example/thirdparty v1.0.0
`)
	writeFile(t, root, "core/ok.go", "package core\n")

	violations, err := run(root)
	if err != nil {
		t.Fatalf("run() error = %v", err)
	}
	if len(violations) != 1 {
		t.Fatalf("run() violations = %d, want 1:\n%s", len(violations), joinViolations(violations))
	}
	if violations[0].file != "go.mod" {
		t.Errorf("violation file = %q, want go.mod", violations[0].file)
	}
	if !strings.Contains(violations[0].reason, "standard-library only") {
		t.Errorf("violation reason = %q, want the standard-library rule", violations[0].reason)
	}
}

func TestRunReportsNoTestify(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	writeFile(t, root, "go.mod", "module github.com/ijaidev/gojent\n\ngo 1.25.5\n")
	writeFile(t, root, "codjent/go.mod", "module github.com/ijaidev/gojent/codjent\n\ngo 1.25.5\n\nrequire github.com/stretchr/testify v1.10.0\n")
	writeFile(t, root, "mcp/go.mod", "module github.com/ijaidev/gojent/mcp\n\ngo 1.25.5\n// Removed github.com/stretchr/testify\n")
	writeFile(t, root, "codjent/internal/app/app_test.go", `package app
import _ "github.com/stretchr/testify/require"
`)

	violations, err := run(root)
	if err != nil {
		t.Fatalf("run() error = %v", err)
	}
	if len(violations) != 2 {
		t.Fatalf("run() violations = %d, want 2:\n%s", len(violations), joinViolations(violations))
	}
	for _, v := range violations {
		if !strings.Contains(v.reason, "testify is forbidden") {
			t.Errorf("unexpected reason: %v", v)
		}
	}
}

func TestRunReportsCoreLogging(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	writeFile(t, root, "go.mod", "module github.com/ijaidev/gojent\n\ngo 1.25.5\n")
	writeFile(t, root, "core/agent/bad.go", `package agent
import (
	"fmt"
	"log"
	"log/slog"
	"os"
)
func bad() {
	log.Println("x")
	slog.Info("y")
	fmt.Println("z")
	fmt.Fprintf(os.Stdout, "w")
}
`)
	writeFile(t, root, "core/agent/dot.go", `package agent
import (
	. "fmt"
	. "os"
)
func dot() {
	Println("dot")
	Fprintln(Stderr, "err")
}
`)
	// Logging in core test files is allowed.
	writeFile(t, root, "core/agent/ok_test.go", `package agent
import (
	"fmt"
	"log"
)
func helper() {
	log.Println("ok")
	fmt.Println("ok")
}
`)

	violations, err := run(root)
	if err != nil {
		t.Fatalf("run() error = %v", err)
	}
	if len(violations) != 6 {
		t.Fatalf("run() violations = %d, want 6:\n%s", len(violations), joinViolations(violations))
	}
}

func TestRunReportsNonSnakeCaseJSON(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	writeFile(t, root, "go.mod", "module github.com/ijaidev/gojent\n\ngo 1.25.5\n")
	writeFile(t, root, "core/llm/types.go", `package llm
type Base struct {
	ID string `+"`json:\"id\"`"+`
}
type NonJSONConfig struct {
	MaxRetries int
}
type Good struct {
	Base
	UserID   string `+"`json:\"user_id,omitempty\"`"+`
	Hidden   string `+"`json:\"-\"`"+`
	internal string `+"`json:\"camelCaseOK\"`"+`
}
type Bad struct {
	UserID string `+"`json:\"userId\"`"+`
	Empty  string `+"`json:\",omitempty\"`"+`
	Untagged string
	*Base `+"`json:\"baseObj\"`"+`
}
`)
	writeFile(t, root, "tools/fs/types.go", `package fs
type BadToolInput struct {
	MaxBytes int `+"`json:\"maxBytes\"`"+`
}
`)
	writeFile(t, root, "compaction/types.go", `package compaction
type GoodCheckpoint struct {
	SummaryText string `+"`json:\"summary_text\"`"+`
}
type BadCheckpoint struct {
	SummaryText string `+"`json:\"summaryText\"`"+`
}
`)
	// ACP uses external protocol camelCase and is allowed.
	writeFile(t, root, "codjent/internal/acp/proto.go", `package acp
type Req struct {
	SessionID string `+"`json:\"sessionId\"`"+`
}
`)

	violations, err := run(root)
	if err != nil {
		t.Fatalf("run() error = %v", err)
	}
	if len(violations) != 6 {
		t.Fatalf("run() violations = %d, want 6:\n%s", len(violations), joinViolations(violations))
	}
	joined := joinViolations(violations)
	for _, want := range []string{"userId", ",omitempty", "Untagged", "baseObj", "maxBytes", "summaryText"} {
		if !strings.Contains(joined, want) {
			t.Errorf("violations missing %q:\n%s", want, joined)
		}
	}
}

func TestRunReportsConformanceAndHTTPHeader(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	writeFile(t, root, "go.mod", "module github.com/ijaidev/gojent\n\ngo 1.25.5\n")
	// Blank-import of httpheader without calling Merge and testless provider.
	writeFile(t, root, "providers/acme/go.mod", "module github.com/ijaidev/gojent/providers/acme\n\ngo 1.25.5\n")
	writeFile(t, root, "providers/acme/acme.go", `package acme
import _ "github.com/ijaidev/gojent/providers/internal/httpheader"
`)
	// Uncalled helper and shadowed local llmtest variable must not pass.
	writeFile(t, root, "providers/beta/go.mod", "module github.com/ijaidev/gojent/providers/beta\n\ngo 1.25.5\n")
	writeFile(t, root, "providers/beta/beta.go", `package beta
import hh "github.com/ijaidev/gojent/providers/internal/httpheader"
func initHeaders() { _, _ = hh.Merge(nil) }
`)
	writeFile(t, root, "providers/beta/beta_test.go", `package beta_test
import (
	"testing"
	"github.com/ijaidev/gojent/core/llm/llmtest"
)
type fake struct{}
func (fake) Run() {}
func unusedHelper(t *testing.T) { llmtest.Run(t, nil) }
func TestFake(t *testing.T) {
	llmtest := fake{}
	llmtest.Run()
}
`)
	// Testless store must fail conformance check.
	writeFile(t, root, "stores/redis/store.go", "package redis\n")

	violations, err := run(root)
	if err != nil {
		t.Fatalf("run() error = %v", err)
	}
	if len(violations) != 4 {
		t.Fatalf("run() violations = %d, want 4:\n%s", len(violations), joinViolations(violations))
	}
	joined := joinViolations(violations)
	for _, want := range []string{
		`providers/acme:1: provider:acme imports "github.com/ijaidev/gojent/core/llm/llmtest"`,
		`providers/acme:1: provider:acme imports "github.com/ijaidev/gojent/providers/internal/httpheader"`,
		`providers/beta:1: provider:beta`,
		"sessiontest.Run",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("violations missing %q:\n%s", want, joined)
		}
	}
	if strings.Contains(joined, `providers/beta:1: provider:beta imports "github.com/ijaidev/gojent/providers/internal/httpheader"`) {
		t.Errorf("providers/beta should not have an httpheader violation:\n%s", joined)
	}
}

func TestRunConformanceTestMainAndDirectoryIsolation(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	writeFile(t, root, "go.mod", "module github.com/ijaidev/gojent\n\ngo 1.25.5\n")
	// TestMain(t *testing.T) is an ordinary test in Go and must satisfy conformance.
	writeFile(t, root, "providers/mainok/mainok.go", "package mainok\n")
	writeFile(t, root, "providers/mainok/mainok_test.go", `package mainok_test
import (
	"testing"
	"github.com/ijaidev/gojent/core/llm/llmtest"
)
func TestMain(t *testing.T) { llmtest.Run(t, nil) }
`)
	// Same package name in two directories must not share helper graph nodes,
	// and noop.Run("suite", helper) must not count as a *testing.T subtest.
	writeFile(t, root, "providers/split/split.go", "package split\n")
	writeFile(t, root, "providers/split/split_test.go", `package split
import "testing"
type noop struct{}
func (noop) Run(string, func(*testing.T)) {}
func runSuite(*testing.T) {}
func TestOnlyNoop(t *testing.T) {
	runSuite(t)
	noop{}.Run("suite", runSuite)
}
`)
	writeFile(t, root, "providers/split/sub/split_test.go", `package split
import (
	"testing"
	"github.com/ijaidev/gojent/core/llm/llmtest"
)
func runSuite(t *testing.T) { llmtest.Run(t, nil) }
func TestMain(m *testing.M) { _ = m }
`)

	violations, err := run(root)
	if err != nil {
		t.Fatalf("run() error = %v", err)
	}
	if len(violations) != 1 {
		t.Fatalf("run() violations = %d, want 1:\n%s", len(violations), joinViolations(violations))
	}
	if violations[0].file != "providers/split" {
		t.Errorf("violation file = %q, want providers/split", violations[0].file)
	}
}

func TestRunReportsJustfileMismatch(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	writeFile(t, root, "go.mod", "module github.com/ijaidev/gojent\n\ngo 1.25.5\n")
	writeFile(t, root, "justfile", "modules := \"mcp ghost\"\n")
	writeFile(t, root, "mcp/go.mod", "module github.com/ijaidev/gojent/mcp\n\ngo 1.25.5\n")
	writeFile(t, root, "mcp/justfile", "test:\n\tgo test ./...\nvet := \"go vet ./...\"\nbuild target:\n\tgo build {{target}}\n")
	writeFile(t, root, "stores/sqlite/go.mod", "module github.com/ijaidev/gojent/stores/sqlite\n\ngo 1.25.5\n")

	violations, err := run(root)
	if err != nil {
		t.Fatalf("run() error = %v", err)
	}
	joined := joinViolations(violations)
	for _, want := range []string{
		"non-root Go module must be listed",
		"must have a justfile",
		"missing required \"vet\" recipe",
		"missing required \"build\" recipe",
		"directory without a go.mod",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("violations missing %q:\n%s", want, joined)
		}
	}
}

func TestRunReportsMissingRootJustfileModules(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	writeFile(t, root, "go.mod", "module github.com/ijaidev/gojent\n\ngo 1.25.5\n")
	writeFile(t, root, "justfile", "check:\n\tgo test ./...\n")
	writeFile(t, root, "mcp/go.mod", "module github.com/ijaidev/gojent/mcp\n\ngo 1.25.5\n")

	violations, err := run(root)
	if err != nil {
		t.Fatalf("run() error = %v", err)
	}
	joined := joinViolations(violations)
	for _, want := range []string{
		"root justfile must declare modules",
		"must have a justfile",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("violations missing %q:\n%s", want, joined)
		}
	}
}

func TestRunForbidsGoModReplace(t *testing.T) {
	t.Parallel()

	t.Run("rejects single-line and block replace directives", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		writeFile(t, root, "go.mod", "module github.com/ijaidev/gojent\n\ngo 1.25.5\n\nreplace example.com/a => ./a\n")
		writeFile(t, root, "codjent/go.mod", "module github.com/ijaidev/gojent/codjent\n\ngo 1.25.5\n\nreplace (\n\tgithub.com/ijaidev/gojent => ../\n)\n")
		writeFile(t, root, "mcp/go.mod", "module github.com/ijaidev/gojent/mcp\n\ngo 1.25.5\n\nreplace(\n\tgithub.com/ijaidev/gojent => ../\n)\n")

		violations, err := run(root)
		if err != nil {
			t.Fatalf("run() error = %v", err)
		}
		got := make(map[string]int)
		for _, v := range violations {
			if v.importPath == "replace" && strings.Contains(v.reason, "replace directives in go.mod are forbidden") {
				got[v.file] = v.line
			}
		}
		want := map[string]int{
			"go.mod":         5,
			"codjent/go.mod": 5,
			"mcp/go.mod":     5,
		}
		for file, wantLine := range want {
			if got[file] != wantLine {
				t.Errorf("replace violation for %q = line %d, want line %d (all violations:\n%s)", file, got[file], wantLine, joinViolations(violations))
			}
		}
		if len(got) != len(want) {
			t.Errorf("replace violation count = %d, want %d (got=%v)", len(got), len(want), got)
		}
	})

	t.Run("ignores comments and module paths containing replace", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		writeFile(t, root, "go.mod", "module github.com/ijaidev/gojent\n\ngo 1.25.5\n// replace is forbidden\n")
		writeFile(t, root, "codjent/go.mod", "module github.com/ijaidev/gojent/codjent\n\ngo 1.25.5\n\n// do not use replace directives\nrequire github.com/example/replace-tool v1.0.0\n")

		violations, err := run(root)
		if err != nil {
			t.Fatalf("run() error = %v", err)
		}
		for _, v := range violations {
			if v.importPath == "replace" {
				t.Errorf("unexpected replace violation: %s", v)
			}
		}
	})
}

func TestRunTelemetryRestrictions(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	writeFile(t, root, "go.mod", "module github.com/ijaidev/gojent\n\ngo 1.25.5\n")
	writeFile(t, root, "telemetry/ok.go", `package telemetry
import (
	_ "github.com/ijaidev/gojent/core/agent"
	_ "go.opentelemetry.io/otel"
	_ "go.opentelemetry.io/otel/metric"
	_ "go.opentelemetry.io/otel/trace"
)
`)
	writeFile(t, root, "telemetry/ok_test.go", `package telemetry
import (
	_ "go.opentelemetry.io/otel/sdk/metric"
	_ "go.opentelemetry.io/otel/sdk/trace"
)
`)
	writeFile(t, root, "telemetry/bad_sdk.go", `package telemetry
import (
	_ "go.opentelemetry.io/otel/sdk"
	_ "go.opentelemetry.io/otel/sdk/trace"
)
`)
	writeFile(t, root, "telemetry/bad_exporters.go", `package telemetry
import (
	_ "go.opentelemetry.io/otel/exporters"
	_ "go.opentelemetry.io/otel/exporters/otlp/otlptrace"
)
`)
	writeFile(t, root, "telemetry/bad_dep.go", `package telemetry
import _ "github.com/ijaidev/gojent/providers/openai"
`)
	writeFile(t, root, "core/agent/bad.go", `package agent
import _ "github.com/ijaidev/gojent/telemetry"
`)
	writeFile(t, root, "mcp/bad.go", `package mcp
import _ "github.com/ijaidev/gojent/telemetry"
`)

	violations, err := run(root)
	if err != nil {
		t.Fatalf("run() error = %v", err)
	}
	if len(violations) != 7 {
		t.Fatalf("run() violations = %d, want 7:\n%s", len(violations), joinViolations(violations))
	}
	joined := joinViolations(violations)
	for _, want := range []string{
		`telemetry/bad_sdk.go:3: telemetry imports "go.opentelemetry.io/otel/sdk"`,
		`telemetry/bad_sdk.go:4: telemetry imports "go.opentelemetry.io/otel/sdk/trace"`,
		`telemetry/bad_exporters.go:3: telemetry imports "go.opentelemetry.io/otel/exporters"`,
		`telemetry/bad_exporters.go:4: telemetry imports "go.opentelemetry.io/otel/exporters/otlp/otlptrace"`,
		`telemetry/bad_dep.go:2: telemetry imports "github.com/ijaidev/gojent/providers/openai"`,
		`core/agent/bad.go:2: core imports "github.com/ijaidev/gojent/telemetry"`,
		`mcp/bad.go:2: mcp imports "github.com/ijaidev/gojent/telemetry"`,
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("violations missing %q:\n%s", want, joined)
		}
	}
}

func TestRunCompactionRestrictions(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	writeFile(t, root, "go.mod", "module github.com/ijaidev/gojent\n\ngo 1.25.5\n")
	writeFile(t, root, "compaction/ok.go", `package compaction
import (
	"context"
	_ "github.com/ijaidev/gojent/core/agent"
	_ "github.com/ijaidev/gojent/core/llm"
	_ "github.com/ijaidev/gojent/core/session"
)
var _ = context.Background
`)
	writeFile(t, root, "compaction/bad_provider.go", `package compaction
import _ "github.com/ijaidev/gojent/providers/mockllm"
`)
	writeFile(t, root, "compaction/bad_tools.go", `package compaction
import _ "github.com/ijaidev/gojent/tools/fs"
`)
	writeFile(t, root, "compaction/bad_third_party.go", `package compaction
import _ "github.com/example/tokenizer"
`)
	writeFile(t, root, "core/agent/bad_compaction.go", `package agent
import _ "github.com/ijaidev/gojent/compaction"
`)

	violations, err := run(root)
	if err != nil {
		t.Fatalf("run() error = %v", err)
	}
	if len(violations) != 4 {
		t.Fatalf("run() violations = %d, want 4:\n%s", len(violations), joinViolations(violations))
	}
	joined := joinViolations(violations)
	for _, want := range []string{
		`compaction/bad_provider.go:2: compaction imports "github.com/ijaidev/gojent/providers/mockllm"`,
		`compaction/bad_tools.go:2: compaction imports "github.com/ijaidev/gojent/tools/fs"`,
		`compaction/bad_third_party.go:2: compaction imports "github.com/example/tokenizer"`,
		`core/agent/bad_compaction.go:2: core imports "github.com/ijaidev/gojent/compaction"`,
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("violations missing %q:\n%s", want, joined)
		}
	}
}

func writeFile(t *testing.T, root, rel, content string) {
	t.Helper()
	path := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func joinViolations(violations []violation) string {
	lines := make([]string, 0, len(violations))
	for _, v := range violations {
		lines = append(lines, v.String())
	}
	return strings.Join(lines, "\n")
}
