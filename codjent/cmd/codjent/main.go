// Command codjent runs the ACP-first codjent agent (`codjent acp`) and its
// interactive provider manager TUI (`codjent`).
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"

	"github.com/ijaidev/gojent/codjent/internal/app"
	"github.com/ijaidev/gojent/codjent/internal/config"
	"github.com/ijaidev/gojent/codjent/internal/provider"
	"github.com/ijaidev/gojent/codjent/internal/provider/catalog"
	googleprovider "github.com/ijaidev/gojent/codjent/internal/provider/google"
	"github.com/ijaidev/gojent/codjent/internal/provider/presets"
	"github.com/ijaidev/gojent/codjent/internal/store/sqlite"
	"github.com/ijaidev/gojent/codjent/internal/tui"
)

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "acp":
			return runACP(os.Args[2:])
		case "mcp":
			return runMCP(os.Args[2:])
		}
	}

	cfg, err := config.Parse(os.Args[1:], os.Stderr)
	if errors.Is(err, flag.ErrHelp) {
		return nil
	}
	if err != nil {
		return err
	}

	return runTUI(cfg)
}

// runTUI opens the interactive Bubble Tea provider and model manager.
func runTUI(cfg config.Config) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	store, providerCatalog, err := openCatalog(ctx, cfg)
	if err != nil {
		return err
	}

	presetManager := presets.NewManager(cfg.PresetCachePath())
	workspace := cfg.Workspace
	if strings.TrimSpace(workspace) == "" {
		if cwd, err := os.Getwd(); err == nil {
			workspace = cwd
		}
	}
	tuiErr := tui.Run(ctx, tui.Options{
		Catalog:   providerCatalog,
		Presets:   presetManager,
		MCPStore:  store,
		Workspace: workspace,
		DataDir:   cfg.DataDir,
	})
	closeErr := store.Close()
	return errors.Join(tuiErr, closeErr)
}

func openCatalog(ctx context.Context, cfg config.Config) (*sqlite.Store, *catalog.Catalog, error) {
	store, err := sqlite.New(ctx, cfg.DatabasePath())
	if err != nil {
		return nil, nil, err
	}

	providerCatalog, err := catalog.New(ctx, store)
	if err != nil {
		return nil, nil, errors.Join(fmt.Errorf("load provider catalog: %w", err), store.Close())
	}
	if err := seedGoogleProvider(ctx, providerCatalog, store, cfg); err != nil {
		return nil, nil, errors.Join(fmt.Errorf("seed provider catalog: %w", err), store.Close())
	}
	return store, providerCatalog, nil
}

// newService opens the store, provider catalog, and application service used
// by the ACP stdio server.
func newService(ctx context.Context, cfg config.Config) (*app.Service, *catalog.Catalog, error) {
	store, providerCatalog, err := openCatalog(ctx, cfg)
	if err != nil {
		return nil, nil, err
	}

	service, err := app.New(app.Config{
		Store:              store,
		Checkpoints:        store,
		MCPStore:           store,
		Models:             providerCatalog,
		Workspace:          cfg.Workspace,
		DefaultProvider:    cfg.Provider,
		DefaultModel:       cfg.Model,
		MaxSteps:           cfg.MaxSteps,
		DisableAutoCompact: !cfg.AutoCompact,
		ProjectDocMaxBytes: cfg.ProjectDocMaxBytes,
		MCPDeferThreshold:  cfg.MCPDeferThreshold,
		DisableMCPDefer:    cfg.MCPDeferThreshold == 0,
	})
	if err != nil {
		return nil, nil, errors.Join(fmt.Errorf("create service: %w", err), store.Close())
	}
	return service, providerCatalog, nil
}

// seedGoogleProvider preserves the former static Google provider on first run.
// It only acts when no providers are configured and either Google settings are
// present or existing threads still reference the old "google" provider. Fresh
// installs can therefore open the TUI with no provider.
func seedGoogleProvider(ctx context.Context, cat *catalog.Catalog, store *sqlite.Store, cfg config.Config) error {
	if len(cat.Configs()) > 0 {
		return nil
	}

	models := slices.Clone(cfg.GoogleModels)
	if model := strings.TrimSpace(cfg.Model); model != "" && !slices.Contains(models, model) {
		models = append(models, model)
	}
	hasKey := strings.TrimSpace(os.Getenv("GEMINI_API_KEY")) != "" ||
		strings.TrimSpace(os.Getenv("GOOGLE_API_KEY")) != ""
	if len(models) == 0 && !hasKey {
		count, err := store.CountThreadsByProvider(ctx, googleprovider.ID)
		if err != nil {
			return err
		}
		if count == 0 {
			return nil
		}
	}
	if len(models) == 0 {
		models = []string{googleprovider.DefaultModel}
	}

	infos := make([]provider.ModelInfo, len(models))
	for index, id := range models {
		infos[index] = provider.ModelInfo{ID: id, Name: id}
	}
	_, err := cat.Seed(ctx, googleprovider.ID, provider.ConfigInput{
		Name:         "Google Gemini",
		Format:       provider.FormatGoogle,
		DefaultModel: cfg.Model,
		Models:       infos,
	})
	return err
}
