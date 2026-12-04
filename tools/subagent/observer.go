package subagent

import (
	"time"

	"github.com/ijaidev/gojent/core/agent"
	"github.com/ijaidev/gojent/core/llm"
)

// EventKind identifies a live subagent lifecycle or agent-execution event.
type EventKind string

const (
	// EventCreated is emitted synchronously when a subagent is registered before
	// any turn starts or Spawn returns.
	EventCreated EventKind = "created"
	// EventTurnStarted is emitted when a subagent begins a turn.
	EventTurnStarted EventKind = "turn_started"
	// EventAgentEvent wraps a live core/agent Event emitted by the subagent run.
	EventAgentEvent EventKind = "agent_event"
	// EventTurnCompleted is emitted when a subagent finishes a turn.
	EventTurnCompleted EventKind = "turn_completed"
	// EventUpdated is emitted when a subagent's metadata or workspace changes
	// (e.g., foreground-to-background promotion or workspace cleanup).
	EventUpdated EventKind = "updated"
	// EventCompleted is emitted when a subagent finishes all turns cleanly.
	EventCompleted EventKind = "completed"
	// EventFailed is emitted when a subagent terminates with an error.
	EventFailed EventKind = "failed"
	// EventCanceled is emitted when a subagent terminates due to cancellation.
	EventCanceled EventKind = "canceled"
)

// Event is a live lifecycle or execution notification for a managed subagent.
type Event struct {
	Kind             EventKind        `json:"kind"`
	SubagentID       string           `json:"subagent_id"`
	ParentSubagentID string           `json:"parent_subagent_id,omitempty"`
	SessionID        string           `json:"session_id,omitempty"`
	ParentSessionID  string           `json:"parent_session_id,omitempty"`
	ParentCallID     string           `json:"parent_call_id,omitempty"`
	Profile          string           `json:"profile"`
	Title            string           `json:"title,omitempty"`
	Description      string           `json:"description,omitempty"`
	Prompt           string           `json:"prompt,omitempty"`
	Turn             int              `json:"turn,omitempty"`
	Snapshot         *Snapshot        `json:"snapshot,omitempty"`
	AgentEvent       agent.Event      `json:"-"`
	FinishReason     llm.FinishReason `json:"finish_reason,omitempty"`
	Usage            llm.Usage        `json:"usage"`
	Error            string           `json:"error,omitempty"`
	ObservedAt       time.Time        `json:"observed_at"`
}

// Observer receives live subagent lifecycle and child agent events. Delivery is
// serialized in strict causal order per subagent, and panics inside an observer
// are recovered so they never break execution or cleanup.
type Observer func(Event)

func emitSafe(obs Observer, ev Event) {
	if obs == nil {
		return
	}
	defer func() {
		_ = recover()
	}()
	obs(ev)
}

func (s *managedSubagent) emitCreated(snap Snapshot) {
	if s.observer == nil {
		close(s.createdDone)
		return
	}
	s.observeMu.Lock()
	defer s.observeMu.Unlock()
	emitSafe(s.observer, Event{
		Kind:             EventCreated,
		SubagentID:       s.id,
		ParentSubagentID: s.parentSubagentID,
		SessionID:        s.session.ID,
		ParentSessionID:  s.parentSessionID,
		ParentCallID:     s.parentCallID,
		Profile:          s.profile.Name,
		Title:            s.title,
		Description:      s.description,
		Prompt:           s.initialPrompt,
		Snapshot:         &snap,
		ObservedAt:       time.Now(),
	})
	close(s.createdDone)
}

func (s *managedSubagent) emitEvent(ev Event) {
	if s.observer == nil {
		return
	}
	<-s.createdDone
	s.observeMu.Lock()
	defer s.observeMu.Unlock()
	if ev.ObservedAt.IsZero() {
		ev.ObservedAt = time.Now()
	}
	ev.SubagentID = s.id
	ev.ParentSubagentID = s.parentSubagentID
	ev.SessionID = s.session.ID
	ev.ParentSessionID = s.parentSessionID
	ev.ParentCallID = s.parentCallID
	ev.Profile = s.profile.Name
	ev.Title = s.title
	ev.Description = s.description
	emitSafe(s.observer, ev)
}
