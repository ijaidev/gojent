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

type modelOption struct {
	id              string
	name            string
	contextWindow   int
	reasoning       bool
	reasoningLevels []string
	recommended     bool
	custom          bool
	discovered      bool
}

type modelPickerState struct {
	search            textinput.Model
	customInput       textinput.Model
	addingCustom      bool
	discovering       bool
	activeDiscoveryID uint64

	options  []modelOption
	selected map[string]bool
	cursor   int
	offset   int
}

func (m *Model) invalidateDiscovery() {
	m.discoverySeq++
	m.modelPicker.activeDiscoveryID = 0
	m.modelPicker.discovering = false
}

func (m *Model) openModelPicker() {
	search := textinput.New()
	search.Placeholder = "Search models by ID or name..."
	search.CharLimit = 120
	search.Width = 52
	search.Focus()

	customIn := textinput.New()
	customIn.Placeholder = "Enter custom model ID (e.g. my-org/my-model)"
	customIn.CharLimit = 160
	customIn.Width = 52

	selected := make(map[string]bool, len(m.form.models))
	for _, info := range m.form.models {
		selected[info.ID] = true
	}

	options := make([]modelOption, 0)
	seen := make(map[string]struct{})

	// Start with preset catalog models when available so rich metadata is preserved.
	if m.form.preset != nil {
		for index := range m.form.preset.Models {
			pm := m.form.preset.Models[index]
			if _, dup := seen[pm.ID]; dup {
				continue
			}
			seen[pm.ID] = struct{}{}
			options = append(options, modelOption{
				id:              pm.ID,
				name:            pm.Name,
				contextWindow:   pm.ContextWindow,
				reasoning:       pm.Reasoning,
				reasoningLevels: slices.Clone(pm.ReasoningLevels),
				recommended:     pm.Recommended,
			})
		}
	}

	// Ensure every currently configured model is present even if custom.
	for _, info := range m.form.models {
		if _, dup := seen[info.ID]; dup {
			continue
		}
		seen[info.ID] = struct{}{}
		options = append(options, modelOption{
			id:              info.ID,
			name:            info.Name,
			reasoning:       len(info.ReasoningLevels) > 0,
			reasoningLevels: slices.Clone(info.ReasoningLevels),
			custom:          true,
		})
	}

	m.modelPicker = modelPickerState{
		search:      search,
		customInput: customIn,
		options:     options,
		selected:    selected,
	}
	m.mode = viewModelPicker
	m.clearNotice()
}

func (m *Model) filteredModelOptions() []modelOption {
	query := strings.ToLower(strings.TrimSpace(m.modelPicker.search.Value()))
	if query == "" {
		return m.modelPicker.options
	}
	out := make([]modelOption, 0, len(m.modelPicker.options))
	for index := range m.modelPicker.options {
		opt := m.modelPicker.options[index]
		haystack := strings.ToLower(opt.id + " " + opt.name)
		if strings.Contains(haystack, query) {
			out = append(out, opt)
		}
	}
	return out
}

func (m *Model) mergeDiscoveredModels(models []provider.ModelInfo) int {
	existing := make(map[string]int, len(m.modelPicker.options))
	for index := range m.modelPicker.options {
		existing[m.modelPicker.options[index].id] = index
	}
	hadSelection := len(m.selectedModels()) > 0
	added := 0
	for _, info := range models {
		if _, ok := existing[info.ID]; ok {
			continue
		}
		m.modelPicker.options = append(m.modelPicker.options, modelOption{
			id:              info.ID,
			name:            info.Name,
			reasoning:       len(info.ReasoningLevels) > 0,
			reasoningLevels: slices.Clone(info.ReasoningLevels),
			discovered:      true,
		})
		if !hadSelection {
			m.modelPicker.selected[info.ID] = true
		}
		added++
	}
	m.syncModelPickerToForm()
	return added
}

func (m *Model) selectedModels() []provider.ModelInfo {
	out := make([]provider.ModelInfo, 0, len(m.modelPicker.selected))
	for index := range m.modelPicker.options {
		opt := m.modelPicker.options[index]
		if !m.modelPicker.selected[opt.id] {
			continue
		}
		name := strings.TrimSpace(opt.name)
		if name == "" {
			name = opt.id
		}
		out = append(out, provider.ModelInfo{
			ID:              opt.id,
			Name:            name,
			ReasoningLevels: slices.Clone(opt.reasoningLevels),
		})
	}
	return out
}

func (m *Model) syncModelPickerToForm() {
	selected := m.selectedModels()
	m.form.models = selected
	if len(selected) == 0 {
		m.form.defaultModel = ""
		return
	}
	hasDefault := false
	for _, info := range selected {
		if info.ID == m.form.defaultModel {
			hasDefault = true
			break
		}
	}
	if !hasDefault {
		m.form.defaultModel = selected[0].ID
	}
}

func (m *Model) triggerModelDiscovery() tea.Cmd {
	m.discoverySeq++
	reqID := m.discoverySeq
	m.modelPicker.activeDiscoveryID = reqID
	m.modelPicker.discovering = true
	m.setNotice(noticeInfo, "Querying endpoint for available models...")

	req := presets.DiscoveryRequest{
		Format:  m.currentFormat(),
		BaseURL: m.form.baseURLInput.Value(),
		APIKey:  m.form.apiKeyInput.Value(),
		Headers: m.effectiveDiscoveryHeaders(),
	}
	ctx := m.ctx
	cat := m.catalog
	editingID := m.form.editingID
	clearAPIKey := m.form.clearAPIKey
	discover := m.discover
	return tea.Batch(
		m.spinner.Tick,
		func() tea.Msg {
			models, err := cat.DiscoverModels(ctx, editingID, clearAPIKey, req, discover)
			return discoverModelsMsg{requestID: reqID, models: models, err: err}
		},
	)
}

func (m *Model) updateModelPicker(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	if m.modelPicker.addingCustom {
		switch msg.String() {
		case "esc":
			m.modelPicker.addingCustom = false
			m.modelPicker.customInput.Blur()
			m.modelPicker.search.Focus()
			return m, nil
		case "enter":
			id := strings.TrimSpace(m.modelPicker.customInput.Value())
			if id == "" {
				m.setNotice(noticeErr, "Model ID cannot be empty.")
				return m, nil
			}
			exists := false
			for index := range m.modelPicker.options {
				if m.modelPicker.options[index].id == id {
					exists = true
					break
				}
			}
			if !exists {
				m.modelPicker.options = append([]modelOption{{id: id, name: id, custom: true}}, m.modelPicker.options...)
			}
			m.modelPicker.selected[id] = true
			m.syncModelPickerToForm()
			m.modelPicker.addingCustom = false
			m.modelPicker.customInput.SetValue("")
			m.modelPicker.customInput.Blur()
			m.modelPicker.search.Focus()
			m.setNotice(noticeOK, fmt.Sprintf("Added and selected custom model %q.", id))
			return m, nil
		}
		var cmd tea.Cmd
		m.modelPicker.customInput, cmd = m.modelPicker.customInput.Update(msg)
		return m, cmd
	}

	filtered := m.filteredModelOptions()
	pageSize := m.modelPageSize()

	switch msg.String() {
	case "esc", "ctrl+d":
		m.invalidateDiscovery()
		m.syncModelPickerToForm()
		m.modelPicker.search.Blur()
		m.mode = viewProviderForm
		m.syncFormFocus()
		return m, nil
	case "up":
		if m.modelPicker.cursor > 0 {
			m.modelPicker.cursor--
			if m.modelPicker.cursor < m.modelPicker.offset {
				m.modelPicker.offset = m.modelPicker.cursor
			}
		}
		return m, nil
	case "down":
		if m.modelPicker.cursor < len(filtered)-1 {
			m.modelPicker.cursor++
			if m.modelPicker.cursor >= m.modelPicker.offset+pageSize {
				m.modelPicker.offset = m.modelPicker.cursor - pageSize + 1
			}
		}
		return m, nil
	case " ":
		if len(filtered) > 0 && m.modelPicker.cursor < len(filtered) {
			id := filtered[m.modelPicker.cursor].id
			if m.modelPicker.selected[id] {
				delete(m.modelPicker.selected, id)
			} else {
				m.modelPicker.selected[id] = true
			}
			m.syncModelPickerToForm()
		}
		return m, nil
	case "enter":
		if len(filtered) > 0 && m.modelPicker.cursor < len(filtered) {
			id := filtered[m.modelPicker.cursor].id
			m.modelPicker.selected[id] = true
			m.form.defaultModel = id
			m.syncModelPickerToForm()
			m.setNotice(noticeOK, fmt.Sprintf("Default model set to %q.", id))
		}
		return m, nil
	case "ctrl+a":
		m.modelPicker.addingCustom = true
		m.modelPicker.search.Blur()
		m.modelPicker.customInput.SetValue("")
		m.modelPicker.customInput.Focus()
		m.clearNotice()
		return m, nil
	case "ctrl+f":
		if !m.modelPicker.discovering {
			cmd := m.triggerModelDiscovery()
			return m, cmd
		}
		return m, nil
	case "ctrl+t":
		if len(filtered) > 0 {
			allSelected := true
			for index := range filtered {
				if !m.modelPicker.selected[filtered[index].id] {
					allSelected = false
					break
				}
			}
			hasFilter := strings.TrimSpace(m.modelPicker.search.Value()) != ""
			if allSelected {
				for index := range filtered {
					delete(m.modelPicker.selected, filtered[index].id)
				}
				m.syncModelPickerToForm()
				if hasFilter {
					m.setNotice(noticeOK, fmt.Sprintf("Deselected %d matching model(s).", len(filtered)))
				} else {
					m.setNotice(noticeOK, fmt.Sprintf("Cleared all %d model(s).", len(filtered)))
				}
			} else {
				for index := range filtered {
					m.modelPicker.selected[filtered[index].id] = true
				}
				m.syncModelPickerToForm()
				if hasFilter {
					m.setNotice(noticeOK, fmt.Sprintf("Selected all %d matching model(s).", len(filtered)))
				} else {
					m.setNotice(noticeOK, fmt.Sprintf("Selected all %d model(s).", len(filtered)))
				}
			}
		}
		return m, nil
	case "ctrl+r":
		if m.form.preset != nil {
			m.modelPicker.selected = make(map[string]bool)
			for _, rec := range m.form.preset.RecommendedModels() {
				m.modelPicker.selected[rec.ID] = true
			}
			m.form.defaultModel = m.form.preset.DefaultModel
			m.syncModelPickerToForm()
			m.setNotice(noticeOK, "Reset selection to preset defaults.")
		}
		return m, nil
	}

	var cmd tea.Cmd
	m.modelPicker.search, cmd = m.modelPicker.search.Update(msg)
	updated := m.filteredModelOptions()
	if m.modelPicker.cursor >= len(updated) {
		m.modelPicker.cursor = max(0, len(updated)-1)
	}
	if m.modelPicker.offset > m.modelPicker.cursor {
		m.modelPicker.offset = m.modelPicker.cursor
	}
	return m, cmd
}

func (m *Model) modelPageSize() int {
	size := m.height - 16
	if size < 6 {
		return 6
	}
	if size > 18 {
		return 18
	}
	return size
}

func (m *Model) viewModelPicker() string {
	var b strings.Builder
	subtitle := fmt.Sprintf("%d selected · default: %s", len(m.form.models), fallbackString(m.form.defaultModel, "(none)"))
	if m.modelPicker.discovering {
		subtitle = m.spinner.View() + " Probing endpoint for models..."
	}
	b.WriteString(m.renderHeader("Select Models · " + subtitle))
	b.WriteString(m.renderNotice())

	var content strings.Builder
	if m.modelPicker.addingCustom {
		content.WriteString(m.styles.section.Render("Add Custom Model ID") + "\n")
		content.WriteString("Model ID: " + m.modelPicker.customInput.View() + "\n\n")
		content.WriteString(m.styles.muted.Render("Enter add & select · Esc cancel"))
		b.WriteString(m.styles.panel.Render(content.String()))
		return b.String()
	}

	content.WriteString("Search: " + m.modelPicker.search.View() + "\n\n")

	filtered := m.filteredModelOptions()
	pageSize := m.modelPageSize()
	if len(filtered) == 0 {
		content.WriteString(m.styles.muted.Render("No models in list yet. Press Ctrl+F to probe the endpoint or Ctrl+A to add a custom model ID."))
	} else {
		end := min(len(filtered), m.modelPicker.offset+pageSize)
		for index := m.modelPicker.offset; index < end; index++ {
			opt := filtered[index]
			checked := "[ ]"
			if m.modelPicker.selected[opt.id] {
				checked = m.styles.badgeOK.Render("[x]")
			}
			star := "  "
			if opt.id == m.form.defaultModel && m.modelPicker.selected[opt.id] {
				star = m.styles.badgeStar.Render("★ ")
			}
			meta := make([]string, 0, 3)
			if opt.name != "" && opt.name != opt.id {
				meta = append(meta, opt.name)
			}
			if opt.contextWindow > 0 {
				meta = append(meta, fmt.Sprintf("%dk ctx", opt.contextWindow/1000))
			}
			if len(opt.reasoningLevels) > 0 {
				meta = append(meta, formatModelReasoningSummary(opt.reasoningLevels))
			} else if opt.reasoning {
				meta = append(meta, "reasoning")
			}
			if opt.custom {
				meta = append(meta, "custom")
			} else if opt.discovered {
				meta = append(meta, "discovered")
			}
			line := fmt.Sprintf("%s %s%s", checked, star, opt.id)
			if len(meta) > 0 {
				line += "  " + m.styles.muted.Render(strings.Join(meta, " · "))
			}
			if index == m.modelPicker.cursor {
				content.WriteString(m.styles.selected.Render("▸ "+line) + "\n")
			} else {
				content.WriteString(m.styles.normal.Render("  "+line) + "\n")
			}
		}
		if len(filtered) > pageSize {
			content.WriteString("\n" + m.styles.muted.Render(fmt.Sprintf("Showing %d–%d of %d matching models", m.modelPicker.offset+1, end, len(filtered))))
		}
	}

	b.WriteString(m.styles.panel.Render(strings.TrimRight(content.String(), "\n")))
	b.WriteString("\n")
	b.WriteString(m.styles.help.Render(
		"type to search · ↑/↓ move · Space toggle · Ctrl+T select/clear all · Enter set default ★ · Ctrl+A custom ID · Ctrl+F live probe · Ctrl+R reset defaults · Esc done",
	))
	return b.String()
}

func formatModelReasoningSummary(levels []string) string {
	switch len(levels) {
	case 0:
		return "reasoning"
	case 1:
		return "reasoning:" + levels[0]
	case 2:
		return "reasoning:" + levels[0] + "/" + levels[1]
	default:
		return fmt.Sprintf("reasoning:%s..%s", levels[0], levels[len(levels)-1])
	}
}

func fallbackString(val, fallback string) string {
	if strings.TrimSpace(val) == "" {
		return fallback
	}
	return val
}
