package acp

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/ijaidev/gojent/codjent/internal/app"
	"github.com/ijaidev/gojent/codjent/internal/provider"
	"github.com/ijaidev/gojent/core/llm"
)

// ProtocolVersion is the ACP major version this server implements.
const ProtocolVersion = 2

// AgentName and AgentVersion identify codjent during initialization.
const (
	AgentName    = "codjent"
	AgentVersion = "0.4.0"
)

// JSON-RPC 2.0 error codes used by the server.
const (
	codeParseError         = -32700
	codeInvalidRequest     = -32600
	codeMethodNotFound     = -32601
	codeInvalidParams      = -32602
	codeInternalError      = -32603
	codeUnknownSession     = -32002
	codeUnsupportedVersion = -32022
	codeRequestCancelled   = -32800
)

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
	// Result and Error carry a response frame for a request this server sent.
	Result json.RawMessage `json:"result"`
	Error  *rpcError       `json:"error"`
}

func (r rpcRequest) hasID() bool {
	return len(r.ID) > 0 && string(r.ID) != "null"
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

func (e *rpcError) Error() string {
	return fmt.Sprintf("acp: %s (%d)", e.Message, e.Code)
}

func invalidParams(format string, args ...any) *rpcError {
	return &rpcError{Code: codeInvalidParams, Message: fmt.Sprintf(format, args...)}
}

func internalError(err error) *rpcError {
	return &rpcError{Code: codeInternalError, Message: err.Error()}
}

func unknownSession(id string) *rpcError {
	err := &rpcError{Code: codeUnknownSession, Message: fmt.Sprintf("unknown session %q", id)}
	if id != "" {
		err.Data = map[string]any{"sessionId": id}
	}
	return err
}

type initializeParams struct {
	ProtocolVersion *int            `json:"protocolVersion"`
	Info            json.RawMessage `json:"info"`
	Capabilities    json.RawMessage `json:"capabilities"`
}

type newSessionParams struct {
	Cwd                   string            `json:"cwd"`
	AdditionalDirectories []string          `json:"additionalDirectories"`
	MCPServers            []json.RawMessage `json:"mcpServers"`
}

type setConfigOptionParams struct {
	SessionID string          `json:"sessionId"`
	ConfigID  string          `json:"configId"`
	Type      string          `json:"type"`
	Value     json.RawMessage `json:"value"`
}

type promptParams struct {
	SessionID      string            `json:"sessionId"`
	Prompt         []json.RawMessage `json:"prompt"`
	IdempotencyKey *string           `json:"idempotencyKey"`
}

type cancelParams struct {
	SessionID string `json:"sessionId"`
}

type cancelTerminalParams struct {
	SessionID  string `json:"sessionId"`
	TerminalID string `json:"terminalId"`
}

type listSessionsParams struct {
	Cwd    string `json:"cwd"`
	Cursor string `json:"cursor"`
}

type resumeSessionParams struct {
	SessionID string `json:"sessionId"`
	Cwd       string `json:"cwd"`
	// AdditionalDirectories is nil when the client omitted the field. In that
	// case the persisted roots stay unchanged; an explicit empty array clears
	// them.
	AdditionalDirectories *[]string         `json:"additionalDirectories"`
	MCPServers            []json.RawMessage `json:"mcpServers"`
	ReplayFrom            *replayFrom       `json:"replayFrom"`
}

type forkSessionParams struct {
	SessionID string `json:"sessionId"`
	Cwd       string `json:"cwd"`
	// AdditionalDirectories is nil when the client omitted the field, which
	// keeps the source thread's roots on the clone.
	AdditionalDirectories *[]string         `json:"additionalDirectories"`
	MCPServers            []json.RawMessage `json:"mcpServers"`
}

type sessionIDParams struct {
	SessionID string `json:"sessionId"`
}

// replayFrom requests history replay. Only the stable "start" cursor is
// supported; other cursor types are rejected rather than silently ignored.
type replayFrom struct {
	Type string `json:"type"`
}

const replayFromStart = "start"

type sessionList struct {
	Sessions   []sessionInfo `json:"sessions"`
	NextCursor string        `json:"nextCursor,omitempty"`
}

type sessionInfo struct {
	SessionID             string   `json:"sessionId"`
	Cwd                   string   `json:"cwd"`
	AdditionalDirectories []string `json:"additionalDirectories,omitempty"`
	Title                 string   `json:"title,omitempty"`
	UpdatedAt             string   `json:"updatedAt,omitempty"`
}

type contentBlock struct {
	Type     string            `json:"type"`
	Text     string            `json:"text"`
	MIMEType string            `json:"mimeType"`
	Data     string            `json:"data"`
	URI      string            `json:"uri"`
	Name     string            `json:"name"`
	Resource *embeddedResource `json:"resource"`
}

type embeddedResource struct {
	URI      string `json:"uri"`
	MIMEType string `json:"mimeType"`
	Text     string `json:"text"`
	Blob     string `json:"blob"`
}

type configOption struct {
	ConfigID     string              `json:"configId"`
	Name         string              `json:"name"`
	Description  string              `json:"description,omitempty"`
	Category     string              `json:"category,omitempty"`
	Type         string              `json:"type"`
	CurrentValue any                 `json:"currentValue"`
	Options      []configOptionValue `json:"options,omitempty"`
}

type configOptionValue struct {
	Value       string `json:"value"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

const reasoningDefaultValue = "default"

// configOptions builds the complete option list for a thread. Setup responses
// and session/set_config_option always return the whole list.
func (s *Server) configOptions(thread *app.Thread) []configOption {
	providers := s.service.Providers()
	modelOptions := make([]configOptionValue, 0)
	defaultModelValue := ""
	for _, providerInfo := range providers {
		if defaultModelValue == "" && len(providerInfo.Models) > 0 {
			selected := providerInfo.Models[0].ID
			if providerInfo.DefaultModel != "" {
				for _, model := range providerInfo.Models {
					if model.ID == providerInfo.DefaultModel {
						selected = model.ID
						break
					}
				}
			}
			defaultModelValue = providerInfo.ID + "/" + selected
		}
		for _, model := range providerInfo.Models {
			modelOptions = append(modelOptions, configOptionValue{
				Value:       providerInfo.ID + "/" + model.ID,
				Name:        model.Name,
				Description: providerInfo.Name,
			})
		}
	}

	modelValue := ""
	if thread.Provider != "" && thread.Model != "" {
		modelValue = thread.Provider + "/" + thread.Model
	} else {
		modelValue = defaultModelValue
	}
	activeModel := findProviderModel(providers, modelValue)

	reasoningOptions := reasoningConfigOptions(activeModel)
	reasoningValue := string(thread.ReasoningLevel)
	if reasoningValue == "" || !hasConfigOptionValue(reasoningOptions, reasoningValue) {
		reasoningValue = reasoningDefaultValue
	}

	options := make([]configOption, 0, 3)
	if len(modelOptions) > 0 {
		options = append(options, configOption{
			ConfigID:     "model",
			Name:         "Model",
			Description:  "Provider and model used for new turns",
			Category:     "model",
			Type:         "select",
			CurrentValue: modelValue,
			Options:      modelOptions,
		})
	}
	options = append(options,
		configOption{
			ConfigID:     "thought_level",
			Name:         "Reasoning effort",
			Description:  "How much internal reasoning the model may spend",
			Category:     "thought_level",
			Type:         "select",
			CurrentValue: reasoningValue,
			Options:      reasoningOptions,
		},
		configOption{
			ConfigID:     "collaboration_mode",
			Name:         "Collaboration mode",
			Description:  "Execute normally or plan before touching the workspace",
			Category:     "mode",
			Type:         "select",
			CurrentValue: string(thread.CollaborationMode),
			Options: []configOptionValue{
				{Value: string(app.CollaborationDefault), Name: "Default", Description: "Execute tools normally"},
				{Value: string(app.CollaborationPlan), Name: "Plan", Description: "Read and plan without mutating the workspace"},
			},
		},
	)
	return options
}

func findProviderModel(providers []provider.Info, modelValue string) *provider.ModelInfo {
	providerID, modelID, ok := strings.Cut(modelValue, "/")
	if !ok || providerID == "" || modelID == "" {
		return nil
	}
	for pIdx := range providers {
		if providers[pIdx].ID != providerID {
			continue
		}
		for mIdx := range providers[pIdx].Models {
			if providers[pIdx].Models[mIdx].ID == modelID {
				info := providers[pIdx].Models[mIdx]
				info.ReasoningLevels = slices.Clone(info.ReasoningLevels)
				return &info
			}
		}
	}
	return nil
}

func reasoningConfigOptions(model *provider.ModelInfo) []configOptionValue {
	options := []configOptionValue{
		{Value: reasoningDefaultValue, Name: "Default", Description: "Use the model's default reasoning effort"},
	}
	if model != nil && len(model.ReasoningLevels) > 0 {
		for _, level := range model.ReasoningLevels {
			options = append(options, formatReasoningLevelOption(level))
		}
		return options
	}
	return append(options,
		formatReasoningLevelOption(string(llm.ReasoningLevelNone)),
		formatReasoningLevelOption(string(llm.ReasoningLevelMinimal)),
		formatReasoningLevelOption(string(llm.ReasoningLevelLow)),
		formatReasoningLevelOption(string(llm.ReasoningLevelMedium)),
		formatReasoningLevelOption(string(llm.ReasoningLevelHigh)),
	)
}

func formatReasoningLevelOption(level string) configOptionValue {
	switch strings.ToLower(strings.TrimSpace(level)) {
	case "none":
		return configOptionValue{Value: level, Name: "None", Description: "Disable model reasoning"}
	case "minimal":
		return configOptionValue{Value: level, Name: "Minimal"}
	case "low":
		return configOptionValue{Value: level, Name: "Low"}
	case "medium":
		return configOptionValue{Value: level, Name: "Medium"}
	case "high":
		return configOptionValue{Value: level, Name: "High"}
	case "xhigh":
		return configOptionValue{Value: level, Name: "Extra High"}
	case "max":
		return configOptionValue{Value: level, Name: "Max"}
	default:
		name := level
		if name != "" && name[0] >= 'a' && name[0] <= 'z' {
			name = strings.ToUpper(name[:1]) + name[1:]
		}
		return configOptionValue{Value: level, Name: name}
	}
}

func hasConfigOptionValue(options []configOptionValue, value string) bool {
	for _, opt := range options {
		if opt.Value == value {
			return true
		}
	}
	return false
}

func validateCwd(raw string) (string, *rpcError) {
	cwd := strings.TrimSpace(raw)
	if cwd == "" {
		return "", invalidParams("cwd is required")
	}
	if !filepath.IsAbs(cwd) {
		return "", invalidParams("cwd must be an absolute path")
	}
	cwd = filepath.Clean(cwd)
	info, err := os.Stat(cwd)
	if err != nil {
		return "", invalidParams("cwd %q: %v", raw, err)
	}
	if !info.IsDir() {
		return "", invalidParams("cwd %q is not a directory", raw)
	}
	return cwd, nil
}

func validateAdditionalDirectories(input []string) ([]string, *rpcError) {
	if len(input) == 0 {
		return nil, nil
	}
	dirs := make([]string, 0, len(input))
	for index, raw := range input {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			return nil, invalidParams("additionalDirectories[%d] is empty", index)
		}
		if !filepath.IsAbs(trimmed) {
			return nil, invalidParams("additionalDirectories[%d] must be an absolute path", index)
		}
		dirs = append(dirs, filepath.Clean(trimmed))
	}
	return dirs, nil
}
