// Package config resolves codjent runtime configuration from environment
// variables and command-line flags.
package config

import (
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"github.com/ijaidev/gojent/codjent/internal/harness"
	"github.com/ijaidev/gojent/codjent/internal/mcpcfg"
	googleprovider "github.com/ijaidev/gojent/codjent/internal/provider/google"
)

// DefaultMaxSteps is the default ReAct step limit. Zero means unlimited.
const DefaultMaxSteps = 0

// DefaultAutoCompact is the default automatic context compaction setting.
const DefaultAutoCompact = true

// DefaultProjectDocMaxBytes is the default combined byte cap for AGENTS.md
// instruction files loaded in a session.
const DefaultProjectDocMaxBytes = harness.DefaultProjectDocMaxBytes

// DefaultMCPDeferThreshold is the default active MCP tool count above which
// Codjent exposes deferred MCP tool search instead of eager schemas.
const DefaultMCPDeferThreshold = mcpcfg.DefaultDeferThreshold

// Config is the fully resolved runtime configuration.
type Config struct {
	DataDir            string
	Workspace          string
	Provider           string
	Model              string
	GoogleModels       []string
	MaxSteps           int
	AutoCompact        bool
	ProjectDocMaxBytes int
	MCPDeferThreshold  int
}

// Load reads configuration from the environment and applies defaults.
func Load() (Config, error) {
	dataDir, err := DataDir()
	if err != nil {
		return Config{}, err
	}

	cfg := Config{
		DataDir:            dataDir,
		Workspace:          strings.TrimSpace(os.Getenv("CODJENT_WORKSPACE")),
		Provider:           strings.TrimSpace(os.Getenv("CODJENT_PROVIDER")),
		Model:              strings.TrimSpace(os.Getenv("CODJENT_MODEL")),
		GoogleModels:       splitCSV(os.Getenv("CODJENT_GOOGLE_MODELS")),
		MaxSteps:           DefaultMaxSteps,
		AutoCompact:        DefaultAutoCompact,
		ProjectDocMaxBytes: DefaultProjectDocMaxBytes,
		MCPDeferThreshold:  DefaultMCPDeferThreshold,
	}

	if raw := strings.TrimSpace(os.Getenv("CODJENT_MAX_STEPS")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil {
			return Config{}, fmt.Errorf("config: CODJENT_MAX_STEPS: %w", err)
		}
		cfg.MaxSteps = n
	}
	if raw := strings.TrimSpace(os.Getenv("CODJENT_AUTO_COMPACT")); raw != "" {
		enabled, err := strconv.ParseBool(raw)
		if err != nil {
			return Config{}, fmt.Errorf("config: CODJENT_AUTO_COMPACT: %w", err)
		}
		cfg.AutoCompact = enabled
	}
	if raw := strings.TrimSpace(os.Getenv("CODJENT_PROJECT_DOC_MAX_BYTES")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil {
			return Config{}, fmt.Errorf("config: CODJENT_PROJECT_DOC_MAX_BYTES: %w", err)
		}
		cfg.ProjectDocMaxBytes = n
	}
	if raw := strings.TrimSpace(os.Getenv("CODJENT_MCP_DEFER_THRESHOLD")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil {
			return Config{}, fmt.Errorf("config: CODJENT_MCP_DEFER_THRESHOLD: %w", err)
		}
		cfg.MCPDeferThreshold = n
	}
	if len(cfg.GoogleModels) == 0 {
		cfg.GoogleModels = nil
	}
	return cfg, cfg.Validate()
}

// Parse loads environment defaults, then applies flags.
func Parse(args []string, output io.Writer) (Config, error) {
	cfg, err := Load()
	if err != nil {
		return Config{}, err
	}

	models := strings.Join(cfg.GoogleModels, ",")

	fs := flag.NewFlagSet("codjent", flag.ContinueOnError)
	fs.SetOutput(output)
	fs.StringVar(&cfg.DataDir, "data-dir", cfg.DataDir, "directory for the SQLite database and preset cache")
	fs.StringVar(&cfg.Workspace, "workspace", cfg.Workspace, "agent workspace (defaults to the current directory)")
	fs.StringVar(&cfg.Provider, "provider", cfg.Provider, "default model provider")
	fs.StringVar(&cfg.Model, "model", cfg.Model, "default model ID")
	fs.StringVar(&models, "google-models", models, "comma-separated Google model IDs")
	fs.IntVar(&cfg.MaxSteps, "max-steps", cfg.MaxSteps, "maximum ReAct steps per run (0 = unlimited)")
	fs.BoolVar(&cfg.AutoCompact, "auto-compact", cfg.AutoCompact, "automatically compact long conversation context during runs")
	fs.IntVar(&cfg.ProjectDocMaxBytes, "project-doc-max-bytes", cfg.ProjectDocMaxBytes, "combined byte cap for loaded AGENTS.md instruction files")
	fs.IntVar(&cfg.MCPDeferThreshold, "mcp-defer-threshold", cfg.MCPDeferThreshold, "active MCP tool count above which deferred tool search activates (0 = disabled)")

	if err := fs.Parse(args); err != nil {
		return Config{}, err
	}
	cfg.GoogleModels = splitCSV(models)
	return cfg, cfg.Validate()
}

// Validate checks values that can be checked without touching the filesystem.
func (c Config) Validate() error {
	if strings.TrimSpace(c.DataDir) == "" {
		return fmt.Errorf("config: data directory is required")
	}
	if c.MaxSteps < 0 {
		return fmt.Errorf("config: max steps must be zero (unlimited) or positive")
	}
	if c.ProjectDocMaxBytes <= 0 {
		return fmt.Errorf("config: project doc max bytes must be positive")
	}
	if c.MCPDeferThreshold < 0 {
		return fmt.Errorf("config: mcp defer threshold must be zero (disabled) or positive")
	}
	return nil
}

// DatabasePath returns the SQLite database path inside DataDir.
func (c Config) DatabasePath() string {
	return filepath.Join(c.DataDir, "codjent.db")
}

// PresetCachePath returns the local refreshed preset catalog cache path inside
// DataDir.
func (c Config) PresetCachePath() string {
	return filepath.Join(c.DataDir, "preset-catalog.json")
}

// DataDir resolves an OS-appropriate application data directory. The
// CODJENT_DATA_DIR environment variable overrides the platform default.
func DataDir() (string, error) {
	if raw := strings.TrimSpace(os.Getenv("CODJENT_DATA_DIR")); raw != "" {
		return expandHome(raw)
	}

	switch runtime.GOOS {
	case "darwin":
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("config: resolve home directory: %w", err)
		}
		return filepath.Join(home, "Library", "Application Support", "codjent"), nil
	case "windows":
		if local := strings.TrimSpace(os.Getenv("LOCALAPPDATA")); local != "" {
			return filepath.Join(local, "codjent"), nil
		}
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("config: resolve home directory: %w", err)
		}
		return filepath.Join(home, "AppData", "Local", "codjent"), nil
	default:
		if xdg := strings.TrimSpace(os.Getenv("XDG_DATA_HOME")); xdg != "" {
			return filepath.Join(xdg, "codjent"), nil
		}
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("config: resolve home directory: %w", err)
		}
		return filepath.Join(home, ".local", "share", "codjent"), nil
	}
}

func splitCSV(raw string) []string {
	var values []string
	seen := make(map[string]struct{})
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if _, ok := seen[part]; ok {
			continue
		}
		seen[part] = struct{}{}
		values = append(values, part)
	}
	return values
}

func expandHome(path string) (string, error) {
	if path != "~" && !strings.HasPrefix(path, "~/") && !strings.HasPrefix(path, `~\`) {
		return path, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("config: resolve home directory: %w", err)
	}
	if path == "~" {
		return home, nil
	}
	return filepath.Join(home, path[2:]), nil
}

// GoogleProviderConfig adapts codjent config to the Google provider adapter.
func (c Config) GoogleProviderConfig() googleprovider.Config {
	return googleprovider.Config{
		Models:       c.GoogleModels,
		DefaultModel: c.Model,
	}
}
