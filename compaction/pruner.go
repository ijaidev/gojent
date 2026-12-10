package compaction

import (
	"context"
	"fmt"
	"strings"

	"github.com/ijaidev/gojent/core/agent"
	"github.com/ijaidev/gojent/core/llm"
)

const (
	defaultHighWatermarkFraction = 0.80
	defaultLowWatermarkFraction  = 0.60
	defaultLowToHighRatio        = 0.75
)

var _ agent.Compactor = (*ToolPruner)(nil)

// PrunedToolResult describes a tool result being replaced by ToolPruner.
type PrunedToolResult struct {
	// CallID is the correlated tool call ID.
	CallID string
	// Name is the tool name, when known.
	Name string
	// Kind is the tool execution kind.
	Kind llm.ToolKind
	// Status is the tool result status.
	Status llm.ToolStatus
	// PayloadBytes is the approximate byte length of the original payload.
	PayloadBytes int
}

// ToolPrunerConfig configures watermark-based deterministic tool-output pruning
// (microcompaction).
type ToolPrunerConfig struct {
	// HighWatermarkTokens triggers proactive pruning when estimated
	// conversation tokens exceed this count. When zero, HighWatermarkFraction
	// of req.Limits.ContextWindow is used.
	HighWatermarkTokens int
	// LowWatermarkTokens is the target estimated token count to prune down to.
	// When zero, LowWatermarkFraction of req.Limits.ContextWindow (or 75% of
	// HighWatermarkTokens when an explicit high watermark is set) is used.
	LowWatermarkTokens int
	// HighWatermarkFraction triggers proactive pruning when estimated tokens
	// exceed ContextWindow * HighWatermarkFraction. Defaults to 0.80 when
	// both HighWatermarkTokens and HighWatermarkFraction are zero.
	HighWatermarkFraction float64
	// LowWatermarkFraction sets the low-watermark target as a fraction of
	// ContextWindow. Defaults to 0.60 alongside the default high watermark, or
	// 75% of HighWatermarkFraction when custom.
	LowWatermarkFraction float64

	// ProtectRecentTurns keeps the newest N complete turns untouched. When both
	// ProtectRecentTurns and ProtectRecentTokens are zero, the newest turn (or
	// newest tool exchange inside a single-turn run) is protected.
	ProtectRecentTurns int
	// ProtectRecentTokens keeps recent trailing messages covering at least this
	// many estimated tokens untouched.
	ProtectRecentTokens int

	// MinPayloadBytes skips tool results whose payload byte size is smaller
	// than this threshold. Zero allows pruning any tool result that shrinks
	// when replaced by its placeholder.
	MinPayloadBytes int

	// Placeholder formats the replacement text for a pruned tool result. When
	// nil (or when it returns an empty string), a concise default placeholder
	// naming the tool and payload byte size is used.
	Placeholder func(PrunedToolResult) string

	// Estimator estimates token counts. Defaults to DefaultTokenEstimator().
	Estimator TokenEstimator
}

// ToolPruner implements agent.Compactor by replacing historical tool-result
// payloads outside a protected recent tail with concise placeholders once the
// conversation crosses a high-watermark threshold.
type ToolPruner struct {
	highWatermarkTokens   int
	lowWatermarkTokens    int
	highWatermarkFraction float64
	lowWatermarkFraction  float64
	protectRecentTurns    int
	protectRecentTokens   int
	minPayloadBytes       int
	placeholder           func(PrunedToolResult) string
	estimator             TokenEstimator
}

// NewToolPruner validates cfg and constructs a ToolPruner.
func NewToolPruner(cfg ToolPrunerConfig) (*ToolPruner, error) {
	if cfg.HighWatermarkTokens < 0 || cfg.LowWatermarkTokens < 0 {
		return nil, fmt.Errorf("%w: watermark token thresholds cannot be negative", ErrInvalidConfig)
	}
	if err := validateFraction("high_watermark_fraction", cfg.HighWatermarkFraction); err != nil {
		return nil, err
	}
	if err := validateFraction("low_watermark_fraction", cfg.LowWatermarkFraction); err != nil {
		return nil, err
	}
	if cfg.HighWatermarkTokens > 0 && cfg.LowWatermarkTokens > 0 && cfg.LowWatermarkTokens > cfg.HighWatermarkTokens {
		return nil, fmt.Errorf("%w: low_watermark_tokens (%d) exceeds high_watermark_tokens (%d)", ErrInvalidConfig, cfg.LowWatermarkTokens, cfg.HighWatermarkTokens)
	}
	if cfg.HighWatermarkFraction > 0 && cfg.LowWatermarkFraction > 0 && cfg.LowWatermarkFraction > cfg.HighWatermarkFraction {
		return nil, fmt.Errorf("%w: low_watermark_fraction (%v) exceeds high_watermark_fraction (%v)", ErrInvalidConfig, cfg.LowWatermarkFraction, cfg.HighWatermarkFraction)
	}
	if cfg.ProtectRecentTurns < 0 || cfg.ProtectRecentTokens < 0 {
		return nil, fmt.Errorf("%w: protected tail limits cannot be negative", ErrInvalidConfig)
	}
	if cfg.MinPayloadBytes < 0 {
		return nil, fmt.Errorf("%w: min_payload_bytes cannot be negative", ErrInvalidConfig)
	}

	highFrac := cfg.HighWatermarkFraction
	lowFrac := cfg.LowWatermarkFraction
	if cfg.HighWatermarkTokens == 0 && highFrac == 0 {
		highFrac = defaultHighWatermarkFraction
		if cfg.LowWatermarkTokens == 0 && lowFrac == 0 {
			lowFrac = defaultLowWatermarkFraction
		}
	} else if cfg.LowWatermarkTokens == 0 && lowFrac == 0 && highFrac > 0 {
		lowFrac = highFrac * defaultLowToHighRatio
	}

	return &ToolPruner{
		highWatermarkTokens:   cfg.HighWatermarkTokens,
		lowWatermarkTokens:    cfg.LowWatermarkTokens,
		highWatermarkFraction: highFrac,
		lowWatermarkFraction:  lowFrac,
		protectRecentTurns:    cfg.ProtectRecentTurns,
		protectRecentTokens:   cfg.ProtectRecentTokens,
		minPayloadBytes:       cfg.MinPayloadBytes,
		placeholder:           cfg.Placeholder,
		estimator:             resolveEstimator(cfg.Estimator),
	}, nil
}

// Compact implements agent.Compactor.
//
// Below the high watermark on proactive runs, Compact returns Compacted: false
// and leaves req.Messages untouched to preserve prompt-cache prefixes. Above
// the high watermark (or on reactive context-overflow retries), it replaces old
// tool-result payloads outside the protected recent tail until estimated size
// reaches the low watermark or no eligible outputs remain.
func (p *ToolPruner) Compact(ctx context.Context, req agent.CompactionRequest) (agent.CompactionResult, error) {
	if p == nil {
		return agent.CompactionResult{}, ErrNilCompactor
	}
	if err := ctx.Err(); err != nil {
		return agent.CompactionResult{}, err
	}
	if len(req.Messages) == 0 {
		return agent.CompactionResult{Compacted: false}, nil
	}

	high, low := p.resolveWatermarks(req.Limits)
	currentTokens := p.estimator.Estimate(req.Messages)
	if req.Trigger != agent.CompactionReactive {
		if high <= 0 || currentTokens <= high {
			return agent.CompactionResult{Compacted: false}, nil
		}
	}

	targetTokens := low
	if req.Trigger == agent.CompactionReactive && (targetTokens <= 0 || currentTokens <= targetTokens) {
		// Overflow occurred even though the estimate fell at or below target (or
		// ContextWindow is unknown); prune all eligible old tool results.
		targetTokens = 0
	}

	protectedStart := protectedStartIndex(req.Messages, p.protectRecentTurns, p.protectRecentTokens, p.estimator)

	var working []llm.Message
	changed := false

	pruneRange := func(start, end int) bool {
		for msgIdx := start; msgIdx < end; msgIdx++ {
			if req.Messages[msgIdx].Role != llm.RoleUser {
				continue
			}
			for partIdx, part := range req.Messages[msgIdx].Content {
				orig, ok := part.(*llm.ToolResultPart)
				if !ok || orig == nil {
					continue
				}
				// Preserve pending user-input requests so ToolResult.Validate keeps passing.
				if orig.Status == llm.ToolStatusInputRequired {
					continue
				}

				origBytes := toolResultPayloadBytes(orig)
				if p.minPayloadBytes > 0 && origBytes < p.minPayloadBytes {
					continue
				}

				info := PrunedToolResult{
					CallID:       orig.CallID,
					Name:         orig.Name,
					Kind:         orig.Kind,
					Status:       orig.Status,
					PayloadBytes: origBytes,
				}
				placeholder := p.formatPlaceholder(info)
				if isAlreadyPruned(orig, placeholder) {
					continue
				}

				if working == nil {
					working = llm.CloneMessages(req.Messages)
				}

				replacement := llm.NewToolResultPart(llm.ToolResult{
					CallID:  orig.CallID,
					Name:    orig.Name,
					Kind:    orig.Kind,
					Status:  orig.Status,
					Content: []llm.Part{llm.NewTextPart(placeholder)},
				})
				replacement.Provider = orig.Provider.Clone()

				prevPart := working[msgIdx].Content[partIdx]
				working[msgIdx].Content[partIdx] = replacement

				afterTokens := p.estimator.Estimate(working)
				if afterTokens >= currentTokens {
					working[msgIdx].Content[partIdx] = prevPart
					continue
				}

				changed = true
				currentTokens = afterTokens
				if targetTokens > 0 && currentTokens <= targetTokens {
					return true
				}
			}
		}
		return false
	}

	if protectedStart > 0 && pruneRange(0, protectedStart) {
		return agent.CompactionResult{Messages: working, Compacted: true}, nil
	}
	if !changed && req.Trigger == agent.CompactionReactive && protectedStart < len(req.Messages) {
		// Reactive overflow fallback: if no older tool outputs could be pruned,
		// allow pruning oversized tool outputs inside the protected tail so the
		// retry can recover instead of propagating the overflow.
		pruneRange(protectedStart, len(req.Messages))
	}

	if !changed {
		return agent.CompactionResult{Compacted: false}, nil
	}
	return agent.CompactionResult{Messages: working, Compacted: true}, nil
}

func (p *ToolPruner) resolveWatermarks(limits llm.Limits) (high, low int) {
	high = resolveTokenLimit(p.highWatermarkTokens, p.highWatermarkFraction, limits.ContextWindow)
	low = resolveTokenLimit(p.lowWatermarkTokens, p.lowWatermarkFraction, limits.ContextWindow)
	if high > 0 && low == 0 {
		low = max(1, int(float64(high)*defaultLowToHighRatio))
	}
	if high > 0 && low > high {
		low = high
	}
	return high, low
}

func (p *ToolPruner) formatPlaceholder(info PrunedToolResult) string {
	if p.placeholder != nil {
		if text := p.placeholder(info); text != "" {
			return text
		}
	}
	return defaultToolPlaceholder(info)
}

func defaultToolPlaceholder(info PrunedToolResult) string {
	if info.Name != "" {
		return fmt.Sprintf("[pruned tool output: %s (%d bytes)]", info.Name, info.PayloadBytes)
	}
	return fmt.Sprintf("[pruned tool output (%d bytes)]", info.PayloadBytes)
}

func protectedStartIndex(messages []llm.Message, protectTurns, protectTokens int, est TokenEstimator) int {
	n := len(messages)
	if n == 0 {
		return 0
	}

	protectedFrom := n
	if protectTurns > 0 {
		turns := SplitTurns(messages)
		switch {
		case len(turns) == 0:
			protectedFrom = 0
		case protectTurns >= len(turns):
			protectedFrom = turns[0].Start
		default:
			protectedFrom = turns[len(turns)-protectTurns].Start
		}
	}

	if protectTokens > 0 {
		tokenStart := n
		for i := n - 1; i >= 0; i-- {
			tokenStart = i
			if est.Estimate(messages[i:]) >= protectTokens {
				break
			}
		}
		if tokenStart > 0 && messages[tokenStart].Role == llm.RoleUser && len(messages[tokenStart].ToolResults()) > 0 {
			if messages[tokenStart-1].Role == llm.RoleAssistant && countLocalToolCalls(messages[tokenStart-1]) > 0 {
				tokenStart--
			}
		}
		if tokenStart < protectedFrom {
			protectedFrom = tokenStart
		}
	}

	if protectTurns == 0 && protectTokens == 0 {
		turns := SplitTurns(messages)
		switch {
		case len(turns) > 1:
			protectedFrom = turns[len(turns)-1].Start
		case len(turns) == 1:
			lastUser := -1
			for i := n - 1; i >= turns[0].Start; i-- {
				if messages[i].Role == llm.RoleUser {
					lastUser = i
					break
				}
			}
			if lastUser >= 0 {
				protectedFrom = lastUser
			} else {
				protectedFrom = turns[0].Start
			}
		default:
			protectedFrom = 0
		}
	}

	return max(0, protectedFrom)
}

func toolResultPayloadBytes(res *llm.ToolResultPart) int {
	total := len(res.Structured) + len(res.InputRequests)
	for _, part := range res.Content {
		switch p := part.(type) {
		case *llm.TextPart:
			if p != nil {
				total += len(p.Text)
			}
		case *llm.FilePart:
			if p != nil {
				total += len(p.Data) + len(p.URL) + len(p.FileID)
			}
		}
	}
	return total
}

func isAlreadyPruned(res *llm.ToolResultPart, placeholder string) bool {
	if len(res.Structured) > 0 || len(res.InputRequests) > 0 || len(res.Content) != 1 {
		return false
	}
	text, ok := res.Content[0].(*llm.TextPart)
	if !ok || text == nil {
		return false
	}
	if text.Text == placeholder {
		return true
	}
	return isDefaultPlaceholder(res.Name, text.Text)
}

func isDefaultPlaceholder(name, text string) bool {
	var prefix string
	if name != "" {
		prefix = "[pruned tool output: " + name + " ("
	} else {
		prefix = "[pruned tool output ("
	}
	const suffix = " bytes)]"
	if !strings.HasPrefix(text, prefix) || !strings.HasSuffix(text, suffix) {
		return false
	}
	digits := text[len(prefix) : len(text)-len(suffix)]
	if digits == "" {
		return false
	}
	for i := 0; i < len(digits); i++ {
		if digits[i] < '0' || digits[i] > '9' {
			return false
		}
	}
	return true
}
