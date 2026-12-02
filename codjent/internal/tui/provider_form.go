package tui

import (
	"fmt"
	"slices"
	"strings"

	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/ijaidev/gojent/codjent/internal/provider"
	"github.com/ijaidev/gojent/codjent/internal/provider/presets"
)

type formField int

const (
	fieldName formField = iota
	fieldFormat
	fieldBaseURL
	fieldAPIKey
	fieldModels
	fieldHeaders
	fieldCount
)

type formState struct {
	editingID     string
	savedBaseURL  string
	savedFormat   provider.Format
	pendingReload bool
	apiKeySet     bool
	clearAPIKey   bool
	disabled      bool

	preset    *presets.Preset
	focus     formField
	formatIdx int

	nameInput    textinput.Model
	baseURLInput textinput.Model
	apiKeyInput  textinput.Model

	models            []provider.ModelInfo
	defaultModel      string
	headers           []provider.Header
	retainedHeaderSet map[string]bool
}

func newFormInputs() (nameInput, baseURLInput, apiKeyInput textinput.Model) {
	nameInput = textinput.New()
	nameInput.Placeholder = "e.g. OpenRouter, OpenAI, Ollama Local"
	nameInput.CharLimit = 80
	nameInput.Width = 52

	baseURLInput = textinput.New()
	baseURLInput.Placeholder = "https://api.openai.com/v1"
	baseURLInput.CharLimit = 0
	baseURLInput.Width = 52

	apiKeyInput = textinput.New()
	apiKeyInput.Placeholder = "paste API key (write-only, masked)"
	apiKeyInput.EchoMode = textinput.EchoPassword
	apiKeyInput.EchoCharacter = '•'
	apiKeyInput.CharLimit = 0
	apiKeyInput.Width = 52
	return nameInput, baseURLInput, apiKeyInput
}

func formatIndex(format provider.Format) int {
	for index, f := range provider.Formats() {
		if f == format {
			return index
		}
	}
	return 0
}

func (m *Model) openNewPresetForm(preset presets.Preset) {
	nameIn, baseIn, keyIn := newFormInputs()
	nameIn.SetValue(preset.Name)
	baseIn.SetValue(preset.BaseURL)
	if preset.Local {
		keyIn.Placeholder = "optional for local endpoints"
	} else if envName := preset.DetectedEnvVar(); envName != "" {
		keyIn.Placeholder = fmt.Sprintf("paste API key ($%s detected in env)", envName)
	}

	cloned := preset.Clone()
	defaults := cloned.RecommendedModels()
	defaultModel := cloned.DefaultModel
	if defaultModel == "" && len(defaults) > 0 {
		defaultModel = defaults[0].ID
	}

	defaultHeaders := slices.Clone(cloned.Headers)
	if defaultHeaders == nil {
		defaultHeaders = []provider.Header{}
	}

	m.invalidateDiscovery()
	m.form = formState{
		preset:       &cloned,
		focus:        fieldAPIKey,
		formatIdx:    formatIndex(cloned.Format),
		nameInput:    nameIn,
		baseURLInput: baseIn,
		apiKeyInput:  keyIn,
		models:       defaults,
		defaultModel: defaultModel,
		headers:      defaultHeaders,
	}
	if cloned.Local {
		m.form.focus = fieldModels
	}
	m.syncFormFocus()
	m.mode = viewProviderForm
	m.clearNotice()
}

func (m *Model) openNewCustomForm() {
	nameIn, baseIn, keyIn := newFormInputs()
	m.invalidateDiscovery()
	m.form = formState{
		focus:        fieldName,
		formatIdx:    formatIndex(provider.FormatOpenAICompletion),
		nameInput:    nameIn,
		baseURLInput: baseIn,
		apiKeyInput:  keyIn,
		models:       []provider.ModelInfo{},
		headers:      []provider.Header{},
	}
	m.syncFormFocus()
	m.mode = viewProviderForm
	m.clearNotice()
}

func (m *Model) openEditForm(cfg provider.Config) {
	nameIn, baseIn, keyIn := newFormInputs()
	nameIn.SetValue(cfg.Name)
	baseIn.SetValue(cfg.BaseURL)
	if cfg.APIKeySet {
		keyIn.Placeholder = "stored (leave blank to keep, Ctrl+K to clear)"
	}

	var matched *presets.Preset
	if p, ok := m.matchPresetForConfig(cfg); ok {
		matched = &p
	}

	retained := make(map[string]bool, len(cfg.Headers))
	for _, h := range cfg.Headers {
		retained[strings.ToLower(strings.TrimSpace(h.Name))] = true
	}

	m.invalidateDiscovery()
	m.form = formState{
		editingID:         cfg.ID,
		savedBaseURL:      cfg.BaseURL,
		savedFormat:       cfg.Format,
		apiKeySet:         cfg.APIKeySet,
		disabled:          cfg.Disabled,
		preset:            matched,
		focus:             fieldName,
		formatIdx:         formatIndex(cfg.Format),
		nameInput:         nameIn,
		baseURLInput:      baseIn,
		apiKeyInput:       keyIn,
		models:            provider.CloneModelInfos(cfg.Models),
		defaultModel:      cfg.DefaultModel,
		headers:           slices.Clone(cfg.Headers),
		retainedHeaderSet: retained,
	}
	m.syncFormFocus()
	m.mode = viewProviderForm
	m.clearNotice()
}

func (m *Model) syncFormFocus() {
	m.form.nameInput.Blur()
	m.form.baseURLInput.Blur()
	m.form.apiKeyInput.Blur()
	switch m.form.focus {
	case fieldName:
		m.form.nameInput.Focus()
	case fieldBaseURL:
		m.form.baseURLInput.Focus()
	case fieldAPIKey:
		m.form.apiKeyInput.Focus()
	}
}

func normalizeBaseURLForCompare(raw string) string {
	return strings.TrimRight(strings.TrimSpace(raw), "/")
}

// effectiveDiscoveryHeaders excludes retained headers from an existing saved
// provider if the operator edited the base URL without saving yet, preventing
// unsaved-destination header egress during live model discovery.
func (m *Model) effectiveDiscoveryHeaders() []provider.Header {
	savedBase := normalizeBaseURLForCompare(m.form.savedBaseURL)
	curBase := normalizeBaseURLForCompare(m.form.baseURLInput.Value())
	sameTarget := m.form.editingID == "" || (curBase == savedBase && m.currentFormat() == m.form.savedFormat)
	if sameTarget {
		return slices.Clone(m.form.headers)
	}
	filtered := make([]provider.Header, 0, len(m.form.headers))
	for _, h := range m.form.headers {
		if m.form.retainedHeaderSet != nil && m.form.retainedHeaderSet[strings.ToLower(strings.TrimSpace(h.Name))] {
			continue
		}
		filtered = append(filtered, h)
	}
	return filtered
}

func (m *Model) currentFormat() provider.Format {
	formats := provider.Formats()
	if m.form.formatIdx < 0 || m.form.formatIdx >= len(formats) {
		return formats[0]
	}
	return formats[m.form.formatIdx]
}

func (m *Model) updateProviderForm(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "esc":
		m.invalidateDiscovery()
		m.mode = viewDashboard
		m.clearNotice()
		return m, nil
	case "ctrl+s":
		return m.saveProviderForm()
	case "tab", "down":
		m.form.focus = (m.form.focus + 1) % fieldCount
		m.syncFormFocus()
		return m, nil
	case "shift+tab", "up":
		m.form.focus = (m.form.focus - 1 + fieldCount) % fieldCount
		m.syncFormFocus()
		return m, nil
	case "ctrl+k":
		if m.form.apiKeySet {
			m.form.clearAPIKey = !m.form.clearAPIKey
			m.form.pendingReload = false
			if m.form.clearAPIKey {
				m.form.apiKeyInput.SetValue("")
			}
			return m, nil
		}
	case "ctrl+f":
		m.form.pendingReload = false
		m.openModelPicker()
		cmd := m.triggerModelDiscovery()
		return m, cmd
	}

	switch m.form.focus {
	case fieldName:
		if msg.String() == "enter" {
			m.form.focus = fieldFormat
			m.syncFormFocus()
			return m, nil
		}
		prev := m.form.nameInput.Value()
		var cmd tea.Cmd
		m.form.nameInput, cmd = m.form.nameInput.Update(msg)
		if m.form.nameInput.Value() != prev {
			m.form.pendingReload = false
		}
		return m, cmd
	case fieldFormat:
		formats := provider.Formats()
		switch msg.String() {
		case "left", "h":
			m.form.formatIdx = (m.form.formatIdx - 1 + len(formats)) % len(formats)
			m.form.pendingReload = false
		case "right", "l", " ":
			m.form.formatIdx = (m.form.formatIdx + 1) % len(formats)
			m.form.pendingReload = false
		case "enter":
			m.form.focus = fieldBaseURL
			m.syncFormFocus()
		}
		return m, nil
	case fieldBaseURL:
		if msg.String() == "enter" {
			m.form.focus = fieldAPIKey
			m.syncFormFocus()
			return m, nil
		}
		prev := m.form.baseURLInput.Value()
		var cmd tea.Cmd
		m.form.baseURLInput, cmd = m.form.baseURLInput.Update(msg)
		if m.form.baseURLInput.Value() != prev {
			m.form.pendingReload = false
		}
		return m, cmd
	case fieldAPIKey:
		if msg.String() == "enter" {
			m.form.focus = fieldModels
			m.syncFormFocus()
			return m, nil
		}
		prev := m.form.apiKeyInput.Value()
		var cmd tea.Cmd
		m.form.apiKeyInput, cmd = m.form.apiKeyInput.Update(msg)
		if m.form.apiKeyInput.Value() != prev {
			m.form.pendingReload = false
		}
		if strings.TrimSpace(m.form.apiKeyInput.Value()) != "" {
			m.form.clearAPIKey = false
		}
		return m, cmd
	case fieldModels:
		if msg.String() == "enter" || msg.String() == " " {
			m.form.pendingReload = false
			m.openModelPicker()
			return m, nil
		}
	case fieldHeaders:
		if msg.String() == "enter" || msg.String() == " " {
			m.form.pendingReload = false
			m.openHeadersEditor()
			return m, nil
		}
	}
	return m, nil
}

func (m *Model) saveProviderForm() (tea.Model, tea.Cmd) {
	if m.form.pendingReload && m.form.editingID != "" {
		if err := m.catalog.Reload(m.ctx); err != nil {
			m.setNotice(noticeErr, fmt.Sprintf("Provider saved, but catalog reload failed (press Ctrl+S to retry): %v", err))
			return m, nil
		}
		savedID := m.form.editingID
		m.form.pendingReload = false
		m.reloadConfigs()
		for index := range m.configs {
			if m.configs[index].ID == savedID {
				m.cursor = index
				break
			}
		}
		m.mode = viewDashboard
		m.setNotice(noticeOK, fmt.Sprintf("Saved provider %q.", strings.TrimSpace(m.form.nameInput.Value())))
		return m, nil
	}

	apiKey := strings.TrimSpace(m.form.apiKeyInput.Value())
	clearKey := m.form.clearAPIKey && apiKey == ""
	input := provider.ConfigInput{
		Name:         m.form.nameInput.Value(),
		Format:       m.currentFormat(),
		BaseURL:      m.form.baseURLInput.Value(),
		DefaultModel: m.form.defaultModel,
		Models:       provider.CloneModelInfos(m.form.models),
		Headers:      slices.Clone(m.form.headers),
		APIKey:       apiKey,
		ClearAPIKey:  clearKey,
	}

	creating := m.form.editingID == ""
	var (
		saved provider.Config
		err   error
	)
	if creating {
		saved, err = m.catalog.Create(m.ctx, input)
	} else {
		saved, err = m.catalog.Update(m.ctx, m.form.editingID, input)
	}
	if err != nil {
		if creating && saved.ID != "" {
			// Persistence committed before snapshot reload failed: retain the
			// committed ID so retrying reloads instead of creating a duplicate.
			m.form.editingID = saved.ID
			m.form.apiKeySet = saved.APIKeySet
			m.form.clearAPIKey = false
			m.form.apiKeyInput.SetValue("")
			m.form.pendingReload = true
			m.setNotice(noticeErr, fmt.Sprintf("Provider saved, but catalog reload failed (press Ctrl+S to retry): %v", err))
			return m, nil
		}
		m.setNotice(noticeErr, fmt.Sprintf("Cannot save provider: %v", err))
		return m, nil
	}

	m.reloadConfigs()
	for index := range m.configs {
		if m.configs[index].ID == saved.ID {
			m.cursor = index
			break
		}
	}
	m.mode = viewDashboard
	if creating {
		m.setNotice(noticeOK, fmt.Sprintf("Created provider %q with %d model(s).", saved.Name, len(saved.Models)))
	} else {
		m.setNotice(noticeOK, fmt.Sprintf("Updated provider %q (%d model(s)).", saved.Name, len(saved.Models)))
	}
	return m, nil
}

func (m *Model) viewProviderForm() string {
	var b strings.Builder
	heading := "New Provider"
	if m.form.editingID != "" {
		heading = "Edit Provider"
	} else if m.form.preset != nil {
		heading = "New Provider · " + m.form.preset.Name
	}
	b.WriteString(m.renderHeader(heading + " (stored locally in SQLite and exposed over ACP)"))
	b.WriteString(m.renderNotice())

	labelStyle := func(f formField) string {
		names := []string{"Name", "Wire Format", "Base URL", "API Key", "Models", "Headers"}
		if m.form.focus == f {
			return m.styles.labelFocus.Render("▸ " + names[f])
		}
		return m.styles.label.Render("  " + names[f])
	}

	var rows strings.Builder
	rows.WriteString(labelStyle(fieldName) + m.form.nameInput.View() + "\n")

	formatChips := make([]string, 0, len(provider.Formats()))
	for index, f := range provider.Formats() {
		if index == m.form.formatIdx {
			formatChips = append(formatChips, m.styles.selected.Render(string(f)))
		} else {
			formatChips = append(formatChips, m.styles.muted.Render(string(f)))
		}
	}
	rows.WriteString(labelStyle(fieldFormat) + strings.Join(formatChips, " ") + "\n")
	rows.WriteString(labelStyle(fieldBaseURL) + m.form.baseURLInput.View() + "\n")

	keySuffix := ""
	switch {
	case m.form.clearAPIKey:
		keySuffix = "  " + m.styles.danger.Render("[will clear stored key]")
	case m.form.apiKeySet && strings.TrimSpace(m.form.apiKeyInput.Value()) == "":
		keySuffix = "  " + m.styles.badgeOK.Render("[key set]")
	}
	rows.WriteString(labelStyle(fieldAPIKey) + m.form.apiKeyInput.View() + keySuffix + "\n\n")

	modelSummary := fmt.Sprintf("%d selected", len(m.form.models))
	if m.form.defaultModel != "" {
		modelSummary += fmt.Sprintf(" · default: ★ %s", m.form.defaultModel)
	}
	if len(m.form.models) == 0 {
		modelSummary = "none selected — press Enter to pick or Ctrl+F to probe /models"
	} else {
		modelSummary += "  (Enter to search/edit, Ctrl+F to discover)"
	}
	if m.form.focus == fieldModels {
		rows.WriteString(labelStyle(fieldModels) + m.styles.selected.Render(modelSummary) + "\n")
	} else {
		rows.WriteString(labelStyle(fieldModels) + modelSummary + "\n")
	}

	headerSummary := fmt.Sprintf("%d configured  (Enter to edit static/dynamic headers)", len(m.form.headers))
	if m.form.focus == fieldHeaders {
		rows.WriteString(labelStyle(fieldHeaders) + m.styles.selected.Render(headerSummary) + "\n")
	} else {
		rows.WriteString(labelStyle(fieldHeaders) + m.styles.muted.Render(headerSummary) + "\n")
	}

	b.WriteString(m.styles.panel.Render(strings.TrimRight(rows.String(), "\n")))
	b.WriteString("\n")
	help := "Tab/↑/↓ move · ←/→ change format · Enter open sub-editor · Ctrl+F discover models · Ctrl+S save · Esc cancel"
	if m.form.apiKeySet {
		help = "Tab/↑/↓ move · Ctrl+K toggle clear key · Enter open sub-editor · Ctrl+F discover · Ctrl+S save · Esc cancel"
	}
	b.WriteString(m.styles.help.Render(help))
	return b.String()
}
