package acp

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ijaidev/gojent/codjent/internal/app"
	"github.com/ijaidev/gojent/core/llm"
	"github.com/ijaidev/gojent/providers/mockllm"
)

// blockingCompactionModel answers the first model call and blocks later calls
// until their context is canceled.
func blockingCompactionModel(t *testing.T, firstText string) (model llm.Model, started <-chan struct{}) {
	t.Helper()
	startedCh := make(chan struct{})
	var startedOnce sync.Once
	var calls atomic.Int32
	model = mockllm.New("unused").ApplyOptions(mockllm.WithCustomStreamHandler(
		func(ctx context.Context, _ *llm.Request) (llm.Stream, error) {
			if calls.Add(1) == 1 {
				return llm.NewSliceStream(ctx, textStep(firstText)), nil
			}
			startedOnce.Do(func() { close(startedCh) })
			<-ctx.Done()
			return nil, ctx.Err()
		},
	))
	return model, startedCh
}

func allowedPrompt(t *testing.T, h *harness, id int, sessionID, text string) {
	t.Helper()
	response, _ := h.call(id, "session/prompt", map[string]any{
		"sessionId": sessionID,
		"prompt":    []any{map[string]any{"type": "text", "text": text}},
	})
	resultOf(t, response)
}

func completePrompt(t *testing.T, h *harness, id int, sessionID, text string) *promptTrace {
	t.Helper()
	allowedPrompt(t, h, id, sessionID, text)
	return h.drain(func(map[string]any) string { t.Fatal("unexpected permission request"); return "" })
}

func compactPrompt(t *testing.T, h *harness, id int, sessionID, instructions string) *promptTrace {
	t.Helper()
	text := "/compact"
	if instructions != "" {
		text += " " + instructions
	}
	response, _ := h.call(id, "session/prompt", map[string]any{
		"sessionId": sessionID,
		"prompt":    []any{map[string]any{"type": "text", "text": text}},
	})
	resultOf(t, response)
	return h.drain(func(map[string]any) string { t.Fatal("unexpected permission request"); return "" })
}

func findCompactionUpdate(t *testing.T, trace *promptTrace, status string) map[string]any {
	t.Helper()
	for _, update := range trace.updates {
		if update["sessionUpdate"] == "compaction_update" && update["status"] == status {
			return update
		}
	}
	t.Fatalf("no compaction_update with status %q in %+v", status, trace.updates)
	return nil
}

func compactionUpdateStatuses(trace *promptTrace) []string {
	statuses := make([]string, 0)
	for _, update := range trace.updates {
		if update["sessionUpdate"] != "compaction_update" {
			continue
		}
		status, _ := update["status"].(string)
		statuses = append(statuses, status)
	}
	return statuses
}

func compactionChunks(t *testing.T, trace *promptTrace, compactionID string) []string {
	t.Helper()
	chunks := make([]string, 0)
	for _, update := range trace.updates {
		if update["sessionUpdate"] != "compaction_summary_chunk" {
			continue
		}
		if update["compactionId"] != compactionID {
			t.Fatalf("chunk compactionId = %v, want %q", update["compactionId"], compactionID)
		}
		content, _ := update["content"].(map[string]any)
		text, _ := content["text"].(string)
		if content["type"] != "text" || text == "" {
			t.Fatalf("chunk content = %+v", update["content"])
		}
		chunks = append(chunks, text)
	}
	return chunks
}

func compactionSummaryText(t *testing.T, update map[string]any) string {
	t.Helper()
	blocks, ok := update["summary"].([]any)
	if !ok || len(blocks) == 0 {
		t.Fatalf("compaction summary = %v", update["summary"])
	}
	parts := make([]string, 0, len(blocks))
	for _, item := range blocks {
		block, _ := item.(map[string]any)
		text, _ := block["text"].(string)
		if block["type"] != "text" || text == "" {
			t.Fatalf("summary block = %+v", block)
		}
		parts = append(parts, text)
	}
	return strings.Join(parts, "\n")
}

func messageFingerprints(messages []*app.Message) []string {
	fingerprints := make([]string, len(messages))
	for index, message := range messages {
		fingerprints[index] = message.ID + "\x00" + string(message.Role()) + "\x00" + message.Text()
	}
	return fingerprints
}

func threadMessages(t *testing.T, h *harness, sessionID string) []*app.Message {
	t.Helper()
	detail, err := h.service.GetThread(context.Background(), sessionID)
	if err != nil {
		t.Fatalf("GetThread: %v", err)
	}
	return detail.Messages
}

func TestCompactStreamsSummaryAndReplacesHistory(t *testing.T) {
	model := mockllm.New(
		"first answer",
		"second answer",
		"The database is Postgres on port 5432.",
		"after compaction",
	)
	h := newHarness(t, func() llm.Model { return model })
	initializeHarness(t, h)
	cwd := t.TempDir()
	sessionID := createSession(t, h, 2, cwd, nil)

	completePrompt(t, h, 3, sessionID, "remember the database is postgres")
	completePrompt(t, h, 4, sessionID, "remember the port is 5432")

	trace := compactPrompt(t, h, 5, sessionID, "preserve database decisions")

	statuses := compactionUpdateStatuses(trace)
	if len(statuses) < 2 || statuses[0] != "in_progress" || statuses[len(statuses)-1] != "completed" {
		t.Fatalf("compaction statuses = %v", statuses)
	}
	inProgress := findCompactionUpdate(t, trace, "in_progress")
	compactionID, _ := inProgress["compactionId"].(string)
	if compactionID == "" {
		t.Fatalf("in_progress update has no compactionId: %v", inProgress)
	}
	chunks := compactionChunks(t, trace, compactionID)
	if len(chunks) == 0 {
		t.Fatal("compaction streamed no summary chunks")
	}
	summary := strings.Join(chunks, "")
	completed := findCompactionUpdate(t, trace, "completed")
	if got := compactionSummaryText(t, completed); got != summary {
		t.Fatalf("completed summary = %q, want %q", got, summary)
	}
	if completed["error"] != nil {
		t.Fatalf("completed update has error: %+v", completed)
	}

	// Raw persisted history stays append-only and intact after non-destructive /compact.
	messages := threadMessages(t, h, sessionID)
	if len(messages) != 4 {
		t.Fatalf("persisted raw messages after compaction = %d, want 4: %+v", len(messages), messages)
	}

	completePrompt(t, h, 6, sessionID, "what did we decide?")

	calls := model.Calls()
	if len(calls) != 4 {
		t.Fatalf("model calls = %d, want 4", len(calls))
	}
	compactionCall := calls[2]
	if len(compactionCall.Messages) != 1 {
		t.Fatalf("compaction request messages = %+v", compactionCall.Messages)
	}
	compactionPrompt := compactionCall.Messages[0].Text()
	for _, want := range []string{"postgres", "5432", "preserve database decisions"} {
		if !strings.Contains(compactionPrompt, want) {
			t.Fatalf("compaction prompt is missing %q: %s", want, compactionPrompt)
		}
	}

	followUp := calls[3]
	if len(followUp.Messages) != 3 {
		t.Fatalf("follow-up request messages = %+v", followUp.Messages)
	}
	if text := followUp.Messages[1].Text(); !strings.Contains(text, summary) {
		t.Fatalf("follow-up summary message = %q", text)
	}
	if text := followUp.Messages[2].Text(); text != "what did we decide?" {
		t.Fatalf("follow-up user message = %q", text)
	}
	for _, message := range followUp.Messages {
		text := message.Text()
		for _, old := range []string{"remember the database", "remember the port", "first answer", "second answer"} {
			if strings.Contains(text, old) {
				t.Fatalf("follow-up request still contains %q: %s", old, text)
			}
		}
	}

	response, _ := h.call(7, "session/close", map[string]any{"sessionId": sessionID})
	resultOf(t, response)
	response, notifications := h.call(8, "session/resume", map[string]any{
		"sessionId":  sessionID,
		"cwd":        cwd,
		"replayFrom": map[string]any{"type": "start"},
	})
	resultOf(t, response)
	replayedUserText := ""
	for _, update := range sessionUpdates(notifications) {
		if update["sessionUpdate"] != "user_message" {
			continue
		}
		content, _ := update["content"].([]any)
		for _, item := range content {
			block, _ := item.(map[string]any)
			text, _ := block["text"].(string)
			replayedUserText += text
		}
	}
	// session/resume replays the full raw conversation history intact without erasing scrollback.
	for _, want := range []string{"remember the database is postgres", "remember the port is 5432", "what did we decide?"} {
		if !strings.Contains(replayedUserText, want) {
			t.Fatalf("resume replay = %q, missing raw user message %q", replayedUserText, want)
		}
	}
}

func TestCompactModelFailureLeavesTranscriptIntact(t *testing.T) {
	var calls atomic.Int32
	model := mockllm.New("unused").ApplyOptions(mockllm.WithCustomStreamHandler(
		func(ctx context.Context, _ *llm.Request) (llm.Stream, error) {
			if calls.Add(1) == 1 {
				return llm.NewSliceStream(ctx, textStep("first answer")), nil
			}
			return nil, errors.New("model exploded")
		},
	))
	h := newHarness(t, func() llm.Model { return model })
	initializeHarness(t, h)
	sessionID := createSession(t, h, 2, t.TempDir(), nil)

	completePrompt(t, h, 3, sessionID, "keep this turn")
	before := messageFingerprints(threadMessages(t, h, sessionID))
	if len(before) != 2 {
		t.Fatalf("messages before compaction = %v", before)
	}

	trace := compactPrompt(t, h, 4, sessionID, "")
	failed := findCompactionUpdate(t, trace, "failed")
	message, _ := failed["error"].(string)
	if !strings.Contains(message, "model exploded") {
		t.Fatalf("failed error = %q", message)
	}

	after := messageFingerprints(threadMessages(t, h, sessionID))
	if !slices.Equal(before, after) {
		t.Fatalf("transcript changed on failure:\nbefore %v\nafter  %v", before, after)
	}
}

func TestCompactCancelLeavesTranscriptIntact(t *testing.T) {
	model, started := blockingCompactionModel(t, "first answer")
	h := newHarness(t, func() llm.Model { return model })
	initializeHarness(t, h)
	sessionID := createSession(t, h, 2, t.TempDir(), nil)

	completePrompt(t, h, 3, sessionID, "keep this turn")
	before := messageFingerprints(threadMessages(t, h, sessionID))
	if len(before) != 2 {
		t.Fatalf("messages before compaction = %v", before)
	}

	response, _ := h.call(4, "session/prompt", map[string]any{
		"sessionId": sessionID,
		"prompt":    []any{map[string]any{"type": "text", "text": "/compact"}},
	})
	resultOf(t, response)
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("compaction never reached the model")
	}
	h.notify("session/cancel", map[string]any{"sessionId": sessionID})

	trace := h.drain(func(map[string]any) string { t.Fatal("unexpected permission request"); return "" })
	cancelUpdate := findCompactionUpdate(t, trace, compactionStatusCancelled)
	message, _ := cancelUpdate["error"].(string)
	if message == "" {
		t.Fatalf("cancel update has no error: %+v", cancelUpdate)
	}
	sawCancelledIdle := false
	for _, update := range trace.updates {
		if update["sessionUpdate"] == "state_update" &&
			update["state"] == "idle" &&
			update["stopReason"] == compactionStatusCancelled {
			sawCancelledIdle = true
		}
	}
	if !sawCancelledIdle {
		t.Fatalf("no cancel idle state update in %+v", trace.updates)
	}

	after := messageFingerprints(threadMessages(t, h, sessionID))
	if !slices.Equal(before, after) {
		t.Fatalf("transcript changed on cancel:\nbefore %v\nafter  %v", before, after)
	}
}

func TestResumeRejectsActiveCompaction(t *testing.T) {
	model, started := blockingCompactionModel(t, "first answer")
	h := newHarness(t, func() llm.Model { return model })
	initializeHarness(t, h)
	cwd := t.TempDir()
	sessionID := createSession(t, h, 2, cwd, nil)

	completePrompt(t, h, 3, sessionID, "keep this turn")
	response, _ := h.call(4, "session/prompt", map[string]any{
		"sessionId": sessionID,
		"prompt":    []any{map[string]any{"type": "text", "text": "/compact"}},
	})
	resultOf(t, response)
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("compaction never reached the model")
	}

	response, _ = h.call(5, "session/resume", map[string]any{
		"sessionId":  sessionID,
		"cwd":        cwd,
		"replayFrom": map[string]any{"type": "start"},
	})
	if code := errorCode(t, response); code != codeInvalidParams {
		t.Fatalf("session/resume error code = %d, want %d", code, codeInvalidParams)
	}

	h.notify("session/cancel", map[string]any{"sessionId": sessionID})
	trace := h.drain(func(map[string]any) string { t.Fatal("unexpected permission request"); return "" })
	findCompactionUpdate(t, trace, compactionStatusCancelled)
}

func TestCompactIdempotencyKeyReturnsCachedCompaction(t *testing.T) {
	model := mockllm.New("first answer", "compacted summary")
	h := newHarness(t, func() llm.Model { return model })
	initializeHarness(t, h)
	sessionID := createSession(t, h, 2, t.TempDir(), nil)

	completePrompt(t, h, 3, sessionID, "keep this turn")
	params := map[string]any{
		"sessionId":      sessionID,
		"prompt":         []any{map[string]any{"type": "text", "text": "/compact"}},
		"idempotencyKey": "compact-1",
	}
	response, _ := h.call(4, "session/prompt", params)
	firstID, _ := resultOf(t, response)["messageId"].(string)
	if firstID == "" {
		t.Fatal("first /compact returned no messageId")
	}
	h.drain(func(map[string]any) string { t.Fatal("unexpected permission request"); return "" })
	calls := model.CallCount()
	if calls != 2 {
		t.Fatalf("model calls after /compact = %d, want 2", calls)
	}

	response, notifications := h.call(5, "session/prompt", params)
	secondID, _ := resultOf(t, response)["messageId"].(string)
	if secondID != firstID {
		t.Fatalf("duplicate /compact messageId = %q, want %q", secondID, firstID)
	}
	if unexpected := notificationsExcept(notifications, "available_commands_update"); len(unexpected) != 0 {
		t.Fatalf("duplicate /compact emitted updates: %+v", unexpected)
	}
	if got := model.CallCount(); got != calls {
		t.Fatalf("duplicate /compact model calls = %d, want %d", got, calls)
	}
	if messages := threadMessages(t, h, sessionID); len(messages) != 2 {
		t.Fatalf("raw messages after duplicate /compact = %d, want 2", len(messages))
	}
}

func TestCancelSessionCancelsCompactionWhenRunAlreadyFinished(t *testing.T) {
	h := newHarness(t, func() llm.Model { return mockllm.New("unused") })
	thread, err := h.service.CreateThread(context.Background(), app.CreateThreadInput{Cwd: t.TempDir()})
	if err != nil {
		t.Fatalf("CreateThread: %v", err)
	}

	sess := newSession(thread, nil)
	sess.setActive("run-finished")
	cancelCh := make(chan struct{})
	sess.beginCompaction(func() { close(cancelCh) }, make(chan struct{}))
	server := &Server{service: h.service, sessions: map[string]*session{thread.ID: sess}}

	params, err := json.Marshal(map[string]any{"sessionId": thread.ID})
	if err != nil {
		t.Fatalf("marshal cancel params: %v", err)
	}
	if _, rpcErr := server.cancelSession(params); rpcErr != nil {
		t.Fatalf("cancelSession: %v", rpcErr)
	}
	select {
	case <-cancelCh:
	case <-time.After(5 * time.Second):
		t.Fatal("session/cancel did not cancel compaction while a finished run was active")
	}
}

func TestNoAutomaticCompactionWithoutCommand(t *testing.T) {
	model := mockllm.New("first answer", "second answer")
	h := newHarness(t, func() llm.Model { return model })
	initializeHarness(t, h)
	sessionID := createSession(t, h, 2, t.TempDir(), nil)

	first := completePrompt(t, h, 3, sessionID, "first turn")
	second := completePrompt(t, h, 4, sessionID, "second turn")
	for _, trace := range []*promptTrace{first, second} {
		for _, update := range trace.updates {
			if update["sessionUpdate"] == "compaction_update" ||
				update["sessionUpdate"] == "compaction_summary_chunk" {
				t.Fatalf("automatic compaction update: %+v", update)
			}
		}
	}
	if got := model.CallCount(); got != 2 {
		t.Fatalf("model calls = %d, want 2", got)
	}
	if messages := threadMessages(t, h, sessionID); len(messages) != 4 {
		t.Fatalf("persisted messages = %d, want 4", len(messages))
	}
}

func TestCompactWithoutHistoryIsInvalid(t *testing.T) {
	h := newHarness(t, func() llm.Model { return mockllm.New("unused") })
	initializeHarness(t, h)
	sessionID := createSession(t, h, 2, t.TempDir(), nil)

	response, notifications := h.call(3, "session/prompt", map[string]any{
		"sessionId": sessionID,
		"prompt":    []any{map[string]any{"type": "text", "text": "/compact"}},
	})
	if code := errorCode(t, response); code != codeInvalidParams {
		t.Fatalf("error code = %d, want %d", code, codeInvalidParams)
	}
	if unexpected := notificationsExcept(notifications, "available_commands_update"); len(unexpected) != 0 {
		t.Fatalf("empty compaction emitted updates: %+v", unexpected)
	}
	if messages := threadMessages(t, h, sessionID); len(messages) != 0 {
		t.Fatalf("empty compaction persisted messages: %+v", messages)
	}
}

func TestAutoCompactionEmitsACPUpdatesOnlyWhenCompactingOrFailing(t *testing.T) {
	t.Run("silent on no-op step and emits compaction_update on reactive auto-compaction", func(t *testing.T) {
		var streamCalls atomic.Int32
		model := mockllm.New("Summary of earlier discussion.").ApplyOptions(
			mockllm.WithUsage(llm.Usage{PromptTokens: 12, CompletionTokens: 8, TotalTokens: 20}),
			mockllm.WithCustomStreamHandler(func(ctx context.Context, _ *llm.Request) (llm.Stream, error) {
				switch streamCalls.Add(1) {
				case 1:
					return llm.NewSliceStream(ctx, textStep("turn 1 answer")), nil
				case 2:
					return nil, &llm.Error{Kind: llm.KindContextOverflow, Err: errors.New("window exceeded")}
				default:
					return llm.NewSliceStream(ctx, textStep("turn 2 recovered")), nil
				}
			}),
		)
		h := newHarness(t, func() llm.Model { return model })
		initializeHarness(t, h)
		cwd := t.TempDir()
		sessionID := createSession(t, h, 2, cwd, nil)

		// Turn 1: routine no-op compaction check emits zero compaction_update notifications.
		turn1 := completePrompt(t, h, 3, sessionID, "first normal turn")
		if got := compactionUpdateStatuses(turn1); len(got) != 0 {
			t.Fatalf("turn 1 compaction_update statuses = %v, want empty", got)
		}

		// Turn 2: overflow triggers reactive auto-compaction and emits in_progress -> completed.
		turn2 := completePrompt(t, h, 4, sessionID, "second turn triggers overflow")
		statuses := compactionUpdateStatuses(turn2)
		if len(statuses) != 2 || statuses[0] != "in_progress" || statuses[1] != "completed" {
			t.Fatalf("turn 2 compaction_update statuses = %v, want [in_progress completed]", statuses)
		}
		completed := findCompactionUpdate(t, turn2, "completed")
		if got := compactionSummaryText(t, completed); got != "Summary of earlier discussion." {
			t.Fatalf("completed summary = %q, want %q", got, "Summary of earlier discussion.")
		}

		// Raw messages remain completely preserved on session/resume.
		if raw := threadMessages(t, h, sessionID); len(raw) != 4 {
			t.Fatalf("raw messages = %d, want 4", len(raw))
		}
	})

	t.Run("emits failed compaction_update when auto-compaction fails", func(t *testing.T) {
		var streamCalls atomic.Int32
		model := mockllm.New("unused").ApplyOptions(
			mockllm.WithCustomHandler(func(context.Context, *llm.Request) (*llm.Response, error) {
				return nil, errors.New("summarizer unavailable")
			}),
			mockllm.WithCustomStreamHandler(func(ctx context.Context, _ *llm.Request) (llm.Stream, error) {
				if streamCalls.Add(1) == 1 {
					return llm.NewSliceStream(ctx, textStep("turn 1 answer")), nil
				}
				return nil, &llm.Error{Kind: llm.KindContextOverflow, Err: errors.New("window exceeded")}
			}),
		)
		h := newHarness(t, func() llm.Model { return model })
		initializeHarness(t, h)
		sessionID := createSession(t, h, 2, t.TempDir(), nil)

		completePrompt(t, h, 3, sessionID, "first turn")
		turn2 := completePrompt(t, h, 4, sessionID, "second turn fails compaction")
		statuses := compactionUpdateStatuses(turn2)
		if len(statuses) != 2 || statuses[0] != "in_progress" || statuses[1] != "failed" {
			t.Fatalf("turn 2 compaction_update statuses = %v, want [in_progress failed]", statuses)
		}
		failed := findCompactionUpdate(t, turn2, "failed")
		if msg, _ := failed["error"].(string); !strings.Contains(msg, "summarizer unavailable") {
			t.Fatalf("failed compaction_update error = %q", msg)
		}
	})
}
