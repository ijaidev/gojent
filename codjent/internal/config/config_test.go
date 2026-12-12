package config

import (
	"errors"
	"flag"
	"io"
	"path/filepath"
	"runtime"
	"testing"
)

func clearConfigEnv(t *testing.T) {
	t.Helper()
	for _, key := range []string{
		"CODJENT_DATA_DIR",
		"CODJENT_WORKSPACE",
		"CODJENT_PROVIDER",
		"CODJENT_MODEL",
		"CODJENT_GOOGLE_MODELS",
		"CODJENT_MAX_STEPS",
		"CODJENT_AUTO_COMPACT",
		"CODJENT_PROJECT_DOC_MAX_BYTES",
		"CODJENT_MCP_DEFER_THRESHOLD",
		"XDG_DATA_HOME",
	} {
		t.Setenv(key, "")
	}
}

func TestLoadDefaults(t *testing.T) {
	clearConfigEnv(t)
	dir := t.TempDir()
	t.Setenv("CODJENT_DATA_DIR", dir)

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.DataDir != dir {
		t.Fatalf("data dir = %q, want %q", cfg.DataDir, dir)
	}
	if cfg.Provider != "" || cfg.Model != "" {
		t.Fatalf("provider/model = %q/%q", cfg.Provider, cfg.Model)
	}
	if cfg.MaxSteps != DefaultMaxSteps || !cfg.AutoCompact || cfg.ProjectDocMaxBytes != DefaultProjectDocMaxBytes || cfg.MCPDeferThreshold != DefaultMCPDeferThreshold {
		t.Fatalf("steps/autoCompact/projectDocMaxBytes/mcpDeferThreshold = %d/%v/%d/%d", cfg.MaxSteps, cfg.AutoCompact, cfg.ProjectDocMaxBytes, cfg.MCPDeferThreshold)
	}
	if cfg.DatabasePath() != filepath.Join(dir, "codjent.db") {
		t.Fatalf("database path = %q", cfg.DatabasePath())
	}
	if cfg.PresetCachePath() != filepath.Join(dir, "preset-catalog.json") {
		t.Fatalf("preset cache path = %q", cfg.PresetCachePath())
	}
}

func TestLoadEnvironment(t *testing.T) {
	clearConfigEnv(t)
	t.Setenv("CODJENT_DATA_DIR", "~/codjent-test")
	t.Setenv("CODJENT_WORKSPACE", "/tmp/workspace")
	t.Setenv("CODJENT_PROVIDER", "google")
	t.Setenv("CODJENT_MODEL", "gemini-test")
	t.Setenv("CODJENT_GOOGLE_MODELS", "gemini-a, gemini-b, gemini-a")
	t.Setenv("CODJENT_MAX_STEPS", "7")
	t.Setenv("CODJENT_AUTO_COMPACT", "false")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Workspace != "/tmp/workspace" || cfg.Model != "gemini-test" {
		t.Fatalf("config = %+v", cfg)
	}
	if cfg.MaxSteps != 7 || cfg.AutoCompact {
		t.Fatalf("steps/autoCompact = %d/%v", cfg.MaxSteps, cfg.AutoCompact)
	}
	if len(cfg.GoogleModels) != 2 || cfg.GoogleModels[0] != "gemini-a" || cfg.GoogleModels[1] != "gemini-b" {
		t.Fatalf("google models = %v", cfg.GoogleModels)
	}
	if got := cfg.GoogleProviderConfig().DefaultModel; got != "gemini-test" {
		t.Fatalf("provider default model = %q", got)
	}
}

func TestParseFlagsOverrideEnvironment(t *testing.T) {
	clearConfigEnv(t)
	t.Setenv("CODJENT_DATA_DIR", t.TempDir())
	t.Setenv("CODJENT_MAX_STEPS", "4")
	t.Setenv("CODJENT_AUTO_COMPACT", "false")

	cfg, err := Parse([]string{
		"--data-dir", "/tmp/codjent-flags",
		"--max-steps", "9",
		"--auto-compact=true",
		"--google-models", "a,b",
	}, io.Discard)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if cfg.DataDir != "/tmp/codjent-flags" {
		t.Fatalf("config = %+v", cfg)
	}
	if cfg.MaxSteps != 9 || !cfg.AutoCompact {
		t.Fatalf("steps/autoCompact = %d/%v", cfg.MaxSteps, cfg.AutoCompact)
	}
	if len(cfg.GoogleModels) != 2 {
		t.Fatalf("google models = %v", cfg.GoogleModels)
	}

	// Flag --auto-compact=false overrides default true and env true.
	t.Setenv("CODJENT_AUTO_COMPACT", "true")
	disabled, err := Parse([]string{"--auto-compact=false"}, io.Discard)
	if err != nil {
		t.Fatalf("Parse --auto-compact=false: %v", err)
	}
	if disabled.AutoCompact {
		t.Fatalf("AutoCompact = true, want false")
	}

	// Invalid CODJENT_AUTO_COMPACT fails cleanly.
	t.Setenv("CODJENT_AUTO_COMPACT", "sometimes")
	if _, err := Load(); err == nil {
		t.Fatal("Load accepted invalid CODJENT_AUTO_COMPACT")
	}
}

func TestParseHelp(t *testing.T) {
	clearConfigEnv(t)
	t.Setenv("CODJENT_DATA_DIR", t.TempDir())
	_, err := Parse([]string{"--help"}, io.Discard)
	if !errors.Is(err, flag.ErrHelp) {
		t.Fatalf("error = %v", err)
	}
}

func TestLegacyHTTPAndFrontendFlagsRejected(t *testing.T) {
	clearConfigEnv(t)
	t.Setenv("CODJENT_DATA_DIR", t.TempDir())

	for _, args := range [][]string{
		{"--addr", "127.0.0.1:8787"},
		{"--allowed-origins", "http://localhost:3000"},
		{"--frontend-dir", "/tmp/frontend"},
		{"--no-frontend"},
		{"--access-mode", "full"},
	} {
		if _, err := Parse(args, io.Discard); err == nil {
			t.Fatalf("Parse(%v) succeeded, want unknown flag error", args)
		}
	}
}

func TestValidation(t *testing.T) {
	clearConfigEnv(t)
	t.Setenv("CODJENT_DATA_DIR", t.TempDir())

	unlimited, err := Parse([]string{"--max-steps", "0"}, io.Discard)
	if err != nil {
		t.Fatalf("Parse unlimited steps: %v", err)
	}
	if unlimited.MaxSteps != 0 {
		t.Fatalf("max steps = %d, want 0 (unlimited)", unlimited.MaxSteps)
	}
	if _, err := Parse([]string{"--max-steps", "-1"}, io.Discard); err == nil {
		t.Fatal("expected negative max steps error")
	}
	if _, err := Parse([]string{"--project-doc-max-bytes", "0"}, io.Discard); err == nil {
		t.Fatal("expected non-positive project doc max bytes error")
	}
	customDoc, err := Parse([]string{"--project-doc-max-bytes", "8192"}, io.Discard)
	if err != nil || customDoc.ProjectDocMaxBytes != 8192 {
		t.Fatalf("Parse --project-doc-max-bytes = (%+v, %v)", customDoc, err)
	}
	if _, err := Parse([]string{"--mcp-defer-threshold", "-1"}, io.Discard); err == nil {
		t.Fatal("expected negative mcp defer threshold error")
	}
	deferZero, err := Parse([]string{"--mcp-defer-threshold", "0"}, io.Discard)
	if err != nil || deferZero.MCPDeferThreshold != 0 {
		t.Fatalf("Parse --mcp-defer-threshold 0 = (%+v, %v)", deferZero, err)
	}
	t.Setenv("CODJENT_MCP_DEFER_THRESHOLD", "24")
	envDefer, err := Load()
	if err != nil || envDefer.MCPDeferThreshold != 24 {
		t.Fatalf("Load CODJENT_MCP_DEFER_THRESHOLD = (%+v, %v)", envDefer, err)
	}
}

func TestDataDirXDG(t *testing.T) {
	if runtime.GOOS == "darwin" || runtime.GOOS == "windows" {
		t.Skip("XDG is a Unix convention")
	}
	clearConfigEnv(t)
	t.Setenv("XDG_DATA_HOME", "/tmp/xdg-data")
	dir, err := DataDir()
	if err != nil {
		t.Fatalf("DataDir: %v", err)
	}
	if dir != "/tmp/xdg-data/codjent" {
		t.Fatalf("dir = %q", dir)
	}
}

func TestDataDirOverride(t *testing.T) {
	clearConfigEnv(t)
	t.Setenv("CODJENT_DATA_DIR", "/tmp/codjent-override")
	dir, err := DataDir()
	if err != nil {
		t.Fatalf("DataDir: %v", err)
	}
	if dir != "/tmp/codjent-override" {
		t.Fatalf("dir = %q", dir)
	}
}
