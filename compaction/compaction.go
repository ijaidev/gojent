// Package compaction provides turn-safe transcript primitives and pluggable
// context-compaction strategies implementing core/agent.Compactor.
//
// The package depends only on the Go standard library and Gojent's core
// contracts.
package compaction

import (
	"errors"
	"fmt"
	"math"
	"reflect"

	"github.com/ijaidev/gojent/core/llm"
	"github.com/ijaidev/gojent/core/session"
)

var (
	// ErrInvalidConfig is returned when a compactor configuration contains an
	// out-of-range or inconsistent setting.
	ErrInvalidConfig = errors.New("compaction: invalid configuration")
	// ErrNilCompactor is returned when a Chain receives a nil compactor stage or
	// is invoked on a nil receiver.
	ErrNilCompactor = errors.New("compaction: compactor is nil")
)

func isNilValue(v any) bool {
	if v == nil {
		return true
	}
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Pointer, reflect.Interface, reflect.Func, reflect.Slice, reflect.Map, reflect.Chan:
		return rv.IsNil()
	default:
		return false
	}
}

func resolveEstimator(e TokenEstimator) TokenEstimator {
	if isNilValue(e) {
		return DefaultTokenEstimator()
	}
	return e
}

func validateFraction(name string, f float64) error {
	if math.IsNaN(f) || math.IsInf(f, 0) || f < 0 || f > 1 {
		return fmt.Errorf("%w: %s must be between 0 and 1, got %v", ErrInvalidConfig, name, f)
	}
	return nil
}

func resolveTokenLimit(explicit int, fraction float64, contextWindow int) int {
	if explicit > 0 {
		return explicit
	}
	if fraction > 0 && contextWindow > 0 {
		limit := int(float64(contextWindow) * fraction)
		if limit <= 0 {
			return 1
		}
		return limit
	}
	return 0
}

func addUsage(total, call llm.Usage) llm.Usage {
	return llm.Usage{
		PromptTokens:     total.PromptTokens + call.PromptTokens,
		CompletionTokens: total.CompletionTokens + call.CompletionTokens,
		TotalTokens:      total.TotalTokens + call.TotalTokens,
		ReasoningTokens:  total.ReasoningTokens + call.ReasoningTokens,
		CachedTokens:     total.CachedTokens + call.CachedTokens,
		CacheWriteTokens: total.CacheWriteTokens + call.CacheWriteTokens,
	}
}

func cloneSession(s *session.Session) *session.Session {
	if s == nil {
		return nil
	}
	cp := *s
	return &cp
}
