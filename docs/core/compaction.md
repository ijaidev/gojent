---
title: Context Compaction
description: Keep long multi-step runs and persisted sessions within model limits using the core/agent Compactor seam, stdlib compaction strategies, and non-destructive checkpoints.
section: core
order: 8
pkg: compaction
---

Gojent bounds long multi-step runs and persisted conversations through an opt-in, provider-neutral [`agent.Compactor`](https://pkg.go.dev/github.com/ijaidev/gojent/core/agent#Compactor) seam in `core/agent` paired with the standard-library-only [`compaction`](https://pkg.go.dev/github.com/ijaidev/gojent/compaction) package. Compaction updates only the runner's active in-memory conversation by default, leaving raw `session.Store` append logs intact while supporting optional non-destructive checkpoints.

## The core/agent compaction seam

Attach a default compactor via `agent.Config.Compactor` or override it per run via `agent.WithCompactor` (or `agent.RunOptions.Compactor`):

```go no-compile
type CompactionTrigger string

const (
	CompactionProactive CompactionTrigger = "proactive"
	CompactionReactive  CompactionTrigger = "reactive"
)

type CompactionRequest struct {
	Step      int
	Trigger   CompactionTrigger
	Messages  []llm.Message // deep copy excluding static Agent.Instructions
	Model     string
	Limits    llm.Limits
	LastUsage llm.Usage
	Session   *session.Session
}

type CompactionResult struct {
	Messages  []llm.Message
	Compacted bool
	Usage     llm.Usage
}

type Compactor interface {
	Compact(ctx context.Context, req CompactionRequest) (CompactionResult, error)
}

type CompactorFunc func(ctx context.Context, req CompactionRequest) (CompactionResult, error)
```

Runtime behavior stays opt-in and fail-closed:

- **Defaults, overrides, and subagent isolation:** When no `Compactor` is configured, zero compaction calls or extra events occur. When both `agent.Config.Compactor` and `RunOptions.Compactor` are set, the run option wins; pass a no-op `agent.CompactorFunc` returning `agent.CompactionResult{}, nil` to disable an agent default for a single run. Compactors are **never implicitly inherited** across subagent boundaries (`AsTool`, `AsToolWith`, `AsTypedTool`, or nested runs)—configure child compaction explicitly on the child agent or `AsToolConfig.Options`.
- **Proactive pre-step compaction (`agent.CompactionProactive`):** Before each model call, the runner invokes the compactor with a deep copy of the active in-memory conversation (excluding static `Agent.Instructions`). If `Compacted` is `true`, the runner validates and swaps in the returned slice for the current and subsequent steps while leaving raw `session.Store` appends untouched. Returning `Compacted: false` leaves the transcript byte-identical to keep prompt-cache prefixes warm.
- **Reactive overflow recovery (`agent.CompactionReactive`):** If a model call fails with `llm.KindContextOverflow` (inspected via `llm.AsError(err)`) before producing any visible streamed output (`TextDelta`, `ThinkingDelta`, or `ToolCallDelta`, across `RetryPolicy` attempts, and not on a `BeforeModel` policy error), the runner invokes the compactor once with `CompactionReactive`. If `Compacted` is `true`, the runner rebuilds the request and retries the model call **at most once** for that step. If visible deltas were already emitted, compaction reports `Compacted: false`, or the retry overflows again, the error propagates immediately without looping.
- **Fail-closed transcript validation:** Errors, recovered panics (`*agent.PanicError`), or `Compacted: true` transcripts that are empty, hold nil parts, fail `llm.ValidateTranscript` (for example orphaned tool calls or tool results), or end with unresolved local tool calls abort the run before any model request is sent. Tool-call IDs from accepted compacted messages are reserved to prevent ID collisions on later steps.
- **Events and budget roll-up:** Every compaction call emits paired `agent.CompactionStart` (`Step`, `Trigger`, `MessagesBefore`) and `agent.CompactionEnd` (`Step`, `Trigger`, `MessagesBefore`, `MessagesAfter`, `Compacted`, `Usage`, `Err`) events to the run `Sink`. Any reported `CompactionResult.Usage` rolls into `agent.Response.Usage` and active `agent.Budget.MaxTotalTokens` (including shared parent-child budgets), halting with `agent.ErrBudgetExceeded` if exceeded. `Budget.MaxDuration` and context cancellation abort cleanly.

## Turn-safe primitives and token estimation

Gojent stores assistant tool calls in `llm.RoleAssistant` messages and matching tool results in the immediately following `llm.RoleUser` message (`llm.ToolResultsMessage`). Dropping or splitting one side breaks `llm.ValidateTranscript` and loses provider replay state.

The `compaction` package provides standard-library-only building blocks so custom and built-in compactors always cut at valid turn boundaries:

- **`compaction.SplitSystemPrefix(messages)`** separates leading `llm.RoleSystem` and `llm.RoleDeveloper` messages from conversational turns into deep-copied slices.
- **`compaction.SplitTurns(messages)`** skips any leading instruction prefix and segments conversational history into atomic `compaction.Turn` (`Messages`, `Start`, `End`) units grouping each user turn with its dependent assistant tool-call and tool-result messages. Retained turns reconstructed in their original order (without duplicating turns) via **`compaction.JoinTurns(turns)`** satisfy `llm.ValidateTranscript` (when the input did) and retain `Message.Provider` and `PartMeta.Provider` replay metadata.
- **`compaction.TokenEstimator` / `compaction.DefaultTokenEstimator()`** provides deterministic token estimation (`EstimateTokens`, `EstimateMessageTokens`, and `TokenEstimatorFunc`) using ~4 bytes per token plus per-message and per-part overhead across text, reasoning, refusals, tool calls, tool results, and file payloads.

## Prompt-cache-safe pruning with ToolPruner

`compaction.NewToolPruner(compaction.ToolPrunerConfig)` builds a deterministic microcompactor (`*compaction.ToolPruner`) that shrinks bulky historical tool outputs without invalidating prompt caches on every turn:

- **High/low watermarks:** Below `HighWatermarkTokens` (or `HighWatermarkFraction` of `req.Limits.ContextWindow`, defaulting to `0.80`), proactive calls return `Compacted: false` and leave messages byte-for-byte unchanged so prefix caches stay warm. Once crossed, oldest eligible tool outputs are pruned until estimated tokens reach `LowWatermarkTokens` / `LowWatermarkFraction` (default `0.60`, or 75% of a custom high watermark).
- **Protected tail and idempotency:** `ProtectRecentTurns` and `ProtectRecentTokens` keep the newest turns intact (defaulting to the newest complete turn, or newest tool exchange in a single-turn loop). Replaced payloads keep `CallID`, `Name`, `Kind`, `Status`, and `Provider` metadata intact using `Placeholder` (default `[pruned tool output: <name> (<n> bytes)]`), skip outputs smaller than `MinPayloadBytes`, never prune `llm.ToolStatusInputRequired`, skip already-pruned placeholders, and on reactive overflow fall back to pruning oversized payloads inside the protected tail if nothing older qualifies:

```go
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strings"

	"github.com/ijaidev/gojent/compaction"
	"github.com/ijaidev/gojent/core/agent"
	"github.com/ijaidev/gojent/core/llm"
	"github.com/ijaidev/gojent/core/session"
	"github.com/ijaidev/gojent/core/tool"
	"github.com/ijaidev/gojent/providers/mockllm"
)

type blobArgs struct {
	Payload string `json:"payload" description:"Synthetic tool payload"`
}

func main() {
	ctx := context.Background()

	readBlob := tool.MustNew(tool.Config[blobArgs, string]{
		ID:          "read_blob",
		Description: "Return a synthetic payload.",
		Annotations: tool.Annotations{ReadOnly: true},
		Execute: func(_ context.Context, in blobArgs) (string, error) {
			return in.Payload, nil
		},
	})

	step := 0
	model := mockllm.New().ApplyOptions(
		mockllm.WithCustomStreamHandler(func(ctx context.Context, _ *llm.Request) (llm.Stream, error) {
			step++
			switch step {
			case 1:
				return streamToolCall(ctx, "c1", `{"payload":"`+strings.Repeat("A", 1200)+`"}`), nil
			case 2:
				return streamToolCall(ctx, "c2", `{"payload":"`+strings.Repeat("B", 1200)+`"}`), nil
			default:
				return streamText(ctx, "Pruned older blob and kept latest."), nil
			}
		}),
	)

	pruner, err := compaction.NewToolPruner(compaction.ToolPrunerConfig{
		HighWatermarkTokens: 450,
		LowWatermarkTokens:  350,
	})
	if err != nil {
		log.Fatal(err)
	}

	store := session.NewMemory()
	defer func() { _ = store.Close() }()

	assistant, err := agent.New(agent.Config{
		Name:         "pruner",
		Instructions: "Inspect payloads concisely.",
		Model:        model,
		Tools:        []tool.Tool{readBlob},
		Store:        store,
		Compactor:    pruner,
	})
	if err != nil {
		log.Fatal(err)
	}

	resp, err := assistant.Generate(ctx, "Read two blobs.",
		agent.WithSession("prune-demo", "tenant-a"),
	)
	if err != nil {
		log.Fatal(err)
	}

	// In-memory conversation on step 3 pruned c1 (index 3 after system, user, assistant).
	prunedPart := resp.Messages[3].Content[0].(*llm.ToolResultPart)
	// Raw session store still retains the complete original c1 payload (index 2 without system).
	raw, err := store.Load(ctx, session.Session{ID: "prune-demo", ResourceID: "tenant-a"})
	if err != nil {
		log.Fatal(err)
	}
	rawPart := raw[2].Content[0].(*llm.ToolResultPart)

	fmt.Printf("in-memory=%q raw-bytes=%d\n", prunedPart.Text(), len(rawPart.Text()))
}

func streamToolCall(ctx context.Context, callID, inputJSON string) llm.Stream {
	return llm.NewSliceStream(ctx, []llm.StreamEvent{
		llm.MessageStart{Model: "mock-llm"},
		llm.PartStart{Index: 0, Part: llm.NewToolCallPart(llm.ToolCall{
			CallID: callID,
			Name:   "read_blob",
			Input:  json.RawMessage(inputJSON),
		})},
		llm.PartEnd{Index: 0},
		llm.MessageEnd{Status: llm.MessageStatusCompleted, FinishReason: llm.FinishReasonTool},
	})
}

func streamText(ctx context.Context, text string) llm.Stream {
	return llm.NewSliceStream(ctx, []llm.StreamEvent{
		llm.MessageStart{Model: "mock-llm"},
		llm.PartStart{Index: 0, Part: llm.NewTextPart("")},
		llm.PartDelta{Index: 0, Kind: llm.PartTypeText, Text: text},
		llm.PartEnd{Index: 0},
		llm.MessageEnd{Status: llm.MessageStatusCompleted, FinishReason: llm.FinishReasonStop},
	})
}
```

## Sliding-window trimming

`compaction.NewSlidingWindow(compaction.SlidingWindowConfig)` drops the oldest complete `Turn` values whenever `MaxTurns`, `MaxTokens`, or `MaxTokensFraction` (defaulting to `0.80` of `req.Limits.ContextWindow` when all three bounds are zero) is exceeded. Leading `RoleSystem` and `RoleDeveloper` messages and at least the newest complete turn are always retained, so a trimmed transcript is never empty and never splits a tool call from its result. On `CompactionReactive`, if estimates do not select a cut and multiple turns exist, the oldest complete turn is dropped so the retry can shrink.

## Pluggable-model summarization

`compaction.NewSummarizer(compaction.SummarizerConfig)` summarizes older complete turns using any `llm.Model` (typically a fast, low-cost model distinct from the primary agent model):

- **Prompt-cache preservation and recent tail:** Below `TriggerTokens` / `TriggerFraction` (default `0.80` of `req.Limits.ContextWindow`) on proactive calls, or when no older turns exist outside `ProtectRecentTurns` (default `1`), `Summarizer` returns `Compacted: false` without calling `Model`. On `CompactionReactive`, it compacts regardless of the proactive threshold and shrinks `ProtectRecentTurns` to `1` if needed.
- **Prompt framing and bounded windowing:** Older turns are flattened with `PartByteLimit` (default `8 KiB`, UTF-8 rune-safe truncation), omitting `*llm.ReasoningPart` entries completely, bounded by an estimated token budget derived from `Model.Info().Limits.ContextWindow` minus output headroom (`MaxOutputTokens`, clamped to `Limits.MaxOutput`)—or a 256 KiB transcript byte cap when `ContextWindow == 0` (reached via `CompactionReactive` or an explicit `TriggerTokens`, which can still exceed an unreported model limit)—and wrapped inside `<conversation_transcript>` tags alongside system-level untrusted-data framing (`Instructions` appends caller preservation guidance to the system prompt). This framing mitigates—but cannot eliminate—model prompt injection when summarizing untrusted user messages or tool outputs.
- **Validation and accounting:** `Summarizer` rejects nil, incomplete, non-stop, refusal, or empty responses, aborts cleanly on context cancellation, replaces older turns with one `llm.UserMessage(SummaryPrefix + summary)` before the verbatim recent tail, and reports `Usage` in `CompactionResult.Usage`.

## Multi-tier composition with Chain

`compaction.NewChain(compaction.ChainConfig)` runs an ordered pipeline of `agent.Compactor` stages—such as `ToolPruner` → `Summarizer` → `SlidingWindow`—forwarding each stage's compacted messages and adjusted `LastUsage` to the next stage, short-circuiting once `TargetTokens` or `TargetFraction` is reached, and summing `llm.Usage` across all executed stages:

```go
package main

import (
	"context"
	"errors"
	"fmt"
	"log"

	"github.com/ijaidev/gojent/compaction"
	"github.com/ijaidev/gojent/core/agent"
	"github.com/ijaidev/gojent/core/llm"
	"github.com/ijaidev/gojent/core/session"
	"github.com/ijaidev/gojent/providers/mockllm"
)

func main() {
	ctx := context.Background()

	store := session.NewMemory()
	defer func() { _ = store.Close() }()
	if err := store.Append(ctx, session.Session{ID: "chain-demo", ResourceID: "tenant-a"},
		llm.UserMessage("Gather error counts from yesterday's logs."),
		llm.AssistantMessage("Collected 42 warnings and 0 fatal errors."),
	); err != nil {
		log.Fatal(err)
	}

	pruner, err := compaction.NewToolPruner(compaction.ToolPrunerConfig{
		HighWatermarkTokens: 1000,
		LowWatermarkTokens:  700,
	})
	if err != nil {
		log.Fatal(err)
	}

	summaryModel := mockllm.New("Earlier turn collected 42 warnings and 0 fatal errors.").ApplyOptions(
		mockllm.WithUsage(llm.Usage{PromptTokens: 15, CompletionTokens: 10, TotalTokens: 25}),
	)
	summarizer, err := compaction.NewSummarizer(compaction.SummarizerConfig{
		Model:              summaryModel,
		Instructions:       "Preserve counts and log findings.",
		TriggerTokens:      1000,
		ProtectRecentTurns: 1,
		MaxOutputTokens:    256,
	})
	if err != nil {
		log.Fatal(err)
	}

	window, err := compaction.NewSlidingWindow(compaction.SlidingWindowConfig{
		MaxTurns: 4,
	})
	if err != nil {
		log.Fatal(err)
	}

	chain, err := compaction.NewChain(compaction.ChainConfig{
		Stages:       []agent.Compactor{pruner, summarizer, window},
		TargetTokens: 120,
	})
	if err != nil {
		log.Fatal(err)
	}

	attempt := 0
	primary := mockllm.New().ApplyOptions(
		mockllm.WithCustomStreamHandler(func(ctx context.Context, _ *llm.Request) (llm.Stream, error) {
			attempt++
			if attempt == 1 {
				return nil, &llm.Error{Kind: llm.KindContextOverflow, Err: errors.New("context limit reached")}
			}
			return llm.NewSliceStream(ctx, []llm.StreamEvent{
				llm.MessageStart{Model: "mock-llm"},
				llm.PartStart{Index: 0, Part: llm.NewTextPart("")},
				llm.PartDelta{Index: 0, Kind: llm.PartTypeText, Text: "Ready to inspect today's logs."},
				llm.PartEnd{Index: 0},
				llm.MessageEnd{
					Status:       llm.MessageStatusCompleted,
					FinishReason: llm.FinishReasonStop,
					Usage:        llm.Usage{PromptTokens: 30, CompletionTokens: 8, TotalTokens: 38},
				},
			}), nil
		}),
	)

	assistant, err := agent.New(agent.Config{
		Name:      "ops",
		Model:     primary,
		Store:     store,
		Compactor: chain,
	})
	if err != nil {
		log.Fatal(err)
	}

	var compactedEvents int
	resp, err := assistant.Generate(ctx, "Now check today's logs.",
		agent.WithSession("chain-demo", "tenant-a"),
		agent.WithSink(agent.SinkFunc(func(ev agent.Event) {
			if end, ok := ev.(agent.CompactionEnd); ok && end.Compacted {
				compactedEvents++
			}
		})),
	)
	if err != nil {
		log.Fatal(err)
	}
	// TotalTokens combines summarizer (25) + recovered model call (38) = 63.
	fmt.Printf("%s (compactions=%d total_tokens=%d)\n", resp.Text, compactedEvents, resp.Usage.TotalTokens)
}
```

## Non-destructive cross-run checkpointing

Because `core/session.Store` is strictly append-only (`Load` and `Append`), in-memory compaction during a run would otherwise re-compact old history on every fresh `Generate` or `Stream` call. `compaction.WrapStore` and `compaction.CheckpointingCompactor` persist compacted checkpoints out-of-band without ever mutating or deleting raw history:

- **`compaction.WrapStore(base, checkpoints)`** returns a `*compaction.Store` implementing `session.Store`. `Append` forwards raw messages straight to `base`, while `Load` reads raw messages from `base` and materializes `Checkpoint.Messages` followed by any raw messages appended after `Checkpoint.Offset`.
- **`(*compaction.Store).Compactor(inner)`** (or `compaction.NewCheckpointingCompactor`) wraps any `agent.Compactor` (`ToolPruner`, `Summarizer`, `Chain`) to save a `compaction.Checkpoint` atomically **only after successful compaction** (`Compacted: true`, non-canceled context, valid transcript).
- **Safety and isolation:** `compaction.NewMemoryCheckpointStore` isolates checkpoints by both `Session.ID` and `Session.ResourceID` and shares per-session save locks across compactors using it (and compactors created from the same `*compaction.Store`), so earlier or equal-offset concurrent compactions never regress newer checkpoints. Checkpoints saved by `CheckpointingCompactor` also bind `PrefixHash` (SHA-256 of the canonical raw prefix) so truncated or diverged raw histories ignore stale checkpoints, and map exact request prefixes so concurrent appends are preserved; however, `PrefixHash` is optional for directly saved checkpoints (empty hashes skip prefix verification) and an identical raw prefix under a reused `(Session.ID, Session.ResourceID)` still matches, so callers must clear checkpoints when resetting or reusing session identities. Custom or distributed `compaction.CheckpointStore` implementations shared across separate instances or processes must enforce `(Session.ID, Session.ResourceID)` tenant isolation and atomic, monotonic `Offset` updates in `SaveCheckpoint`:

```go
package main

import (
	"context"
	"fmt"
	"log"

	"github.com/ijaidev/gojent/compaction"
	"github.com/ijaidev/gojent/core/agent"
	"github.com/ijaidev/gojent/core/llm"
	"github.com/ijaidev/gojent/core/session"
	"github.com/ijaidev/gojent/providers/mockllm"
)

func main() {
	ctx := context.Background()

	base := session.NewMemory()
	defer func() { _ = base.Close() }()
	checkpoints := compaction.NewMemoryCheckpointStore()

	wrapped, err := compaction.WrapStore(base, checkpoints)
	if err != nil {
		log.Fatal(err)
	}

	sess := session.Session{ID: "conv-1", ResourceID: "tenant-a"}
	if err := wrapped.Append(ctx, sess,
		llm.UserMessage("Turn 1 question"),
		llm.AssistantMessage("Turn 1 answer"),
		llm.UserMessage("Turn 2 question"),
		llm.AssistantMessage("Turn 2 answer"),
	); err != nil {
		log.Fatal(err)
	}

	window, err := compaction.NewSlidingWindow(compaction.SlidingWindowConfig{MaxTurns: 2})
	if err != nil {
		log.Fatal(err)
	}
	compactor, err := wrapped.Compactor(window)
	if err != nil {
		log.Fatal(err)
	}

	assistant, err := agent.New(agent.Config{
		Name:      "assistant",
		Model:     mockllm.New("Turn 3 answer", "Turn 4 answer"),
		Store:     wrapped,
		Compactor: compactor,
	})
	if err != nil {
		log.Fatal(err)
	}

	if _, err := assistant.Generate(ctx, "Turn 3 question", agent.WithSession(sess.ID, sess.ResourceID)); err != nil {
		log.Fatal(err)
	}
	if _, err := assistant.Generate(ctx, "Turn 4 question", agent.WithSession(sess.ID, sess.ResourceID)); err != nil {
		log.Fatal(err)
	}

	materialized, err := wrapped.Load(ctx, sess)
	if err != nil {
		log.Fatal(err)
	}
	raw, err := base.Load(ctx, sess)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("materialized=%d raw=%d\n", len(materialized), len(raw))
}
```

See [Sessions & Stores](/docs/core/sessions) for persistence semantics, [Observability](/docs/core/observability) for `Sink` and `Tracer` integration, and [pkg.go.dev](https://pkg.go.dev/github.com/ijaidev/gojent/compaction) for full symbol reference.
