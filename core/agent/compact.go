package agent

import (
	"context"
	"errors"
	"fmt"
	"reflect"

	"github.com/ijaidev/gojent/core/llm"
	"github.com/ijaidev/gojent/core/session"
)

// CompactionTrigger indicates why compaction ran.
type CompactionTrigger string

const (
	// CompactionProactive runs before a model step to keep the active
	// conversation within context limits.
	CompactionProactive CompactionTrigger = "proactive"
	// CompactionReactive runs after a context-overflow model failure so the
	// step can retry once with a compacted transcript.
	CompactionReactive CompactionTrigger = "reactive"
)

// CompactionRequest describes the active conversation state passed to a
// Compactor.
type CompactionRequest struct {
	// Step is the zero-based model step index.
	Step int
	// Trigger indicates whether compaction is proactive or reactive.
	Trigger CompactionTrigger
	// Messages is a deep copy of the active in-memory conversation, excluding
	// static agent instructions.
	Messages []llm.Message
	// Model is the active model identifier.
	Model string
	// Limits reports the active model's token limits.
	Limits llm.Limits
	// LastUsage is the prior model step's token usage, if any.
	LastUsage llm.Usage
	// Session identifies the active session, if any.
	Session *session.Session
}

// CompactionResult reports the outcome of a Compactor.Compact call.
type CompactionResult struct {
	// Messages is the replacement conversation when Compacted is true.
	Messages []llm.Message
	// Compacted reports whether the transcript was modified.
	Compacted bool
	// Usage reports any token usage consumed by compaction.
	Usage llm.Usage
}

// Compactor optionally compacts the active in-memory conversation before a
// model step (proactively) or after a context-overflow error (reactively).
type Compactor interface {
	Compact(ctx context.Context, req CompactionRequest) (CompactionResult, error)
}

// CompactorFunc adapts a function to Compactor.
type CompactorFunc func(ctx context.Context, req CompactionRequest) (CompactionResult, error)

// Compact implements Compactor.
func (f CompactorFunc) Compact(ctx context.Context, req CompactionRequest) (CompactionResult, error) {
	return f(ctx, req)
}

func (r *runner) compact(
	ctx context.Context,
	step int,
	trigger CompactionTrigger,
	lastUsage llm.Usage,
	conversation []llm.Message,
) ([]llm.Message, bool, error) {
	before := len(conversation)
	r.emit(CompactionStart{
		Step:           step,
		Trigger:        trigger,
		MessagesBefore: before,
	})

	compactCtx, compactBudget := withCompactionBudget(ctx)
	result, err := guardValue(func() (CompactionResult, error) {
		req := CompactionRequest{
			Step:      step,
			Trigger:   trigger,
			Messages:  llm.CloneMessages(conversation),
			Model:     r.opts.Model.ModelID(),
			Limits:    r.opts.Model.Info().Limits,
			LastUsage: lastUsage,
			Session:   cloneSession(r.opts.Session),
		}
		return r.opts.Compactor.Compact(compactCtx, req)
	})
	usage := result.Usage
	if !hasUsage(usage) {
		usage = compactBudget.snapshotUsage()
	}
	if err == nil && ctx.Err() != nil {
		err = r.contextError(ctx)
	}
	if err != nil {
		var panicErr *PanicError
		if !errors.As(err, &panicErr) {
			if ctx.Err() != nil {
				err = r.contextError(ctx)
			} else {
				err = fmt.Errorf("agent: compact: %w", err)
			}
		}
		if r.budget != nil && hasUsage(usage) {
			r.budget.recordUsage(usage)
		}
		r.emit(CompactionEnd{
			Step:           step,
			Trigger:        trigger,
			MessagesBefore: before,
			MessagesAfter:  before,
			Compacted:      false,
			Usage:          usage,
			Err:            err,
		})
		return conversation, false, err
	}

	if !result.Compacted {
		if r.budget != nil && hasUsage(usage) {
			r.budget.recordUsage(usage)
		}
		r.emit(CompactionEnd{
			Step:           step,
			Trigger:        trigger,
			MessagesBefore: before,
			MessagesAfter:  before,
			Compacted:      false,
			Usage:          usage,
		})
		return conversation, false, nil
	}

	if validErr := validateCompactedTranscript(result.Messages); validErr != nil {
		if r.budget != nil && hasUsage(usage) {
			r.budget.recordUsage(usage)
		}
		r.emit(CompactionEnd{
			Step:           step,
			Trigger:        trigger,
			MessagesBefore: before,
			MessagesAfter:  before,
			Compacted:      false,
			Usage:          usage,
			Err:            validErr,
		})
		return conversation, false, validErr
	}

	updated := llm.CloneMessages(result.Messages)
	r.reserveToolCallIDs(updated)
	if r.budget != nil && hasUsage(usage) {
		r.budget.recordUsage(usage)
	}
	r.emit(CompactionEnd{
		Step:           step,
		Trigger:        trigger,
		MessagesBefore: before,
		MessagesAfter:  len(updated),
		Compacted:      true,
		Usage:          usage,
	})
	return updated, true, nil
}

func (r *runner) reserveToolCallIDs(messages []llm.Message) {
	for i := range messages {
		for _, call := range messages[i].ToolCalls() {
			if call.CallID != "" {
				r.usedCallID[call.CallID] = true
			}
		}
	}
}

func validateCompactedTranscript(messages []llm.Message) error {
	if len(messages) == 0 {
		return fmt.Errorf("agent: invalid compacted transcript: %w: empty messages", llm.ErrInvalidMessage)
	}
	for i := range messages {
		for j, part := range messages[i].Content {
			if err := validateNonNilPart(part); err != nil {
				return fmt.Errorf("agent: invalid compacted transcript: message %d content[%d]: %w", i, j, err)
			}
		}
	}
	if err := llm.ValidateTranscript(messages); err != nil {
		return fmt.Errorf("agent: invalid compacted transcript: %w", err)
	}
	if last := messages[len(messages)-1]; last.Role == llm.RoleAssistant {
		for _, call := range last.ToolCalls() {
			switch call.EffectiveKind() {
			case llm.ToolKindFunction, llm.ToolKindCustom, llm.ToolKindMCP:
				return fmt.Errorf("agent: invalid compacted transcript: %w: unresolved trailing tool call %q", llm.ErrInvalidMessage, call.CallID)
			}
		}
	}
	return nil
}

func validateNonNilPart(part llm.Part) error {
	if err := checkPartPointer(part); err != nil {
		return err
	}
	if result, ok := part.(*llm.ToolResultPart); ok {
		for j, nested := range result.Content {
			// Check direct children without recursing into nested ToolResultPart
			// values (which are invalid and could form a cycle).
			if err := checkPartPointer(nested); err != nil {
				return fmt.Errorf("tool result content[%d]: %w", j, err)
			}
		}
	}
	return nil
}

func checkPartPointer(part llm.Part) error {
	if part == nil {
		return fmt.Errorf("%w: nil part", llm.ErrInvalidMessage)
	}
	rv := reflect.ValueOf(part)
	if rv.Kind() == reflect.Pointer && rv.IsNil() {
		return fmt.Errorf("%w: nil part (%T)", llm.ErrInvalidMessage, part)
	}
	return nil
}

func isContextOverflow(err error) bool {
	providerErr, ok := llm.AsError(err)
	return ok && providerErr.Kind == llm.KindContextOverflow
}

func hasUsage(u llm.Usage) bool {
	return u != (llm.Usage{})
}
