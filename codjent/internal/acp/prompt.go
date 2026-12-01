package acp

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/ijaidev/gojent/codjent/internal/app"
	"github.com/ijaidev/gojent/core/llm"
)

func (s *Server) prompt(ctx context.Context, raw json.RawMessage) (any, *rpcError) {
	var params promptParams
	if err := decodeParams(raw, &params); err != nil {
		return nil, err
	}
	sess, rpcErr := s.session(params.SessionID)
	if rpcErr != nil {
		return nil, rpcErr
	}
	if len(params.Prompt) == 0 {
		return nil, invalidParams("prompt must not be empty")
	}
	key := ""
	if params.IdempotencyKey != nil {
		key = *params.IdempotencyKey
		if key == "" || len(key) > 255 {
			return nil, invalidParams("idempotencyKey must be 1 to 255 characters")
		}
		if messageID, ok := sess.lookupIdempotent(key); ok {
			return map[string]any{"messageId": messageID}, nil
		}
	}

	content, attachments, rpcErr := parsePrompt(params.Prompt)
	if rpcErr != nil {
		return nil, rpcErr
	}

	run, err := s.service.StartMessageWith(ctx, sess.id, app.StartMessageInput{
		Content:     content,
		Attachments: attachments,
	})
	if err != nil {
		return nil, mapAppError(err, sess.id)
	}

	messageID := "user-" + run.ID
	if key != "" {
		sess.rememberIdempotent(key, messageID)
	}
	sess.setActive(run.ID)

	s.notify("session/update", map[string]any{
		"sessionId": sess.id,
		"update": map[string]any{
			"sessionUpdate": "state_update",
			"state":         "running",
		},
	})
	s.notify("session/update", map[string]any{
		"sessionId": sess.id,
		"update": map[string]any{
			"sessionUpdate": "user_message",
			"messageId":     messageID,
			"content":       params.Prompt,
		},
	})

	go s.streamRun(ctx, sess, run.ID)
	return map[string]any{"messageId": messageID}, nil
}

func parsePrompt(blocks []json.RawMessage) (string, []app.AttachmentInput, *rpcError) {
	var content strings.Builder
	attachments := make([]app.AttachmentInput, 0)
	for index, raw := range blocks {
		var block contentBlock
		if err := json.Unmarshal(raw, &block); err != nil {
			return "", nil, invalidParams("prompt[%d]: invalid content block", index)
		}
		switch block.Type {
		case "text":
			content.WriteString(block.Text)
		case "image":
			attachment, rpcErr := imageAttachment(index, block.MIMEType, block.Data)
			if rpcErr != nil {
				return "", nil, rpcErr
			}
			attachments = append(attachments, attachment)
		case "resource":
			text, attachment, rpcErr := embeddedResourceContent(index, block.Resource)
			if rpcErr != nil {
				return "", nil, rpcErr
			}
			if text != "" {
				if content.Len() > 0 {
					content.WriteString("\n\n")
				}
				content.WriteString(text)
			}
			if attachment != nil {
				attachments = append(attachments, *attachment)
			}
		case "resource_link":
			if strings.TrimSpace(block.URI) == "" {
				return "", nil, invalidParams("prompt[%d]: resource_link uri is required", index)
			}
			name := strings.TrimSpace(block.Name)
			if name == "" {
				name = block.URI
			}
			if content.Len() > 0 {
				content.WriteString("\n\n")
			}
			fmt.Fprintf(&content, "[Resource link: %s](%s)", name, block.URI)
		default:
			return "", nil, invalidParams("prompt[%d]: unsupported content type %q", index, block.Type)
		}
	}
	if strings.TrimSpace(content.String()) == "" && len(attachments) == 0 {
		return "", nil, invalidParams("prompt must contain text, an image, or embedded content")
	}
	return content.String(), attachments, nil
}

func imageAttachment(index int, mimeType, encoded string) (app.AttachmentInput, *rpcError) {
	mimeType = strings.ToLower(strings.TrimSpace(mimeType))
	switch mimeType {
	case "image/png", "image/jpeg", "image/webp":
	default:
		return app.AttachmentInput{}, invalidParams(
			"prompt[%d]: image MIME type must be image/png, image/jpeg, or image/webp", index)
	}
	data, err := decodeBase64(encoded)
	if err != nil {
		return app.AttachmentInput{}, invalidParams("prompt[%d]: image data is not valid base64", index)
	}
	return app.AttachmentInput{
		Filename: "image" + imageExtension(mimeType),
		MIMEType: mimeType,
		Data:     data,
	}, nil
}

func embeddedResourceContent(index int, resource *embeddedResource) (string, *app.AttachmentInput, *rpcError) {
	if resource == nil {
		return "", nil, invalidParams("prompt[%d]: resource is required", index)
	}
	if strings.TrimSpace(resource.URI) == "" {
		return "", nil, invalidParams("prompt[%d]: resource uri is required", index)
	}
	if resource.Text != "" {
		return fmt.Sprintf("[Embedded resource: %s]\n%s", resource.URI, resource.Text), nil, nil
	}
	if resource.Blob == "" {
		return "", nil, invalidParams("prompt[%d]: resource must contain text or blob data", index)
	}
	data, err := decodeBase64(resource.Blob)
	if err != nil {
		return "", nil, invalidParams("prompt[%d]: resource blob is not valid base64", index)
	}
	mimeType := strings.ToLower(strings.TrimSpace(resource.MIMEType))
	if strings.HasPrefix(mimeType, "text/") {
		return fmt.Sprintf("[Embedded resource: %s]\n%s", resource.URI, string(data)), nil, nil
	}
	attachment, rpcErr := imageAttachment(index, mimeType, resource.Blob)
	if rpcErr != nil {
		return "", nil, rpcErr
	}
	return "", &attachment, nil
}

func decodeBase64(value string) ([]byte, error) {
	value = strings.TrimSpace(value)
	if decoded, err := base64.StdEncoding.DecodeString(value); err == nil {
		return decoded, nil
	}
	return base64.RawStdEncoding.DecodeString(value)
}

func imageExtension(mimeType string) string {
	switch mimeType {
	case "image/png":
		return ".png"
	case "image/jpeg":
		return ".jpg"
	case "image/webp":
		return ".webp"
	default:
		return ""
	}
}

func (s *Server) streamRun(ctx context.Context, sess *session, runID string) {
	defer sess.clearActive(runID)

	backlog, live, cancel, err := s.service.Subscribe(runID, 0)
	if err != nil {
		s.notifyIdle(sess.id, "error", err.Error(), nil)
		return
	}
	defer cancel()

	state := runStreamState{
		server:        s,
		sess:          sess,
		sessionID:     sess.id,
		runID:         runID,
		assistantID:   "assistant-" + runID,
		thoughtID:     "thought-" + runID,
		contextWindow: 0,
	}
	for _, event := range backlog {
		if state.handle(event) {
			return
		}
	}
	for {
		select {
		case <-ctx.Done():
			return
		case event, ok := <-live:
			if !ok {
				state.fail("run event stream closed")
				return
			}
			if state.handle(event) {
				return
			}
		}
	}
}

type runStreamState struct {
	server        *Server
	sess          *session
	sessionID     string
	runID         string
	assistantID   string
	thoughtID     string
	contextWindow int
	lastUsage     llm.Usage
}

// handle applies one app event. It reports whether the run reached its terminal
// event.
func (s *runStreamState) handle(event app.Event) bool {
	switch event.Type {
	case app.EventRunStarted:
		// running was already announced when the prompt was accepted.
	case app.EventTextDelta:
		delta, ok := event.Data.(app.TextDeltaEvent)
		if !ok || delta.Text == "" {
			return false
		}
		s.server.notify("session/update", map[string]any{
			"sessionId": s.sessionID,
			"update": map[string]any{
				"sessionUpdate": "agent_message_chunk",
				"messageId":     messageIDFor(s.assistantID, delta.Step),
				"content": map[string]any{
					"type": "text",
					"text": delta.Text,
				},
			},
		})
	case app.EventThinkingDelta:
		delta, ok := event.Data.(app.ThinkingDeltaEvent)
		if !ok || delta.Text == "" {
			return false
		}
		s.server.notify("session/update", map[string]any{
			"sessionId": s.sessionID,
			"update": map[string]any{
				"sessionUpdate": "agent_thought_chunk",
				"messageId":     messageIDFor(s.thoughtID, delta.Step),
				"content": map[string]any{
					"type": "text",
					"text": delta.Text,
				},
			},
		})
	case app.EventToolCall:
		call, ok := event.Data.(app.ToolCallEvent)
		if !ok {
			return false
		}
		s.toolCall(call, "pending")
		s.toolCall(call, "in_progress")
	case app.EventToolResult:
		result, ok := event.Data.(app.ToolResultEvent)
		if !ok {
			return false
		}
		s.toolResult(result)
	case app.EventApprovalRequired:
		approval, ok := event.Data.(app.ApprovalRequiredEvent)
		if !ok {
			return false
		}
		// ACP permission prompts arrive in a later ticket. Until then, deny
		// rather than leave the run waiting forever. A rejection is a normal
		// tool failure, not a failed turn.
		_ = s.server.service.ResolveApproval(s.runID, approval.Approval.ID, app.ApprovalDecision{
			Allow: false,
			Note:  "ACP permission requests are not supported yet",
		})
	case app.EventUsage:
		usage, ok := event.Data.(app.UsageEvent)
		if !ok {
			return false
		}
		s.lastUsage = usage.Usage
		s.contextWindow = usage.ContextWindow
		s.usage(usage)
	case app.EventRunCompleted:
		completed, ok := event.Data.(app.RunCompletedEvent)
		if !ok {
			completed = app.RunCompletedEvent{}
		}
		s.lastUsage = completed.Usage
		s.sess.clearActive(s.runID)
		s.server.notifyIdle(s.sessionID, stopReason(completed.FinishReason), "", &completed.Usage)
		return true
	case app.EventRunCanceled:
		s.sess.clearActive(s.runID)
		s.server.notifyIdle(s.sessionID, "cancelled", "", s.usagePointer()) //nolint:misspell // ACP defines the British spelling.
		return true
	case app.EventRunFailed:
		failed, ok := event.Data.(app.RunFailedEvent)
		message := "run failed"
		if ok && failed.Error != "" {
			message = failed.Error
		}
		s.sess.clearActive(s.runID)
		s.server.notifyIdle(s.sessionID, "error", message, s.usagePointer())
		return true
	}
	return false
}

func (s *runStreamState) usagePointer() *llm.Usage {
	if s.lastUsage.TotalTokens == 0 && s.lastUsage.PromptTokens == 0 && s.lastUsage.CompletionTokens == 0 {
		return nil
	}
	usage := s.lastUsage
	return &usage
}

func (s *runStreamState) toolCall(call app.ToolCallEvent, status string) {
	if call.ID == "" {
		return
	}
	sessionUpdate := "tool_call_update"
	if status == "pending" {
		sessionUpdate = "tool_call"
	}
	update := map[string]any{
		"sessionUpdate": sessionUpdate,
		"toolCallId":    call.ID,
		"title":         toolTitle(call.Name),
		"name":          call.Name,
		"kind":          toolKind(call.Name),
		"status":        status,
	}
	if status == "pending" && call.Arguments != "" {
		var raw any
		if err := json.Unmarshal([]byte(call.Arguments), &raw); err == nil {
			update["rawInput"] = raw
		}
	}
	s.server.notify("session/update", map[string]any{
		"sessionId": s.sessionID,
		"update":    update,
	})
}

func (s *runStreamState) toolResult(result app.ToolResultEvent) {
	if result.ID == "" {
		return
	}
	update := map[string]any{
		"sessionUpdate": "tool_call_update",
		"toolCallId":    result.ID,
		"status":        "completed",
	}
	text := result.Output
	if result.Error != "" {
		update["status"] = "failed"
		text = result.Error
	} else if result.Skipped {
		update["status"] = "cancelled" //nolint:misspell // ACP defines the British spelling.
	}
	if text != "" {
		update["content"] = []any{map[string]any{
			"type": "content",
			"content": map[string]any{
				"type": "text",
				"text": text,
			},
		}}
		update["rawOutput"] = text
	}
	s.server.notify("session/update", map[string]any{
		"sessionId": s.sessionID,
		"update":    update,
	})
}

func (s *runStreamState) usage(event app.UsageEvent) {
	used, size := usageCounts(event.Usage, event.ContextWindow)
	if used <= 0 {
		return
	}
	s.server.notify("session/update", map[string]any{
		"sessionId": s.sessionID,
		"update": map[string]any{
			"sessionUpdate": "usage_update",
			"used":          used,
			"size":          size,
		},
	})
}

func (s *runStreamState) fail(message string) {
	s.sess.clearActive(s.runID)
	s.server.notifyIdle(s.sessionID, "error", message, s.usagePointer())
}

func usageCounts(usage llm.Usage, contextWindow int) (used, size int) {
	used = usage.PromptTokens + usage.CompletionTokens
	if used <= 0 {
		used = usage.TotalTokens
	}
	size = contextWindow
	if size <= 0 {
		size = used
	}
	if size < used {
		size = used
	}
	return used, size
}

func messageIDFor(base string, step int) string {
	return fmt.Sprintf("%s-%d", base, step)
}

func stopReason(reason llm.FinishReason) string {
	switch reason {
	case llm.FinishReasonLength:
		return "max_tokens"
	case llm.FinishReasonContentFilter:
		return "refusal"
	default:
		return "end_turn"
	}
}

func toolKind(name string) string {
	switch name {
	case "read_file", "list_files":
		return "read"
	case "glob_files", "grep_files":
		return "search"
	case "write_file", "edit_file":
		return "edit"
	case "execute_command", "kill_process", "process_status", "read_process_output", "wait_process":
		return "execute"
	default:
		return "other"
	}
}

func toolTitle(name string) string {
	switch name {
	case "read_file":
		return "Read file"
	case "write_file":
		return "Write file"
	case "edit_file":
		return "Edit file"
	case "list_files":
		return "List files"
	case "glob_files":
		return "Find files"
	case "grep_files":
		return "Search files"
	case "execute_command":
		return "Run command"
	case "kill_process":
		return "Stop process"
	case "process_status":
		return "Inspect process"
	case "read_process_output":
		return "Read process output"
	case "wait_process":
		return "Wait for process"
	default:
		if name == "" {
			return "Tool call"
		}
		return "Run " + name
	}
}

func (s *Server) notifyIdle(sessionID, reason, message string, usage *llm.Usage) {
	update := map[string]any{
		"sessionUpdate": "state_update",
		"state":         "idle",
		"stopReason":    reason,
	}
	if usage != nil {
		update["usage"] = usageObject(*usage)
	}
	if reason == "error" && message != "" {
		update["error"] = map[string]any{
			"code":    codeInternalError,
			"message": message,
		}
	}
	s.notify("session/update", map[string]any{
		"sessionId": sessionID,
		"update":    update,
	})
}

func usageObject(usage llm.Usage) map[string]any {
	total := usage.TotalTokens
	if total == 0 {
		total = usage.PromptTokens + usage.CompletionTokens
	}
	object := map[string]any{
		"inputTokens":  usage.PromptTokens,
		"outputTokens": usage.CompletionTokens,
		"totalTokens":  total,
	}
	if usage.ReasoningTokens > 0 {
		object["thoughtTokens"] = usage.ReasoningTokens
	}
	if usage.CachedTokens > 0 {
		object["cachedReadTokens"] = usage.CachedTokens
	}
	return object
}
