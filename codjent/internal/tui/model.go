package tui

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/charmbracelet/bubbles/spinner"
	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/ijaidev/gojent/codjent/internal/provider"
	"github.com/ijaidev/gojent/codjent/internal/provider/presets"
)

type viewMode int

const (
	viewDashboard viewMode = iota
	viewPresetPicker
	viewProviderForm
	viewModelPicker
	viewHeaders
)

type noticeKind int

const (
	noticeNone noticeKind = iota
	noticeInfo
	noticeOK
	noticeErr
)

type notice struct {
	kind noticeKind
	text string
}

type catalogRefreshMsg struct {
	catalog presets.Catalog
	err     error
}

type discoverModelsMsg struct {
	requestID uint64
	models    []provider.ModelInfo
	err       error
}

// Model is the Bubble Tea state machine for Codjent's provider manager.
type Model struct {
	ctx      context.Context
	catalog  Catalog
	presets  PresetManager
	discover DiscoverFunc
	dataDir  string
	styles   theme

	width  int
	height int

	mode   viewMode
	notice notice

	// Persisted providers and usage flags.
	configs []provider.Config
	inUse   map[string]bool
	cursor  int

	// Delete confirmation overlay on dashboard.
	confirmDelete bool
	deleteTarget  provider.Config

	// Preset catalog state.
	presetCatalog presets.Catalog
	presetSource  presets.Source
	refreshing    bool
	spinner       spinner.Model

	// Preset picker state.
	presetFilter textinput.Model
	presetCursor int

	// Provider form state.
	form formState

	// Searchable model multi-select state.
	discoverySeq uint64
	modelPicker  modelPickerState

	// Custom headers editor state.
	headers headerEditorState
}

// NewModel initializes the TUI model from the persisted catalog and preset
// manager without performing any network calls.
func NewModel(ctx context.Context, opts Options) (*Model, error) {
	if opts.Catalog == nil {
		return nil, errors.New("tui: catalog is required")
	}
	if opts.Presets == nil {
		return nil, errors.New("tui: preset manager is required")
	}
	discover := opts.Discover
	if discover == nil {
		discover = presets.DiscoverModels
	}
	if ctx == nil {
		ctx = context.Background()
	}

	presetCatalog, source, err := opts.Presets.Load()
	if err != nil {
		return nil, fmt.Errorf("tui: load presets: %w", err)
	}

	sp := spinner.New()
	sp.Spinner = spinner.Dot

	filter := textinput.New()
	filter.Placeholder = "Search presets (openai, openrouter, ollama...)"
	filter.CharLimit = 80
	filter.Width = 48

	m := &Model{
		ctx:           ctx,
		catalog:       opts.Catalog,
		presets:       opts.Presets,
		discover:      discover,
		dataDir:       strings.TrimSpace(opts.DataDir),
		styles:        defaultTheme(),
		width:         100,
		height:        32,
		mode:          viewDashboard,
		inUse:         make(map[string]bool),
		presetCatalog: presetCatalog,
		presetSource:  source,
		spinner:       sp,
		presetFilter:  filter,
	}
	m.reloadConfigs()
	return m, nil
}

// Init satisfies tea.Model.
func (m *Model) Init() tea.Cmd {
	return nil
}

// Update handles Bubble Tea messages across all views.
func (m *Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch typed := msg.(type) {
	case tea.WindowSizeMsg:
		m.width = typed.Width
		m.height = typed.Height
		return m, nil
	case spinner.TickMsg:
		if m.refreshing || m.modelPicker.discovering {
			var cmd tea.Cmd
			m.spinner, cmd = m.spinner.Update(typed)
			return m, cmd
		}
		return m, nil
	case catalogRefreshMsg:
		m.refreshing = false
		if typed.err != nil {
			m.setNotice(noticeErr, fmt.Sprintf("Catalog refresh failed (keeping %s catalog): %v", m.presetSource, typed.err))
			return m, nil
		}
		m.presetCatalog = typed.catalog
		m.presetSource = presets.SourceCached
		total := 0
		for index := range m.presetCatalog.Providers {
			total += len(m.presetCatalog.Providers[index].Models)
		}
		m.setNotice(noticeOK, fmt.Sprintf("Catalog refreshed: %d presets, %d models cached.", len(m.presetCatalog.Providers), total))
		return m, nil
	case discoverModelsMsg:
		if m.mode != viewModelPicker || typed.requestID == 0 || typed.requestID != m.modelPicker.activeDiscoveryID {
			return m, nil
		}
		m.modelPicker.discovering = false
		m.modelPicker.activeDiscoveryID = 0
		if typed.err != nil {
			m.setNotice(noticeErr, fmt.Sprintf("Live discovery failed: %v — press Ctrl+A to add model IDs manually.", typed.err))
			return m, nil
		}
		added := m.mergeDiscoveredModels(typed.models)
		m.setNotice(noticeOK, fmt.Sprintf("Discovered %d model(s) (%d new) from endpoint.", len(typed.models), added))
		return m, nil
	case tea.KeyMsg:
		if typed.String() == "ctrl+c" {
			return m, tea.Quit
		}
		switch m.mode {
		case viewDashboard:
			return m.updateDashboard(typed)
		case viewPresetPicker:
			return m.updatePresetPicker(typed)
		case viewProviderForm:
			return m.updateProviderForm(typed)
		case viewModelPicker:
			return m.updateModelPicker(typed)
		case viewHeaders:
			return m.updateHeaders(typed)
		}
	}
	return m, nil
}

// View renders the active TUI screen.
func (m *Model) View() string {
	var body string
	switch m.mode {
	case viewDashboard:
		body = m.viewDashboard()
	case viewPresetPicker:
		body = m.viewPresetPicker()
	case viewProviderForm:
		body = m.viewProviderForm()
	case viewModelPicker:
		body = m.viewModelPicker()
	case viewHeaders:
		body = m.viewHeaders()
	}
	return m.styles.app.Render(body)
}

func (m *Model) reloadConfigs() {
	m.configs = m.catalog.Configs()
	inUse := make(map[string]bool, len(m.configs))
	for index := range m.configs {
		id := m.configs[index].ID
		used, err := m.catalog.InUse(m.ctx, id)
		if err == nil && used {
			inUse[id] = true
		}
	}
	m.inUse = inUse
	if len(m.configs) == 0 {
		m.cursor = 0
	} else if m.cursor >= len(m.configs) {
		m.cursor = len(m.configs) - 1
	}
}

func (m *Model) setNotice(kind noticeKind, text string) {
	m.notice = notice{kind: kind, text: text}
}

func (m *Model) clearNotice() {
	m.notice = notice{}
}

func (m *Model) renderNotice() string {
	if m.notice.kind == noticeNone || m.notice.text == "" {
		return ""
	}
	switch m.notice.kind {
	case noticeErr:
		return m.styles.errBanner.Render(m.notice.text) + "\n\n"
	case noticeOK:
		return m.styles.okBanner.Render(m.notice.text) + "\n\n"
	default:
		return m.styles.infoBanner.Render(m.notice.text) + "\n\n"
	}
}

func (m *Model) renderHeader(subtitle string) string {
	title := m.styles.header.Render("Codjent · Provider Manager")
	meta := m.styles.subtitle.Render(subtitle)
	return title + "\n" + meta + "\n\n"
}

func (m *Model) triggerCatalogRefresh() tea.Cmd {
	m.refreshing = true
	m.setNotice(noticeInfo, "Refreshing provider catalog from upstream...")
	ctx := m.ctx
	mgr := m.presets
	return tea.Batch(
		m.spinner.Tick,
		func() tea.Msg {
			cat, err := mgr.Refresh(ctx)
			return catalogRefreshMsg{catalog: cat, err: err}
		},
	)
}

func (m *Model) matchPresetForConfig(cfg provider.Config) (presets.Preset, bool) {
	base := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	for index := range m.presetCatalog.Providers {
		p := m.presetCatalog.Providers[index]
		if p.Format != cfg.Format {
			continue
		}
		presetBase := strings.TrimRight(strings.TrimSpace(p.BaseURL), "/")
		if base != "" && presetBase != "" && strings.EqualFold(base, presetBase) {
			return p.Clone(), true
		}
	}
	// Fallback: match single-format cloud preset when BaseURL is empty (default).
	if base == "" {
		for index := range m.presetCatalog.Providers {
			p := m.presetCatalog.Providers[index]
			if !p.Local && p.Format == cfg.Format {
				return p.Clone(), true
			}
		}
	}
	return presets.Preset{}, false
}

// Configs returns the current snapshot of persisted public provider configs.
func (m *Model) Configs() []provider.Config {
	return slices.Clone(m.configs)
}

// PresetSource reports whether the active preset catalog is embedded or cached.
func (m *Model) PresetSource() presets.Source {
	return m.presetSource
}
