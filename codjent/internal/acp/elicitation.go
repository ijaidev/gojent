package acp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strings"

	"github.com/ijaidev/gojent/core/tool"
	"github.com/ijaidev/gojent/mcp"
)

// Elicitation request and response actions from ACP v2.
const (
	elicitationModeForm = "form"
	elicitationModeURL  = "url"
	elicitationAccept   = "accept"
	elicitationDecline  = "decline"
	elicitationCancel   = "cancel"
)

type toolCallIDContextKey struct{}

func withToolCallID(ctx context.Context, callID string) context.Context {
	if callID == "" {
		return ctx
	}
	return context.WithValue(ctx, toolCallIDContextKey{}, callID)
}

func toolCallIDFromContext(ctx context.Context) string {
	id, _ := ctx.Value(toolCallIDContextKey{}).(string)
	return id
}

// toolCallContextTool attaches the active tool call ID onto ctx so downstream
// ACP elicitation requests can populate ElicitationSessionScope.toolCallId.
type toolCallContextTool struct {
	tool.Tool
}

func (t *toolCallContextTool) Execute(ctx context.Context, call tool.Call) (tool.Result, error) {
	return t.Tool.Execute(withToolCallID(ctx, call.ID), call)
}

// askUserInput is the model-facing shape of the ask_user tool.
type askUserInput struct {
	Message   string            `json:"message" description:"What you need from the user and why"`
	Questions []askUserQuestion `json:"questions" description:"One or more structured questions for the user"`
}

// askUserQuestion maps one field in a form elicitation. Type is text, select,
// multi_select, boolean, or number; options is required for a select or
// multi_select.
type askUserQuestion struct {
	ID       string   `json:"id" description:"Stable property name for the answer"`
	Question string   `json:"question" description:"Question or label shown to the user"`
	Type     string   `json:"type" description:"One of text, select, multi_select, boolean, number"`
	Options  []string `json:"options,omitempty" description:"Choices for select and multi_select"`
	Required bool     `json:"required,omitempty" description:"Whether the user must answer"`
}

// askUserResult is returned to the model. Decline and cancel are normal
// results so the run continues.
type askUserResult struct {
	Action  string         `json:"action"`
	Answers map[string]any `json:"answers,omitempty"`
	Error   string         `json:"error,omitempty"`
}

// newAskUserTool exposes form elicitation to the model.
func newAskUserTool(s *Server, sess *session) (tool.Tool, error) {
	base, err := tool.New(tool.Config[askUserInput, askUserResult]{
		ID:          "ask_user",
		Description: "Ask the user one or more structured questions when a decision, preference, or missing detail blocks progress. Returns the submitted answers, or a declined/cancelled action.", //nolint:misspell // ACP defines the British spelling.
		Execute: func(ctx context.Context, input askUserInput) (askUserResult, error) {
			schema, err := askUserSchema(input)
			if err != nil {
				return askUserResult{}, err
			}
			params := map[string]any{
				"sessionId":       sess.id,
				"mode":            elicitationModeForm,
				"message":         strings.TrimSpace(input.Message),
				"requestedSchema": schema,
			}
			if callID := toolCallIDFromContext(ctx); callID != "" {
				params["toolCallId"] = callID
			}
			endAction := sess.beginAction(ctx, func() {
				s.notifyState(sess.id, "requires_action")
			})
			result, rpcErr := s.request(ctx, "elicitation/create", params)
			endAction(ctx.Err() == nil, func() {
				s.notifyState(sess.id, "running")
			})
			if rpcErr != nil {
				if ctxErr := ctx.Err(); ctxErr != nil {
					// Cancellation is a normal outcome the model should see.
					return askUserResult{Action: elicitationCancel, Error: ctxErr.Error()}, nil //nolint:nilerr // a canceled question is a tool result, not a run failure
				}
				return askUserResult{Action: elicitationCancel, Error: "the client could not answer the question"}, nil //nolint:nilerr // declined questions are reported to the model
			}
			response, err := decodeElicitationResponse(result)
			if err != nil {
				return askUserResult{Action: elicitationCancel, Error: "the client returned an invalid answer"}, nil //nolint:nilerr // a malformed answer is a tool result, not a run failure
			}
			switch response.Action {
			case elicitationAccept:
				return askUserResult{Action: elicitationAccept, Answers: response.Content}, nil
			case elicitationDecline, elicitationCancel:
				return askUserResult{Action: response.Action}, nil
			default:
				// ACP requires unknown actions to be handled as cancel.
				return askUserResult{Action: elicitationCancel}, nil
			}
		},
	})
	if err != nil {
		return nil, err
	}
	return &toolCallContextTool{Tool: base}, nil
}

// askUserSchema builds the restricted flat form schema ACP clients accept.
func askUserSchema(input askUserInput) (map[string]any, error) {
	if strings.TrimSpace(input.Message) == "" {
		return nil, fmt.Errorf("ask_user: message cannot be empty")
	}
	if len(input.Questions) == 0 {
		return nil, fmt.Errorf("ask_user: at least one question is required")
	}
	properties := make(map[string]any, len(input.Questions))
	required := make([]string, 0, len(input.Questions))
	seen := make(map[string]struct{}, len(input.Questions))
	for index, question := range input.Questions {
		id := strings.TrimSpace(question.ID)
		if id == "" {
			return nil, fmt.Errorf("ask_user: questions[%d]: id is required", index)
		}
		if _, duplicate := seen[id]; duplicate {
			return nil, fmt.Errorf("ask_user: questions[%d]: duplicate id %q", index, id)
		}
		seen[id] = struct{}{}
		label := strings.TrimSpace(question.Question)
		if label == "" {
			return nil, fmt.Errorf("ask_user: questions[%d]: question is required", index)
		}

		property := map[string]any{"title": label}
		switch question.Type {
		case "", "text":
			property["type"] = "string"
		case "select":
			options, err := questionOptions(index, question.Options)
			if err != nil {
				return nil, err
			}
			property["type"] = "string"
			property["enum"] = options
		case "multi_select":
			options, err := questionOptions(index, question.Options)
			if err != nil {
				return nil, err
			}
			property["type"] = "array"
			property["items"] = map[string]any{"type": "string", "enum": options}
		case "boolean":
			property["type"] = "boolean"
		case "number":
			property["type"] = "number"
		default:
			return nil, fmt.Errorf("ask_user: questions[%d]: unsupported type %q", index, question.Type)
		}
		properties[id] = property
		if question.Required {
			required = append(required, id)
		}
	}
	schema := map[string]any{
		"type":       "object",
		"properties": properties,
	}
	if len(required) > 0 {
		schema["required"] = required
	}
	return schema, nil
}

func questionOptions(index int, options []string) ([]string, error) {
	if len(options) == 0 {
		return nil, fmt.Errorf("ask_user: questions[%d]: options are required for this type", index)
	}
	values := make([]string, 0, len(options))
	for optionIndex, option := range options {
		option = strings.TrimSpace(option)
		if option == "" {
			return nil, fmt.Errorf("ask_user: questions[%d].options[%d] is empty", index, optionIndex)
		}
		values = append(values, option)
	}
	return values, nil
}

// mcpElicitationHandler bridges a session MCP client's input requests to ACP
// form or URL elicitation according to the client's advertised capabilities.
// Unsupported modes decline without interrupting the turn.
func (s *Server) mcpElicitationHandler(sessionID string) mcp.ElicitationHandler {
	return func(ctx context.Context, request mcp.Elicitation) (mcp.ElicitationResponse, error) {
		message := strings.TrimSpace(request.Message)
		if message == "" {
			message = "The MCP server requests input."
		}

		var params map[string]any
		switch request.Mode {
		case mcp.ElicitationForm:
			if !s.formElicitation.Load() {
				return mcp.ElicitationResponse{Action: mcp.ElicitationDecline}, nil
			}
			schema := request.RequestedSchema
			if schema == nil {
				schema = map[string]any{"type": "object", "properties": map[string]any{}}
			}
			params = map[string]any{
				"sessionId":       sessionID,
				"mode":            elicitationModeForm,
				"message":         message,
				"requestedSchema": schema,
			}
		case mcp.ElicitationURL:
			if !s.urlElicitation.Load() {
				return mcp.ElicitationResponse{Action: mcp.ElicitationDecline}, nil
			}
			targetURL, elicitationID, ok := validURLElicitation(request.URL, request.ElicitationID)
			if !ok {
				return mcp.ElicitationResponse{Action: mcp.ElicitationDecline}, nil
			}
			params = map[string]any{
				"sessionId":     sessionID,
				"mode":          elicitationModeURL,
				"message":       message,
				"url":           targetURL,
				"elicitationId": elicitationID,
			}
		default:
			return mcp.ElicitationResponse{Action: mcp.ElicitationDecline}, nil
		}

		if callID := toolCallIDFromContext(ctx); callID != "" {
			params["toolCallId"] = callID
		}
		var endAction func(bool, func())
		if sess := s.lookupSession(sessionID); sess != nil {
			endAction = sess.beginAction(ctx, func() {
				s.notifyState(sessionID, "requires_action")
			})
		}
		result, rpcErr := s.request(ctx, "elicitation/create", params)
		if endAction != nil {
			endAction(ctx.Err() == nil, func() {
				s.notifyState(sessionID, "running")
			})
		}
		if rpcErr != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return mcp.ElicitationResponse{}, ctxErr
			}
			return mcp.ElicitationResponse{Action: mcp.ElicitationDecline}, nil //nolint:nilerr // an unanswered request declines the MCP input
		}
		response, err := decodeElicitationResponse(result)
		if err != nil {
			return mcp.ElicitationResponse{Action: mcp.ElicitationDecline}, nil //nolint:nilerr // a malformed answer declines the MCP input
		}
		switch response.Action {
		case elicitationAccept:
			accepted := mcp.ElicitationResponse{Action: mcp.ElicitationAccept}
			if request.Mode == mcp.ElicitationForm {
				accepted.Content = response.Content
			}
			return accepted, nil
		case elicitationDecline:
			return mcp.ElicitationResponse{Action: mcp.ElicitationDecline}, nil
		default:
			// Cancel and unknown actions both stop the MCP request cleanly.
			return mcp.ElicitationResponse{Action: mcp.ElicitationCancel}, nil
		}
	}
}

func validURLElicitation(rawURL, rawID string) (targetURL, elicitationID string, ok bool) {
	targetURL = strings.TrimSpace(rawURL)
	elicitationID = strings.TrimSpace(rawID)
	if targetURL == "" || elicitationID == "" {
		return "", "", false
	}
	parsed, err := url.Parse(targetURL)
	if err != nil || parsed.Host == "" {
		return "", "", false
	}
	switch strings.ToLower(parsed.Scheme) {
	case "http", "https":
		return targetURL, elicitationID, true
	default:
		return "", "", false
	}
}

type elicitationResponse struct {
	Action  string         `json:"action"`
	Content map[string]any `json:"content"`
}

// decodeElicitationResponse parses a client elicitation result while keeping
// exact JSON numeric representations (via json.Number) and rejecting trailing
// tokens.
func decodeElicitationResponse(raw json.RawMessage) (elicitationResponse, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var response elicitationResponse
	if err := dec.Decode(&response); err != nil {
		return elicitationResponse{}, err
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return elicitationResponse{}, errors.New("trailing data in elicitation response")
	}
	return response, nil
}

// setClientCapabilities records the capabilities that gate optional ACP
// features. ACP requires capability objects to be explicitly present and
// non-null.
func (s *Server) setClientCapabilities(raw json.RawMessage) {
	var capabilities struct {
		Elicitation struct {
			Form json.RawMessage `json:"form"`
			URL  json.RawMessage `json:"url"`
		} `json:"elicitation"`
	}
	if len(raw) == 0 || string(raw) == "null" {
		s.formElicitation.Store(false)
		s.urlElicitation.Store(false)
		return
	}
	if err := json.Unmarshal(raw, &capabilities); err != nil {
		s.formElicitation.Store(false)
		s.urlElicitation.Store(false)
		return
	}
	s.formElicitation.Store(capabilityObjectEnabled(capabilities.Elicitation.Form))
	s.urlElicitation.Store(capabilityObjectEnabled(capabilities.Elicitation.URL))
}

// capabilityObjectEnabled accepts only an explicit capability object or true.
// False, null, missing, and malformed values stay disabled.
func capabilityObjectEnabled(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return false
	}
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		return false
	}
	switch value := value.(type) {
	case bool:
		return value
	case map[string]any:
		return true
	default:
		return false
	}
}
