package compaction

import (
	"context"
	"fmt"

	"github.com/ijaidev/gojent/core/agent"
	"github.com/ijaidev/gojent/core/llm"
)

const defaultWindowMaxTokensFraction = 0.80

var _ agent.Compactor = (*SlidingWindow)(nil)

// SlidingWindowConfig configures turn-safe sliding-window trimming.
type SlidingWindowConfig struct {
	// MaxTurns caps the number of non-instruction turns kept. Zero disables
	// the turn-count limit.
	MaxTurns int
	// MaxTokens caps the total estimated tokens kept (including any leading
	// system/developer prefix). When zero, MaxTokensFraction of
	// req.Limits.ContextWindow is used if configured.
	MaxTokens int
	// MaxTokensFraction caps total estimated tokens at
	// ContextWindow * MaxTokensFraction. Defaults to 0.80 when MaxTurns,
	// MaxTokens, and MaxTokensFraction are all zero.
	MaxTokensFraction float64
	// Estimator estimates token counts. Defaults to DefaultTokenEstimator().
	Estimator TokenEstimator
}

// SlidingWindow implements agent.Compactor by dropping the oldest complete
// conversational turns when bounds are exceeded while preserving leading
// system/developer instructions and the newest complete turns within budget.
type SlidingWindow struct {
	maxTurns          int
	maxTokens         int
	maxTokensFraction float64
	estimator         TokenEstimator
}

// NewSlidingWindow validates cfg and constructs a SlidingWindow trimmer.
func NewSlidingWindow(cfg SlidingWindowConfig) (*SlidingWindow, error) {
	if cfg.MaxTurns < 0 || cfg.MaxTokens < 0 {
		return nil, fmt.Errorf("%w: max_turns and max_tokens cannot be negative", ErrInvalidConfig)
	}
	if err := validateFraction("max_tokens_fraction", cfg.MaxTokensFraction); err != nil {
		return nil, err
	}

	frac := cfg.MaxTokensFraction
	if cfg.MaxTurns == 0 && cfg.MaxTokens == 0 && frac == 0 {
		frac = defaultWindowMaxTokensFraction
	}

	return &SlidingWindow{
		maxTurns:          cfg.MaxTurns,
		maxTokens:         cfg.MaxTokens,
		maxTokensFraction: frac,
		estimator:         resolveEstimator(cfg.Estimator),
	}, nil
}

// Compact implements agent.Compactor.
//
// Leading RoleSystem and RoleDeveloper messages are always retained, and whole
// turns are never split. When nothing older can safely be dropped or the
// transcript is already within bounds, Compact returns Compacted: false.
func (w *SlidingWindow) Compact(ctx context.Context, req agent.CompactionRequest) (agent.CompactionResult, error) {
	if w == nil {
		return agent.CompactionResult{}, ErrNilCompactor
	}
	if err := ctx.Err(); err != nil {
		return agent.CompactionResult{}, err
	}
	if len(req.Messages) == 0 {
		return agent.CompactionResult{Compacted: false}, nil
	}

	prefix, rest := SplitSystemPrefix(req.Messages)
	turns := SplitTurns(rest)
	if len(turns) <= 1 {
		return agent.CompactionResult{Compacted: false}, nil
	}

	keepStart := 0
	if w.maxTurns > 0 && len(turns) > w.maxTurns {
		keepStart = len(turns) - w.maxTurns
	}

	maxTokens := resolveTokenLimit(w.maxTokens, w.maxTokensFraction, req.Limits.ContextWindow)
	if maxTokens > 0 {
		for keepStart < len(turns)-1 {
			candidate := assembleWindow(prefix, turns[keepStart:])
			if w.estimator.Estimate(candidate) <= maxTokens {
				break
			}
			keepStart++
		}
	}
	if keepStart == 0 && req.Trigger == agent.CompactionReactive {
		// Provider reported context overflow even though turn/token estimates
		// did not select a cut; drop the oldest complete turn so the reactive
		// retry can shrink.
		keepStart = 1
	}

	if keepStart == 0 {
		return agent.CompactionResult{Compacted: false}, nil
	}

	kept := assembleWindow(prefix, turns[keepStart:])
	return agent.CompactionResult{Messages: kept, Compacted: true}, nil
}

func assembleWindow(prefix []llm.Message, turns []Turn) []llm.Message {
	total := len(prefix)
	for i := range turns {
		total += len(turns[i].Messages)
	}
	out := make([]llm.Message, 0, total)
	out = append(out, prefix...)
	for i := range turns {
		out = append(out, turns[i].Messages...)
	}
	return out
}
