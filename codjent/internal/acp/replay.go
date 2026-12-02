package acp

import (
	"encoding/base64"
	"strings"

	"github.com/ijaidev/gojent/codjent/internal/app"
	"github.com/ijaidev/gojent/core/llm"
)

// replayTranscript reports retained history for a session/resume request. Each
// message is rebuilt from canonical parts; assistant text and reasoning use the
// same chunk updates as live delivery so clients can reuse their transcript
// projection. Results are folded into their tool calls so every replayed call
// ends in a final status.
func (s *Server) replayTranscript(sess *session, messages []*app.Message) {
	results := toolResultsByCall(messages)
	for _, message := range messages {
		if message == nil {
			continue
		}
		switch message.Payload.Role {
		case llm.RoleUser:
			s.replayUserMessage(sess.id, message)
		case llm.RoleAssistant:
			s.replayAssistantMessage(sess, message, results)
		}
	}
	s.notify("session/update", map[string]any{
		"sessionId": sess.id,
		"update": map[string]any{
			"sessionUpdate": "replay_complete",
		},
	})
}

func (s *Server) replayUserMessage(sessionID string, message *app.Message) {
	content := replayUserContent(message.Payload.Content)
	if len(content) == 0 {
		return
	}
	s.notify("session/update", map[string]any{
		"sessionId": sessionID,
		"update": map[string]any{
			"sessionUpdate": "user_message",
			"messageId":     message.ID,
			"content":       content,
		},
	})
}

func (s *Server) replayAssistantMessage(sess *session, message *app.Message, results map[string]llm.ToolResult) {
	if reasoning := replayReasoning(message.Payload.Content); reasoning != "" {
		messageID := message.ID + ":thought"
		s.replayChunks(sess.id, "agent_thought", "agent_thought_chunk", messageID, reasoning)
	}
	if text := replayText(message.Payload.Content); text != "" {
		s.replayChunks(sess.id, "agent_message", "agent_message_chunk", message.ID, text)
	}
	for _, part := range message.Payload.Content {
		call, ok := part.(*llm.ToolCallPart)
		if !ok || call.EffectiveKind() == llm.ToolKindServer {
			continue
		}
		s.replayToolCall(sess, call, results[call.CallID])
	}
}

// replayChunks initializes a whole message and then appends its content as one
// chunk. ACP requires the empty message update before chunks under the same ID.
func (s *Server) replayChunks(sessionID, dispatch, chunk, messageID, text string) {
	s.notify("session/update", map[string]any{
		"sessionId": sessionID,
		"update": map[string]any{
			"sessionUpdate": dispatch,
			"messageId":     messageID,
			"content":       []map[string]any{},
		},
	})
	s.notify("session/update", map[string]any{
		"sessionId": sessionID,
		"update": map[string]any{
			"sessionUpdate": chunk,
			"messageId":     messageID,
			"content": map[string]any{
				"type": "text",
				"text": text,
			},
		},
	})
}

func (s *Server) replayToolCall(sess *session, call *llm.ToolCallPart, result llm.ToolResult) {
	status := "completed"
	text := ""
	if result.CallID == "" {
		status = "failed"
		text = "No result was recorded."
	} else {
		text = replayContentText(result.Content)
		switch result.Status {
		case llm.ToolStatusError, llm.ToolStatusIncomplete, llm.ToolStatusDenied, llm.ToolStatusInputRequired:
			status = "failed"
		}
	}

	update := sess.toolCallFields(call.CallID, call.Name, string(call.Input), status, nil)
	update["sessionUpdate"] = "tool_call"
	if text != "" {
		update["content"] = []map[string]any{{
			"type": "content",
			"content": map[string]any{
				"type": "text",
				"text": text,
			},
		}}
		update["rawOutput"] = text
	}
	s.notify("session/update", map[string]any{
		"sessionId": sess.id,
		"update":    update,
	})
}

func toolResultsByCall(messages []*app.Message) map[string]llm.ToolResult {
	results := make(map[string]llm.ToolResult)
	for _, message := range messages {
		if message == nil {
			continue
		}
		for _, part := range message.Payload.Content {
			result, ok := part.(*llm.ToolResultPart)
			if !ok || result.CallID == "" {
				continue
			}
			results[result.CallID] = result.ToolResult
		}
	}
	return results
}

func replayUserContent(parts []llm.Part) []map[string]any {
	content := make([]map[string]any, 0, len(parts))
	for _, part := range parts {
		switch typed := part.(type) {
		case *llm.TextPart:
			if typed.Text != "" {
				content = append(content, map[string]any{"type": "text", "text": typed.Text})
			}
		case *llm.FilePart:
			if strings.HasPrefix(typed.MIMEType, "image/") && len(typed.Data) > 0 {
				content = append(content, map[string]any{
					"type":     "image",
					"mimeType": typed.MIMEType,
					"data":     base64.StdEncoding.EncodeToString(typed.Data),
				})
				continue
			}
			if typed.URL != "" {
				content = append(content, map[string]any{
					"type": "resource_link",
					"uri":  typed.URL,
					"name": typed.Filename,
				})
				continue
			}
			if typed.Filename != "" {
				content = append(content, map[string]any{
					"type": "text",
					"text": "[File: " + typed.Filename + "]",
				})
			}
		}
	}
	return content
}

func replayReasoning(parts []llm.Part) string {
	var segments []string
	for _, part := range parts {
		reasoning, ok := part.(*llm.ReasoningPart)
		if !ok {
			continue
		}
		if reasoning.Text != "" {
			segments = append(segments, reasoning.Text)
		}
		for _, summary := range reasoning.Summary {
			if summary != "" {
				segments = append(segments, summary)
			}
		}
	}
	return strings.Join(segments, "\n")
}

func replayText(parts []llm.Part) string {
	var segments []string
	for _, part := range parts {
		switch typed := part.(type) {
		case *llm.TextPart:
			if typed.Text != "" {
				segments = append(segments, typed.Text)
			}
		case *llm.RefusalPart:
			if typed.Text != "" {
				segments = append(segments, typed.Text)
			}
		}
	}
	return strings.Join(segments, "\n")
}

func replayContentText(parts []llm.Part) string {
	var segments []string
	for _, part := range parts {
		if text, ok := part.(*llm.TextPart); ok && text.Text != "" {
			segments = append(segments, text.Text)
		}
	}
	return strings.Join(segments, "\n")
}

// notifyIdleSnapshot reports a resumed session's current foreground state.
func (s *Server) notifyIdleSnapshot(sessionID string) {
	s.notify("session/update", map[string]any{
		"sessionId": sessionID,
		"update": map[string]any{
			"sessionUpdate": "state_update",
			"state":         "idle",
		},
	})
}
