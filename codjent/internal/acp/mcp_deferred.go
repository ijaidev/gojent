package acp

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/ijaidev/gojent/core/tool"
)

const (
	mcpToolSearchName          = "mcp_tool_search"
	mcpToolCallName            = "mcp_tool_call"
	defaultMCPSearchLimit      = 10
	maxMCPSearchLimit          = 25
	maxDeferredDescSummaryRune = 120
)

// mcpRunSnapshot captures one immutable MCP tool view for the lifetime of a
// single agent run so live catalog refreshes apply cleanly on the next turn
// without mutating an in-flight run's prompt prefix or tool definitions.
type mcpRunSnapshot struct {
	deferred     bool
	entries      []mcpToolEntry
	byIdentity   map[mcpIdentity]mcpToolEntry
	byNormalized map[string]mcpToolEntry
	tools        []tool.Tool
	summaryBlock string
}

func (sess *session) buildMCPRunSnapshot(deferThreshold int) *mcpRunSnapshot {
	if sess == nil || sess.mcp == nil {
		return nil
	}
	entries := sess.mcp.entryList()
	if len(entries) == 0 {
		return nil
	}
	snap := &mcpRunSnapshot{
		entries:      entries,
		byIdentity:   make(map[mcpIdentity]mcpToolEntry, len(entries)),
		byNormalized: make(map[string]mcpToolEntry, len(entries)),
	}
	for i := range entries {
		e := entries[i]
		snap.byNormalized[e.normalizedName] = e
		if e.identity.server != "" && e.identity.tool != "" {
			snap.byIdentity[e.identity] = e
		}
	}

	if deferThreshold > 0 && len(entries) > deferThreshold {
		snap.deferred = true
		searchTool, searchErr := newMCPToolSearchTool(snap)
		callTool, callErr := newMCPToolCallTool(snap)
		if searchErr == nil && callErr == nil {
			snap.tools = []tool.Tool{searchTool, callTool}
			snap.summaryBlock = formatDeferredMCPSummary(entries)
			return snap
		}
	}

	direct := make([]tool.Tool, 0, len(entries))
	for i := range entries {
		direct = append(direct, entries[i].tool)
	}
	snap.tools = direct
	return snap
}

func (s *mcpRunSnapshot) lookupIdentity(serverName, rawTool string) (mcpToolEntry, bool) {
	if s == nil {
		return mcpToolEntry{}, false
	}
	entry, ok := s.byIdentity[mcpIdentity{server: serverName, tool: rawTool}]
	return entry, ok
}

func (s *mcpRunSnapshot) lookupNormalized(name string) (mcpToolEntry, bool) {
	if s == nil {
		return mcpToolEntry{}, false
	}
	entry, ok := s.byNormalized[name]
	return entry, ok
}

type mcpToolSearchInput struct {
	Query  string `json:"query,omitempty" description:"Optional keyword query matching server name, tool name, or description. Empty returns tools up to limit."`
	Server string `json:"server,omitempty" description:"Optional exact MCP server name filter."`
	Limit  int    `json:"limit,omitempty" description:"Maximum number of matching tools to return (default 10, max 25)."`
}

type mcpToolSearchMatch struct {
	Server      string          `json:"server"`
	Tool        string          `json:"tool"`
	Description string          `json:"description,omitempty"`
	ReadOnly    bool            `json:"read_only"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
}

type mcpToolSearchResult struct {
	Matches []mcpToolSearchMatch `json:"matches"`
	Total   int                  `json:"total"`
}

func newMCPToolSearchTool(snap *mcpRunSnapshot) (tool.Tool, error) {
	return tool.New(tool.Config[mcpToolSearchInput, mcpToolSearchResult]{
		ID:          mcpToolSearchName,
		Description: "Search deferred external MCP tools by keyword or server name and return their full JSON parameter schemas.",
		Annotations: tool.Annotations{ReadOnly: true},
		Execute: func(_ context.Context, input mcpToolSearchInput) (mcpToolSearchResult, error) {
			limit := input.Limit
			if limit <= 0 {
				limit = defaultMCPSearchLimit
			}
			if limit > maxMCPSearchLimit {
				limit = maxMCPSearchLimit
			}
			serverFilter := strings.TrimSpace(input.Server)
			tokens := strings.Fields(strings.ToLower(strings.TrimSpace(input.Query)))

			matches := make([]mcpToolSearchMatch, 0, min(limit, len(snap.entries)))
			total := 0
			for i := range snap.entries {
				e := snap.entries[i]
				if serverFilter != "" && !strings.EqualFold(e.identity.server, serverFilter) {
					continue
				}
				if !mcpEntryMatchesTokens(e, tokens) {
					continue
				}
				total++
				if len(matches) < limit {
					matches = append(matches, mcpToolSearchMatch{
						Server:      e.identity.server,
						Tool:        e.identity.tool,
						Description: e.description,
						ReadOnly:    e.readOnly,
						Parameters:  append(json.RawMessage(nil), e.parameters...),
					})
				}
			}
			return mcpToolSearchResult{Matches: matches, Total: total}, nil
		},
	})
}

func mcpEntryMatchesTokens(entry mcpToolEntry, tokens []string) bool {
	if len(tokens) == 0 {
		return true
	}
	haystack := strings.ToLower(entry.identity.server + " " + entry.identity.tool + " " + entry.identity.server + "." + entry.identity.tool + " " + entry.description)
	for _, tok := range tokens {
		if !strings.Contains(haystack, tok) {
			return false
		}
	}
	return true
}

type mcpToolCallInput struct {
	Server    string         `json:"server" description:"Exact MCP server name from mcp_tool_search or deferred catalog."`
	Tool      string         `json:"tool" description:"Exact raw MCP tool name on that server."`
	Arguments map[string]any `json:"arguments,omitempty" description:"JSON arguments object matching the target MCP tool's schema."`
}

func newMCPToolCallTool(snap *mcpRunSnapshot) (tool.Tool, error) {
	return tool.New(tool.Config[mcpToolCallInput, tool.Result]{
		ID:          mcpToolCallName,
		Description: "Invoke a deferred external MCP tool by server and tool name. Use mcp_tool_search first to inspect its parameter schema.",
		Annotations: tool.Annotations{ReadOnly: false},
		Execute: func(ctx context.Context, input mcpToolCallInput) (tool.Result, error) {
			serverName := strings.TrimSpace(input.Server)
			toolName := strings.TrimSpace(input.Tool)
			if serverName == "" || toolName == "" {
				return tool.Result{}, fmt.Errorf("mcp_tool_call: server and tool are required")
			}
			entry, ok := snap.lookupIdentity(serverName, toolName)
			if !ok {
				return tool.Result{}, fmt.Errorf("mcp_tool_call: unknown MCP tool %s.%s", serverName, toolName)
			}
			args := input.Arguments
			if args == nil {
				args = map[string]any{}
			}
			encoded, err := json.Marshal(args)
			if err != nil {
				return tool.Result{}, fmt.Errorf("mcp_tool_call: encode arguments: %w", err)
			}
			return entry.tool.Execute(ctx, tool.Call{
				ID:        tool.CallIDFromContext(ctx),
				Name:      entry.normalizedName,
				Arguments: json.RawMessage(encoded),
			})
		},
	})
}

func formatDeferredMCPSummary(entries []mcpToolEntry) string {
	var b strings.Builder
	b.WriteString("<deferred_mcp_tools>\n")
	b.WriteString("External MCP tools are deferred to save context. Call mcp_tool_search to inspect a tool's schema and mcp_tool_call with server, tool, and arguments to invoke it.\n")
	b.WriteString("Available MCP tools:\n")
	for i := range entries {
		e := entries[i]
		desc := compactOneLine(e.description, maxDeferredDescSummaryRune)
		if desc != "" {
			fmt.Fprintf(&b, "- %s.%s: %s\n", e.identity.server, e.identity.tool, desc)
		} else {
			fmt.Fprintf(&b, "- %s.%s\n", e.identity.server, e.identity.tool)
		}
	}
	b.WriteString("</deferred_mcp_tools>")
	return b.String()
}

func compactOneLine(s string, maxRunes int) string {
	s = strings.Join(strings.Fields(s), " ")
	if maxRunes <= 0 || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	runes := []rune(s)
	return string(runes[:maxRunes]) + "..."
}

// parseDeferredMCPTarget extracts server, tool, and target arguments from a
// deferred mcp_tool_call payload.
func parseDeferredMCPTarget(rawArguments string) (identity *mcpIdentity, targetArgs map[string]any, ok bool) {
	args := toolArguments(rawArguments)
	if args == nil {
		return nil, nil, false
	}
	serverName := strings.TrimSpace(argumentString(args, "server"))
	toolName := strings.TrimSpace(argumentString(args, "tool"))
	if serverName == "" || toolName == "" {
		return nil, nil, false
	}
	nested, _ := args["arguments"].(map[string]any)
	return &mcpIdentity{server: serverName, tool: toolName}, nested, true
}

// resolveMCPCall resolves either a direct MCP tool call or a deferred
// mcp_tool_call against the run's immutable snapshot (falling back to sess.mcp).
// Unknown or malformed mcp_tool_call targets always report known=false and
// readOnly=false so callers fail closed.
func (sess *session) resolveMCPCall(
	name string,
	rawArguments string,
	snap *mcpRunSnapshot,
) (identity *mcpIdentity, targetArgs map[string]any, readOnly, known, isDeferredCall bool) {
	if name == mcpToolCallName {
		id, nested, ok := parseDeferredMCPTarget(rawArguments)
		if !ok {
			return nil, nil, false, false, true
		}
		if snap != nil {
			if entry, found := snap.lookupIdentity(id.server, id.tool); found {
				return id, nested, entry.readOnly, true, true
			}
			return id, nested, false, false, true
		}
		if sess != nil && sess.mcp != nil {
			if entry, found := sess.mcp.lookupByIdentity(id.server, id.tool); found {
				return id, nested, entry.readOnly, true, true
			}
		}
		return id, nested, false, false, true
	}

	if snap != nil {
		if entry, found := snap.lookupNormalized(name); found && entry.identity.server != "" && entry.identity.tool != "" {
			id := entry.identity
			return &id, toolArguments(rawArguments), entry.readOnly, true, false
		}
	}
	if id, ok := sess.mcpIdentity(name); ok {
		return id, toolArguments(rawArguments), sess.mcpToolReadOnly(name), true, false
	}
	return nil, nil, false, false, false
}

func mcpPermissionKey(name string, identity *mcpIdentity, isDeferredCall bool) string {
	if isDeferredCall && identity != nil {
		return "mcp:" + identity.server + "/" + identity.tool
	}
	return name
}
