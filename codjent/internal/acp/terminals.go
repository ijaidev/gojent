package acp

import (
	"encoding/base64"
	"sync"

	"github.com/ijaidev/gojent/codjent/internal/app"
	"github.com/ijaidev/gojent/tools/exec"
)

const (
	// terminalChunkBytes bounds one base64 terminal_output_chunk payload before
	// encoding, so a chatty command cannot create oversized JSON-RPC frames.
	terminalChunkBytes = 32 << 10
	// maxPendingTerminalBytes bounds live output buffered for a slow client. The
	// process observer never blocks on JSON-RPC delivery; excess chunks are
	// dropped instead of delaying command execution.
	maxPendingTerminalBytes = 4 << 20
)

// runTerminals buffers live process events until the run stream can emit them.
// It decouples the synchronous process observer from JSON-RPC writing.
type runTerminals struct {
	mu                 sync.Mutex
	pending            []app.ProcessEvent
	pendingOutputBytes int
	announced          map[string]bool
	wake               chan struct{}
	done               chan struct{}
	doneOnce           sync.Once
	live               int
	runEnded           bool
	closed             bool
}

func newRunTerminals() *runTerminals {
	return &runTerminals{
		announced: make(map[string]bool),
		wake:      make(chan struct{}, 1),
		done:      make(chan struct{}),
	}
}

// observe implements app.ProcessObserver. It only appends to a bounded buffer.
func (t *runTerminals) observe(event app.ProcessEvent) {
	if event.ToolCallID == "" {
		return
	}
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return
	}
	switch event.Kind {
	case exec.ProcessEventStart:
		t.live++
	case exec.ProcessEventExit:
		if t.live > 0 {
			t.live--
		}
	}
	if event.Kind == exec.ProcessEventOutput {
		if t.pendingOutputBytes+len(event.Data) > maxPendingTerminalBytes {
			t.mu.Unlock()
			return
		}
		t.pendingOutputBytes += len(event.Data)
	}
	t.pending = append(t.pending, event)
	t.finishLocked()
	t.mu.Unlock()
	t.signal()
}

// finishRun is called once the run reaches its terminal state. Terminal
// streams stay open until every already-started process exits.
func (t *runTerminals) finishRun() {
	t.mu.Lock()
	t.runEnded = true
	t.finishLocked()
	t.mu.Unlock()
	t.signal()
}

// finishLocked closes done once the run has ended and no process is live.
func (t *runTerminals) finishLocked() {
	if t.closed || (t.runEnded && t.live == 0) {
		t.doneOnce.Do(func() { close(t.done) })
	}
}

func (t *runTerminals) signal() {
	select {
	case t.wake <- struct{}{}:
	default:
	}
}

// announce allows events for one tool call to be emitted. A tool_call update
// must reach the client before its terminal content and output.
func (t *runTerminals) announce(callID string) {
	if callID == "" {
		return
	}
	t.mu.Lock()
	t.announced[callID] = true
	t.mu.Unlock()
	t.signal()
}

// takeAnnounced removes queued events for announced calls, preserving order.
func (t *runTerminals) takeAnnounced() []app.ProcessEvent {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.pending) == 0 {
		return nil
	}
	events := make([]app.ProcessEvent, 0, len(t.pending))
	remaining := make([]app.ProcessEvent, 0, len(t.pending))
	bytes := 0
	for _, event := range t.pending {
		if t.announced[event.ToolCallID] {
			events = append(events, event)
			continue
		}
		remaining = append(remaining, event)
		if event.Kind == exec.ProcessEventOutput {
			bytes += len(event.Data)
		}
	}
	t.pending = remaining
	t.pendingOutputBytes = bytes
	return events
}

// takeAll removes every queued event. It is used before a run's terminal state
// so already-exited commands report their exit status before the run goes idle.
func (t *runTerminals) takeAll() []app.ProcessEvent {
	t.mu.Lock()
	defer t.mu.Unlock()
	events := t.pending
	t.pending = nil
	t.pendingOutputBytes = 0
	return events
}

func (t *runTerminals) close() {
	t.mu.Lock()
	t.closed = true
	t.pending = nil
	t.pendingOutputBytes = 0
	t.finishLocked()
	t.mu.Unlock()
}

// terminalStream is one execute_command process exposed as an ACP terminal.
type terminalStream struct {
	id      string
	started bool
	exited  bool
}

// emitTerminals forwards buffered process events as ACP session updates.
func (s *runStreamState) emitTerminals(events []app.ProcessEvent) {
	if len(events) == 0 {
		return
	}
	if s.liveTerminals == nil {
		s.liveTerminals = make(map[string]*terminalStream)
	}
	for _, event := range events {
		emitTerminalEvent(s.server, s.sessionID, s.liveTerminals, event)
	}
}

func emitTerminalEvent(server *Server, sessionID string, live map[string]*terminalStream, event app.ProcessEvent) {
	callID := event.ToolCallID
	if callID == "" {
		return
	}
	terminal := live[callID]

	switch event.Kind {
	case exec.ProcessEventStart:
		if terminal != nil && terminal.started {
			return
		}
		snapshot := event.Snapshot
		if snapshot == nil {
			return
		}
		terminal = &terminalStream{id: event.ProcessID, started: true}
		live[callID] = terminal
		server.registerLiveTerminal(sessionID, terminal.id)
		server.notify("session/update", map[string]any{
			"sessionId": sessionID,
			"update": map[string]any{
				"sessionUpdate": "terminal_update",
				"terminalId":    terminal.id,
				"command":       snapshot.Command,
				"cwd":           snapshot.WorkingDir,
				"capabilities": map[string]any{
					"cancel": map[string]any{},
				},
			},
		})
		// Link the terminal to its tool call after the initial tool_call_update
		// frame has been sent. A client can also retain the terminal by ID alone.
		server.notify("session/update", map[string]any{
			"sessionId": sessionID,
			"update": map[string]any{
				"sessionUpdate": "tool_call_update",
				"toolCallId":    callID,
				"status":        "in_progress",
				"content": []map[string]any{
					{"type": "terminal", "terminalId": terminal.id},
				},
			},
		})
	case exec.ProcessEventOutput:
		if terminal == nil || !terminal.started || terminal.exited || len(event.Data) == 0 {
			return
		}
		for start := 0; start < len(event.Data); start += terminalChunkBytes {
			end := min(start+terminalChunkBytes, len(event.Data))
			server.notify("session/update", map[string]any{
				"sessionId": sessionID,
				"update": map[string]any{
					"sessionUpdate": "terminal_output_chunk",
					"terminalId":    terminal.id,
					"data":          base64.StdEncoding.EncodeToString(event.Data[start:end]),
				},
			})
		}
	case exec.ProcessEventExit:
		if terminal == nil || !terminal.started || terminal.exited {
			return
		}
		terminal.exited = true
		server.unregisterLiveTerminal(terminal.id)
		exitStatus := make(map[string]any)
		if snapshot := event.Snapshot; snapshot != nil {
			if snapshot.ExitCode != nil {
				exitStatus["exitCode"] = *snapshot.ExitCode
			}
			if snapshot.Signal != "" {
				exitStatus["signal"] = snapshot.Signal
			}
		}
		server.notify("session/update", map[string]any{
			"sessionId": sessionID,
			"update": map[string]any{
				"sessionUpdate": "terminal_update",
				"terminalId":    terminal.id,
				"exitStatus":    exitStatus,
				"capabilities":  map[string]any{},
			},
		})
	}
}

// terminalContent returns the terminal anchor for a tool call once its process
// has started.
func (s *runStreamState) terminalContent(callID string) map[string]any {
	return terminalContentFor(s.liveTerminals, callID)
}

func terminalContentFor(live map[string]*terminalStream, callID string) map[string]any {
	terminal := live[callID]
	if terminal == nil || !terminal.started {
		return nil
	}
	return map[string]any{"type": "terminal", "terminalId": terminal.id}
}
