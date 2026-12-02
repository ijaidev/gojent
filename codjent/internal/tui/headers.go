package tui

import (
	"fmt"
	"strings"

	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/ijaidev/gojent/codjent/internal/provider"
)

type headerEditorState struct {
	cursor     int
	adding     bool
	addFocus   int // 0=name, 1=secret, 2=dynamic, 3=value
	nameInput  textinput.Model
	valueInput textinput.Model
	secret     bool
	dynamic    bool
}

func (m *Model) openHeadersEditor() {
	nameIn := textinput.New()
	nameIn.Placeholder = "e.g. X-Title or X-Session-Id"
	nameIn.CharLimit = 0
	nameIn.Width = 44

	valIn := textinput.New()
	valIn.Placeholder = "value or {{session.id}} / {{session.resource_id}}"
	valIn.CharLimit = 0
	valIn.Width = 44
	valIn.EchoCharacter = '•'

	m.headers = headerEditorState{
		nameInput:  nameIn,
		valueInput: valIn,
	}
	m.mode = viewHeaders
	m.clearNotice()
}

func headerIsMasked(h provider.Header) bool {
	return h.Secret || provider.IsSensitiveHeaderName(h.Name)
}

func (m *Model) syncHeaderValueMask() {
	if m.headers.secret || provider.IsSensitiveHeaderName(m.headers.nameInput.Value()) {
		m.headers.valueInput.EchoMode = textinput.EchoPassword
	} else {
		m.headers.valueInput.EchoMode = textinput.EchoNormal
	}
}

func (m *Model) updateHeaders(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	if m.headers.adding {
		switch msg.String() {
		case "esc":
			m.headers.adding = false
			m.headers.nameInput.Blur()
			m.headers.valueInput.Blur()
			return m, nil
		case "tab", "down":
			m.headers.addFocus = (m.headers.addFocus + 1) % 4
			m.syncHeaderAddFocus()
			return m, nil
		case "shift+tab", "up":
			m.headers.addFocus = (m.headers.addFocus + 3) % 4
			m.syncHeaderAddFocus()
			return m, nil
		case " ":
			switch m.headers.addFocus {
			case 1:
				m.headers.secret = !m.headers.secret
				m.syncHeaderValueMask()
				return m, nil
			case 2:
				m.headers.dynamic = !m.headers.dynamic
				return m, nil
			}
		case "enter":
			if m.headers.addFocus < 3 {
				m.headers.addFocus++
				m.syncHeaderAddFocus()
				return m, nil
			}
			return m.commitNewHeader()
		}

		var cmd tea.Cmd
		switch m.headers.addFocus {
		case 0:
			m.headers.nameInput, cmd = m.headers.nameInput.Update(msg)
			m.syncHeaderValueMask()
		case 3:
			m.headers.valueInput, cmd = m.headers.valueInput.Update(msg)
		}
		return m, cmd
	}

	switch msg.String() {
	case "esc":
		m.mode = viewProviderForm
		m.syncFormFocus()
		m.clearNotice()
		return m, nil
	case "up", "k":
		if m.headers.cursor > 0 {
			m.headers.cursor--
		}
	case "down", "j":
		if m.headers.cursor < len(m.form.headers)-1 {
			m.headers.cursor++
		}
	case "a":
		m.headers.adding = true
		m.headers.addFocus = 0
		m.headers.nameInput.SetValue("")
		m.headers.valueInput.SetValue("")
		m.headers.secret = false
		m.headers.dynamic = false
		m.syncHeaderValueMask()
		m.syncHeaderAddFocus()
		m.clearNotice()
	case "t", " ":
		if len(m.form.headers) > 0 {
			m.form.headers[m.headers.cursor].Dynamic = !m.form.headers[m.headers.cursor].Dynamic
		}
	case "d", "x":
		if len(m.form.headers) > 0 {
			idx := m.headers.cursor
			removed := m.form.headers[idx].Name
			if m.form.retainedHeaderSet != nil {
				delete(m.form.retainedHeaderSet, strings.ToLower(strings.TrimSpace(removed)))
			}
			m.form.headers = append(m.form.headers[:idx], m.form.headers[idx+1:]...)
			if m.headers.cursor >= len(m.form.headers) && m.headers.cursor > 0 {
				m.headers.cursor--
			}
			m.setNotice(noticeOK, fmt.Sprintf("Removed header %q.", removed))
		}
	}
	return m, nil
}

func (m *Model) commitNewHeader() (tea.Model, tea.Cmd) {
	name := strings.TrimSpace(m.headers.nameInput.Value())
	value := strings.TrimSpace(m.headers.valueInput.Value())
	if name == "" {
		m.setNotice(noticeErr, "Header name is required.")
		return m, nil
	}
	if len(name) > provider.MaxHeaderNameLength {
		m.setNotice(noticeErr, fmt.Sprintf("Header name must be at most %d bytes.", provider.MaxHeaderNameLength))
		return m, nil
	}
	if len(value) > provider.MaxHeaderValueLength {
		m.setNotice(noticeErr, fmt.Sprintf("Header value must be at most %d bytes (got %d).", provider.MaxHeaderValueLength, len(value)))
		return m, nil
	}
	for _, existing := range m.form.headers {
		if strings.EqualFold(strings.TrimSpace(existing.Name), name) {
			m.setNotice(noticeErr, fmt.Sprintf("Header %q already exists; delete it first to replace.", existing.Name))
			return m, nil
		}
	}

	isSecret := m.headers.secret || provider.IsSensitiveHeaderName(name)
	if m.form.retainedHeaderSet != nil {
		delete(m.form.retainedHeaderSet, strings.ToLower(name))
	}
	m.form.headers = append(m.form.headers, provider.Header{
		Name:    name,
		Value:   value,
		Dynamic: m.headers.dynamic,
		Secret:  isSecret,
	})
	m.headers.adding = false
	m.headers.nameInput.SetValue("")
	m.headers.valueInput.SetValue("")
	m.headers.secret = false
	m.headers.dynamic = false
	m.syncHeaderValueMask()
	m.headers.cursor = len(m.form.headers) - 1
	m.setNotice(noticeOK, fmt.Sprintf("Added header %q.", name))
	return m, nil
}

func (m *Model) syncHeaderAddFocus() {
	m.headers.nameInput.Blur()
	m.headers.valueInput.Blur()
	switch m.headers.addFocus {
	case 0:
		m.headers.nameInput.Focus()
	case 3:
		m.headers.valueInput.Focus()
	}
}

func (m *Model) viewHeaders() string {
	var b strings.Builder
	b.WriteString(m.renderHeader("Custom HTTP Headers · static values or {{session.id}} / {{session.resource_id}} templates"))
	b.WriteString(m.renderNotice())

	var content strings.Builder
	if m.headers.adding {
		content.WriteString(m.styles.section.Render("Add Header") + "\n")
		label := func(idx int, text string) string {
			if m.headers.addFocus == idx {
				return m.styles.labelFocus.Render("▸ " + text)
			}
			return m.styles.label.Render("  " + text)
		}
		secretText := "[ ] mask as secret"
		if m.headers.secret || provider.IsSensitiveHeaderName(m.headers.nameInput.Value()) {
			secretText = m.styles.badgeOK.Render("[x] masked secret")
		}
		modeText := "[ ] dynamic template"
		if m.headers.dynamic {
			modeText = m.styles.badgeOK.Render("[x] dynamic template")
		}
		content.WriteString(label(0, "Name") + m.headers.nameInput.View() + "\n")
		content.WriteString(label(1, "Secret") + secretText + "\n")
		content.WriteString(label(2, "Dynamic") + modeText + "\n")
		content.WriteString(label(3, "Value") + m.headers.valueInput.View() + "\n\n")
		content.WriteString(m.styles.muted.Render("Tab move · Space toggle option · Enter next/add · Esc cancel"))
		b.WriteString(m.styles.panel.Render(content.String()))
		return b.String()
	}

	if len(m.form.headers) == 0 {
		content.WriteString(m.styles.muted.Render("No custom headers configured. Press 'a' to add one."))
	} else {
		content.WriteString(m.styles.section.Render(fmt.Sprintf("Headers (%d)", len(m.form.headers))) + "\n")
		for index, h := range m.form.headers {
			kind := "static"
			if h.Dynamic {
				kind = "dynamic"
			}
			displayVal := h.Value
			if headerIsMasked(h) {
				displayVal = "••••••••"
				kind += ", secret"
			}
			line := fmt.Sprintf("%s: %s  %s", h.Name, displayVal, m.styles.muted.Render("["+kind+"]"))
			if index == m.headers.cursor {
				content.WriteString(m.styles.selected.Render("▸ "+line) + "\n")
			} else {
				content.WriteString(m.styles.normal.Render("  "+line) + "\n")
			}
		}
	}

	b.WriteString(m.styles.panel.Render(strings.TrimRight(content.String(), "\n")))
	b.WriteString("\n")
	b.WriteString(m.styles.help.Render("↑/↓ navigate · a add header · t toggle static/dynamic · d delete · Esc done"))
	return b.String()
}
