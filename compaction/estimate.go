package compaction

import "github.com/ijaidev/gojent/core/llm"

const (
	messageOverheadTokens  = 4
	partOverheadTokens     = 4
	fileBaseOverheadTokens = 8
	bytesPerEstimatedToken = 4
)

// TokenEstimator estimates the token count of a sequence of messages.
type TokenEstimator interface {
	Estimate(messages []llm.Message) int
}

// TokenEstimatorFunc adapts a function to TokenEstimator.
type TokenEstimatorFunc func(messages []llm.Message) int

// Estimate implements TokenEstimator.
func (f TokenEstimatorFunc) Estimate(messages []llm.Message) int {
	return f(messages)
}

type defaultTokenEstimator struct{}

func (defaultTokenEstimator) Estimate(messages []llm.Message) int {
	return EstimateTokens(messages)
}

// DefaultTokenEstimator returns the standard-library-only deterministic
// token estimator (~4 bytes per token with per-message and per-part overhead).
func DefaultTokenEstimator() TokenEstimator {
	return defaultTokenEstimator{}
}

// EstimateTokens returns a deterministic estimate of the token count for
// messages without mutating or panicking on empty or nil fields.
func EstimateTokens(messages []llm.Message) int {
	total := 0
	for i := range messages {
		total += EstimateMessageTokens(messages[i])
	}
	return total
}

// EstimateMessageTokens returns a deterministic estimate of the token count
// for a single message, accounting for text, reasoning, refusals, tool calls,
// tool results, and file payloads.
func EstimateMessageTokens(msg llm.Message) int {
	tokens := messageOverheadTokens + estimateByteTokens(len(msg.Name))
	for _, part := range msg.Content {
		tokens += estimatePartTokens(part, 0)
	}
	return tokens
}

func estimatePartTokens(part llm.Part, depth int) int {
	if part == nil {
		return 0
	}
	switch p := part.(type) {
	case *llm.TextPart:
		if p == nil {
			return 0
		}
		return estimateByteTokens(len(p.Text))
	case *llm.ReasoningPart:
		if p == nil {
			return 0
		}
		tokens := estimateByteTokens(len(p.Text))
		for _, s := range p.Summary {
			tokens += estimateByteTokens(len(s))
		}
		if p.Redacted && tokens == 0 {
			for _, raw := range p.Provider {
				tokens += estimateByteTokens(len(raw))
			}
			if tokens == 0 {
				tokens = partOverheadTokens
			}
		}
		return tokens
	case *llm.RefusalPart:
		if p == nil {
			return 0
		}
		return estimateByteTokens(len(p.Text))
	case *llm.ToolCallPart:
		if p == nil {
			return 0
		}
		return partOverheadTokens +
			estimateByteTokens(len(p.Name)) +
			estimateByteTokens(len(p.CallID)) +
			estimateByteTokens(len(p.Input))
	case *llm.ToolResultPart:
		if p == nil {
			return 0
		}
		tokens := partOverheadTokens +
			estimateByteTokens(len(p.Name)) +
			estimateByteTokens(len(p.CallID)) +
			estimateByteTokens(len(p.Structured)) +
			estimateByteTokens(len(p.InputRequests))
		// Guard against non-canonical nested ToolResultPart cycles.
		if depth == 0 {
			for _, nested := range p.Content {
				tokens += estimatePartTokens(nested, depth+1)
			}
		}
		return tokens
	case *llm.FilePart:
		if p == nil {
			return 0
		}
		return fileBaseOverheadTokens +
			estimateByteTokens(len(p.MIMEType)) +
			estimateByteTokens(len(p.Filename)) +
			estimateByteTokens(len(p.URL)) +
			estimateByteTokens(len(p.FileID)) +
			estimateByteTokens(len(p.Data))
	default:
		return 0
	}
}

func estimateByteTokens(n int) int {
	if n <= 0 {
		return 0
	}
	return (n + bytesPerEstimatedToken - 1) / bytesPerEstimatedToken
}
