package tui

import (
	"context"
	"fmt"
	"net/url"
	"os/exec"
	"runtime"
	"strings"

	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/ijaidev/gojent/codjent/internal/mcpcfg"
)

// MCPLoginFunc performs interactive OAuth 2.1 login for one HTTP MCP server.
type MCPLoginFunc func(ctx context.Context, store mcpcfg.Store, cfg mcpcfg.ServerConfig, present func(context.Context, string) error) error

type mcpLoginDoneMsg struct {
	serverName string
	err        error
}

type mcpRow struct {
	server        mcpcfg.ServerConfig
	authenticated bool
	trusted       bool
}

type mcpFormField int

const (
	mcpFieldName mcpFormField = iota
	mcpFieldTransport
	mcpFieldTarget // Command (stdio) or URL (http)
	mcpFieldArgs   // Args (stdio) or OAuth Client ID (http)
	mcpFieldSecret // Env KEY=VAL (stdio) or Header Name:Value (http) — write-only masked!
	mcpFieldScopes // OAuth scopes CSV (http only)
	mcpFieldCount
)

type mcpFormState struct {
	editingName string
	existing    mcpcfg.ServerConfig
	transport   mcpcfg.TransportType
	focus       mcpFormField

	nameInput   textinput.Model
	targetInput textinput.Model
	argsInput   textinput.Model
	secretInput textinput.Model
	scopesInput textinput.Model
}

func (m *Model) openMCPView() {
	if m.mcpStore == nil {
		m.setNotice(noticeErr, "MCP store is unavailable.")
		return
	}
	m.reloadMCPServers()
	m.mode = viewMCPList
	m.mcpConfirmDelete = false
	m.mcpDeleteTarget = ""
	m.clearNotice()
}

func (m *Model) reloadMCPServers() {
	if m.mcpStore == nil {
		m.mcpRows = nil
		return
	}
	userServers, err := m.mcpStore.ListMCPServers(m.ctx)
	if err != nil {
		m.setNotice(noticeErr, fmt.Sprintf("Failed to load MCP servers: %v", err))
		return
	}
	rows := make([]mcpRow, 0, len(userServers))
	for i := range userServers {
		srv := userServers[i]
		auth := false
		if srv.Type == mcpcfg.TransportHTTP && srv.URL != "" {
			auth, _ = m.mcpStore.HasMCPOAuthState(m.ctx, mcpcfg.OAuthKey(srv.Name, srv.URL))
		}
		rows = append(rows, mcpRow{server: srv, authenticated: auth})
	}

	if m.workspace != "" {
		if resolvedRoot, err := mcpcfg.ResolveWorkspaceRoot(m.workspace); err == nil {
			projServers, _ := mcpcfg.LoadProjectFile(resolvedRoot, nil)
			for i := range projServers {
				srv := projServers[i]
				trust, trustErr := m.mcpStore.GetMCPTrust(m.ctx, resolvedRoot, srv.Name)
				trusted := trustErr == nil && trust != nil && trust.ConfigHash == srv.ConfigHash
				auth := false
				if srv.Type == mcpcfg.TransportHTTP && srv.URL != "" {
					auth, _ = m.mcpStore.HasMCPOAuthState(m.ctx, mcpcfg.OAuthKey(srv.Name, srv.URL))
				}
				rows = append(rows, mcpRow{server: srv, authenticated: auth, trusted: trusted})
			}
		}
	}

	m.mcpRows = rows
	if len(m.mcpRows) == 0 {
		m.mcpCursor = 0
		m.mcpOffset = 0
	} else {
		if m.mcpCursor >= len(m.mcpRows) {
			m.mcpCursor = len(m.mcpRows) - 1
		}
		m.mcpOffset = clampOffset(m.mcpCursor, m.mcpOffset, len(m.mcpRows), m.dashboardPageSize())
	}
}

func (m *Model) updateMCPList(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	if m.mcpConfirmDelete {
		switch msg.String() {
		case "y", "Y", "enter":
			name := m.mcpDeleteTarget
			m.mcpConfirmDelete = false
			m.mcpDeleteTarget = ""
			if existing, err := m.mcpStore.GetMCPServer(m.ctx, name); err == nil && existing.Type == mcpcfg.TransportHTTP && existing.URL != "" {
				_ = m.mcpStore.DeleteMCPOAuthState(m.ctx, mcpcfg.OAuthKey(existing.Name, existing.URL))
			}
			if err := m.mcpStore.DeleteMCPServer(m.ctx, name); err != nil {
				m.setNotice(noticeErr, fmt.Sprintf("Cannot delete %q: %v", name, err))
				return m, nil
			}
			m.reloadMCPServers()
			m.setNotice(noticeOK, fmt.Sprintf("Deleted MCP server %q.", name))
			return m, nil
		case "n", "N", "esc":
			m.mcpConfirmDelete = false
			m.mcpDeleteTarget = ""
			m.clearNotice()
			return m, nil
		}
		return m, nil
	}

	switch msg.String() {
	case "q":
		return m, tea.Quit
	case "esc", "b":
		m.mode = viewDashboard
		m.clearNotice()
		return m, nil
	case "up", "k":
		if m.mcpCursor > 0 {
			m.mcpCursor--
			m.mcpOffset = clampOffset(m.mcpCursor, m.mcpOffset, len(m.mcpRows), m.dashboardPageSize())
		}
	case "down", "j":
		if m.mcpCursor < len(m.mcpRows)-1 {
			m.mcpCursor++
			m.mcpOffset = clampOffset(m.mcpCursor, m.mcpOffset, len(m.mcpRows), m.dashboardPageSize())
		}
	case "a":
		m.openNewMCPForm()
	case "enter", "e":
		if len(m.mcpRows) > 0 {
			row := m.mcpRows[m.mcpCursor]
			if row.server.Source == mcpcfg.SourceProject {
				m.setNotice(noticeInfo, "Project .mcp.json servers are edited in .mcp.json; press t to toggle trust or l to log in.")
				return m, nil
			}
			m.openEditMCPForm(row.server)
		}
	case "t", " ":
		if len(m.mcpRows) > 0 {
			m.toggleSelectedMCP()
		}
	case "d", "x":
		if len(m.mcpRows) > 0 {
			row := m.mcpRows[m.mcpCursor]
			if row.server.Source == mcpcfg.SourceProject {
				m.setNotice(noticeInfo, "Project .mcp.json servers cannot be deleted here; press t to revoke trust.")
				return m, nil
			}
			m.mcpConfirmDelete = true
			m.mcpDeleteTarget = row.server.Name
			m.clearNotice()
		}
	case "l":
		if len(m.mcpRows) > 0 && !m.mcpLoggingIn {
			row := m.mcpRows[m.mcpCursor]
			if row.server.Type != mcpcfg.TransportHTTP {
				m.setNotice(noticeErr, fmt.Sprintf("Server %q uses stdio transport; OAuth login requires http.", row.server.Name))
				return m, nil
			}
			if row.server.Source == mcpcfg.SourceProject {
				resolvedRoot, err := mcpcfg.ResolveWorkspaceRoot(m.workspace)
				if err != nil {
					m.setNotice(noticeErr, fmt.Sprintf("Project MCP server %q is not trusted. Press t to trust it before logging in.", row.server.Name))
					return m, nil
				}
				trust, trustErr := m.mcpStore.GetMCPTrust(m.ctx, resolvedRoot, row.server.Name)
				if trustErr != nil || trust == nil || row.server.ConfigHash == "" || trust.ConfigHash != row.server.ConfigHash {
					m.setNotice(noticeErr, fmt.Sprintf("Project MCP server %q is not trusted. Press t to trust it before logging in.", row.server.Name))
					return m, nil
				}
			}
			cmd := m.triggerMCPLogin(row.server)
			return m, cmd
		}
	}
	return m, nil
}

func (m *Model) toggleSelectedMCP() {
	row := m.mcpRows[m.mcpCursor]
	if row.server.Source == mcpcfg.SourceProject {
		resolvedRoot, err := mcpcfg.ResolveWorkspaceRoot(m.workspace)
		if err != nil {
			m.setNotice(noticeErr, fmt.Sprintf("Cannot resolve workspace: %v", err))
			return
		}
		if row.trusted {
			if err := m.mcpStore.DeleteMCPTrust(m.ctx, resolvedRoot, row.server.Name); err != nil {
				m.setNotice(noticeErr, fmt.Sprintf("Failed to revoke trust: %v", err))
				return
			}
			m.reloadMCPServers()
			m.setNotice(noticeOK, fmt.Sprintf("Revoked trust for project MCP server %q.", row.server.Name))
			return
		}
		if err := m.mcpStore.SetMCPTrust(m.ctx, mcpcfg.TrustRecord{
			WorkspaceRoot: resolvedRoot,
			ServerName:    row.server.Name,
			ConfigHash:    row.server.ConfigHash,
		}); err != nil {
			m.setNotice(noticeErr, fmt.Sprintf("Failed to trust server: %v", err))
			return
		}
		m.reloadMCPServers()
		m.setNotice(noticeOK, fmt.Sprintf("Trusted project MCP server %q.", row.server.Name))
		return
	}

	wantDisabled := !row.server.Disabled
	if err := m.mcpStore.SetMCPServerDisabled(m.ctx, row.server.Name, wantDisabled); err != nil {
		m.setNotice(noticeErr, fmt.Sprintf("Update failed: %v", err))
		return
	}
	m.reloadMCPServers()
	if wantDisabled {
		m.setNotice(noticeOK, fmt.Sprintf("Disabled MCP server %q.", row.server.Name))
	} else {
		m.setNotice(noticeOK, fmt.Sprintf("Enabled MCP server %q.", row.server.Name))
	}
}

func (m *Model) triggerMCPLogin(srv mcpcfg.ServerConfig) tea.Cmd {
	m.mcpLoggingIn = true
	m.setNotice(noticeInfo, fmt.Sprintf("Signing in to MCP server %q (complete login in your browser)...", srv.Name))
	ctx := m.ctx
	store := m.mcpStore
	loginFn := m.mcpLogin
	return tea.Batch(
		m.spinner.Tick,
		func() tea.Msg {
			err := loginFn(ctx, store, srv, func(_ context.Context, authURL string) error {
				return openTUIBrowser(authURL)
			})
			return mcpLoginDoneMsg{serverName: srv.Name, err: err}
		},
	)
}

func openTUIBrowser(rawURL string) error {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", rawURL)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", rawURL)
	default:
		cmd = exec.Command("xdg-open", rawURL)
	}
	return cmd.Start()
}

func (m *Model) viewMCPList() string {
	var b strings.Builder
	subtitle := "User SQLite & workspace .mcp.json servers (all secrets write-only)"
	if m.mcpLoggingIn {
		subtitle = m.spinner.View() + " Waiting for OAuth 2.1 loopback callback..."
	}
	b.WriteString(m.styles.header.Render("Codjent · MCP Servers") + "\n" + m.styles.subtitle.Render(subtitle) + "\n\n")
	b.WriteString(m.renderNotice())

	if m.mcpConfirmDelete {
		prompt := m.styles.danger.Render(fmt.Sprintf("Delete MCP server %q?", m.mcpDeleteTarget))
		detail := m.styles.muted.Render("This permanently removes the server configuration, stored env/headers, and OAuth tokens.")
		b.WriteString(m.styles.panel.Render(prompt + "\n" + detail + "\n\n[y] Confirm delete   [n/Esc] Cancel"))
		return b.String()
	}

	var list strings.Builder
	if len(m.mcpRows) == 0 {
		list.WriteString(m.styles.muted.Render("No MCP servers configured yet.\n\n"))
		list.WriteString("Press " + m.styles.accent.Render("a") + " to add a stdio or HTTP MCP server.")
	} else {
		list.WriteString(m.styles.section.Render(fmt.Sprintf("MCP Servers (%d)", len(m.mcpRows))) + "\n")
		pageSize := m.dashboardPageSize()
		m.mcpOffset = clampOffset(m.mcpCursor, m.mcpOffset, len(m.mcpRows), pageSize)
		end := min(len(m.mcpRows), m.mcpOffset+pageSize)
		for i := m.mcpOffset; i < end; i++ {
			list.WriteString(m.renderMCPRow(m.mcpRows[i], i == m.mcpCursor) + "\n")
		}
	}
	b.WriteString(m.styles.panel.Render(strings.TrimRight(list.String(), "\n")))
	b.WriteString("\n")
	b.WriteString(m.styles.help.Render(
		"↑/↓ navigate · a add · Enter/e edit · t enable/trust · l oauth login · d delete · Esc providers · q quit",
	))
	return b.String()
}

func (m *Model) renderMCPRow(row mcpRow, selected bool) string {
	pub := row.server.Public(row.authenticated)
	var status string
	switch {
	case pub.Source == mcpcfg.SourceProject && row.trusted:
		status = m.styles.badgeOK.Render("● project:trusted")
	case pub.Source == mcpcfg.SourceProject:
		status = m.styles.badgeWarn.Render("⚠ project:untrusted")
	case pub.Disabled:
		status = m.styles.badgeMuted.Render("○ disabled")
	default:
		status = m.styles.badgeOK.Render("● active")
	}

	parts := []string{
		status,
		pub.Name,
		m.styles.muted.Render(fmt.Sprintf("[%s]", pub.Type)),
	}
	if pub.Type == mcpcfg.TransportHTTP {
		parts = append(parts, m.styles.muted.Render(pub.URL))
		if len(pub.HeaderKeys) > 0 {
			parts = append(parts, m.styles.muted.Render(fmt.Sprintf("%d header(s)", len(pub.HeaderKeys))))
		}
		if pub.OAuthAuthenticated {
			parts = append(parts, m.styles.badgeOK.Render("oauth: signed in"))
		}
	} else {
		parts = append(parts, m.styles.muted.Render(pub.Command))
		if len(pub.EnvKeys) > 0 {
			parts = append(parts, m.styles.muted.Render(fmt.Sprintf("%d env var(s)", len(pub.EnvKeys))))
		}
	}

	prefix := "  "
	if selected {
		prefix = "▸ "
		return m.styles.selected.Render(prefix + strings.Join(parts, "  "))
	}
	return m.styles.normal.Render(prefix + strings.Join(parts, "  "))
}

func newMCPFormInputs() (nameIn, targetIn, argsIn, secretIn, scopesIn textinput.Model) {
	nameIn = textinput.New()
	nameIn.Placeholder = "e.g. github, postgres, docs"
	nameIn.CharLimit = 80
	nameIn.Width = 52

	targetIn = textinput.New()
	targetIn.Placeholder = "command or https://..."
	targetIn.Width = 52

	argsIn = textinput.New()
	argsIn.Placeholder = "space-separated args (stdio) or OAuth client ID (http)"
	argsIn.Width = 52

	secretIn = textinput.New()
	secretIn.Placeholder = "write-only KEY=VALUE (stdio) or Header:Value (http)"
	secretIn.EchoMode = textinput.EchoPassword
	secretIn.EchoCharacter = '•'
	secretIn.Width = 52

	scopesIn = textinput.New()
	scopesIn.Placeholder = "optional OAuth scopes (space/comma separated)"
	scopesIn.Width = 52
	return nameIn, targetIn, argsIn, secretIn, scopesIn
}

func (m *Model) openNewMCPForm() {
	nameIn, targetIn, argsIn, secretIn, scopesIn := newMCPFormInputs()
	m.mcpForm = mcpFormState{
		transport:   mcpcfg.TransportHTTP,
		focus:       mcpFieldName,
		nameInput:   nameIn,
		targetInput: targetIn,
		argsInput:   argsIn,
		secretInput: secretIn,
		scopesInput: scopesIn,
	}
	m.syncMCPFormFocus()
	m.mode = viewMCPForm
	m.clearNotice()
}

func (m *Model) openEditMCPForm(srv mcpcfg.ServerConfig) {
	nameIn, targetIn, argsIn, secretIn, scopesIn := newMCPFormInputs()
	nameIn.SetValue(srv.Name)
	if srv.Type == mcpcfg.TransportHTTP {
		targetIn.SetValue(srv.URL)
		if srv.OAuth != nil {
			argsIn.SetValue(srv.OAuth.ClientID)
			scopesIn.SetValue(strings.Join(srv.OAuth.Scopes, " "))
		}
		if len(srv.Headers) > 0 {
			secretIn.Placeholder = fmt.Sprintf("%d header(s) stored (leave blank to keep, or enter Name:Value)", len(srv.Headers))
		}
	} else {
		targetIn.SetValue(srv.Command)
		argsIn.SetValue(strings.Join(srv.Args, " "))
		if len(srv.Env) > 0 {
			secretIn.Placeholder = fmt.Sprintf("%d env var(s) stored (leave blank to keep, or enter KEY=VALUE)", len(srv.Env))
		}
	}

	m.mcpForm = mcpFormState{
		editingName: srv.Name,
		existing:    srv,
		transport:   srv.Type,
		focus:       mcpFieldTarget,
		nameInput:   nameIn,
		targetInput: targetIn,
		argsInput:   argsIn,
		secretInput: secretIn,
		scopesInput: scopesIn,
	}
	m.syncMCPFormFocus()
	m.mode = viewMCPForm
	m.clearNotice()
}

func (m *Model) syncMCPFormFocus() {
	m.mcpForm.nameInput.Blur()
	m.mcpForm.targetInput.Blur()
	m.mcpForm.argsInput.Blur()
	m.mcpForm.secretInput.Blur()
	m.mcpForm.scopesInput.Blur()
	switch m.mcpForm.focus {
	case mcpFieldName:
		m.mcpForm.nameInput.Focus()
	case mcpFieldTarget:
		m.mcpForm.targetInput.Focus()
	case mcpFieldArgs:
		m.mcpForm.argsInput.Focus()
	case mcpFieldSecret:
		m.mcpForm.secretInput.Focus()
	case mcpFieldScopes:
		m.mcpForm.scopesInput.Focus()
	}
}

func (m *Model) updateMCPForm(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "esc":
		m.mode = viewMCPList
		m.clearNotice()
		return m, nil
	case "ctrl+s":
		m.saveMCPForm()
		return m, nil
	case "tab", "down":
		m.mcpForm.focus = (m.mcpForm.focus + 1) % mcpFieldCount
		if m.mcpForm.transport == mcpcfg.TransportStdio && m.mcpForm.focus == mcpFieldScopes {
			m.mcpForm.focus = mcpFieldName
		}
		m.syncMCPFormFocus()
		return m, nil
	case "shift+tab", "up":
		m.mcpForm.focus--
		if m.mcpForm.focus < 0 {
			m.mcpForm.focus = mcpFieldCount - 1
		}
		if m.mcpForm.transport == mcpcfg.TransportStdio && m.mcpForm.focus == mcpFieldScopes {
			m.mcpForm.focus = mcpFieldSecret
		}
		m.syncMCPFormFocus()
		return m, nil
	case "left", "right", " ":
		if m.mcpForm.focus == mcpFieldTransport {
			if m.mcpForm.transport == mcpcfg.TransportHTTP {
				m.mcpForm.transport = mcpcfg.TransportStdio
			} else {
				m.mcpForm.transport = mcpcfg.TransportHTTP
			}
			return m, nil
		}
	case "enter":
		lastField := mcpFieldScopes
		if m.mcpForm.transport == mcpcfg.TransportStdio {
			lastField = mcpFieldSecret
		}
		if m.mcpForm.focus == lastField {
			m.saveMCPForm()
			return m, nil
		}
		m.mcpForm.focus = (m.mcpForm.focus + 1) % mcpFieldCount
		m.syncMCPFormFocus()
		return m, nil
	}

	var cmd tea.Cmd
	switch m.mcpForm.focus {
	case mcpFieldName:
		m.mcpForm.nameInput, cmd = m.mcpForm.nameInput.Update(msg)
	case mcpFieldTarget:
		m.mcpForm.targetInput, cmd = m.mcpForm.targetInput.Update(msg)
	case mcpFieldArgs:
		m.mcpForm.argsInput, cmd = m.mcpForm.argsInput.Update(msg)
	case mcpFieldSecret:
		m.mcpForm.secretInput, cmd = m.mcpForm.secretInput.Update(msg)
	case mcpFieldScopes:
		m.mcpForm.scopesInput, cmd = m.mcpForm.scopesInput.Update(msg)
	}
	return m, cmd
}

func (m *Model) saveMCPForm() {
	name := strings.TrimSpace(m.mcpForm.nameInput.Value())
	if name == "" {
		m.setNotice(noticeErr, "Server name is required.")
		return
	}
	cfg := mcpcfg.ServerConfig{
		Name:     name,
		Type:     m.mcpForm.transport,
		Source:   mcpcfg.SourceUser,
		Disabled: m.mcpForm.existing.Disabled,
	}

	target := strings.TrimSpace(m.mcpForm.targetInput.Value())
	secretRaw := strings.TrimSpace(m.mcpForm.secretInput.Value())

	switch cfg.Type {
	case mcpcfg.TransportStdio:
		if target == "" {
			m.setNotice(noticeErr, "Command is required for stdio server.")
			return
		}
		cfg.Command = target
		cfg.Args = strings.Fields(m.mcpForm.argsInput.Value())
		if len(m.mcpForm.existing.Env) > 0 {
			cfg.Env = make(map[string]string, len(m.mcpForm.existing.Env))
			for k, v := range m.mcpForm.existing.Env {
				cfg.Env[k] = v
			}
		}
		if secretRaw != "" {
			k, v, ok := strings.Cut(secretRaw, "=")
			k = strings.TrimSpace(k)
			if !ok || k == "" || strings.Contains(k, "=") {
				m.setNotice(noticeErr, "Env entry must be KEY=VALUE.")
				return
			}
			if cfg.Env == nil {
				cfg.Env = make(map[string]string)
			}
			cfg.Env[k] = v
		}
	case mcpcfg.TransportHTTP:
		parsed, err := url.Parse(target)
		if err != nil || parsed.Scheme == "" || parsed.Host == "" {
			m.setNotice(noticeErr, "URL must be an absolute URL for http server.")
			return
		}
		cfg.URL = target
		if len(m.mcpForm.existing.Headers) > 0 {
			cfg.Headers = make(map[string]string, len(m.mcpForm.existing.Headers))
			for k, v := range m.mcpForm.existing.Headers {
				cfg.Headers[k] = v
			}
		}
		if secretRaw != "" {
			k, v, ok := splitMCPHeader(secretRaw)
			if !ok {
				m.setNotice(noticeErr, "Header entry must be Name:Value or Name=Value.")
				return
			}
			if cfg.Headers == nil {
				cfg.Headers = make(map[string]string)
			}
			cfg.Headers[k] = v
		}
		clientID := strings.TrimSpace(m.mcpForm.argsInput.Value())
		scopes := splitMCPScopes(m.mcpForm.scopesInput.Value())
		if clientID != "" || len(scopes) > 0 || m.mcpForm.existing.OAuth != nil {
			oauth := &mcpcfg.OAuthSettings{}
			if m.mcpForm.existing.OAuth != nil {
				*oauth = *m.mcpForm.existing.OAuth
			}
			oauth.ClientID = clientID
			oauth.Scopes = scopes
			if oauth.ClientID != "" || oauth.ClientSecret != "" || len(oauth.Scopes) > 0 || oauth.ClientIDMetadataURL != "" {
				cfg.OAuth = oauth
			}
		}
	}

	if err := m.mcpStore.UpsertMCPServer(m.ctx, cfg); err != nil {
		m.setNotice(noticeErr, fmt.Sprintf("Save failed: %v", err))
		return
	}
	if m.mcpForm.editingName != "" && m.mcpForm.editingName != cfg.Name {
		_ = m.mcpStore.DeleteMCPServer(m.ctx, m.mcpForm.editingName)
	}
	m.reloadMCPServers()
	m.mode = viewMCPList
	m.setNotice(noticeOK, fmt.Sprintf("Saved MCP server %q.", cfg.Name))
}

func splitMCPHeader(raw string) (key, value string, ok bool) {
	idx := strings.IndexAny(raw, ":=")
	if idx <= 0 {
		return "", "", false
	}
	key = strings.TrimSpace(raw[:idx])
	if key == "" || strings.ContainsAny(key, " \t\r\n") {
		return "", "", false
	}
	val := raw[idx+1:]
	if raw[idx] == ':' {
		val = strings.TrimSpace(val)
	}
	return key, val, true
}

func splitMCPScopes(raw string) []string {
	raw = strings.ReplaceAll(raw, ",", " ")
	fields := strings.Fields(raw)
	if len(fields) == 0 {
		return nil
	}
	return fields
}

func (m *Model) viewMCPForm() string {
	var b strings.Builder
	title := "Add MCP Server"
	if m.mcpForm.editingName != "" {
		title = "Edit MCP Server · " + m.mcpForm.editingName
	}
	b.WriteString(m.styles.header.Render("Codjent · "+title) + "\n")
	b.WriteString(m.styles.subtitle.Render("Secrets are write-only and never displayed") + "\n\n")
	b.WriteString(m.renderNotice())

	label := func(field mcpFormField, text string) string {
		if m.mcpForm.focus == field {
			return m.styles.labelFocus.Render(text)
		}
		return m.styles.label.Render(text)
	}

	var form strings.Builder
	form.WriteString(label(mcpFieldName, "Name") + m.mcpForm.nameInput.View() + "\n")
	transportVal := fmt.Sprintf("< %s >  (←/→ switch)", m.mcpForm.transport)
	form.WriteString(label(mcpFieldTransport, "Transport") + transportVal + "\n")
	if m.mcpForm.transport == mcpcfg.TransportHTTP {
		form.WriteString(label(mcpFieldTarget, "URL") + m.mcpForm.targetInput.View() + "\n")
		form.WriteString(label(mcpFieldArgs, "OAuth Client") + m.mcpForm.argsInput.View() + "\n")
		form.WriteString(label(mcpFieldSecret, "Add Header") + m.mcpForm.secretInput.View() + "\n")
		form.WriteString(label(mcpFieldScopes, "OAuth Scopes") + m.mcpForm.scopesInput.View() + "\n")
	} else {
		form.WriteString(label(mcpFieldTarget, "Command") + m.mcpForm.targetInput.View() + "\n")
		form.WriteString(label(mcpFieldArgs, "Args") + m.mcpForm.argsInput.View() + "\n")
		form.WriteString(label(mcpFieldSecret, "Add Env") + m.mcpForm.secretInput.View() + "\n")
	}

	b.WriteString(m.styles.panel.Render(strings.TrimRight(form.String(), "\n")))
	b.WriteString("\n")
	b.WriteString(m.styles.help.Render("Tab/↑/↓ move · ←/→ transport · Ctrl+S/Enter save · Esc cancel"))
	return b.String()
}
