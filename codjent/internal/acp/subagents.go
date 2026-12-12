package acp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ijaidev/gojent/codjent/internal/app"
	"github.com/ijaidev/gojent/core/agent"
	"github.com/ijaidev/gojent/core/llm"
	"github.com/ijaidev/gojent/tools/subagent"
)

const acpCancelledStatus = "cancelled" //nolint:misspell // ACP defines the British spelling.

type streamTextReducer struct {
	parts     map[streamTextKey]string
	stepOrder map[int][]int
}

type streamTextKey struct {
	step  int
	index int
}

func (r *streamTextReducer) recordIndex(step, index int) {
	if r.stepOrder == nil {
		r.stepOrder = make(map[int][]int)
	}
	if !slices.Contains(r.stepOrder[step], index) {
		r.stepOrder[step] = append(r.stepOrder[step], index)
	}
}

func (r *streamTextReducer) isLastIndex(step, index int) bool {
	order := r.stepOrder[step]
	return len(order) > 0 && order[len(order)-1] == index
}

func (r *streamTextReducer) stepText(step int) string {
	var b strings.Builder
	for _, idx := range r.stepOrder[step] {
		b.WriteString(r.parts[streamTextKey{step: step, index: idx}])
	}
	return b.String()
}

func (r *streamTextReducer) apply(step, index int, text string, replace bool) (delta string, replaced bool) {
	if r.parts == nil {
		r.parts = make(map[streamTextKey]string)
	}
	key := streamTextKey{step: step, index: index}
	previous := r.parts[key]
	if replace {
		if text == previous {
			return "", false
		}
		r.recordIndex(step, index)
		r.parts[key] = text
		if strings.HasPrefix(text, previous) && r.isLastIndex(step, index) {
			return text[len(previous):], false
		}
		if previous == "" && r.isLastIndex(step, index) {
			return text, false
		}
		return r.stepText(step), true
	}
	if text == "" {
		return "", false
	}
	r.recordIndex(step, index)
	r.parts[key] = previous + text
	if !r.isLastIndex(step, index) {
		return r.stepText(step), true
	}
	return text, false
}

type subagentBridge struct {
	server   *Server
	rootSess *session

	mu        sync.Mutex
	closed    bool
	children  map[string]*acpSubagent
	bySession map[string]*acpSubagent
	callRefs  map[string][]string
	pumpWG    sync.WaitGroup
}

type acpSubagent struct {
	bridge          *subagentBridge
	subagentID      string
	sessionID       string
	parentSessionID string
	acpSess         *session
	terminals       *runTerminals

	termMu        sync.Mutex
	liveTerminals map[string]*terminalStream

	mu              sync.Mutex
	title           string
	description     string
	cwd             string
	additionalDirs  []string
	turn            int
	idleSentForTurn int
	running         bool
	waitingAction   int
	text            streamTextReducer
	thinking        streamTextReducer
	permissions     *runPermissions
	lastUsage       llm.Usage
	contextWindow   int
}

func newSubagentBridge(server *Server, rootSess *session) *subagentBridge {
	return &subagentBridge{
		server:    server,
		rootSess:  rootSess,
		children:  make(map[string]*acpSubagent),
		bySession: make(map[string]*acpSubagent),
		callRefs:  make(map[string][]string),
	}
}

func (b *subagentBridge) lookupChild(subagentID string) *acpSubagent {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.children[subagentID]
}

func (b *subagentBridge) lookupBySession(sessionID string) *acpSubagent {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.bySession[sessionID]
}

func (b *subagentBridge) recordCallRef(parentSessionID, callID, childSessionID string) {
	if parentSessionID == "" || callID == "" || childSessionID == "" {
		return
	}
	key := parentSessionID + "\x00" + callID
	b.mu.Lock()
	defer b.mu.Unlock()
	existing := b.callRefs[key]
	if !slices.Contains(existing, childSessionID) {
		b.callRefs[key] = append(existing, childSessionID)
	}
}

func (b *subagentBridge) isPlanMode(parentSessionID string) bool {
	if b.rootSess != nil && b.rootSess.planMode.Load() {
		return true
	}
	if parentSessionID != "" && b.rootSess != nil && parentSessionID != b.rootSess.id {
		if parent := b.lookupBySession(parentSessionID); parent != nil {
			parent.mu.Lock()
			pm := parent.permissions != nil && parent.permissions.planMode
			parent.mu.Unlock()
			return pm
		}
	}
	return false
}

func (b *subagentBridge) observe(ev subagent.Event) {
	switch ev.Kind {
	case subagent.EventCreated:
		b.handleCreated(ev)
	case subagent.EventTurnStarted:
		b.handleTurnStarted(ev)
	case subagent.EventAgentEvent:
		b.handleAgentEvent(ev)
	case subagent.EventUpdated:
		b.handleUpdated(ev)
	case subagent.EventTurnCompleted, subagent.EventCompleted, subagent.EventFailed, subagent.EventCanceled:
		b.handleIdle(ev)
	}
}

func (b *subagentBridge) handleCreated(ev subagent.Event) {
	parentSessionID := strings.TrimSpace(ev.ParentSessionID)
	if parentSessionID == "" {
		parentSessionID = b.rootSess.id
	}

	cwd := ""
	isolated := false
	if ev.Snapshot != nil {
		cwd = ev.Snapshot.WorkspacePath
		isolated = ev.Snapshot.WorkspaceMode == subagent.WorkspaceWorktree
	}
	if cwd == "" {
		cwd = b.rootSess.cwd
	}

	var additionalDirs []string
	if isolated {
		additionalDirs = []string{}
	} else if parentChild := b.lookupBySession(parentSessionID); parentChild != nil {
		additionalDirs = parentChild.copyAdditionalDirs()
	} else if len(b.rootSess.roots) > 1 {
		additionalDirs = slices.Clone(b.rootSess.roots[1:])
	} else {
		additionalDirs = []string{}
	}

	roots := sessionRoots(cwd, additionalDirs)
	var subagents *app.SessionSubagents
	if b.rootSess != nil {
		subagents = b.rootSess.subagents
	}
	childACP := &session{
		id:            ev.SessionID,
		cwd:           cwd,
		roots:         roots,
		resolvedRoots: resolveSessionRoots(roots),
		subagents:     subagents,
		permissions:   make(map[string]string),
	}

	child := &acpSubagent{
		bridge:          b,
		subagentID:      ev.SubagentID,
		sessionID:       ev.SessionID,
		parentSessionID: parentSessionID,
		acpSess:         childACP,
		terminals:       newRunTerminals(),
		title:           ev.Title,
		description:     ev.Description,
		cwd:             cwd,
		additionalDirs:  slices.Clone(additionalDirs),
		permissions:     newRunPermissions(b.isPlanMode(parentSessionID)),
	}

	b.mu.Lock()
	b.children[ev.SubagentID] = child
	b.bySession[ev.SessionID] = child
	startPump := !b.closed
	if startPump {
		b.pumpWG.Add(1)
	}
	b.mu.Unlock()
	if startPump {
		go b.pumpChildTerminals(child)
	} else {
		child.terminals.close()
	}

	b.server.registerChildSession(child)
	if ev.ParentCallID != "" {
		b.recordCallRef(parentSessionID, ev.ParentCallID, ev.SessionID)
	}

	update := map[string]any{
		"sessionUpdate":         "subagent_update",
		"sessionId":             ev.SessionID,
		"title":                 ev.Title,
		"description":           ev.Description,
		"capabilities":          map[string]any{"cancel": map[string]any{}},
		"cwd":                   cwd,
		"additionalDirectories": additionalDirs,
	}
	b.server.notifySessionUpdate(parentSessionID, update)
}

func (b *subagentBridge) handleTurnStarted(ev subagent.Event) {
	child := b.lookupChild(ev.SubagentID)
	if child == nil {
		return
	}

	child.mu.Lock()
	defer child.mu.Unlock()

	child.turn = ev.Turn
	child.running = true
	child.waitingAction = 0
	child.text = streamTextReducer{}
	child.thinking = streamTextReducer{}
	child.lastUsage = llm.Usage{}
	if b.rootSess.subagents != nil {
		child.contextWindow = b.rootSess.subagents.ContextWindow(child.sessionID)
	}
	child.permissions = newRunPermissions(b.isPlanMode(child.parentSessionID))

	parentPatch := child.metadataPatchLocked(ev.Snapshot)

	b.server.notifySessionUpdate(child.sessionID, map[string]any{
		"sessionUpdate":      "session_message",
		"messageId":          fmt.Sprintf("msg-%s-%d", child.subagentID, ev.Turn),
		"senderSessionId":    child.parentSessionID,
		"recipientSessionId": child.sessionID,
		"content": []map[string]any{
			{"type": "text", "text": ev.Prompt},
		},
	})
	b.server.notifySessionUpdate(child.sessionID, map[string]any{
		"sessionUpdate": "state_update",
		"state":         "running",
	})

	parentPatch["sessionUpdate"] = "subagent_update"
	parentPatch["sessionId"] = child.sessionID
	parentPatch["state"] = map[string]any{"state": "running"}
	b.server.notifySessionUpdate(child.parentSessionID, parentPatch)
}

func (b *subagentBridge) handleUpdated(ev subagent.Event) {
	child := b.lookupChild(ev.SubagentID)
	if child == nil {
		return
	}
	child.mu.Lock()
	defer child.mu.Unlock()

	patch := child.metadataPatchLocked(ev.Snapshot)
	if len(patch) == 0 {
		return
	}
	patch["sessionUpdate"] = "subagent_update"
	patch["sessionId"] = child.sessionID
	b.server.notifySessionUpdate(child.parentSessionID, patch)
}

func (b *subagentBridge) handleIdle(ev subagent.Event) {
	child := b.lookupChild(ev.SubagentID)
	if child == nil {
		return
	}
	// Deliver any causally prior terminal start/output/exit events before
	// announcing that the child session reached idle.
	child.flushAllTerminals()

	child.mu.Lock()

	turn := ev.Turn
	if turn <= 0 {
		turn = child.turn
	}
	if turn > 0 && child.idleSentForTurn >= turn {
		child.mu.Unlock()
		return
	}
	if turn > 0 {
		child.idleSentForTurn = turn
	}
	child.running = false
	child.waitingAction = 0

	reason, errMessage := resolveChildStopReason(ev)
	usage := ev.Usage
	if usage.TotalTokens == 0 && usage.PromptTokens == 0 && usage.CompletionTokens == 0 {
		usage = child.lastUsage
	}
	var usagePtr *llm.Usage
	if usage.TotalTokens > 0 || usage.PromptTokens > 0 || usage.CompletionTokens > 0 {
		u := usage
		usagePtr = &u
	}

	stateSnapshot := map[string]any{
		"state":      "idle",
		"stopReason": reason,
	}
	if usagePtr != nil {
		stateSnapshot["usage"] = usageObject(*usagePtr)
	}
	if reason == "error" && errMessage != "" {
		stateSnapshot["error"] = map[string]any{
			"code":    codeInternalError,
			"message": errMessage,
		}
	}

	stateUpdate := make(map[string]any, len(stateSnapshot)+1)
	for k, v := range stateSnapshot {
		stateUpdate[k] = v
	}
	stateUpdate["sessionUpdate"] = "state_update"
	b.server.notifySessionUpdate(child.sessionID, stateUpdate)

	parentUpdate := child.metadataPatchLocked(ev.Snapshot)
	parentUpdate["sessionUpdate"] = "subagent_update"
	parentUpdate["sessionId"] = child.sessionID
	parentUpdate["state"] = stateSnapshot
	b.server.notifySessionUpdate(child.parentSessionID, parentUpdate)
	child.mu.Unlock()

	b.clearSessionCallRefs(child.sessionID)
}

func (b *subagentBridge) handleAgentEvent(ev subagent.Event) {
	child := b.lookupChild(ev.SubagentID)
	if child == nil {
		return
	}

	switch typed := ev.AgentEvent.(type) {
	case agent.TextDelta:
		child.mu.Lock()
		delta, replaced := child.text.apply(typed.Step, typed.Index, typed.Text, typed.Replace)
		turn := child.turn
		child.mu.Unlock()
		if delta == "" {
			return
		}
		messageID := fmt.Sprintf("assistant-%s-t%d-%d", child.subagentID, turn, typed.Step)
		if replaced {
			b.server.notifySessionUpdate(child.sessionID, map[string]any{
				"sessionUpdate": "agent_message",
				"messageId":     messageID,
				"content":       []map[string]any{},
			})
		}
		b.server.notifySessionUpdate(child.sessionID, map[string]any{
			"sessionUpdate": "agent_message_chunk",
			"messageId":     messageID,
			"content": map[string]any{
				"type": "text",
				"text": delta,
			},
		})

	case agent.ThinkingDelta:
		child.mu.Lock()
		delta, replaced := child.thinking.apply(typed.Step, typed.Index, typed.Text, typed.Replace)
		turn := child.turn
		child.mu.Unlock()
		if delta == "" {
			return
		}
		messageID := fmt.Sprintf("thought-%s-t%d-%d", child.subagentID, turn, typed.Step)
		if replaced {
			b.server.notifySessionUpdate(child.sessionID, map[string]any{
				"sessionUpdate": "agent_thought",
				"messageId":     messageID,
				"content":       []map[string]any{},
			})
		}
		b.server.notifySessionUpdate(child.sessionID, map[string]any{
			"sessionUpdate": "agent_thought_chunk",
			"messageId":     messageID,
			"content": map[string]any{
				"type": "text",
				"text": delta,
			},
		})

	case agent.ToolStart:
		args := string(typed.Call.Arguments)
		if args == "" {
			args = "{}"
		}
		child.mu.Lock()
		snapshot := child.acpSess.snapshotFile(typed.Call.Name, args)
		record := &toolCallRecord{
			title:     toolTitle(typed.Call.Name, args),
			kind:      toolKind(typed.Call.Name),
			locations: child.acpSess.toolLocations(typed.Call.Name, args, snapshot),
			file:      snapshot,
			newText:   snapshottedText(snapshot, typed.Call.Name, toolArguments(args)),
			arguments: toolArguments(args),
		}
		if child.permissions == nil {
			child.permissions = newRunPermissions(b.isPlanMode(child.parentSessionID))
		}
		child.permissions.record(typed.Call.ID, record)

		pendingFields := child.acpSess.toolCallFields(typed.Call.ID, typed.Call.Name, args, "pending", snapshot)
		pendingFields["sessionUpdate"] = "tool_call_update"
		inProgressFields := child.acpSess.toolCallFields(typed.Call.ID, typed.Call.Name, args, "in_progress", snapshot)
		inProgressFields["sessionUpdate"] = "tool_call_update"
		child.mu.Unlock()

		b.server.notifySessionUpdate(child.sessionID, pendingFields)
		b.server.notifySessionUpdate(child.sessionID, inProgressFields)
		child.terminals.announce(typed.Call.ID)
		child.flushAnnouncedTerminals()

	case agent.ToolEnd:
		if typed.Call.ID == "" {
			return
		}
		child.flushAnnouncedTerminals()
		child.mu.Lock()
		var record *toolCallRecord
		if child.permissions != nil {
			record = child.permissions.take(typed.Call.ID)
		}
		child.mu.Unlock()

		update := map[string]any{
			"sessionUpdate": "tool_call_update",
			"toolCallId":    typed.Call.ID,
			"status":        "completed",
		}
		if record != nil {
			update["title"] = record.title
			update["kind"] = record.kind
			if len(record.locations) > 0 {
				update["locations"] = record.locations
			}
		} else {
			args := string(typed.Call.Arguments)
			update["title"] = toolTitle(typed.Call.Name, args)
			update["kind"] = toolKind(typed.Call.Name)
		}

		var text string
		if typed.Result != nil {
			text = typed.Result.Text()
		}
		if text == "" && typed.Message != nil {
			if results := typed.Message.ToolResults(); len(results) > 0 {
				text = results[0].Text()
			}
		}
		if typed.Err != nil {
			update["status"] = "failed"
			text = typed.Err.Error()
		}

		content := make([]map[string]any, 0, 4)
		if typed.Err == nil && record != nil {
			content = append(content, child.acpSess.completedDiff(record)...)
		}
		if terminal := child.terminalContent(typed.Call.ID); terminal != nil {
			content = append(content, terminal)
		}
		for _, linkedSessionID := range b.takeSessionLinksForTool(child.sessionID, typed.Call.ID, typed.Call.Name, text) {
			content = append(content, map[string]any{
				"type":      "session",
				"sessionId": linkedSessionID,
			})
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
		b.server.notifySessionUpdate(child.sessionID, update)

	case agent.StepEnd:
		if typed.Err != nil {
			return
		}
		if typed.Usage.TotalTokens == 0 && typed.Usage.PromptTokens == 0 && typed.Usage.CompletionTokens == 0 {
			return
		}
		var resolvedCW int
		hasSubagentHost := b.rootSess != nil && b.rootSess.subagents != nil
		if hasSubagentHost {
			resolvedCW = b.rootSess.subagents.ContextWindow(child.sessionID)
		}
		child.mu.Lock()
		child.lastUsage = typed.Usage
		if hasSubagentHost {
			child.contextWindow = resolvedCW
		}
		cw := child.contextWindow
		child.mu.Unlock()
		used, size := usageCounts(typed.Usage, cw)
		if used <= 0 {
			return
		}
		b.server.notifySessionUpdate(child.sessionID, map[string]any{
			"sessionUpdate": "usage_update",
			"used":          used,
			"size":          size,
		})
	}
}

func (b *subagentBridge) takeSessionLinksForTool(parentSessionID, callID, toolName, output string) []string {
	if !isSubagentSessionRefTool(toolName) {
		return nil
	}
	key := parentSessionID + "\x00" + callID
	b.mu.Lock()
	defer b.mu.Unlock()

	var candidates []string
	if callID != "" {
		candidates = append(candidates, b.callRefs[key]...)
		delete(b.callRefs, key)
	}
	candidates = append(candidates, extractSubagentSessionIDs(output)...)
	if len(candidates) == 0 {
		return nil
	}

	var resolved []string
	seen := make(map[string]struct{}, len(candidates))
	for _, id := range candidates {
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		if b.bySession[id] == nil {
			continue
		}
		seen[id] = struct{}{}
		resolved = append(resolved, id)
	}
	return resolved
}

func (b *subagentBridge) clearSessionCallRefs(sessionID string) {
	if b == nil || sessionID == "" {
		return
	}
	prefix := sessionID + "\x00"
	b.mu.Lock()
	defer b.mu.Unlock()
	for key := range b.callRefs {
		if strings.HasPrefix(key, prefix) {
			delete(b.callRefs, key)
		}
	}
}

func (b *subagentBridge) allChildSessionIDs() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	ids := make([]string, 0, len(b.bySession))
	for id := range b.bySession {
		ids = append(ids, id)
	}
	return ids
}

func (b *subagentBridge) observeProcess(ev app.ChildProcessEvent) {
	var child *acpSubagent
	if ev.SessionID != "" {
		child = b.lookupBySession(ev.SessionID)
	}
	if child == nil && ev.SubagentID != "" {
		child = b.lookupChild(ev.SubagentID)
	}
	if child == nil || child.terminals == nil {
		return
	}
	child.terminals.observe(ev.ProcessEvent)
}

func (b *subagentBridge) pumpChildTerminals(child *acpSubagent) {
	defer b.pumpWG.Done()
	for {
		select {
		case <-child.terminals.done:
			child.flushAllTerminals()
			return
		case <-child.terminals.wake:
			child.flushAnnouncedTerminals()
		}
	}
}

func (b *subagentBridge) close() {
	b.mu.Lock()
	b.closed = true
	children := make([]*acpSubagent, 0, len(b.children))
	for _, child := range b.children {
		children = append(children, child)
	}
	b.mu.Unlock()
	for _, child := range children {
		if child.terminals != nil {
			child.terminals.close()
		}
	}
	b.pumpWG.Wait()
}

func (c *acpSubagent) flushAnnouncedTerminals() {
	if c == nil || c.terminals == nil || c.bridge == nil {
		return
	}
	c.termMu.Lock()
	defer c.termMu.Unlock()
	events := c.terminals.takeAnnounced()
	if len(events) == 0 {
		return
	}
	if c.liveTerminals == nil {
		c.liveTerminals = make(map[string]*terminalStream)
	}
	for _, ev := range events {
		emitTerminalEvent(c.bridge.server, c.sessionID, c.liveTerminals, ev)
	}
}

func (c *acpSubagent) flushAllTerminals() {
	if c == nil || c.terminals == nil || c.bridge == nil {
		return
	}
	c.termMu.Lock()
	defer c.termMu.Unlock()
	events := c.terminals.takeAll()
	if len(events) == 0 {
		return
	}
	if c.liveTerminals == nil {
		c.liveTerminals = make(map[string]*terminalStream)
	}
	for _, ev := range events {
		emitTerminalEvent(c.bridge.server, c.sessionID, c.liveTerminals, ev)
	}
}

func (c *acpSubagent) terminalContent(callID string) map[string]any {
	if c == nil {
		return nil
	}
	c.termMu.Lock()
	defer c.termMu.Unlock()
	return terminalContentFor(c.liveTerminals, callID)
}

func (c *acpSubagent) beginAction() func(resuming bool) {
	if c == nil || c.bridge == nil {
		return func(bool) {}
	}
	c.mu.Lock()
	if !c.running {
		c.mu.Unlock()
		return func(bool) {}
	}
	turn := c.turn
	c.waitingAction++
	if c.waitingAction == 1 {
		c.bridge.server.notifyState(c.sessionID, "requires_action")
		c.bridge.server.notifySessionUpdate(c.parentSessionID, map[string]any{
			"sessionUpdate": "subagent_update",
			"sessionId":     c.sessionID,
			"state":         map[string]any{"state": "requires_action"},
		})
	}
	c.mu.Unlock()

	return func(resuming bool) {
		c.mu.Lock()
		if !c.running || c.turn != turn {
			c.mu.Unlock()
			return
		}
		if c.waitingAction > 0 {
			c.waitingAction--
		}
		if c.waitingAction == 0 && resuming {
			c.bridge.server.notifyState(c.sessionID, "running")
			c.bridge.server.notifySessionUpdate(c.parentSessionID, map[string]any{
				"sessionUpdate": "subagent_update",
				"sessionId":     c.sessionID,
				"state":         map[string]any{"state": "running"},
			})
		}
		c.mu.Unlock()
	}
}

func (c *acpSubagent) copyAdditionalDirs() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.additionalDirs) == 0 {
		return []string{}
	}
	return slices.Clone(c.additionalDirs)
}

// metadataPatchLocked updates cached metadata from snap and returns a map
// containing only changed fields. Caller must hold c.mu.
func (c *acpSubagent) metadataPatchLocked(snap *subagent.Snapshot) map[string]any {
	patch := make(map[string]any)
	if snap == nil {
		return patch
	}
	if snap.Title != "" && snap.Title != c.title {
		c.title = snap.Title
		patch["title"] = snap.Title
	}
	if snap.Description != "" && snap.Description != c.description {
		c.description = snap.Description
		patch["description"] = snap.Description
	}
	if snap.WorkspacePath != "" && snap.WorkspacePath != c.cwd {
		c.cwd = snap.WorkspacePath
		c.acpSess.cwd = snap.WorkspacePath
		var dirs []string
		if snap.WorkspaceMode != subagent.WorkspaceWorktree {
			dirs = slices.Clone(c.additionalDirs)
		}
		roots := sessionRoots(snap.WorkspacePath, dirs)
		c.acpSess.roots = roots
		c.acpSess.resolvedRoots = resolveSessionRoots(roots)
		patch["cwd"] = snap.WorkspacePath
	}
	return patch
}

func (c *acpSubagent) ancestorRejected(toolName string) bool {
	if c.bridge == nil {
		return false
	}
	if c.bridge.rootSess != nil && c.bridge.rootSess.permissionFor(toolName) == permissionMemoryReject {
		return true
	}
	parentID := c.parentSessionID
	visited := map[string]bool{c.sessionID: true}
	for parentID != "" && !visited[parentID] {
		visited[parentID] = true
		parent := c.bridge.lookupBySession(parentID)
		if parent == nil {
			break
		}
		if parent.acpSess != nil && parent.acpSess.permissionFor(toolName) == permissionMemoryReject {
			return true
		}
		parentID = parent.parentSessionID
	}
	return false
}

func resolveChildStopReason(ev subagent.Event) (reason, errMessage string) {
	if ev.Kind == subagent.EventCanceled ||
		(ev.Snapshot != nil && ev.Snapshot.Status == subagent.StatusCanceled) ||
		isSubagentCanceledMsg(ev.Error) {
		return acpCancelledStatus, ""
	}
	if ev.Kind == subagent.EventFailed || (ev.Snapshot != nil && ev.Snapshot.Status == subagent.StatusFailed) || ev.Error != "" {
		msg := ev.Error
		if msg == "" && ev.Snapshot != nil {
			msg = ev.Snapshot.Error
		}
		return "error", msg
	}
	return stopReason(ev.FinishReason), ""
}

func isSubagentCanceledMsg(msg string) bool {
	if msg == "" {
		return false
	}
	return msg == subagent.ErrSubagentCanceled.Error() ||
		msg == agent.ErrRunCanceled.Error() ||
		msg == context.Canceled.Error() ||
		strings.Contains(msg, context.Canceled.Error())
}

func isSubagentSessionRefTool(name string) bool {
	switch name {
	case "subagent_spawn", "subagent_send", "subagent_wait", "subagent_status", "subagent_cancel":
		return true
	default:
		return false
	}
}

func extractSubagentSessionIDs(raw string) []string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || !strings.HasPrefix(trimmed, "{") {
		return nil
	}
	var payload struct {
		SessionID string `json:"session_id"`
		Subagent  *struct {
			SessionID string `json:"session_id"`
		} `json:"subagent"`
		Subagents []struct {
			SessionID string `json:"session_id"`
		} `json:"subagents"`
		Snapshots []struct {
			SessionID string `json:"session_id"`
		} `json:"snapshots"`
	}
	if err := json.Unmarshal([]byte(trimmed), &payload); err != nil {
		return nil
	}
	var ids []string
	if payload.SessionID != "" {
		ids = append(ids, payload.SessionID)
	}
	if payload.Subagent != nil && payload.Subagent.SessionID != "" {
		ids = append(ids, payload.Subagent.SessionID)
	}
	for _, s := range payload.Subagents {
		if s.SessionID != "" {
			ids = append(ids, s.SessionID)
		}
	}
	for _, s := range payload.Snapshots {
		if s.SessionID != "" {
			ids = append(ids, s.SessionID)
		}
	}
	return ids
}

func (s *Server) registerChildSession(child *acpSubagent) {
	if child == nil || child.sessionID == "" {
		return
	}
	s.childMu.Lock()
	defer s.childMu.Unlock()
	if s.childSessions == nil {
		s.childSessions = make(map[string]*acpSubagent)
	}
	s.childSessions[child.sessionID] = child
}

func (s *Server) unregisterChildSessions(ids []string) {
	if len(ids) == 0 {
		return
	}
	s.childMu.Lock()
	defer s.childMu.Unlock()
	for _, id := range ids {
		delete(s.childSessions, id)
	}
}

func (s *Server) lookupChildSession(id string) *acpSubagent {
	if id == "" {
		return nil
	}
	s.childMu.Lock()
	defer s.childMu.Unlock()
	return s.childSessions[id]
}

// rejectIfChildSession returns invalidParams (-32602) when sessionID refers to
// a live or persisted child subagent session, enforcing ACP v2 restrictions on
// client-initiated session lifecycle and prompt operations.
func (s *Server) rejectIfChildSession(ctx context.Context, sessionID string) *rpcError {
	trimmed := strings.TrimSpace(sessionID)
	if trimmed == "" {
		return nil
	}
	if s.lookupChildSession(trimmed) != nil {
		return invalidParams("session %q is a child subagent session", trimmed)
	}
	if s.lookupSession(trimmed) != nil {
		return nil
	}
	detail, err := s.service.GetThread(ctx, trimmed)
	if err != nil {
		if errors.Is(err, app.ErrThreadNotFound) {
			return nil
		}
		return mapAppError(err, trimmed)
	}
	if detail != nil && detail.Thread != nil && detail.Thread.ParentThreadID != "" {
		return invalidParams("session %q is a child subagent session", trimmed)
	}
	return nil
}

func (s *Server) approveChildTool(ctx context.Context, rootSess *session, req app.ChildToolApprovalRequest) (app.ToolApprovalDecision, error) {
	child := s.lookupChildSession(req.SessionID)
	var childSess *session
	if child != nil && child.acpSess != nil {
		childSess = child.acpSess
	} else {
		roots := sessionRoots(req.Cwd, req.AdditionalDirs)
		childSess = &session{
			id:            req.SessionID,
			cwd:           req.Cwd,
			roots:         roots,
			resolvedRoots: resolveSessionRoots(roots),
			subagents:     rootSess.subagents,
			permissions:   make(map[string]string),
		}
	}

	snapshot := childSess.snapshotFile(req.Name, req.Arguments)
	record := &toolCallRecord{
		title:     toolTitle(req.Name, req.Arguments),
		kind:      toolKind(req.Name),
		locations: childSess.toolLocations(req.Name, req.Arguments, snapshot),
		file:      snapshot,
		newText:   snapshottedText(snapshot, req.Name, toolArguments(req.Arguments)),
		arguments: toolArguments(req.Arguments),
	}
	if child != nil {
		child.mu.Lock()
		if child.permissions == nil {
			child.permissions = newRunPermissions(rootSess.planMode.Load())
		}
		child.permissions.record(req.ToolCallID, record)
		child.mu.Unlock()
	}

	if rootSess.planMode.Load() && childSess.toolMutates(req.Name, req.Arguments) {
		return app.ToolApprovalDecision{
			Allow: false,
			Note:  "Plan mode is active; mutating tools are blocked until the user switches to Default mode",
		}, nil
	}
	if !childSess.toolNeedsPermission(req.Name, req.Arguments) {
		return app.ToolApprovalDecision{Allow: true}, nil
	}
	if child != nil && child.ancestorRejected(req.Name) {
		return app.ToolApprovalDecision{Allow: false, Note: "rejected for this session"}, nil
	}
	if rootSess.permissionFor(req.Name) == permissionMemoryReject {
		return app.ToolApprovalDecision{Allow: false, Note: "rejected for this session"}, nil
	}
	switch childSess.permissionFor(req.Name) {
	case permissionMemoryAllow:
		return app.ToolApprovalDecision{Allow: true}, nil
	case permissionMemoryReject:
		return app.ToolApprovalDecision{Allow: false, Note: "rejected for this session"}, nil
	}

	toolCall := childSess.toolCallFields(req.ToolCallID, req.Name, req.Arguments, "pending", snapshot)
	endAction := child.beginAction()
	result, rpcErr := s.request(ctx, "session/request_permission",
		requestPermissionParams(childSess.id, toolCall, record.title))
	endAction(ctx.Err() == nil)
	if rpcErr != nil {
		return app.ToolApprovalDecision{Allow: false, Note: "permission request did not complete"}, nil //nolint:nilerr // an unanswered request fails closed
	}

	var response permissionResponse
	if err := json.Unmarshal(result, &response); err != nil {
		return app.ToolApprovalDecision{Allow: false, Note: "permission response was invalid"}, nil //nolint:nilerr // malformed responses fail closed
	}
	childOrAncestorRejected := func() bool {
		if child != nil && child.ancestorRejected(req.Name) {
			return true
		}
		if rootSess.permissionFor(req.Name) == permissionMemoryReject {
			return true
		}
		return childSess.permissionFor(req.Name) == permissionMemoryReject
	}

	switch response.Outcome.Outcome {
	case "selected":
		switch response.Outcome.OptionID {
		case permissionAllowOnce:
			if childOrAncestorRejected() {
				return app.ToolApprovalDecision{Allow: false, Note: "rejected for this session"}, nil
			}
			return app.ToolApprovalDecision{Allow: true}, nil
		case permissionAllowAlways:
			if childOrAncestorRejected() || !childSess.tryRememberAllow(req.Name) || childOrAncestorRejected() {
				return app.ToolApprovalDecision{Allow: false, Note: "rejected for this session"}, nil
			}
			return app.ToolApprovalDecision{Allow: true}, nil
		case permissionRejectAlways:
			childSess.rememberPermission(req.Name, permissionMemoryReject)
			return app.ToolApprovalDecision{Allow: false, Note: "rejected for this session"}, nil
		case permissionRejectOnce:
			return app.ToolApprovalDecision{Allow: false, Note: "rejected"}, nil
		default:
			return app.ToolApprovalDecision{Allow: false, Note: "unknown permission option"}, nil
		}
	case acpCancelledStatus:
		return app.ToolApprovalDecision{Allow: false, Note: "permission request was denied by the client"}, nil
	default:
		return app.ToolApprovalDecision{Allow: false, Note: "permission request returned no outcome"}, nil
	}
}

func (sess *session) closeSubagents(ctx context.Context, server *Server) {
	if sess == nil {
		return
	}
	if sess.subagentBridge != nil && server != nil {
		server.unregisterChildSessions(sess.subagentBridge.allChildSessionIDs())
	}
	if sess.subagents != nil {
		closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		if err := sess.subagents.Close(closeCtx); err != nil && !errors.Is(err, app.ErrClosed) && server != nil {
			server.logger.Printf("session %s: close subagents: %v", sess.id, err)
		}
	}
	if sess.subagentBridge != nil {
		sess.subagentBridge.close()
		if server != nil {
			childIDs := sess.subagentBridge.allChildSessionIDs()
			server.unregisterChildSessions(childIDs)
			for _, id := range childIDs {
				server.unregisterSessionTerminals(id)
			}
		}
	}
}
