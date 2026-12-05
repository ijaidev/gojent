package agent

import (
	"errors"
	"sync"
	"time"

	"github.com/ijaidev/gojent/core/llm"
)

// DefaultMaxSteps is the step budget used when Budget.MaxSteps is zero.
const DefaultMaxSteps = 8

// errDurationBudget identifies the run's own duration deadline so it can be
// distinguished from a caller's context deadline.
var errDurationBudget = errors.New("agent: duration budget exceeded")

// Budget bounds a run. Zero values mean "use the default" for MaxSteps and
// "unlimited" for the other fields.
type Budget struct {
	// MaxSteps is the maximum number of model calls. Zero uses
	// DefaultMaxSteps.
	MaxSteps int
	// MaxToolCalls is the maximum number of tool executions. Zero is
	// unlimited.
	MaxToolCalls int
	// MaxTotalTokens is the maximum cumulative token usage. Zero is unlimited.
	MaxTotalTokens int
	// MaxDuration bounds wall-clock execution. Zero is unlimited.
	MaxDuration time.Duration
}

// steps returns the effective step limit.
func (b Budget) steps() int {
	if b.MaxSteps <= 0 {
		return DefaultMaxSteps
	}
	return b.MaxSteps
}

// budgetTracker tracks cumulative usage and tool calls for a run and, when
// sharing a budget with an enclosing parent run, rolls updates up the parent
// chain under one shared mutex.
type budgetTracker struct {
	mu             *sync.Mutex
	parent         *budgetTracker
	usage          llm.Usage
	toolCalls      int
	maxTotalTokens int
	maxToolCalls   int
	toolExceeded   bool
}

func newBudgetTracker(parent *budgetTracker, budget Budget) *budgetTracker {
	mu := &sync.Mutex{}
	if parent != nil {
		mu = parent.mu
	}
	return &budgetTracker{
		mu:             mu,
		parent:         parent,
		maxTotalTokens: budget.MaxTotalTokens,
		maxToolCalls:   budget.MaxToolCalls,
	}
}

func (b *budgetTracker) recordUsage(call llm.Usage) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for cur := b; cur != nil; cur = cur.parent {
		cur.usage = addUsage(cur.usage, call)
	}
}

func (b *budgetTracker) tokenBudgetExceeded() (int, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for cur := b; cur != nil; cur = cur.parent {
		if cur.maxTotalTokens > 0 && cur.usage.TotalTokens > cur.maxTotalTokens {
			return cur.usage.TotalTokens, true
		}
	}
	return 0, false
}

func (b *budgetTracker) toolBudgetExhausted() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	for cur := b; cur != nil; cur = cur.parent {
		if cur.maxToolCalls > 0 && cur.toolCalls >= cur.maxToolCalls {
			cur.toolExceeded = true
			b.toolExceeded = true
			return true
		}
	}
	return false
}

func (b *budgetTracker) reserveToolCall() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	for cur := b; cur != nil; cur = cur.parent {
		if cur.maxToolCalls > 0 && cur.toolCalls >= cur.maxToolCalls {
			cur.toolExceeded = true
			b.toolExceeded = true
			return false
		}
	}
	for cur := b; cur != nil; cur = cur.parent {
		cur.toolCalls++
	}
	return true
}

func (b *budgetTracker) isToolExceeded() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	for cur := b; cur != nil; cur = cur.parent {
		if cur.toolExceeded {
			return true
		}
	}
	return false
}

func (b *budgetTracker) remainingToolCalls() (int, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	hasLimit := false
	minRemaining := 0
	for cur := b; cur != nil; cur = cur.parent {
		if cur.maxToolCalls <= 0 {
			continue
		}
		remaining := max(cur.maxToolCalls-cur.toolCalls, 0)
		if !hasLimit || remaining < minRemaining {
			minRemaining = remaining
			hasLimit = true
		}
	}
	return minRemaining, hasLimit
}

func (b *budgetTracker) snapshotUsage() llm.Usage {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.usage
}

func (b *budgetTracker) snapshotToolCalls() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.toolCalls
}
