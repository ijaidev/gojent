package app

import (
	"context"
	"sync"

	"github.com/ijaidev/gojent/core/tool"
	"github.com/ijaidev/gojent/tools/exec"
)

// ProcessEvent is a live managed-process event tagged with the tool call that
// started the process.
type ProcessEvent struct {
	ToolCallID string
	exec.ProcessEvent
}

// ProcessObserver receives live lifecycle and output events for processes
// started by one run's execute_command tool. It is called synchronously on the
// process output path and must return promptly.
type ProcessObserver func(ProcessEvent)

// processBinding connects one execute_command tool call to the process it
// starts.
type processBinding struct {
	toolCallID string
	observer   ProcessObserver
	started    chan struct{}
}

// processHub routes manager-level process events to the per-run observer that
// started the process. Tool execution is sequential, but several runs can share
// one workspace manager, so starts are serialized until the process ID is known.
type processHub struct {
	startMu sync.Mutex

	mu      sync.Mutex
	pending *processBinding
	live    map[string]*processBinding
}

func newProcessHub() *processHub {
	return &processHub{live: make(map[string]*processBinding)}
}

// observe is installed as the manager observer. It binds the next start event
// to the pending tool call and forwards that process's events until it exits.
func (h *processHub) observe(event exec.ProcessEvent) {
	h.mu.Lock()
	var binding *processBinding
	switch event.Kind {
	case exec.ProcessEventStart:
		binding = h.pending
		h.pending = nil
		if binding != nil {
			h.live[event.ProcessID] = binding
			close(binding.started)
		}
	case exec.ProcessEventOutput, exec.ProcessEventExit:
		binding = h.live[event.ProcessID]
		if event.Kind == exec.ProcessEventExit {
			delete(h.live, event.ProcessID)
		}
	}
	h.mu.Unlock()

	if binding != nil && binding.observer != nil {
		binding.observer(ProcessEvent{ToolCallID: binding.toolCallID, ProcessEvent: event})
	}
}

// begin reserves the next process start for one tool call. The caller holds the
// start lock until the start event arrives or the tool returns without starting.
func (h *processHub) begin(toolCallID string, observer ProcessObserver) *processBinding {
	h.startMu.Lock()
	binding := &processBinding{
		toolCallID: toolCallID,
		observer:   observer,
		started:    make(chan struct{}),
	}
	h.mu.Lock()
	h.pending = binding
	h.mu.Unlock()
	return binding
}

func (h *processHub) end(binding *processBinding) {
	h.mu.Lock()
	if h.pending == binding {
		h.pending = nil
	}
	h.mu.Unlock()
	h.startMu.Unlock()
}

// observedTool tags every process started by an execute_command call with the
// call ID and the run's observer, then delegates the original tool unchanged.
type observedTool struct {
	inner    tool.Tool
	hub      *processHub
	observer ProcessObserver
}

func (h *processHub) wrap(tools []tool.Tool, observer ProcessObserver) []tool.Tool {
	wrapped := make([]tool.Tool, len(tools))
	copy(wrapped, tools)
	for index, impl := range wrapped {
		if impl.Spec().Name != "execute_command" {
			continue
		}
		wrapped[index] = &observedTool{inner: impl, hub: h, observer: observer}
	}
	return wrapped
}

func (t *observedTool) Spec() tool.Spec {
	return t.inner.Spec()
}

func (t *observedTool) Execute(ctx context.Context, call tool.Call) (tool.Result, error) {
	binding := t.hub.begin(call.ID, t.observer)

	// Release the start lock as soon as this call's process announces itself, or
	// when the tool returns without starting one. The tool itself stays on the
	// caller's goroutine so panic recovery and cancellation keep their semantics.
	release := make(chan struct{})
	go func() {
		select {
		case <-binding.started:
		case <-release:
		}
		t.hub.end(binding)
	}()
	defer close(release)

	return t.inner.Execute(ctx, call)
}
