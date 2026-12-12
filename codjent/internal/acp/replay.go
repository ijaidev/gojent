package acp

import (
	"context"
	"encoding/base64"
	"sort"
	"strings"

	"github.com/ijaidev/gojent/codjent/internal/app"
	"github.com/ijaidev/gojent/core/llm"
)

type replayedChildThread struct {
	thread   *app.Thread
	messages []*app.Message
}

// replayTranscript reports retained history for a session/resume request. Each
// message is rebuilt from canonical parts; assistant text and reasoning use the
// same chunk updates as live delivery so clients can reuse their transcript
// projection. Results are folded into their tool calls so every replayed call
// ends in a final status. Persisted child subagent threads are announced on
// their immediate parents before any reference or child transcript replay.
func (s *Server) replayTranscript(ctx context.Context, sess *session, messages []*app.Message) {
	descendants := s.loadDescendantThreads(ctx, sess.id)
	announced := make(map[string]bool, len(descendants))
	for _, desc := range descendants {
		announced[desc.thread.ID] = true
		s.emitReplaySubagentUpdate(desc.thread)
	}

	s.replaySessionMessages(sess, "", messages, announced)

	for _, desc := range descendants {
		childSess := newSession(desc.thread, nil)
		s.replaySessionMessages(childSess, desc.thread.ParentThreadID, desc.messages, announced)
	}
}

func (s *Server) replaySessionMessages(sess *session, parentSessionID string, messages []*app.Message, announced map[string]bool) {
	for index, message := range messages {
		if message == nil {
			continue
		}
		switch message.Payload.Role {
		case llm.RoleUser:
			if parentSessionID != "" {
				s.replayChildUserMessage(parentSessionID, sess.id, message)
			} else {
				s.replayUserMessage(sess.id, message)
			}
		case llm.RoleAssistant:
			results := resultsForAssistantMessage(messages, index)
			s.replayAssistantMessage(sess, message, results, announced)
		}
	}
	if parentSessionID == "" && sess.tasks != nil && sess.tasks.hasTasks() {
		s.notifyPlanUpdate(sess)
	}
	s.notify("session/update", map[string]any{
		"sessionId": sess.id,
		"update": map[string]any{
			"sessionUpdate": "replay_complete",
		},
	})
}

func (s *Server) emitReplaySubagentUpdate(child *app.Thread) {
	if child == nil || child.ParentThreadID == "" {
		return
	}
	additionalDirs := child.AdditionalDirs
	if child.SubagentBranch != "" || additionalDirs == nil {
		additionalDirs = []string{}
	}
	update := map[string]any{
		"sessionUpdate":         "subagent_update",
		"sessionId":             child.ID,
		"title":                 child.Title,
		"cwd":                   child.Cwd,
		"additionalDirectories": additionalDirs,
	}
	if child.SubagentDescription != "" {
		update["description"] = child.SubagentDescription
	}
	s.notifySessionUpdate(child.ParentThreadID, update)
}

func (s *Server) loadDescendantThreads(ctx context.Context, rootID string) []replayedChildThread {
	queue := []string{rootID}
	visited := map[string]bool{rootID: true}
	var descendants []replayedChildThread

	for len(queue) > 0 {
		parentID := queue[0]
		queue = queue[1:]

		children, err := s.listChildThreads(ctx, parentID)
		if err != nil {
			s.logger.Printf("session %s: list child threads for %s: %v", rootID, parentID, err)
			continue
		}
		sort.Slice(children, func(i, j int) bool {
			if children[i].CreatedAt.Equal(children[j].CreatedAt) {
				return children[i].ID < children[j].ID
			}
			return children[i].CreatedAt.Before(children[j].CreatedAt)
		})
		for _, child := range children {
			if child == nil || visited[child.ID] {
				continue
			}
			visited[child.ID] = true
			detail, err := s.service.GetThread(ctx, child.ID)
			if err != nil {
				s.logger.Printf("session %s: load child thread %s: %v", rootID, child.ID, err)
				continue
			}
			descendants = append(descendants, replayedChildThread{
				thread:   detail.Thread,
				messages: detail.Messages,
			})
			queue = append(queue, child.ID)
		}
	}
	return descendants
}

func (s *Server) listChildThreads(ctx context.Context, parentID string) ([]*app.Thread, error) {
	var all []*app.Thread
	var cursor *app.ThreadCursor
	for {
		page, err := s.service.ListThreadsFiltered(ctx, app.ThreadFilter{
			ParentThreadID: parentID,
			After:          cursor,
			Limit:          app.MaxThreadPageLimit,
		})
		if err != nil {
			return nil, err
		}
		all = append(all, page.Threads...)
		if page.Next == nil {
			break
		}
		cursor = page.Next
	}
	return all, nil
}

func (s *Server) replayChildUserMessage(parentSessionID, childSessionID string, message *app.Message) {
	content := replayUserContent(message.Payload.Content)
	if len(content) == 0 {
		return
	}
	s.notifySessionUpdate(childSessionID, map[string]any{
		"sessionUpdate":      "session_message",
		"messageId":          message.ID,
		"senderSessionId":    parentSessionID,
		"recipientSessionId": childSessionID,
		"content":            content,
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

func (s *Server) replayAssistantMessage(sess *session, message *app.Message, results map[string]llm.ToolResult, announced map[string]bool) {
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
		s.replayToolCall(sess, call, results[call.CallID], announced)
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

func (s *Server) replayToolCall(sess *session, call *llm.ToolCallPart, result llm.ToolResult, announced map[string]bool) {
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
	update["sessionUpdate"] = "tool_call_update"

	var content []map[string]any
	if isSubagentSessionRefTool(call.Name) && len(announced) > 0 {
		seen := make(map[string]struct{})
		for _, sid := range extractSubagentSessionIDs(text) {
			if !announced[sid] {
				continue
			}
			if _, dup := seen[sid]; dup {
				continue
			}
			seen[sid] = struct{}{}
			content = append(content, map[string]any{
				"type":      "session",
				"sessionId": sid,
			})
		}
	}
	if text != "" {
		content = append(content, map[string]any{
			"type": "content",
			"content": map[string]any{
				"type": "text",
				"text": text,
			},
		})
		update["rawOutput"] = text
	}
	if len(content) > 0 {
		update["content"] = content
	}
	s.notify("session/update", map[string]any{
		"sessionId": sess.id,
		"update":    update,
	})
}

// resultsForAssistantMessage collects tool results belonging to the assistant
// message at assistantIndex by scanning forward until the next assistant
// message. Scoping per invocation prevents reused CallIDs in later prompts
// from overwriting earlier results.
func resultsForAssistantMessage(messages []*app.Message, assistantIndex int) map[string]llm.ToolResult {
	results := make(map[string]llm.ToolResult)
	for i := assistantIndex + 1; i < len(messages); i++ {
		message := messages[i]
		if message == nil {
			continue
		}
		if message.Payload.Role == llm.RoleAssistant {
			break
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
