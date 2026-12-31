// Package mockllm provides a deterministic in-memory model for tests,
// examples, and local simulation.
package mockllm

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/ijaidev/gojent/core/llm"
)

const defaultResponseText = "Mock LLM response"

// Turn describes one scripted model response.
type Turn struct {
	// Text is the assistant text content emitted for this turn.
	Text string
	// Reasoning is the reasoning trace emitted before text content.
	Reasoning string
	// ToolCalls are the tool calls requested in this turn.
	ToolCalls []llm.ToolCall
	// Usage overrides the model's default usage for this turn when non-zero.
	Usage llm.Usage
	// FinishReason overrides the default finish reason when non-empty.
	// When empty, it defaults to llm.FinishReasonTool when ToolCalls is
	// non-empty, otherwise llm.FinishReasonStop. Non-stop/non-tool finish
	// reasons (such as llm.FinishReasonLength or llm.FinishReasonContentFilter)
	// report llm.MessageStatusIncomplete, matching real provider adapters.
	FinishReason llm.FinishReason
	// Err, when non-nil, is returned directly by both Generate and Stream.
	Err error
}

// Model is a thread-safe mock implementation of llm.Model and llm.Streamer.
type Model struct {
	mu             sync.RWMutex
	modelID        string
	responses      []string
	turns          []Turn
	callIndex      int
	calls          []llm.Request
	customFn       func(ctx context.Context, req *llm.Request) (*llm.Response, error)
	customStreamFn func(ctx context.Context, req *llm.Request) (llm.Stream, error)
	usage          llm.Usage
	reasoning      string
	toolCalls      []llm.ToolCall
	provider       string
	providerValue  any
	features       llm.Features
}

var (
	_ llm.Model    = (*Model)(nil)
	_ llm.Streamer = (*Model)(nil)
)

// Option configures a Model.
type Option func(*Model)

// DefaultFeatures is the capability set a mock model advertises. It mirrors a
// fully featured adapter so agent capability checks pass.
func DefaultFeatures() llm.Features {
	return llm.Features{
		Streaming:         true,
		Tools:             true,
		ParallelToolCalls: true,
		StrictJSONSchema:  true,
		Reasoning:         true,
		ReasoningSummary:  true,
		Vision:            true,
		AudioIn:           true,
		Video:             true,
		Documents:         true,
		PromptCaching:     llm.CacheModeAutomatic,
		PromptCacheTTL:    true,
		PromptCacheKey:    true,
	}
}

// WithModelID configures a custom model identifier.
func WithModelID(id string) Option {
	return func(m *Model) { m.modelID = id }
}

// WithCustomHandler configures a dynamic generate handler.
func WithCustomHandler(fn func(ctx context.Context, req *llm.Request) (*llm.Response, error)) Option {
	return func(m *Model) { m.customFn = fn }
}

// WithCustomStreamHandler configures a dynamic stream handler.
func WithCustomStreamHandler(fn func(ctx context.Context, req *llm.Request) (llm.Stream, error)) Option {
	return func(m *Model) { m.customStreamFn = fn }
}

// WithUsage configures token usage.
func WithUsage(usage llm.Usage) Option {
	return func(m *Model) { m.usage = usage }
}

// WithReasoning configures a reasoning trace emitted before the text response.
func WithReasoning(text string) Option {
	return func(m *Model) { m.reasoning = text }
}

// WithToolCalls configures tool calls returned on generation.
func WithToolCalls(calls ...llm.ToolCall) Option {
	cloned := cloneCalls(calls)
	return func(m *Model) { m.toolCalls = cloneCalls(cloned) }
}

// WithTurns configures an ordered sequence of scripted model turns. Each
// Generate or Stream call consumes the next turn and repeats the final turn
// once exhausted. Passing no turns clears scripted turns so calls fall back to
// the text responses supplied to New. Applying WithTurns rewinds the turn index
// to 0.
func WithTurns(turns ...Turn) Option {
	cloned := cloneTurns(turns)
	return func(m *Model) {
		m.turns = cloneTurns(cloned)
		m.callIndex = 0
	}
}

// WithProviderMetadata attaches provider metadata to the first response part.
// It exercises the per-part replay-state path in the shared conformance suite.
func WithProviderMetadata(provider string, value any) Option {
	return func(m *Model) {
		m.provider = provider
		m.providerValue = value
	}
}

// WithFeatures overrides the advertised capability set.
func WithFeatures(features llm.Features) Option {
	return func(m *Model) { m.features = features }
}

// New creates a Model that cycles through the supplied text responses.
func New(texts ...string) *Model {
	responses := slices.Clone(texts)
	if len(responses) == 0 {
		responses = []string{defaultResponseText}
	}
	return &Model{
		modelID:   "mock-llm",
		responses: responses,
		calls:     make([]llm.Request, 0),
		usage: llm.Usage{
			PromptTokens:     10,
			CompletionTokens: 20,
			TotalTokens:      30,
		},
		features: DefaultFeatures(),
	}
}

// ApplyOptions applies configuration options.
func (m *Model) ApplyOptions(opts ...Option) *Model {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, opt := range opts {
		if opt != nil {
			opt(m)
		}
	}
	return m
}

// ModelID returns the mock model identifier.
func (m *Model) ModelID() string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.modelID
}

// Info reports static model metadata.
func (m *Model) Info() llm.Info {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return llm.Info{
		Provider: "mock",
		Model:    m.modelID,
		Limits: llm.Limits{
			ContextWindow: 128_000,
			MaxOutput:     4_096,
		},
		Features: m.features,
	}
}

type resolvedTurn struct {
	text          string
	reasoning     string
	toolCalls     []llm.ToolCall
	usage         llm.Usage
	finishReason  llm.FinishReason
	err           error
	provider      string
	providerValue any
	modelID       string
	index         int
}

// Generate implements llm.Model.
func (m *Model) Generate(ctx context.Context, req *llm.Request) (*llm.Response, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	m.mu.Lock()
	m.calls = append(m.calls, cloneRequest(req))
	custom := m.customFn
	var step resolvedTurn
	if custom == nil {
		step = m.nextResolvedTurnLocked()
	}
	m.mu.Unlock()

	if custom != nil {
		return custom(ctx, req)
	}
	if step.err != nil {
		return nil, step.err
	}

	parts := buildParts(step.text, step.reasoning, step.toolCalls)
	if len(parts) == 0 {
		parts = []llm.Part{llm.NewTextPart(defaultResponseText)}
	}
	if step.provider != "" {
		if err := parts[0].Meta().Set(step.provider, step.providerValue); err != nil {
			return nil, fmt.Errorf("mockllm: set provider metadata: %w", err)
		}
	}
	status := messageStatus(step.finishReason)
	message := llm.AssistantMessageWithParts(parts...)
	message.Status = status

	return &llm.Response{
		ID:              fmt.Sprintf("mock-%d", step.index),
		Model:           step.modelID,
		Message:         message,
		Status:          status,
		FinishReason:    step.finishReason,
		RawFinishReason: rawFinishReason(step.finishReason),
		Usage:           step.usage,
	}, nil
}

// Stream implements llm.Streamer.
func (m *Model) Stream(ctx context.Context, req *llm.Request) (llm.Stream, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	m.mu.Lock()
	m.calls = append(m.calls, cloneRequest(req))
	custom := m.customStreamFn
	var step resolvedTurn
	if custom == nil {
		step = m.nextResolvedTurnLocked()
	}
	m.mu.Unlock()

	if custom != nil {
		return custom(ctx, req)
	}
	if step.err != nil {
		return nil, step.err
	}

	events, err := buildEvents(step)
	if err != nil {
		return nil, err
	}
	return llm.NewSliceStream(ctx, events), nil
}

func (m *Model) nextResolvedTurnLocked() resolvedTurn {
	step := resolvedTurn{
		usage:         m.usage,
		provider:      m.provider,
		providerValue: m.providerValue,
		modelID:       m.modelID,
	}
	idx := m.callIndex
	m.callIndex++
	if len(m.turns) > 0 {
		turn := m.turns[min(idx, len(m.turns)-1)]
		step.text = turn.Text
		step.reasoning = turn.Reasoning
		step.toolCalls = cloneCalls(turn.ToolCalls)
		if turn.Usage != (llm.Usage{}) {
			step.usage = turn.Usage
		}
		step.finishReason = turn.FinishReason
		step.err = turn.Err
	} else {
		if len(m.responses) > 0 {
			step.text = m.responses[min(idx, len(m.responses)-1)]
		}
		step.reasoning = m.reasoning
		step.toolCalls = cloneCalls(m.toolCalls)
	}
	if step.finishReason == "" {
		if len(step.toolCalls) > 0 {
			step.finishReason = llm.FinishReasonTool
		} else {
			step.finishReason = llm.FinishReasonStop
		}
	}
	step.index = m.callIndex
	return step
}

// messageStatus maps a terminal finish reason to canonical message status.
// Only a normal stop or a tool request counts as a completed turn, matching
// the real provider adapters.
func messageStatus(reason llm.FinishReason) llm.MessageStatus {
	switch reason {
	case llm.FinishReasonStop, llm.FinishReasonTool, "":
		return llm.MessageStatusCompleted
	default:
		return llm.MessageStatusIncomplete
	}
}

func rawFinishReason(reason llm.FinishReason) string {
	switch reason {
	case llm.FinishReasonTool:
		return "tool_calls"
	default:
		return string(reason)
	}
}

func buildParts(text, reasoning string, calls []llm.ToolCall) []llm.Part {
	parts := make([]llm.Part, 0, len(calls)+2)
	if reasoning != "" {
		parts = append(parts, llm.NewReasoningPart(reasoning))
	}
	if text != "" {
		parts = append(parts, llm.NewTextPart(text))
	}
	for _, call := range calls {
		parts = append(parts, llm.NewToolCallPart(call))
	}
	return parts
}

func buildEvents(step resolvedTurn) ([]llm.StreamEvent, error) {
	if step.text == "" && step.reasoning == "" && len(step.toolCalls) == 0 {
		step.text = defaultResponseText
	}
	events := []llm.StreamEvent{llm.MessageStart{
		ID:    fmt.Sprintf("mock-%d", step.index),
		Model: step.modelID,
	}}

	next := 0
	attachMetadata := func(slot int, part llm.Part) (llm.Part, error) {
		if slot == 0 && step.provider != "" {
			if err := part.Meta().Set(step.provider, step.providerValue); err != nil {
				return nil, fmt.Errorf("mockllm: set provider metadata: %w", err)
			}
		}
		return part, nil
	}

	if step.reasoning != "" {
		slot := next
		next++
		part, err := attachMetadata(slot, llm.NewReasoningPart(""))
		if err != nil {
			return nil, err
		}
		events = append(events, llm.PartStart{Index: slot, Part: part})
		for _, fragment := range fragments(step.reasoning) {
			events = append(events, llm.PartDelta{Index: slot, Kind: llm.PartTypeReasoning, Text: fragment})
		}
		events = append(events, llm.PartEnd{Index: slot})
	}
	if step.text != "" {
		slot := next
		next++
		part, err := attachMetadata(slot, llm.NewTextPart(""))
		if err != nil {
			return nil, err
		}
		events = append(events, llm.PartStart{Index: slot, Part: part})
		for _, fragment := range fragments(step.text) {
			events = append(events, llm.PartDelta{Index: slot, Kind: llm.PartTypeText, Text: fragment})
		}
		events = append(events, llm.PartEnd{Index: slot})
	}
	for _, call := range step.toolCalls {
		slot := next
		next++
		canonical := llm.NewToolCallPart(call)
		part, err := attachMetadata(slot, llm.NewToolCallPart(llm.ToolCall{
			ItemID: canonical.ItemID,
			CallID: canonical.CallID,
			Name:   canonical.Name,
			Kind:   canonical.Kind,
			Status: canonical.Status,
		}))
		if err != nil {
			return nil, err
		}
		events = append(events, llm.PartStart{Index: slot, Part: part})
		if len(canonical.Input) > 0 {
			events = append(events, llm.PartDelta{
				Index: slot,
				Kind:  llm.PartTypeToolCall,
				Call: &llm.ToolCallDelta{
					ItemID:        canonical.ItemID,
					CallID:        canonical.CallID,
					Name:          canonical.Name,
					InputSnapshot: slices.Clone(canonical.Input),
				},
			})
		}
		events = append(events, llm.PartEnd{Index: slot})
	}

	events = append(events, llm.MessageEnd{
		Status:          messageStatus(step.finishReason),
		FinishReason:    step.finishReason,
		RawFinishReason: rawFinishReason(step.finishReason),
		Usage:           step.usage,
	})
	return events, nil
}

// fragments splits text into word-sized pieces for streaming. Every fragment
// is non-empty and concatenating them returns the original text.
func fragments(text string) []string {
	if text == "" {
		return nil
	}
	var out []string
	var current strings.Builder
	runes := []rune(text)
	for i, r := range runes {
		current.WriteRune(r)
		if r == ' ' || r == '\n' || r == '\t' || i == len(runes)-1 {
			out = append(out, current.String())
			current.Reset()
		}
	}
	if current.Len() > 0 {
		out = append(out, current.String())
	}
	return out
}

// Calls returns deep copies of the recorded requests.
func (m *Model) Calls() []llm.Request {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]llm.Request, len(m.calls))
	for i := range m.calls {
		out[i] = *m.calls[i].Clone()
	}
	return out
}

// LastCall returns a copy of the most recent request, or nil.
func (m *Model) LastCall() *llm.Request {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if len(m.calls) == 0 {
		return nil
	}
	return m.calls[len(m.calls)-1].Clone()
}

// CallCount returns the number of Generate or Stream calls.
func (m *Model) CallCount() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return len(m.calls)
}

// SetToolCalls configures tool calls for future generations.
func (m *Model) SetToolCalls(calls ...llm.ToolCall) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.toolCalls = cloneCalls(calls)
}

// SetTurns replaces the scripted turn sequence and rewinds the turn index to 0
// without clearing recorded call history. Passing no turns clears scripted turns
// so future calls fall back to the text responses supplied to New.
func (m *Model) SetTurns(turns ...Turn) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.turns = cloneTurns(turns)
	m.callIndex = 0
}

// Reset clears recorded calls, any tool calls configured via WithToolCalls or
// SetToolCalls, and rewinds the response and turn index to 0. Configured text
// responses and scripted turns are preserved for replay.
func (m *Model) Reset() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.callIndex = 0
	m.calls = make([]llm.Request, 0)
	m.toolCalls = nil
}

func cloneRequest(req *llm.Request) llm.Request {
	if req == nil {
		return llm.Request{}
	}
	return *req.Clone()
}

func cloneCalls(calls []llm.ToolCall) []llm.ToolCall {
	if len(calls) == 0 {
		return nil
	}
	out := make([]llm.ToolCall, len(calls))
	for i, call := range calls {
		call.Input = slices.Clone(call.Input)
		out[i] = call
	}
	return out
}

func cloneTurns(turns []Turn) []Turn {
	if len(turns) == 0 {
		return nil
	}
	out := make([]Turn, len(turns))
	for i := range turns {
		out[i] = turns[i]
		out[i].ToolCalls = cloneCalls(turns[i].ToolCalls)
	}
	return out
}
