package exec

import "time"

// ProcessEventKind identifies a live process lifecycle event.
type ProcessEventKind string

const (
	// ProcessEventStart reports that a managed process started.
	ProcessEventStart ProcessEventKind = "start"
	// ProcessEventOutput reports a live stdout or stderr chunk.
	ProcessEventOutput ProcessEventKind = "output"
	// ProcessEventExit reports the final state of a reaped process.
	ProcessEventExit ProcessEventKind = "exit"
)

// ProcessStream identifies the output stream of an output event.
type ProcessStream string

const (
	// ProcessStdout is standard output.
	ProcessStdout ProcessStream = "stdout"
	// ProcessStderr is standard error.
	ProcessStderr ProcessStream = "stderr"
)

// ProcessEvent is a live lifecycle or output notification for a managed
// process. Start and exit events carry a snapshot; output events carry a copy
// of the chunk in Data, so observers may retain or modify it without affecting
// buffered reads.
type ProcessEvent struct {
	Kind       ProcessEventKind `json:"kind"`
	ProcessID  string           `json:"process_id"`
	Stream     ProcessStream    `json:"stream,omitempty"`
	Data       []byte           `json:"data,omitempty"`
	Snapshot   *Snapshot        `json:"snapshot,omitempty"`
	ObservedAt time.Time        `json:"observed_at"`
}

// ProcessObserver receives live process events synchronously as output is
// written and as a process is reaped. It runs on the process output path, so
// it should return promptly and must not call Manager.Close, Manager.Kill, or
// Manager.Wait. A panic is recovered and cannot break buffering, reaping, or
// manager shutdown.
type ProcessObserver func(ProcessEvent)

// emit delivers one event, recovering observer panics.
func (p *process) emit(event ProcessEvent) {
	if p.observer == nil {
		return
	}
	defer func() {
		_ = recover()
	}()
	p.observer(event)
}

func (p *process) emitStart(snap Snapshot) {
	if p.observer == nil {
		return
	}
	// The start event reports lifecycle only. Output written before the
	// snapshot is excluded here and delivered by the output events instead.
	snap.Tail = ""
	snap.StdoutBytes = 0
	snap.StderrBytes = 0
	snap.OmittedBytes = 0
	snap.LastOutputAt = nil
	snap.NextCursor = 0

	p.observeMu.Lock()
	defer p.observeMu.Unlock()
	p.emit(ProcessEvent{
		Kind:       ProcessEventStart,
		ProcessID:  p.id,
		Snapshot:   &snap,
		ObservedAt: time.Now(),
	})
}

func (p *process) emitOutput(stream ProcessStream, data []byte) {
	if p.observer == nil {
		return
	}
	// Output starts only after the start event has been delivered, so a slow
	// start observer cannot reorder events behind live output.
	<-p.startEventDone

	copied := make([]byte, len(data))
	copy(copied, data)

	p.observeMu.Lock()
	defer p.observeMu.Unlock()
	p.emit(ProcessEvent{
		Kind:       ProcessEventOutput,
		ProcessID:  p.id,
		Stream:     stream,
		Data:       copied,
		ObservedAt: time.Now(),
	})
}

func (p *process) emitExit() {
	if p.observer == nil {
		return
	}
	// The reaper may finish before Start delivers the start event; wait so an
	// exit event never precedes it.
	<-p.startEventDone

	p.observeMu.Lock()
	defer p.observeMu.Unlock()
	snap := p.snapshot(time.Now())
	p.emit(ProcessEvent{
		Kind:       ProcessEventExit,
		ProcessID:  p.id,
		Snapshot:   &snap,
		ObservedAt: time.Now(),
	})
}
