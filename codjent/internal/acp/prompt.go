package acp

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/ijaidev/gojent/codjent/internal/app"
	codharness "github.com/ijaidev/gojent/codjent/internal/harness"
	"github.com/ijaidev/gojent/core/llm"
	"github.com/ijaidev/gojent/core/tool"
)

func (s *Server) prompt(ctx context.Context, raw json.RawMessage) (any, *rpcError) {
	var params promptParams
	if err := decodeParams(raw, &params); err != nil {
		return nil, err
	}
	if rpcErr := s.rejectIfChildSession(ctx, params.SessionID); rpcErr != nil {
		return nil, rpcErr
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
	}

	content, attachments, rpcErr := parsePrompt(params.Prompt)
	if rpcErr != nil {
		return nil, rpcErr
	}
	if instructions, ok := compactCommand(content); ok {
		if len(attachments) > 0 {
			return nil, invalidParams("/compact accepts text instructions only")
		}
		if key != "" {
			if messageID, ok := sess.lookupIdempotent(key); ok {
				return map[string]any{"messageId": messageID}, nil
			}
		}
		if err := s.service.ReloadProviders(ctx); err != nil {
			return nil, internalError(err)
		}
		result, rpcErr := s.compact(ctx, sess, instructions)
		if rpcErr != nil {
			return nil, rpcErr
		}
		if key != "" {
			if payload, ok := result.(map[string]any); ok {
				if messageID, _ := payload["messageId"].(string); messageID != "" {
					sess.rememberIdempotent(key, messageID)
				}
			}
		}
		return result, nil
	}
	if key != "" {
		if messageID, ok := sess.lookupIdempotent(key); ok {
			return map[string]any{"messageId": messageID}, nil
		}
	}
	if err := s.service.ReloadProviders(ctx); err != nil {
		return nil, internalError(err)
	}

	thread, err := s.service.GetThread(ctx, sess.id)
	if err != nil {
		return nil, mapAppError(err, sess.id)
	}
	planMode := thread.Thread.CollaborationMode == app.CollaborationPlan
	sess.planMode.Store(planMode)
	mcpSnap := sess.buildMCPRunSnapshot(s.service.MCPDeferThreshold())
	instructions := sess.mcpInstructions()
	if mcpSnap != nil && mcpSnap.summaryBlock != "" {
		instructions = append(instructions, mcpSnap.summaryBlock)
	}
	if planMode {
		instructions = append(instructions, planModeInstructions)
	}

	expandedContent, _ := codharness.ExpandSkillPrompt(content, sess.skills)

	permissions := newRunPermissionsWithMCP(planMode, mcpSnap)
	terminals := newRunTerminals()
	startReady := sess.prepareRunStart()
	run, err := s.service.StartMessageWith(ctx, sess.id, app.StartMessageInput{
		Content:      expandedContent,
		Attachments:  attachments,
		Tools:        sess.runTools(mcpSnap),
		Subagents:    sess.subagents,
		Instructions: instructions,
		Skills:       sess.skills,
		Approval: func(ctx context.Context, req app.ToolApprovalRequest) (app.ToolApprovalDecision, error) {
			return s.approveTool(ctx, sess, permissions, req)
		},
		Observer: terminals.observe,
	})
	if err != nil {
		sess.abortRunStart(startReady)
		return nil, mapAppError(err, sess.id)
	}

	messageID := run.MessageID
	if messageID == "" {
		messageID = "user-" + run.ID
	}
	if key != "" {
		sess.rememberIdempotent(key, messageID)
	}
	sess.setActive(run.ID)

	sess.emitRunStarted(run.ID, startReady, func() {
		s.notifyState(sess.id, "running")
	})
	s.notify("session/update", map[string]any{
		"sessionId": sess.id,
		"update": map[string]any{
			"sessionUpdate": "user_message",
			"messageId":     messageID,
			"content":       params.Prompt,
		},
	})
	if run.ThreadTitle != "" && run.ThreadTitle != thread.Thread.Title {
		s.notifySessionUpdate(sess.id, map[string]any{
			"sessionUpdate": "session_info_update",
			"title":         run.ThreadTitle,
			"updatedAt":     run.ThreadUpdatedAt.UTC().Format(time.RFC3339Nano),
		})
	}

	go s.streamRun(ctx, sess, run.ID, permissions, terminals)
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

// runTools is the complete transport-provided tool set for one ACP run: the
// session's task tracker, its subagent tools, its MCP tools (direct or
// deferred), and ask_user when the client supports form elicitation.
func (sess *session) runTools(mcpSnap *mcpRunSnapshot) []tool.Tool {
	subagentTools := sess.subagents.Tools()
	var mcpTools []tool.Tool
	if mcpSnap != nil {
		mcpTools = mcpSnap.tools
	}
	count := len(mcpTools) + len(subagentTools)
	if sess.tasks != nil {
		count += len(sess.tasks.tools)
	}
	if sess.askUser != nil {
		count++
	}
	tools := make([]tool.Tool, 0, count)
	if sess.tasks != nil {
		tools = append(tools, sess.tasks.tools...)
	}
	tools = append(tools, subagentTools...)
	tools = append(tools, mcpTools...)
	if sess.askUser != nil {
		tools = append(tools, sess.askUser)
	}
	return tools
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
	text          streamTextReducer
	thinking      streamTextReducer
	permissions   *runPermissions
	terminals     *runTerminals
	liveTerminals map[string]*terminalStream
}

func (s *Server) streamRun(ctx context.Context, sess *session, runID string, permissions *runPermissions, terminals *runTerminals) {
	defer sess.clearActive(runID)
	if sess.subagentBridge != nil {
		defer sess.subagentBridge.clearSessionCallRefs(sess.id)
	}
	defer terminals.close()

	backlog, live, cancel, err := s.service.Subscribe(runID, 0)
	if err != nil {
		sess.emitRunIdle(runID, func() {
			s.notifyIdle(sess.id, "error", err.Error(), nil)
		})
		return
	}
	defer func() {
		if cancel != nil {
			cancel()
		}
	}()

	state := runStreamState{
		server:        s,
		sess:          sess,
		sessionID:     sess.id,
		runID:         runID,
		assistantID:   "assistant-" + runID,
		thoughtID:     "thought-" + runID,
		contextWindow: 0,
		permissions:   permissions,
		terminals:     terminals,
	}

	var lastEventID int64
	processEvent := func(event app.Event) (done, advanced, gapped bool) {
		if event.ID <= lastEventID {
			return false, false, false
		}
		if event.ID > lastEventID+1 {
			return false, false, true
		}
		lastEventID = event.ID
		return state.handleEvent(event), true, false
	}

	failWithGap := func() {
		// Cancel the underlying app run and wait briefly for it to release
		// thread ownership before reporting idle and clearing activeRunID.
		_ = s.service.CancelRun(runID)
		if cancel != nil {
			cancel()
			cancel = nil
		}
		if _, waitLive, waitCancel, subErr := s.service.Subscribe(runID, math.MaxInt64); subErr == nil {
			timer := time.NewTimer(2 * time.Second)
			defer timer.Stop()
			defer waitCancel()
		waitLoop:
			for {
				select {
				case _, open := <-waitLive:
					if !open {
						break waitLoop
					}
				case <-ctx.Done():
					break waitLoop
				case <-timer.C:
					break waitLoop
				}
			}
		}
		state.fail("run event stream overflowed: missed events")
	}

	reconnect := func() (done, ok bool) {
		emptyClosedRetries := 0
		for {
			if ctx.Err() != nil {
				return true, false
			}
			if cancel != nil {
				cancel()
				cancel = nil
			}
			newBacklog, newLive, newCancel, subErr := s.service.Subscribe(runID, lastEventID)
			if subErr != nil {
				if ctx.Err() != nil {
					return true, false
				}
				state.fail("run event stream closed")
				return false, false
			}
			cancel = newCancel
			live = newLive

			anyNew := false
			for _, event := range newBacklog {
				if ctx.Err() != nil {
					return true, false
				}
				terminal, handled, gapped := processEvent(event)
				if gapped {
					failWithGap()
					return false, false
				}
				if handled {
					anyNew = true
				}
				if terminal {
					state.streamTerminalsAfterRun(ctx)
					return true, true
				}
			}
			select {
			case <-ctx.Done():
				return true, false
			case event, liveOK := <-live:
				if !liveOK {
					if anyNew {
						emptyClosedRetries = 0
						continue
					}
					if emptyClosedRetries == 0 {
						// One re-probe catches a transient overflow between an
						// empty backlog snapshot and reading the live channel.
						emptyClosedRetries++
						continue
					}
					if ctx.Err() != nil {
						return true, false
					}
					state.fail("run event stream closed")
					return false, false
				}
				if ctx.Err() != nil {
					return true, false
				}
				terminal, _, gapped := processEvent(event)
				if gapped {
					failWithGap()
					return false, false
				}
				if terminal {
					state.streamTerminalsAfterRun(ctx)
					return true, true
				}
				return false, true
			default:
				return false, true
			}
		}
	}

	for _, event := range backlog {
		if ctx.Err() != nil {
			return
		}
		terminal, _, gapped := processEvent(event)
		if gapped {
			failWithGap()
			return
		}
		if terminal {
			state.streamTerminalsAfterRun(ctx)
			return
		}
	}
	for {
		// Run events take priority so a tool_call is sent before the terminal
		// anchor and output that its process may already have produced.
		select {
		case <-ctx.Done():
			return
		case event, ok := <-live:
			if !ok {
				done, reconnected := reconnect()
				if done || !reconnected {
					return
				}
				continue
			}
			terminal, _, gapped := processEvent(event)
			if gapped {
				state.fail("run event stream overflowed: missed events")
				return
			}
			if terminal {
				state.streamTerminalsAfterRun(ctx)
				return
			}
			continue
		default:
		}

		select {
		case <-ctx.Done():
			return
		case event, ok := <-live:
			if !ok {
				done, reconnected := reconnect()
				if done || !reconnected {
					return
				}
				continue
			}
			terminal, _, gapped := processEvent(event)
			if gapped {
				state.fail("run event stream overflowed: missed events")
				return
			}
			if terminal {
				state.streamTerminalsAfterRun(ctx)
				return
			}
		case <-terminals.wake:
			state.emitTerminals(terminals.takeAnnounced())
		}
	}
}

// streamTerminalsAfterRun keeps reporting started background or promoted
// processes after the agent turn goes idle. It stops when every process exits,
// the client connection closes, or the terminal tracker is closed.
func (s *runStreamState) streamTerminalsAfterRun(ctx context.Context) {
	s.terminals.finishRun()
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.terminals.done:
			s.emitTerminals(s.terminals.takeAll())
			return
		case <-s.terminals.wake:
			s.emitTerminals(s.terminals.takeAnnounced())
		}
	}
}

// handleEvent flushes causally prior terminal events around one run event.
func (s *runStreamState) handleEvent(event app.Event) bool {
	if isTerminalRunEvent(event.Type) {
		// Every process that already exited queued its exit event before this
		// run event, so deliver those terminal updates before going idle.
		s.emitTerminals(s.terminals.takeAll())
	} else {
		s.emitTerminals(s.terminals.takeAnnounced())
	}
	done := s.handle(event)
	if done {
		return true
	}
	s.emitTerminals(s.terminals.takeAnnounced())
	return false
}

func isTerminalRunEvent(eventType string) bool {
	switch eventType {
	case app.EventRunCompleted, app.EventRunCanceled, app.EventRunFailed:
		return true
	default:
		return false
	}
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
		emitText, replaced := s.text.apply(delta.Step, delta.Index, delta.Text, delta.Replace)
		if emitText == "" {
			return false
		}
		messageID := messageIDFor(s.assistantID, delta.Step)
		if replaced {
			s.server.notify("session/update", map[string]any{
				"sessionId": s.sessionID,
				"update": map[string]any{
					"sessionUpdate": "agent_message",
					"messageId":     messageID,
					"content":       []map[string]any{},
				},
			})
		}
		s.server.notify("session/update", map[string]any{
			"sessionId": s.sessionID,
			"update": map[string]any{
				"sessionUpdate": "agent_message_chunk",
				"messageId":     messageID,
				"content": map[string]any{
					"type": "text",
					"text": emitText,
				},
			},
		})
	case app.EventThinkingDelta:
		delta, ok := event.Data.(app.ThinkingDeltaEvent)
		if !ok || delta.Text == "" {
			return false
		}
		emitText, replaced := s.thinking.apply(delta.Step, delta.Index, delta.Text, delta.Replace)
		if emitText == "" {
			return false
		}
		messageID := messageIDFor(s.thoughtID, delta.Step)
		if replaced {
			s.server.notify("session/update", map[string]any{
				"sessionId": s.sessionID,
				"update": map[string]any{
					"sessionUpdate": "agent_thought",
					"messageId":     messageID,
					"content":       []map[string]any{},
				},
			})
		}
		s.server.notify("session/update", map[string]any{
			"sessionId": s.sessionID,
			"update": map[string]any{
				"sessionUpdate": "agent_thought_chunk",
				"messageId":     messageID,
				"content": map[string]any{
					"type": "text",
					"text": emitText,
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
		s.terminals.announce(call.ID)
	case app.EventToolResult:
		result, ok := event.Data.(app.ToolResultEvent)
		if !ok {
			return false
		}
		s.toolResult(result)
	case app.EventCompaction:
		comp, ok := event.Data.(app.CompactionEvent)
		if !ok || comp.ID == "" || comp.Status == "" {
			return false
		}
		s.server.notifyCompaction(s.sessionID, comp.ID, comp.Status, comp.Summary, comp.Error)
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
		if s.sess.subagentBridge != nil {
			s.sess.subagentBridge.clearSessionCallRefs(s.sessionID)
		}
		// Announce idle before releasing waiters so a close that is waiting for
		// this run observes the final state update already written.
		s.sess.emitRunIdle(s.runID, func() {
			s.server.notifyIdle(s.sessionID, stopReason(completed.FinishReason), "", &completed.Usage)
		})
		s.sess.clearActive(s.runID)
		return true
	case app.EventRunCanceled:
		if s.sess.subagentBridge != nil {
			s.sess.subagentBridge.clearSessionCallRefs(s.sessionID)
		}
		s.sess.emitRunIdle(s.runID, func() {
			s.server.notifyIdle(s.sessionID, "cancelled", "", s.usagePointer()) //nolint:misspell // ACP defines the British spelling.
		})
		s.sess.clearActive(s.runID)
		return true
	case app.EventRunFailed:
		failed, ok := event.Data.(app.RunFailedEvent)
		message := "run failed"
		if ok && failed.Error != "" {
			message = failed.Error
		}
		if s.sess.subagentBridge != nil {
			s.sess.subagentBridge.clearSessionCallRefs(s.sessionID)
		}
		s.sess.emitRunIdle(s.runID, func() {
			s.server.notifyIdle(s.sessionID, "error", message, s.usagePointer())
		})
		s.sess.clearActive(s.runID)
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
	var mcpSnap *mcpRunSnapshot
	if s.permissions != nil {
		mcpSnap = s.permissions.mcpSnap
	}
	update := s.sess.toolCallFieldsWithSnapshot(call.ID, call.Name, call.Arguments, status, nil, mcpSnap)
	update["sessionUpdate"] = "tool_call_update"
	s.server.notify("session/update", map[string]any{
		"sessionId": s.sessionID,
		"update":    update,
	})
}

func (s *runStreamState) toolResult(result app.ToolResultEvent) {
	if result.ID == "" {
		return
	}
	record := s.permissions.take(result.ID)
	update := map[string]any{
		"sessionUpdate": "tool_call_update",
		"toolCallId":    result.ID,
		"status":        "completed",
	}
	if record != nil {
		update["title"] = record.title
		update["kind"] = record.kind
		if len(record.locations) > 0 {
			update["locations"] = record.locations
		}
		if record.mcp != nil {
			// Keep the identity on every update: clients project an MCP call
			// from the latest metadata they hold.
			update["_meta"] = mcpToolMeta(record.mcp)
			update["rawInput"] = mcpToolRawInput(record.mcp, record.arguments)
		}
	}
	text := result.Output
	if result.Error != "" {
		update["status"] = "failed"
		text = result.Error
	} else if result.Skipped {
		// ACP defines pending, in_progress, completed, and failed only.
		update["status"] = "failed"
		if text == "" {
			text = "Tool call was skipped."
		}
	}

	content := make([]map[string]any, 0, 3)
	if record != nil && result.Error == "" && !result.Skipped {
		content = append(content, s.sess.completedDiff(record)...)
	}
	if terminal := s.terminalContent(result.ID); terminal != nil {
		content = append(content, terminal)
	}
	if s.sess.subagentBridge != nil {
		for _, linkedSessionID := range s.sess.subagentBridge.takeSessionLinksForTool(s.sessionID, result.ID, result.Name, result.Output) {
			content = append(content, map[string]any{
				"type":      "session",
				"sessionId": linkedSessionID,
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
	s.sess.emitRunIdle(s.runID, func() {
		s.server.notifyIdle(s.sessionID, "error", message, s.usagePointer())
	})
	s.sess.clearActive(s.runID)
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
	if usage.CacheWriteTokens > 0 {
		object["cachedWriteTokens"] = usage.CacheWriteTokens
	}
	return object
}
