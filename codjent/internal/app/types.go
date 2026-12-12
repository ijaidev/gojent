package app

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ijaidev/gojent/codjent/internal/harness"
	"github.com/ijaidev/gojent/core/llm"
	"github.com/ijaidev/gojent/core/tool"
)

var (
	// ErrThreadNotFound is returned when a thread does not exist.
	ErrThreadNotFound = errors.New("thread not found")
	// ErrRunNotFound is returned when a run does not exist.
	ErrRunNotFound = errors.New("run not found")
	// ErrThreadBusy is returned when a thread already has an active run.
	ErrThreadBusy = errors.New("thread already has an active run")
	// ErrRunFinished is returned when an operation needs an active run.
	ErrRunFinished = errors.New("run is already finished")
	// ErrClosed is returned after the service has begun shutting down.
	ErrClosed = errors.New("service is closed")
	// ErrInvalidInput is returned for invalid request data.
	ErrInvalidInput = errors.New("invalid input")
	// ErrCompactionCanceled is returned when explicit context compaction is
	// interrupted before its replacement history is persisted.
	ErrCompactionCanceled = errors.New("compaction canceled")
	// ErrProcessNotRunning is returned when a managed process is unknown or has
	// already exited.
	ErrProcessNotRunning = errors.New("process is not running")
)

const defaultThreadTitle = "New thread"

// CollaborationMode controls how a thread collaborates: execute normally or
// plan before touching the workspace.
type CollaborationMode string

const (
	// CollaborationDefault executes tools normally.
	CollaborationDefault CollaborationMode = "default"
	// CollaborationPlan restricts mutating tools to planning.
	CollaborationPlan CollaborationMode = "plan"
	// DefaultCollaborationMode is the safe default.
	DefaultCollaborationMode = CollaborationDefault
)

// Valid reports whether the mode is recognized.
func (m CollaborationMode) Valid() bool {
	return m == CollaborationDefault || m == CollaborationPlan
}

// validReasoningLevel reports whether a thread reasoning level is recognized.
// The empty level means the agent default.
func validReasoningLevel(level llm.ReasoningLevel) bool {
	switch level {
	case "", llm.ReasoningLevelNone, llm.ReasoningLevelMinimal,
		llm.ReasoningLevelLow, llm.ReasoningLevelMedium, llm.ReasoningLevelHigh:
		return true
	default:
		return false
	}
}

// DefaultThreadPageLimit is the page size used when a caller omits a limit.
const DefaultThreadPageLimit = 50

// MaxThreadPageLimit caps a caller-requested page size.
const MaxThreadPageLimit = 200

// Thread is a persisted conversation and its model settings.
type Thread struct {
	ID                  string             `json:"id"`
	Title               string             `json:"title"`
	Provider            string             `json:"provider"`
	Model               string             `json:"model"`
	Cwd                 string             `json:"cwd"`
	AdditionalDirs      []string           `json:"additional_dirs,omitempty"`
	ReasoningLevel      llm.ReasoningLevel `json:"reasoning_level,omitempty"`
	CollaborationMode   CollaborationMode  `json:"collaboration_mode"`
	ParentThreadID      string             `json:"parent_thread_id,omitempty"`
	SubagentProfile     string             `json:"subagent_profile,omitempty"`
	SubagentDescription string             `json:"subagent_description,omitempty"`
	SubagentBranch      string             `json:"subagent_branch,omitempty"`
	CreatedAt           time.Time          `json:"created_at"`
	UpdatedAt           time.Time          `json:"updated_at"`
}

// ThreadCursor marks a page boundary in a thread listing.
type ThreadCursor struct {
	UpdatedAt time.Time `json:"updated_at"`
	ID        string    `json:"id"`
}

// ThreadFilter selects a page of threads. An empty Cwd matches every workspace.
// IncludeUnassigned also matches threads whose cwd is empty because they
// predate per-thread workspaces; the service resolves those to its workspace.
// By default child threads (ParentThreadID != "") are omitted unless
// IncludeChildren is true or ParentThreadID is specified.
type ThreadFilter struct {
	Cwd               string
	After             *ThreadCursor
	Limit             int
	IncludeUnassigned bool
	IncludeChildren   bool
	ParentThreadID    string
}

// ThreadPage is one page of threads. Next is set only when another page exists.
type ThreadPage struct {
	Threads []*Thread     `json:"threads"`
	Next    *ThreadCursor `json:"next,omitempty"`
}

// Message is one persisted conversation message: the canonical provider-neutral
// payload plus the app envelope (identity, thread, timestamp).
type Message struct {
	ID        string      `json:"id"`
	ThreadID  string      `json:"thread_id"`
	Payload   llm.Message `json:"-"`
	CreatedAt time.Time   `json:"created_at"`
}

// Role returns the canonical message role.
func (m *Message) Role() llm.Role {
	if m == nil {
		return ""
	}
	return m.Payload.Role
}

// Text returns the textual content of a message.
func (m *Message) Text() string {
	if m == nil {
		return ""
	}
	return m.Payload.Text()
}

// ToolCalls returns the canonical tool calls in content order.
func (m *Message) ToolCalls() []llm.ToolCall {
	if m == nil {
		return nil
	}
	return m.Payload.ToolCalls()
}

// ToolResults returns the canonical tool results in content order.
func (m *Message) ToolResults() []llm.ToolResult {
	if m == nil {
		return nil
	}
	return m.Payload.ToolResults()
}

// Thinking returns the readable reasoning content in part order.
func (m *Message) Thinking() string {
	if m == nil {
		return ""
	}
	return reasoningText(m.Payload.Content)
}

// ToLLM returns a deep copy of the canonical payload with empty text parts
// removed. Some providers reject empty text content.
//
// A partial (incomplete or failed) message also drops reasoning parts from the
// replay copy: their provider replay metadata was never captured, and adapters
// such as OpenAI Responses reject free-form reasoning text. The original
// message keeps the reasoning for display.
func (m *Message) ToLLM() llm.Message {
	if m == nil {
		return llm.Message{}
	}
	payload := m.Payload.Clone()
	if payload.Status == llm.MessageStatusIncomplete || payload.Status == llm.MessageStatusFailed {
		payload.Content = withoutReasoningParts(payload.Content)
	}
	payload.Content = llm.NonEmptyParts(payload.Content)
	return payload
}

func withoutReasoningParts(parts []llm.Part) []llm.Part {
	filtered := parts[:0]
	for _, part := range parts {
		if _, ok := part.(*llm.ReasoningPart); ok {
			continue
		}
		filtered = append(filtered, part)
	}
	return filtered
}

func reasoningText(parts []llm.Part) string {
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

// CreateThreadInput is the request body for creating a thread.
type CreateThreadInput struct {
	Title               string             `json:"title"`
	Provider            string             `json:"provider"`
	Model               string             `json:"model"`
	Cwd                 string             `json:"cwd,omitempty"`
	AdditionalDirs      []string           `json:"additional_dirs,omitempty"`
	ReasoningLevel      llm.ReasoningLevel `json:"reasoning_level,omitempty"`
	CollaborationMode   CollaborationMode  `json:"collaboration_mode,omitempty"`
	ParentThreadID      string             `json:"parent_thread_id,omitempty"`
	SubagentProfile     string             `json:"subagent_profile,omitempty"`
	SubagentDescription string             `json:"subagent_description,omitempty"`
	SubagentBranch      string             `json:"subagent_branch,omitempty"`
	// AllowUnconfiguredProvider lets an ACP client open a session before any
	// LLM provider is configured, deferring model selection until a turn runs.
	AllowUnconfiguredProvider bool `json:"-"`
}

// ToolApprovalRequest describes one tool call an approval policy must decide.
type ToolApprovalRequest struct {
	ToolCallID string `json:"tool_call_id"`
	Name       string `json:"name"`
	Arguments  string `json:"arguments"`
}

// ToolApprovalDecision is an approval policy's verdict for one tool call.
type ToolApprovalDecision struct {
	Allow bool   `json:"allow"`
	Note  string `json:"note,omitempty"`
}

// ToolApprovalFunc gates tool calls for one run. When nil, mutating tool calls
// fail closed.
type ToolApprovalFunc func(ctx context.Context, req ToolApprovalRequest) (ToolApprovalDecision, error)

// StartMessageInput is the request body for starting a user message. Content
// may be empty when at least one attachment is present.
type StartMessageInput struct {
	Content     string            `json:"content"`
	Attachments []AttachmentInput `json:"attachments,omitempty"`
	// Approval gates tool calls for this run.
	Approval ToolApprovalFunc `json:"-"`
	// Observer receives live process events for this run's execute_command
	// calls when set.
	Observer ProcessObserver `json:"-"`
	// Tools are transport-provided tools, such as MCP server tools, available
	// only to this run. They are added to the workspace tool set.
	Tools []tool.Tool `json:"-"`
	// Subagents overrides the service-managed subagent host for this run when
	// a transport (such as ACP) owns its own SessionSubagents instance.
	Subagents *SessionSubagents `json:"-"`
	// Instructions append transport-provided system context, such as MCP
	// server instructions, to the workspace instructions for this run.
	Instructions []string `json:"-"`
	// Skills optionally supplies a pre-discovered session skill catalog so
	// ACP command advertisement and model runs share the same snapshot.
	Skills *harness.SkillCatalog `json:"-"`
}

// UpdateThreadInput is a partial thread update.
type UpdateThreadInput struct {
	Title             *string             `json:"title,omitempty"`
	Provider          *string             `json:"provider,omitempty"`
	Model             *string             `json:"model,omitempty"`
	Cwd               *string             `json:"cwd,omitempty"`
	AdditionalDirs    *[]string           `json:"additional_dirs,omitempty"`
	ReasoningLevel    *llm.ReasoningLevel `json:"reasoning_level,omitempty"`
	CollaborationMode *CollaborationMode  `json:"collaboration_mode,omitempty"`
}

// ThreadDetail is a thread with its full transcript.
type ThreadDetail struct {
	Thread    *Thread    `json:"thread"`
	Messages  []*Message `json:"messages"`
	ActiveRun *RunInfo   `json:"active_run,omitempty"`
}

func messageFromLLM(threadID string, m *llm.Message, now time.Time) *Message {
	payload := m.Clone()
	payload.Content = llm.NonEmptyParts(payload.Content)
	if len(payload.Content) == 0 {
		return nil
	}
	return &Message{
		ID:        newID("msg"),
		ThreadID:  threadID,
		Payload:   payload,
		CreatedAt: now,
	}
}

func userMessageWithParts(threadID string, parts []llm.Part, now time.Time) *Message {
	return &Message{
		ID:        newID("msg"),
		ThreadID:  threadID,
		Payload:   llm.UserMessageWithParts(parts...),
		CreatedAt: now,
	}
}

func newID(prefix string) string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%s_%d", prefix, time.Now().UnixNano())
	}
	return prefix + "_" + hex.EncodeToString(b[:])
}

func truncateTitle(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = strings.TrimSpace(s[:i])
	}
	const maxRunes = 60
	if utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	runes := []rune(s)
	return strings.TrimSpace(string(runes[:maxRunes])) + "…"
}
