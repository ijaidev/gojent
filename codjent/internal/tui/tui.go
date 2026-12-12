// Package tui implements Codjent's Bubble Tea terminal user interface for
// managing model providers, presets, credentials, and enabled models.
package tui

import (
	"context"
	"errors"
	"io"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/ijaidev/gojent/codjent/internal/mcpcfg"
	"github.com/ijaidev/gojent/codjent/internal/provider"
	"github.com/ijaidev/gojent/codjent/internal/provider/presets"
)

// Catalog is the persisted provider configuration surface used by the TUI.
type Catalog interface {
	Configs() []provider.Config
	Create(ctx context.Context, input provider.ConfigInput) (provider.Config, error)
	Update(ctx context.Context, id string, input provider.ConfigInput) (provider.Config, error)
	Delete(ctx context.Context, id string) error
	SetDisabled(ctx context.Context, id string, disabled bool) (provider.Config, error)
	InUse(ctx context.Context, id string) (bool, error)
	Reload(ctx context.Context) error
	DiscoverModels(
		ctx context.Context,
		providerID string,
		clearAPIKey bool,
		req presets.DiscoveryRequest,
		discover func(context.Context, presets.DiscoveryRequest) ([]provider.ModelInfo, error),
	) ([]provider.ModelInfo, error)
}

// PresetManager loads and refreshes provider presets and model catalogs.
type PresetManager interface {
	Load() (presets.Catalog, presets.Source, error)
	Refresh(ctx context.Context) (presets.Catalog, error)
}

// DiscoverFunc probes a provider endpoint for selectable models.
type DiscoverFunc func(ctx context.Context, req presets.DiscoveryRequest) ([]provider.ModelInfo, error)

// Options configures a TUI session.
type Options struct {
	Catalog   Catalog
	Presets   PresetManager
	Discover  DiscoverFunc
	MCPStore  mcpcfg.Store
	MCPLogin  MCPLoginFunc
	Workspace string
	DataDir   string
	Input     io.Reader
	Output    io.Writer
}

// Run launches the interactive Bubble Tea provider manager and blocks until
// the user quits or ctx is canceled.
func Run(ctx context.Context, opts Options) error {
	model, err := NewModel(ctx, opts)
	if err != nil {
		return err
	}

	programOpts := []tea.ProgramOption{
		tea.WithAltScreen(),
		tea.WithContext(ctx),
	}
	if opts.Input != nil {
		programOpts = append(programOpts, tea.WithInput(opts.Input))
	}
	if opts.Output != nil {
		programOpts = append(programOpts, tea.WithOutput(opts.Output))
	}

	program := tea.NewProgram(model, programOpts...)
	if _, err := program.Run(); err != nil && !errors.Is(err, context.Canceled) {
		return err
	}
	return nil
}
