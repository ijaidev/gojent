package tui

import (
	"fmt"
	"strings"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/ijaidev/gojent/codjent/internal/provider"
)

func (m *Model) updateDashboard(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	if m.confirmDelete {
		switch msg.String() {
		case "y", "Y", "enter":
			target := m.deleteTarget
			m.confirmDelete = false
			m.deleteTarget = provider.Config{}
			if err := m.catalog.Delete(m.ctx, target.ID); err != nil {
				m.setNotice(noticeErr, fmt.Sprintf("Cannot delete %q: %v", target.Name, err))
				return m, nil
			}
			m.reloadConfigs()
			m.setNotice(noticeOK, fmt.Sprintf("Deleted provider %q.", target.Name))
			return m, nil
		case "n", "N", "esc":
			m.confirmDelete = false
			m.deleteTarget = provider.Config{}
			m.clearNotice()
			return m, nil
		}
		return m, nil
	}

	switch msg.String() {
	case "q":
		return m, tea.Quit
	case "up", "k":
		if m.cursor > 0 {
			m.cursor--
			m.offset = clampOffset(m.cursor, m.offset, len(m.configs), m.dashboardPageSize())
		}
	case "down", "j":
		if m.cursor < len(m.configs)-1 {
			m.cursor++
			m.offset = clampOffset(m.cursor, m.offset, len(m.configs), m.dashboardPageSize())
		}
	case "a":
		m.openPresetPicker()
	case "c":
		m.openNewCustomForm()
	case "enter", "e":
		if len(m.configs) > 0 {
			m.openEditForm(m.configs[m.cursor])
		}
	case "m":
		if len(m.configs) > 0 {
			m.openEditForm(m.configs[m.cursor])
			m.openModelPicker()
		}
	case "t", " ":
		if len(m.configs) > 0 {
			m.toggleSelectedDisabled()
		}
	case "d", "x":
		if len(m.configs) > 0 {
			m.confirmDelete = true
			m.deleteTarget = m.configs[m.cursor]
			m.clearNotice()
		}
	case "r":
		if !m.refreshing {
			cmd := m.triggerCatalogRefresh()
			return m, cmd
		}
	case "M":
		if m.mcpStore != nil {
			m.openMCPView()
		}
	}
	return m, nil
}

func (m *Model) toggleSelectedDisabled() {
	cfg := m.configs[m.cursor]
	wantDisabled := !cfg.Disabled
	wasInUse := m.inUse[cfg.ID]
	if _, err := m.catalog.SetDisabled(m.ctx, cfg.ID, wantDisabled); err != nil {
		m.setNotice(noticeErr, fmt.Sprintf("Update failed: %v", err))
		return
	}
	m.reloadConfigs()
	if wantDisabled {
		if wasInUse {
			m.setNotice(noticeOK, fmt.Sprintf("Disabled provider %q (hidden from ACP; existing threads will need another model if resumed).", cfg.Name))
		} else {
			m.setNotice(noticeOK, fmt.Sprintf("Disabled provider %q (hidden from ACP).", cfg.Name))
		}
	} else {
		m.setNotice(noticeOK, fmt.Sprintf("Enabled provider %q (available in ACP).", cfg.Name))
	}
}

func (m *Model) viewDashboard() string {
	var b strings.Builder

	catalogLabel := fmt.Sprintf("Catalog: %s", m.presetSource)
	if m.presetCatalog.GeneratedAt != "" {
		catalogLabel += fmt.Sprintf(" (%s)", shortDate(m.presetCatalog.GeneratedAt))
	}
	if m.refreshing {
		catalogLabel = m.spinner.View() + " Refreshing catalog..."
	}
	subtitle := fmt.Sprintf("ACP-first provider & model setup  ·  %s", catalogLabel)
	b.WriteString(m.renderHeader(subtitle))
	b.WriteString(m.renderNotice())

	if m.confirmDelete {
		prompt := m.styles.danger.Render(fmt.Sprintf("Delete provider %q?", m.deleteTarget.Name))
		detail := m.styles.muted.Render("This permanently removes the provider configuration and stored API key.")
		body := prompt + "\n" + detail
		if m.inUse[m.deleteTarget.ID] {
			warn := m.styles.badgeWarn.Render("Warning: referenced by existing threads — history stays readable, and resumed threads will need another model.")
			body += "\n" + warn
		}
		b.WriteString(m.styles.panel.Render(body + "\n\n[y] Confirm delete   [n/Esc] Cancel"))
		return b.String()
	}

	var list strings.Builder
	if len(m.configs) == 0 {
		list.WriteString(m.styles.muted.Render("No providers configured yet.\n\n"))
		list.WriteString("Press " + m.styles.accent.Render("a") + " to pick a preset (OpenAI, Anthropic, Google, OpenRouter, Ollama...)\n")
		list.WriteString("or press " + m.styles.accent.Render("c") + " to add a custom provider.")
	} else {
		list.WriteString(m.styles.section.Render(fmt.Sprintf("Configured Providers (%d)", len(m.configs))) + "\n")
		pageSize := m.dashboardPageSize()
		m.offset = clampOffset(m.cursor, m.offset, len(m.configs), pageSize)
		end := min(len(m.configs), m.offset+pageSize)
		for index := m.offset; index < end; index++ {
			cfg := m.configs[index]
			line := m.renderProviderRow(cfg, index == m.cursor)
			list.WriteString(line + "\n")
		}
		if len(m.configs) > pageSize {
			list.WriteString("\n" + m.styles.muted.Render(fmt.Sprintf("Showing %d–%d of %d providers", m.offset+1, end, len(m.configs))))
		}
	}
	b.WriteString(m.styles.panel.Render(strings.TrimRight(list.String(), "\n")))
	b.WriteString("\n")
	helpText := "↑/↓ navigate · a add preset · c custom · Enter/e edit · m models · t enable/disable · d delete · r refresh catalog · q quit"
	if m.mcpStore != nil {
		helpText = "↑/↓ navigate · a add preset · c custom · Enter/e edit · m models · M mcp servers · t enable/disable · d delete · r refresh · q quit"
	}
	b.WriteString(m.styles.help.Render(helpText))
	return b.String()
}

func (m *Model) dashboardPageSize() int {
	return m.listPageSize(13, 18)
}

func (m *Model) renderProviderRow(cfg provider.Config, selected bool) string {
	var status string
	switch {
	case cfg.Disabled:
		status = m.styles.badgeMuted.Render("○ disabled")
	case len(cfg.Models) == 0:
		status = m.styles.badgeWarn.Render("⚠ no models")
	default:
		status = m.styles.badgeOK.Render("● active")
	}

	keyLabel := "key: none"
	if cfg.APIKeySet {
		keyLabel = "key: set"
	}

	parts := []string{
		status,
		cfg.Name,
		m.styles.muted.Render(fmt.Sprintf("[%s]", cfg.Format)),
		m.styles.muted.Render(keyLabel),
		m.styles.muted.Render(fmt.Sprintf("%d model(s)", len(cfg.Models))),
	}
	if cfg.DefaultModel != "" {
		parts = append(parts, m.styles.badgeStar.Render("★ "+cfg.DefaultModel))
	}
	if len(cfg.Headers) > 0 {
		parts = append(parts, m.styles.muted.Render(fmt.Sprintf("%d header(s)", len(cfg.Headers))))
	}
	if m.inUse[cfg.ID] {
		parts = append(parts, m.styles.badgeWarn.Render("in use"))
	}

	prefix := "  "
	if selected {
		prefix = "▸ "
		return m.styles.selected.Render(prefix + strings.Join(parts, "  "))
	}
	return m.styles.normal.Render(prefix + strings.Join(parts, "  "))
}

func shortDate(iso string) string {
	if len(iso) >= 10 {
		return iso[:10]
	}
	return iso
}
