package compaction

import (
	"context"
	"fmt"
	"slices"

	"github.com/ijaidev/gojent/core/agent"
	"github.com/ijaidev/gojent/core/llm"
)

var _ agent.Compactor = (*Chain)(nil)

// ChainConfig configures an ordered sequence of compaction stages.
type ChainConfig struct {
	// Stages lists compactors executed in order. At least one non-nil compactor
	// is required.
	Stages []agent.Compactor
	// TargetTokens short-circuits execution once estimated conversation tokens
	// are at or below this threshold (after any earlier stage reduces the
	// conversation, or immediately on proactive calls). Zero relies on
	// TargetFraction (when set) or individual stages' own triggers.
	TargetTokens int
	// TargetFraction short-circuits execution once estimated tokens are at or
	// below ContextWindow * TargetFraction.
	TargetFraction float64
	// Estimator estimates token counts for target checking and LastUsage
	// adjustment across stages. Defaults to DefaultTokenEstimator().
	Estimator TokenEstimator
}

// Chain composes multiple agent.Compactor stages in order, forwarding each
// stage's compacted transcript and adjusted LastUsage to subsequent stages,
// short-circuiting once TargetTokens / TargetFraction is met, and accumulating
// llm.Usage across all executed stages.
type Chain struct {
	stages         []agent.Compactor
	targetTokens   int
	targetFraction float64
	estimator      TokenEstimator
}

// NewChain validates cfg and constructs a Chain compactor.
func NewChain(cfg ChainConfig) (*Chain, error) {
	if len(cfg.Stages) == 0 {
		return nil, fmt.Errorf("%w: chain requires at least one stage", ErrInvalidConfig)
	}
	for i, stage := range cfg.Stages {
		if isNilValue(stage) {
			return nil, fmt.Errorf("%w: stage %d", ErrNilCompactor, i)
		}
	}
	if cfg.TargetTokens < 0 {
		return nil, fmt.Errorf("%w: target_tokens cannot be negative", ErrInvalidConfig)
	}
	if err := validateFraction("target_fraction", cfg.TargetFraction); err != nil {
		return nil, err
	}

	return &Chain{
		stages:         slices.Clone(cfg.Stages),
		targetTokens:   cfg.TargetTokens,
		targetFraction: cfg.TargetFraction,
		estimator:      resolveEstimator(cfg.Estimator),
	}, nil
}

// Compact implements agent.Compactor.
func (c *Chain) Compact(ctx context.Context, req agent.CompactionRequest) (agent.CompactionResult, error) {
	if c == nil {
		return agent.CompactionResult{}, ErrNilCompactor
	}
	if err := ctx.Err(); err != nil {
		return agent.CompactionResult{}, err
	}

	target := resolveTokenLimit(c.targetTokens, c.targetFraction, req.Limits.ContextWindow)
	current := llm.CloneMessages(req.Messages)
	currentTokens := c.estimator.Estimate(current)
	if req.Trigger != agent.CompactionReactive && target > 0 && currentTokens <= target {
		return agent.CompactionResult{Compacted: false}, nil
	}

	anyCompacted := false
	var totalUsage llm.Usage
	lastUsage := req.LastUsage

	for _, stage := range c.stages {
		if err := ctx.Err(); err != nil {
			return agent.CompactionResult{Usage: totalUsage}, err
		}

		stageReq := agent.CompactionRequest{
			Step:      req.Step,
			Trigger:   req.Trigger,
			Messages:  llm.CloneMessages(current),
			Model:     req.Model,
			Limits:    req.Limits,
			LastUsage: lastUsage,
			Session:   cloneSession(req.Session),
		}
		res, err := stage.Compact(ctx, stageReq)
		totalUsage = addUsage(totalUsage, res.Usage)
		if err != nil {
			return agent.CompactionResult{Usage: totalUsage}, err
		}

		if res.Compacted {
			updated := llm.CloneMessages(res.Messages)
			afterTokens := c.estimator.Estimate(updated)
			lastUsage = adjustLastUsage(lastUsage, currentTokens, afterTokens)
			current = updated
			currentTokens = afterTokens
			anyCompacted = true

			if target > 0 && currentTokens <= target {
				break
			}
		}
	}

	if !anyCompacted {
		return agent.CompactionResult{Compacted: false, Usage: totalUsage}, nil
	}
	return agent.CompactionResult{Messages: current, Compacted: true, Usage: totalUsage}, nil
}

func adjustLastUsage(prev llm.Usage, beforeTokens, afterTokens int) llm.Usage {
	if prev == (llm.Usage{}) {
		return llm.Usage{}
	}
	if afterTokens >= beforeTokens {
		return llm.Usage{}
	}
	saved := beforeTokens - afterTokens
	next := prev
	reduced := min(saved, next.PromptTokens)
	next.PromptTokens -= reduced
	next.TotalTokens = max(0, next.TotalTokens-reduced)
	next.CachedTokens = min(next.CachedTokens, next.PromptTokens)
	next.CacheWriteTokens = min(next.CacheWriteTokens, next.PromptTokens)
	return next
}
