package tui

import (
	"fmt"
	"strings"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/ijaidev/gojent/codjent/internal/provider/presets"
)

type presetChoice struct {
	custom bool
	preset presets.Preset
}

func (m *Model) openPresetPicker() {
	m.mode = viewPresetPicker
	m.presetFilter.SetValue("")
	m.presetFilter.Focus()
	m.presetCursor = 0
	m.clearNotice()
}

func (m *Model) filteredPresets() []presetChoice {
	query := strings.ToLower(strings.TrimSpace(m.presetFilter.Value()))
	choices := make([]presetChoice, 0, len(m.presetCatalog.Providers)+1)
	for index := range m.presetCatalog.Providers {
		p := m.presetCatalog.Providers[index]
		if query != "" {
			haystack := strings.ToLower(p.ID + " " + p.Name + " " + string(p.Format) + " " + p.BaseURL)
			if !strings.Contains(haystack, query) {
				continue
			}
		}
		choices = append(choices, presetChoice{preset: p})
	}
	customHaystack := "custom provider manual endpoint"
	if query == "" || strings.Contains(customHaystack, query) {
		choices = append(choices, presetChoice{custom: true})
	}
	return choices
}

func (m *Model) updatePresetPicker(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	choices := m.filteredPresets()

	switch msg.String() {
	case "esc":
		m.presetFilter.Blur()
		m.mode = viewDashboard
		return m, nil
	case "up":
		if m.presetCursor > 0 {
			m.presetCursor--
		}
		return m, nil
	case "down":
		if m.presetCursor < len(choices)-1 {
			m.presetCursor++
		}
		return m, nil
	case "enter":
		if len(choices) == 0 {
			return m, nil
		}
		if m.presetCursor >= len(choices) {
			m.presetCursor = len(choices) - 1
		}
		chosen := choices[m.presetCursor]
		m.presetFilter.Blur()
		if chosen.custom {
			m.openNewCustomForm()
		} else {
			m.openNewPresetForm(chosen.preset)
		}
		return m, nil
	case "ctrl+r":
		if !m.refreshing {
			cmd := m.triggerCatalogRefresh()
			return m, cmd
		}
		return m, nil
	}

	var cmd tea.Cmd
	m.presetFilter, cmd = m.presetFilter.Update(msg)
	updatedChoices := m.filteredPresets()
	if m.presetCursor >= len(updatedChoices) {
		m.presetCursor = max(0, len(updatedChoices)-1)
	}
	return m, cmd
}

func (m *Model) viewPresetPicker() string {
	var b strings.Builder
	b.WriteString(m.renderHeader("Select a provider preset or start from a custom configuration"))
	b.WriteString(m.renderNotice())

	var content strings.Builder
	content.WriteString(m.styles.section.Render("Add Provider") + "\n")
	content.WriteString("Filter: " + m.presetFilter.View() + "\n\n")

	choices := m.filteredPresets()
	if len(choices) == 0 {
		content.WriteString(m.styles.muted.Render("No presets match your filter."))
	} else {
		for index := range choices {
			choice := &choices[index]
			selected := index == m.presetCursor
			var line string
			if choice.custom {
				line = "Custom Provider  " + m.styles.muted.Render("(enter format, base URL, and discover or type models)")
			} else {
				p := &choice.preset
				meta := []string{
					fmt.Sprintf("[%s]", p.Format),
					p.BaseURL,
				}
				if p.Local {
					meta = append(meta, "local · live discovery")
				} else {
					meta = append(meta, fmt.Sprintf("%d default / %d total models", len(p.RecommendedModels()), len(p.Models)))
				}
				if envName := p.DetectedEnvVar(); envName != "" {
					meta = append(meta, m.styles.badgeOK.Render("$"+envName+" set"))
				}
				line = p.Name + "  " + m.styles.muted.Render(strings.Join(meta, " · "))
			}
			if selected {
				content.WriteString(m.styles.selected.Render("▸ "+line) + "\n")
			} else {
				content.WriteString(m.styles.normal.Render("  "+line) + "\n")
			}
		}
	}

	b.WriteString(m.styles.panel.Render(strings.TrimRight(content.String(), "\n")))
	b.WriteString("\n")
	b.WriteString(m.styles.help.Render("type to filter · ↑/↓ move · Enter select · Ctrl+R refresh catalog · Esc back"))
	return b.String()
}
