package openai

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/ijaidev/gojent/core/llm"
	sdk "github.com/openai/openai-go"
	"github.com/openai/openai-go/packages/respjson"
)

// canonicalResponse converts one non-streaming Chat Completions response into
// canonical form.
func (m *ChatCompletionModel) canonicalResponse(completion *sdk.ChatCompletion) (*llm.Response, error) {
	if completion == nil {
		return nil, fmt.Errorf("%w: nil response", llm.ErrInvalidMessage)
	}
	if len(completion.Choices) == 0 {
		return nil, fmt.Errorf("%w: response contains no choices", llm.ErrInvalidMessage)
	}

	choice := completion.Choices[0]
	parts, err := canonicalChatParts(&choice.Message)
	if err != nil {
		return nil, err
	}
	if len(parts) == 0 {
		return nil, fmt.Errorf("openai: response contains no content: %w", llm.ErrInvalidMessage)
	}

	finish, status := mapChatFinishReason(choice.FinishReason)
	modelID := completion.Model
	if modelID == "" {
		modelID = m.modelID
	}
	message := llm.Message{
		Role:    llm.RoleAssistant,
		Content: parts,
		Status:  status,
	}
	if err := message.Validate(); err != nil {
		return nil, err
	}

	return &llm.Response{
		ID:              completion.ID,
		Model:           modelID,
		Message:         message,
		Status:          status,
		FinishReason:    finish,
		RawFinishReason: choice.FinishReason,
		Usage:           chatUsage(completion.Usage),
	}, nil
}

func canonicalChatParts(message *sdk.ChatCompletionMessage) ([]llm.Part, error) {
	if message == nil {
		return nil, fmt.Errorf("%w: nil message", llm.ErrInvalidMessage)
	}

	parts := make([]llm.Part, 0, 2+len(message.ToolCalls))
	if reasoning := extractChatReasoning(message.JSON.ExtraFields); reasoning != "" {
		parts = append(parts, llm.NewReasoningPart(reasoning))
	}
	if message.Content != "" {
		parts = append(parts, llm.NewTextPart(message.Content))
	}
	if message.Refusal != "" {
		parts = append(parts, llm.NewRefusalPart(message.Refusal))
	}
	for index := range message.ToolCalls {
		call := &message.ToolCalls[index]
		if call.ID == "" {
			return nil, fmt.Errorf("%w: tool call %d has no id", llm.ErrInvalidToolCall, index)
		}
		if call.Function.Name == "" {
			return nil, fmt.Errorf("%w: tool call %d has no name", llm.ErrInvalidToolCall, index)
		}
		input, err := canonicalArguments(call.Function.Arguments)
		if err != nil {
			return nil, fmt.Errorf("tool call %d: %w", index, err)
		}
		parts = append(parts, llm.NewToolCallPart(llm.ToolCall{
			CallID: call.ID,
			Name:   call.Function.Name,
			Input:  input,
		}))
	}
	return parts, nil
}

func mapChatFinishReason(reason string) (llm.FinishReason, llm.MessageStatus) {
	switch reason {
	case "", "stop":
		return llm.FinishReasonStop, llm.MessageStatusCompleted
	case "length":
		return llm.FinishReasonLength, llm.MessageStatusIncomplete
	case "tool_calls", "function_call":
		return llm.FinishReasonTool, llm.MessageStatusCompleted
	case "content_filter":
		return llm.FinishReasonContentFilter, llm.MessageStatusIncomplete
	default:
		return llm.FinishReason(strings.ToLower(reason)), llm.MessageStatusIncomplete
	}
}

func chatUsage(usage sdk.CompletionUsage) llm.Usage {
	return llm.Usage{
		PromptTokens:     int(usage.PromptTokens),
		CompletionTokens: int(usage.CompletionTokens),
		TotalTokens:      int(usage.TotalTokens),
		ReasoningTokens:  int(usage.CompletionTokensDetails.ReasoningTokens),
		CachedTokens:     int(usage.PromptTokensDetails.CachedTokens),
	}
}

// extractChatReasoning extracts non-standard reasoning text from OpenAI-compatible
// ExtraFields using precedence: reasoning_content > reasoning > reasoning_details.
func extractChatReasoning(extra map[string]respjson.Field) string {
	for _, key := range []string{"reasoning_content", "reasoning"} {
		if field, ok := extra[key]; ok {
			raw := field.Raw()
			if raw == "" || raw == respjson.Null {
				continue
			}
			var text string
			if err := json.Unmarshal([]byte(raw), &text); err == nil && text != "" {
				return text
			}
		}
	}
	if field, ok := extra["reasoning_details"]; ok {
		raw := field.Raw()
		if raw != "" && raw != respjson.Null {
			if text := extractReasoningDetails(raw); text != "" {
				return text
			}
		}
	}
	return ""
}

func extractReasoningDetails(raw string) string {
	var single string
	if err := json.Unmarshal([]byte(raw), &single); err == nil {
		return single
	}
	var items []json.RawMessage
	if err := json.Unmarshal([]byte(raw), &items); err != nil {
		return ""
	}
	var out strings.Builder
	for _, item := range items {
		var text string
		if err := json.Unmarshal(item, &text); err == nil {
			out.WriteString(text)
			continue
		}
		var detail struct {
			Text    string `json:"text"`
			Summary string `json:"summary"`
		}
		if err := json.Unmarshal(item, &detail); err != nil {
			continue
		}
		if detail.Text != "" {
			out.WriteString(detail.Text)
		} else if detail.Summary != "" {
			out.WriteString(detail.Summary)
		}
	}
	return out.String()
}
