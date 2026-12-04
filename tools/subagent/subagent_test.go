package subagent_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ijaidev/gojent/core/agent"
	"github.com/ijaidev/gojent/core/llm"
	"github.com/ijaidev/gojent/core/session"
	"github.com/ijaidev/gojent/core/tool"
	"github.com/ijaidev/gojent/tools/subagent"
)

type modelStep struct {
	response *llm.Response
	err      error
	run      func(ctx context.Context, req *llm.Request) (*llm.Response, error)
}

type scriptModel struct {
	mu    sync.Mutex
	steps []modelStep
	calls []llm.Request
	next  int
}

var _ llm.Model = (*scriptModel)(nil)

func (m *scriptModel) ModelID() string { return "scripted" }

func (m *scriptModel) Info() llm.Info {
	return llm.Info{
		Provider: "test",
		Model:    "scripted",
		Features: llm.Features{
			Streaming:        true,
			Tools:            true,
			StrictJSONSchema: true,
		},
	}
}

func (m *scriptModel) Generate(ctx context.Context, req *llm.Request) (*llm.Response, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.mu.Lock()
	m.calls = append(m.calls, *req.Clone())
	idx := m.next
	if idx >= len(m.steps) {
		m.mu.Unlock()
		return nil, fmt.Errorf("unexpected model call %d", idx+1)
	}
	m.next++
	current := m.steps[idx]
	m.mu.Unlock()

	if current.run != nil {
		return current.run(ctx, req)
	}
	return current.response, current.err
}

func (m *scriptModel) Calls() []llm.Request {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]llm.Request, len(m.calls))
	copy(out, m.calls)
	return out
}

func textResponse(text string) *llm.Response {
	return &llm.Response{
		Message:      llm.AssistantMessage(text),
		FinishReason: llm.FinishReasonStop,
		Usage:        llm.Usage{PromptTokens: 3, CompletionTokens: 2, TotalTokens: 5},
	}
}

func finalText(text string) modelStep {
	return modelStep{response: textResponse(text)}
}

func toolCallStep(calls ...llm.ToolCall) modelStep {
	parts := make([]llm.Part, 0, len(calls))
	for _, call := range calls {
		parts = append(parts, llm.NewToolCallPart(call))
	}
	return modelStep{response: &llm.Response{
		Message:      llm.AssistantMessageWithParts(parts...),
		FinishReason: llm.FinishReasonTool,
		Usage:        llm.Usage{PromptTokens: 4, CompletionTokens: 2, TotalTokens: 6},
	}}
}

func mustToolsByName(t *testing.T, ts *subagent.Tools) map[string]tool.Tool {
	t.Helper()
	out := make(map[string]tool.Tool)
	for _, item := range ts.All() {
		out[item.Spec().Name] = item
	}
	return out
}

func executeToolJSON[Out any](t *testing.T, tl tool.Tool, ctx context.Context, input any) Out {
	t.Helper()
	raw, err := json.Marshal(input)
	if err != nil {
		t.Fatalf("marshal tool input: %v", err)
	}
	res, err := tl.Execute(ctx, tool.Call{ID: "call_test", Name: tl.Spec().Name, Arguments: raw})
	if err != nil {
		t.Fatalf("execute %s: %v", tl.Spec().Name, err)
	}
	encoded, err := json.Marshal(res.Data)
	if err != nil {
		t.Fatalf("marshal result data: %v", err)
	}
	var out Out
	if err := json.Unmarshal(encoded, &out); err != nil {
		t.Fatalf("unmarshal %s output: %v", tl.Spec().Name, err)
	}
	return out
}

// S8: sync spawn, background spawn, and foreground promotion on wait timeout.
func TestManager_SpawnModes_S8(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	echoTool := tool.MustNew(tool.Config[struct {
		Text string `json:"text"`
	}, string]{
		ID: "echo",
		Execute: func(_ context.Context, in struct {
			Text string `json:"text"`
		}) (string, error) {
			return "echo:" + in.Text, nil
		},
	})

	syncModel := &scriptModel{steps: []modelStep{
		toolCallStep(llm.ToolCall{CallID: "c1", Name: "echo", Input: json.RawMessage(`{"text":"hi"}`)}),
		finalText("sync-complete"),
	}}

	bgStarted := make(chan struct{})
	bgRelease := make(chan struct{})
	bgModel := &scriptModel{steps: []modelStep{
		{run: func(ctx context.Context, _ *llm.Request) (*llm.Response, error) {
			close(bgStarted)
			select {
			case <-bgRelease:
				return textResponse("bg-complete"), nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}},
	}}

	promoStarted := make(chan struct{})
	promoRelease := make(chan struct{})
	promoModel := &scriptModel{steps: []modelStep{
		{run: func(ctx context.Context, _ *llm.Request) (*llm.Response, error) {
			close(promoStarted)
			select {
			case <-promoRelease:
				return textResponse("promoted-complete"), nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}},
	}}

	m, err := subagent.NewManager(subagent.ManagerConfig{
		Profiles: []subagent.Profile{
			{Name: "sync_worker", Model: syncModel, Tools: []tool.Tool{echoTool}},
			{Name: "bg_worker", Model: bgModel},
			{Name: "promo_worker", Model: promoModel},
		},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer func() { _ = m.Close(ctx) }()

	// 1. Synchronous spawn.
	syncSnap, err := m.Spawn(ctx, subagent.SpawnInput{
		Profile: "sync_worker",
		Prompt:  "do sync",
	})
	if err != nil {
		t.Fatalf("sync Spawn: %v", err)
	}
	if syncSnap.Status != subagent.StatusCompleted || syncSnap.Output != "sync-complete" {
		t.Fatalf("unexpected sync snapshot: %+v", syncSnap)
	}
	if syncSnap.Steps != 2 || syncSnap.ToolCalls != 1 || syncSnap.Usage.TotalTokens != 11 {
		t.Fatalf("unexpected sync metrics: %+v", syncSnap)
	}
	if syncSnap.SessionID == "" || syncSnap.Turn != 1 {
		t.Fatalf("expected session_id and turn=1, got %+v", syncSnap)
	}

	// 2. Background spawn returns active snapshot immediately even if parent ctx cancels.
	bgParentCtx, bgParentCancel := context.WithCancel(ctx)
	bgSnap, err := m.Spawn(bgParentCtx, subagent.SpawnInput{
		Profile:    "bg_worker",
		Prompt:     "do bg",
		Background: true,
	})
	if err != nil {
		t.Fatalf("bg Spawn: %v", err)
	}
	if bgSnap.Status != subagent.StatusRunning || bgSnap.SubagentID == "" {
		t.Fatalf("expected running background snapshot, got %+v", bgSnap)
	}
	<-bgStarted
	bgParentCancel() // Must NOT cancel background child.
	close(bgRelease)

	waitRes, err := m.Wait(ctx, subagent.WaitInput{SubagentIDs: []string{bgSnap.SubagentID}, Timeout: 2 * time.Second})
	if err != nil {
		t.Fatalf("Wait bg: %v", err)
	}
	if waitRes.TimedOut || len(waitRes.Snapshots) != 1 || waitRes.Snapshots[0].Status != subagent.StatusCompleted || waitRes.Snapshots[0].Output != "bg-complete" {
		t.Fatalf("unexpected bg wait result: %+v", waitRes)
	}

	// 3. Slow foreground spawn promotes to background on wait timeout and survives caller ctx cancel.
	promoCtx, promoCancel := context.WithCancel(ctx)
	promoSnap, err := m.Spawn(promoCtx, subagent.SpawnInput{
		Profile: "promo_worker",
		Prompt:  "do slow",
		Wait:    20 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("promo Spawn: %v", err)
	}
	if promoSnap.Status != subagent.StatusRunning || !promoSnap.Promoted {
		t.Fatalf("expected promoted running snapshot, got %+v", promoSnap)
	}
	<-promoStarted
	promoCancel() // Promoted child must keep running independently.
	close(promoRelease)

	promoWait, err := m.Wait(ctx, subagent.WaitInput{SubagentIDs: []string{promoSnap.SubagentID}, Timeout: 2 * time.Second})
	if err != nil {
		t.Fatalf("Wait promo: %v", err)
	}
	if promoWait.TimedOut || promoWait.Snapshots[0].Status != subagent.StatusCompleted || promoWait.Snapshots[0].Output != "promoted-complete" {
		t.Fatalf("unexpected promoted wait result: %+v", promoWait)
	}
}

// S8b: foreground non-promoted spawn cancels cleanly on caller ctx cancel, and
// subagent_spawn bypasses parent ToolTimeout via WithoutDefaultToolTimeout.
func TestTools_WithoutDefaultTimeoutAndForegroundCancel_S8(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	fgStarted := make(chan struct{})
	slowModel := &scriptModel{steps: []modelStep{
		{run: func(ctx context.Context, _ *llm.Request) (*llm.Response, error) {
			close(fgStarted)
			<-ctx.Done()
			return nil, ctx.Err()
		}},
		finalText("after-timeout"),
	}}

	delayedModel := &scriptModel{steps: []modelStep{
		{run: func(ctx context.Context, _ *llm.Request) (*llm.Response, error) {
			timer := time.NewTimer(45 * time.Millisecond)
			defer timer.Stop()
			select {
			case <-timer.C:
				return textResponse("child-finished"), nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}},
	}}

	ts, err := subagent.NewManager(subagent.ManagerConfig{
		Profiles: []subagent.Profile{
			{Name: "fg_cancel", Model: slowModel},
			{Name: "delayed", Model: delayedModel},
		},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer func() { _ = ts.Close(ctx) }()

	fgCtx, fgCancel := context.WithCancel(ctx)
	doneErr := make(chan error, 1)
	go func() {
		_, spawnErr := ts.Spawn(fgCtx, subagent.SpawnInput{
			Profile: "fg_cancel",
			Prompt:  "wait forever",
		})
		doneErr <- spawnErr
	}()
	<-fgStarted
	fgCancel()
	if spawnErr := <-doneErr; !errors.Is(spawnErr, context.Canceled) {
		t.Fatalf("expected context.Canceled on foreground cancel, got %v", spawnErr)
	}
	all := ts.List()
	if len(all) != 1 || all[0].Status != subagent.StatusCanceled {
		t.Fatalf("expected canceled foreground subagent, got %+v", all)
	}

	// Verify parent agent with tiny ToolTimeout (10ms) does not truncate subagent_spawn (45ms).
	subTools, err := subagent.NewTools(ts)
	if err != nil {
		t.Fatalf("NewTools: %v", err)
	}
	parentModel := &scriptModel{steps: []modelStep{
		toolCallStep(llm.ToolCall{
			CallID: "p1",
			Name:   "subagent_spawn",
			Input:  json.RawMessage(`{"profile":"delayed","prompt":"run slow"}`),
		}),
		finalText("parent-ok"),
	}}
	parent, err := agent.New(agent.Config{
		Name:        "parent",
		Model:       parentModel,
		Tools:       subTools.All(),
		ToolTimeout: 10 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("agent.New: %v", err)
	}
	resp, err := parent.Generate(ctx, "go")
	if err != nil {
		t.Fatalf("parent.Generate: %v", err)
	}
	if resp.Text != "parent-ok" {
		t.Fatalf("unexpected parent text: %q", resp.Text)
	}
	results := resp.Messages[len(resp.Messages)-2].ToolResults()
	if len(results) != 1 || results[0].Status != llm.ToolStatusCompleted {
		t.Fatalf("expected completed subagent_spawn tool result despite 10ms ToolTimeout, got %+v", results)
	}
}

// S9: multi-turn follow-up on idle subagent preserves history, and queueing on
// running subagent executes FIFO.
func TestManager_SendResumeAndQueue_S9(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	turn1Started := make(chan struct{})
	turn1Release := make(chan struct{})
	model := &scriptModel{steps: []modelStep{
		{run: func(ctx context.Context, _ *llm.Request) (*llm.Response, error) {
			close(turn1Started)
			select {
			case <-turn1Release:
				return textResponse("turn1-answer"), nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}},
		{run: func(_ context.Context, req *llm.Request) (*llm.Response, error) {
			// Must contain turn 1 user + assistant + turn 2 user.
			if len(req.Messages) < 3 {
				return nil, fmt.Errorf("expected preserved turn 1 history, got %d messages", len(req.Messages))
			}
			return textResponse("turn2-queued-answer"), nil
		}},
		{run: func(_ context.Context, req *llm.Request) (*llm.Response, error) {
			// Must contain turn 1, turn 2, and turn 3 user message.
			if len(req.Messages) < 5 {
				return nil, fmt.Errorf("expected preserved turn 1+2 history, got %d messages", len(req.Messages))
			}
			return textResponse("turn3-resumed-answer"), nil
		}},
	}}

	var createdSessions []subagent.SessionCreateRequest
	m, err := subagent.NewManager(subagent.ManagerConfig{
		DefaultModel: model,
		Profiles:     []subagent.Profile{{Name: "worker"}},
		SessionFactory: func(_ context.Context, req subagent.SessionCreateRequest) (session.Session, error) {
			createdSessions = append(createdSessions, req)
			return session.Session{ID: "sess_" + req.SubagentID, ResourceID: "tenant_1"}, nil
		},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer func() { _ = m.Close(ctx) }()

	// Start turn 1 in background.
	snap1, err := m.Spawn(ctx, subagent.SpawnInput{
		Profile:    "worker",
		Prompt:     "turn1-prompt",
		Background: true,
	})
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	if snap1.SessionID != "sess_"+snap1.SubagentID {
		t.Fatalf("expected custom session id, got %q", snap1.SessionID)
	}
	<-turn1Started

	// Queue turn 2 while turn 1 is still running.
	turn2Done := make(chan subagent.Snapshot, 1)
	turn2Err := make(chan error, 1)
	go func() {
		s, sendErr := m.Send(ctx, subagent.SendInput{
			SubagentID: snap1.SubagentID,
			Prompt:     "turn2-prompt",
		})
		turn2Err <- sendErr
		turn2Done <- s
	}()

	// Wait deterministically until turn 2 is queued before releasing turn 1.
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for {
		st, statusErr := m.Status(snap1.SubagentID)
		if statusErr != nil {
			t.Fatalf("Status: %v", statusErr)
		}
		if st.QueuedTurns == 1 {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatalf("timed out waiting for turn 2 to queue: %v", ctx.Err())
		case <-ticker.C:
		}
	}
	close(turn1Release)
	if sendErr := <-turn2Err; sendErr != nil {
		t.Fatalf("queued Send: %v", sendErr)
	}
	snap2 := <-turn2Done
	if snap2.Status != subagent.StatusCompleted || snap2.Output != "turn2-queued-answer" || snap2.Turn != 2 {
		t.Fatalf("unexpected turn 2 snapshot: %+v", snap2)
	}

	// Now subagent is idle: send turn 3 via subagent_send tool and verify history continuity.
	ts, err := subagent.NewTools(m)
	if err != nil {
		t.Fatalf("NewTools: %v", err)
	}
	toolMap := mustToolsByName(t, ts)
	snap3 := executeToolJSON[subagent.Snapshot](t, toolMap["subagent_send"], ctx, subagent.SendToolInput{
		SubagentID: snap1.SubagentID,
		Prompt:     "turn3-prompt",
	})
	if snap3.Status != subagent.StatusCompleted || snap3.Output != "turn3-resumed-answer" || snap3.Turn != 3 {
		t.Fatalf("unexpected turn 3 snapshot: %+v", snap3)
	}
	if len(createdSessions) != 1 {
		t.Fatalf("expected SessionFactory called once across 3 turns, got %d", len(createdSessions))
	}
	if calls := model.Calls(); len(calls) != 3 {
		t.Fatalf("expected 3 model calls, got %d", len(calls))
	}
}

// S9b: deterministic queue test where Send(background=true) synchronously queues onto running turn 1.
func TestManager_SendQueueDeterministicFIFO_S9(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	t1Started := make(chan struct{})
	t1Release := make(chan struct{})
	var seenPrompts []string
	var mu sync.Mutex

	model := &scriptModel{steps: []modelStep{
		{run: func(ctx context.Context, req *llm.Request) (*llm.Response, error) {
			mu.Lock()
			seenPrompts = append(seenPrompts, req.Messages[len(req.Messages)-1].Text())
			mu.Unlock()
			close(t1Started)
			select {
			case <-t1Release:
				return textResponse("done-1"), nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}},
		{run: func(_ context.Context, req *llm.Request) (*llm.Response, error) {
			mu.Lock()
			seenPrompts = append(seenPrompts, req.Messages[len(req.Messages)-1].Text())
			mu.Unlock()
			return textResponse("done-2"), nil
		}},
		{run: func(_ context.Context, req *llm.Request) (*llm.Response, error) {
			mu.Lock()
			seenPrompts = append(seenPrompts, req.Messages[len(req.Messages)-1].Text())
			mu.Unlock()
			return textResponse("done-3"), nil
		}},
	}}

	m, err := subagent.NewManager(subagent.ManagerConfig{
		DefaultModel: model,
		Profiles:     []subagent.Profile{{Name: "worker"}},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer func() { _ = m.Close(ctx) }()

	s1, err := m.Spawn(ctx, subagent.SpawnInput{Profile: "worker", Prompt: "p1", Background: true})
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	<-t1Started

	// Both background Sends queue synchronously before t1Release closes.
	if _, err := m.Send(ctx, subagent.SendInput{SubagentID: s1.SubagentID, Prompt: "p2", Background: true}); err != nil {
		t.Fatalf("Send p2: %v", err)
	}
	if _, err := m.Send(ctx, subagent.SendInput{SubagentID: s1.SubagentID, Prompt: "p3", Background: true}); err != nil {
		t.Fatalf("Send p3: %v", err)
	}
	close(t1Release)

	res, err := m.Wait(ctx, subagent.WaitInput{SubagentIDs: []string{s1.SubagentID}, Timeout: 2 * time.Second})
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if res.TimedOut || res.Snapshots[0].Turn != 3 || res.Snapshots[0].Output != "done-3" {
		t.Fatalf("unexpected final queued snapshot: %+v", res)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seenPrompts) != 3 || seenPrompts[0] != "p1" || seenPrompts[1] != "p2" || seenPrompts[2] != "p3" {
		t.Fatalf("expected FIFO prompts [p1 p2 p3], got %v", seenPrompts)
	}
}

// S10: Wait(mode="any") returns promptly on first completion while another stalls,
// Wait(mode="all") returns bounded timeout snapshot without hanging, and subagent_status.
func TestManager_WaitAndStatus_S10(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	fastRelease := make(chan struct{})
	slowRelease := make(chan struct{})

	fastModel := &scriptModel{steps: []modelStep{
		{run: func(ctx context.Context, _ *llm.Request) (*llm.Response, error) {
			select {
			case <-fastRelease:
				return textResponse("fast-done"), nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}},
	}}
	slowModel := &scriptModel{steps: []modelStep{
		{run: func(ctx context.Context, _ *llm.Request) (*llm.Response, error) {
			select {
			case <-slowRelease:
				return textResponse("slow-done"), nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}},
	}}

	m, err := subagent.NewManager(subagent.ManagerConfig{
		Profiles: []subagent.Profile{
			{Name: "fast", Model: fastModel},
			{Name: "slow", Model: slowModel},
		},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer func() { _ = m.Close(ctx) }()

	subTools, err := subagent.NewTools(m)
	if err != nil {
		t.Fatalf("NewTools: %v", err)
	}
	toolMap := mustToolsByName(t, subTools)

	fastSnap, err := m.Spawn(ctx, subagent.SpawnInput{Profile: "fast", Prompt: "go", Background: true})
	if err != nil {
		t.Fatalf("Spawn fast: %v", err)
	}
	slowSnap, err := m.Spawn(ctx, subagent.SpawnInput{Profile: "slow", Prompt: "go", Background: true})
	if err != nil {
		t.Fatalf("Spawn slow: %v", err)
	}

	// Release fast while slow remains blocked.
	close(fastRelease)
	anyRes := executeToolJSON[subagent.WaitResult](t, toolMap["subagent_wait"], ctx, subagent.WaitToolInput{
		SubagentIDs:    []string{fastSnap.SubagentID, slowSnap.SubagentID},
		Mode:           "any",
		TimeoutSeconds: 2,
	})
	if anyRes.TimedOut || len(anyRes.CompletedIDs) != 1 || anyRes.CompletedIDs[0] != fastSnap.SubagentID {
		t.Fatalf("unexpected mode=any wait result: %+v", anyRes)
	}

	// Mode "all" with short timeout returns bounded timed_out=true snapshot without hanging.
	allTimeoutRes := executeToolJSON[subagent.WaitResult](t, toolMap["subagent_wait"], ctx, subagent.WaitToolInput{
		SubagentIDs:    []string{fastSnap.SubagentID, slowSnap.SubagentID},
		Mode:           "all",
		TimeoutSeconds: 0.02,
	})
	if !allTimeoutRes.TimedOut || len(allTimeoutRes.Snapshots) != 2 {
		t.Fatalf("expected timed_out=true with 2 snapshots, got %+v", allTimeoutRes)
	}

	// Status list: running only vs include_finished.
	runningOnly := executeToolJSON[subagent.StatusToolOutput](t, toolMap["subagent_status"], ctx, subagent.StatusToolInput{})
	if runningOnly.Total != 1 || runningOnly.Subagents[0].SubagentID != slowSnap.SubagentID {
		t.Fatalf("expected 1 running subagent, got %+v", runningOnly)
	}
	withFinished := executeToolJSON[subagent.StatusToolOutput](t, toolMap["subagent_status"], ctx, subagent.StatusToolInput{
		IncludeFinished: true,
	})
	if withFinished.Total != 2 {
		t.Fatalf("expected 2 total subagents, got %+v", withFinished)
	}
	single := executeToolJSON[subagent.StatusToolOutput](t, toolMap["subagent_status"], ctx, subagent.StatusToolInput{
		SubagentID: fastSnap.SubagentID,
	})
	if single.Total != 1 || single.Subagent == nil || single.Subagent.Output != "fast-done" {
		t.Fatalf("unexpected single status: %+v", single)
	}

	close(slowRelease)
	allRes, err := m.Wait(ctx, subagent.WaitInput{
		SubagentIDs: []string{fastSnap.SubagentID, slowSnap.SubagentID},
		Mode:        "all",
		Timeout:     2 * time.Second,
	})
	if err != nil {
		t.Fatalf("final Wait all: %v", err)
	}
	if allRes.TimedOut || len(allRes.CompletedIDs) != 2 {
		t.Fatalf("expected all completed, got %+v", allRes)
	}
}

// S11: nested parent->child->grandchild cascading cancellation via Cancel and Close.
func TestManager_CascadingCancelAndClose_S11(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var grandchildCtxCanceled atomic.Bool
	grandchildStarted := make(chan string, 1)

	grandchildModel := &scriptModel{steps: []modelStep{
		{run: func(ctx context.Context, _ *llm.Request) (*llm.Response, error) {
			grandchildStarted <- "started"
			<-ctx.Done()
			grandchildCtxCanceled.Store(true)
			return nil, ctx.Err()
		}},
	}}

	childIDCh := make(chan string, 1)
	grandchildIDCh := make(chan string, 1)

	var m *subagent.Manager
	childModel := &scriptModel{steps: []modelStep{
		{run: func(ctx context.Context, _ *llm.Request) (*llm.Response, error) {
			gcSnap, spawnErr := m.Spawn(ctx, subagent.SpawnInput{
				Profile:    "grandchild",
				Prompt:     "gc-task",
				Background: true,
			})
			if spawnErr != nil {
				return nil, spawnErr
			}
			grandchildIDCh <- gcSnap.SubagentID
			<-ctx.Done()
			return nil, ctx.Err()
		}},
	}}

	parentModel := &scriptModel{steps: []modelStep{
		{run: func(ctx context.Context, _ *llm.Request) (*llm.Response, error) {
			cSnap, spawnErr := m.Spawn(ctx, subagent.SpawnInput{
				Profile:    "child",
				Prompt:     "c-task",
				Background: true,
			})
			if spawnErr != nil {
				return nil, spawnErr
			}
			childIDCh <- cSnap.SubagentID
			<-ctx.Done()
			return nil, ctx.Err()
		}},
	}}

	var err error
	m, err = subagent.NewManager(subagent.ManagerConfig{
		Profiles: []subagent.Profile{
			{Name: "parent", Model: parentModel, AllowNested: true},
			{Name: "child", Model: childModel, AllowNested: true},
			{Name: "grandchild", Model: grandchildModel},
		},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	pSnap, err := m.Spawn(ctx, subagent.SpawnInput{
		Profile:    "parent",
		Prompt:     "root-task",
		Background: true,
	})
	if err != nil {
		t.Fatalf("Spawn parent: %v", err)
	}
	<-grandchildStarted
	cID := <-childIDCh
	gcID := <-grandchildIDCh

	// Queue a follow-up on grandchild to verify Cancel clears queued follow-ups too.
	if _, err := m.Send(ctx, subagent.SendInput{SubagentID: gcID, Prompt: "queued", Background: true}); err != nil {
		t.Fatalf("Send queued on grandchild: %v", err)
	}

	canceledSnap, err := m.Cancel(pSnap.SubagentID)
	if err != nil {
		t.Fatalf("Cancel parent: %v", err)
	}
	if canceledSnap.Status != subagent.StatusCanceled {
		t.Fatalf("expected parent canceled, got %+v", canceledSnap)
	}
	if !grandchildCtxCanceled.Load() {
		t.Fatal("expected grandchild context to be canceled")
	}

	cSnap, err := m.Status(cID)
	if err != nil || cSnap.Status != subagent.StatusCanceled {
		t.Fatalf("expected child canceled, got %+v (err=%v)", cSnap, err)
	}
	gcSnap, err := m.Status(gcID)
	if err != nil || gcSnap.Status != subagent.StatusCanceled {
		t.Fatalf("expected grandchild canceled, got %+v (err=%v)", gcSnap, err)
	}

	if err := m.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := m.Spawn(ctx, subagent.SpawnInput{Profile: "grandchild", Prompt: "after close"}); !errors.Is(err, subagent.ErrClosed) {
		t.Fatalf("expected ErrClosed after Close, got %v", err)
	}
}

// S12: concurrency cap, spawn cap, depth cap, lifetime cap, finished pruning,
// and ordered + panic-safe observer events.
func TestManager_GovernanceAndObserver_S12(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var obsMu sync.Mutex
	var events []subagent.Event
	observer := func(ev subagent.Event) {
		obsMu.Lock()
		events = append(events, ev)
		obsMu.Unlock()
		if ev.Kind == subagent.EventCreated {
			panic("observer panic must be recovered")
		}
	}

	blockStarted := make(chan struct{})
	blockRelease := make(chan struct{})
	blockingModel := &scriptModel{steps: []modelStep{
		{run: func(ctx context.Context, _ *llm.Request) (*llm.Response, error) {
			close(blockStarted)
			select {
			case <-blockRelease:
				return textResponse("unblocked"), nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}},
	}}

	quickModel := &scriptModel{steps: []modelStep{
		finalText("ok-1"),
		finalText("ok-2"),
		finalText("ok-3"),
		finalText("ok-4"),
	}}

	concMgr, err := subagent.NewManager(subagent.ManagerConfig{
		MaxConcurrent: 1,
		Profiles: []subagent.Profile{
			{Name: "blocker", Model: blockingModel},
			{Name: "quick", Model: quickModel},
		},
	})
	if err != nil {
		t.Fatalf("NewManager concMgr: %v", err)
	}
	defer func() { _ = concMgr.Close(ctx) }()

	// 1. Concurrency cap (MaxConcurrent = 1).
	s1, err := concMgr.Spawn(ctx, subagent.SpawnInput{Profile: "blocker", Prompt: "hold", Background: true})
	if err != nil {
		t.Fatalf("Spawn blocker: %v", err)
	}
	<-blockStarted
	if _, err := concMgr.Spawn(ctx, subagent.SpawnInput{Profile: "quick", Prompt: "blocked"}); !errors.Is(err, subagent.ErrConcurrencyLimit) {
		t.Fatalf("expected ErrConcurrencyLimit, got %v", err)
	}
	close(blockRelease)
	if _, err := concMgr.Wait(ctx, subagent.WaitInput{SubagentIDs: []string{s1.SubagentID}, Timeout: 2 * time.Second}); err != nil {
		t.Fatalf("Wait s1: %v", err)
	}

	var m *subagent.Manager
	m, err = subagent.NewManager(subagent.ManagerConfig{
		Observer:       observer,
		MaxConcurrent:  3,
		MaxTotalSpawns: 4,
		MaxDepth:       2,
		MaxFinished:    2,
		Profiles: []subagent.Profile{
			{Name: "quick", Model: quickModel},
			{
				Name:        "nester",
				AllowNested: true,
				Model: &scriptModel{steps: []modelStep{
					{run: func(ctx context.Context, _ *llm.Request) (*llm.Response, error) {
						// Depth 1 -> spawn Depth 2 -> spawn Depth 3 (fails).
						childSnap, subErr := m.Spawn(ctx, subagent.SpawnInput{
							Profile: "deep_child",
							Prompt:  "go",
						})
						if subErr != nil {
							return nil, subErr
						}
						if childSnap.Status == subagent.StatusFailed {
							return nil, errors.New(childSnap.Error)
						}
						return textResponse("should-not-reach"), nil
					}},
				}},
			},
			{
				Name:        "deep_child",
				AllowNested: true,
				Model: &scriptModel{steps: []modelStep{
					{run: func(ctx context.Context, _ *llm.Request) (*llm.Response, error) {
						_, subErr := m.Spawn(ctx, subagent.SpawnInput{
							Profile: "quick",
							Prompt:  "too-deep",
						})
						return nil, subErr
					}},
				}},
			},
		},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer func() { _ = m.Close(ctx) }()

	// Spawn #1.
	if _, err := m.Spawn(ctx, subagent.SpawnInput{Profile: "quick", Prompt: "first"}); err != nil {
		t.Fatalf("Spawn 1st: %v", err)
	}

	// 2. Depth cap: nester (spawn #2, depth 1) -> deep_child (spawn #3, depth 2) -> quick (depth 3 > MaxDepth 2).
	depthSnap, err := m.Spawn(ctx, subagent.SpawnInput{Profile: "nester", Prompt: "nest"})
	if err != nil {
		t.Fatalf("Spawn nester: %v", err)
	}
	if depthSnap.Status != subagent.StatusFailed || !strings.Contains(depthSnap.Error, "max depth exceeded") {
		t.Fatalf("expected failed nester due to depth limit, got %+v", depthSnap)
	}

	// 3. Finished pruning (MaxFinished = 2) and SpawnLimit (MaxTotalSpawns = 4).
	// Spawns so far: first (1), nester (2), deep_child (3). One more spawn hits 4, next hits ErrSpawnLimit.
	s4, err := m.Spawn(ctx, subagent.SpawnInput{Profile: "quick", Prompt: "fourth"})
	if err != nil {
		t.Fatalf("Spawn 4th: %v", err)
	}
	if s4.Status != subagent.StatusCompleted {
		t.Fatalf("expected completed 4th spawn, got %+v", s4)
	}
	if _, err := m.Spawn(ctx, subagent.SpawnInput{Profile: "quick", Prompt: "fifth"}); !errors.Is(err, subagent.ErrSpawnLimit) {
		t.Fatalf("expected ErrSpawnLimit, got %v", err)
	}

	list := m.List()
	if len(list) > 2 {
		t.Fatalf("expected finished records pruned to <= 2, got %d: %+v", len(list), list)
	}

	// Verify observer ordering for s4: EventCreated -> EventTurnStarted -> EventAgentEvent* -> EventTurnCompleted -> EventCompleted.
	obsMu.Lock()
	var s4Kinds []subagent.EventKind
	for _, ev := range events {
		if ev.SubagentID == s4.SubagentID {
			s4Kinds = append(s4Kinds, ev.Kind)
		}
	}
	obsMu.Unlock()
	if len(s4Kinds) < 4 {
		t.Fatalf("expected at least 4 observer events for s4, got %v", s4Kinds)
	}
	if s4Kinds[0] != subagent.EventCreated || s4Kinds[1] != subagent.EventTurnStarted {
		t.Fatalf("expected created then turn_started first, got %v", s4Kinds)
	}
	if s4Kinds[len(s4Kinds)-2] != subagent.EventTurnCompleted || s4Kinds[len(s4Kinds)-1] != subagent.EventCompleted {
		t.Fatalf("expected turn_completed then completed last, got %v", s4Kinds)
	}
}

func TestManager_MaxLifetime_S12(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	m, err := subagent.NewManager(subagent.ManagerConfig{
		MaxLifetime: 25 * time.Millisecond,
		Profiles: []subagent.Profile{
			{
				Name: "forever",
				Model: &scriptModel{steps: []modelStep{
					{run: func(ctx context.Context, _ *llm.Request) (*llm.Response, error) {
						<-ctx.Done()
						return nil, ctx.Err()
					}},
				}},
			},
		},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer func() { _ = m.Close(ctx) }()

	snap, err := m.Spawn(ctx, subagent.SpawnInput{Profile: "forever", Prompt: "hang"})
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	if snap.Status != subagent.StatusFailed {
		t.Fatalf("expected StatusFailed on MaxLifetime expiration, got %+v", snap)
	}
}

func TestEventPromptExcludedFromJSON(t *testing.T) {
	ev := subagent.Event{
		Kind:       subagent.EventTurnStarted,
		SubagentID: "sub_1",
		Profile:    "worker",
		Prompt:     "secret prompt text",
	}
	raw, err := json.Marshal(ev)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	if strings.Contains(string(raw), "secret prompt text") || strings.Contains(string(raw), `"prompt"`) {
		t.Fatalf("Event JSON leaked prompt: %s", string(raw))
	}
}

func TestManager_WaitAnyWithBackgroundContext(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	m, err := subagent.NewManager(subagent.ManagerConfig{
		Profiles: []subagent.Profile{{
			Name: "worker",
			Model: &scriptModel{steps: []modelStep{{
				run: func(ctx context.Context, _ *llm.Request) (*llm.Response, error) {
					close(started)
					select {
					case <-release:
						return textResponse("done"), nil
					case <-ctx.Done():
						return nil, ctx.Err()
					}
				},
			}}},
		}},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer func() { _ = m.Close(context.Background()) }()

	snap, err := m.Spawn(context.Background(), subagent.SpawnInput{
		Profile:    "worker",
		Prompt:     "go",
		Background: true,
	})
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	<-started

	// context.Background().Done() == nil must not panic in Wait(mode="any").
	res, err := m.Wait(context.Background(), subagent.WaitInput{
		SubagentIDs: []string{snap.SubagentID},
		Mode:        "any",
		Timeout:     10 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("Wait(mode=any, background ctx): %v", err)
	}
	if !res.TimedOut {
		t.Fatalf("expected TimedOut=true while worker still blocked, got %+v", res)
	}
	close(release)
}

func TestManager_SendQueueLimit(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if _, err := subagent.NewManager(subagent.ManagerConfig{MaxQueuedTurns: -1}); !errors.Is(err, subagent.ErrInvalidInput) {
		t.Fatalf("negative MaxQueuedTurns = %v, want ErrInvalidInput", err)
	}

	started := make(chan struct{})
	release := make(chan struct{})
	m, err := subagent.NewManager(subagent.ManagerConfig{
		MaxQueuedTurns: 2,
		DefaultModel: &scriptModel{steps: []modelStep{
			{run: func(ctx context.Context, _ *llm.Request) (*llm.Response, error) {
				close(started)
				select {
				case <-release:
					return textResponse("t1"), nil
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}},
			finalText("t2"),
			finalText("t3"),
		}},
		Profiles: []subagent.Profile{{Name: "worker"}},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer func() { _ = m.Close(ctx) }()

	snap, err := m.Spawn(ctx, subagent.SpawnInput{Profile: "worker", Prompt: "p1", Background: true})
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	<-started

	if _, err := m.Send(ctx, subagent.SendInput{SubagentID: snap.SubagentID, Prompt: "p2", Background: true}); err != nil {
		t.Fatalf("Send 1: %v", err)
	}
	if _, err := m.Send(ctx, subagent.SendInput{SubagentID: snap.SubagentID, Prompt: "p3", Background: true}); err != nil {
		t.Fatalf("Send 2: %v", err)
	}
	if _, err := m.Send(ctx, subagent.SendInput{SubagentID: snap.SubagentID, Prompt: "p4", Background: true}); !errors.Is(err, subagent.ErrQueueLimit) {
		t.Fatalf("Send 3 = %v, want ErrQueueLimit", err)
	}
	close(release)
}

func TestManager_SpawnRollbackCleansSessionAndWorkspace(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var cleanedWorkspace atomic.Bool
	var cleanedSessionID atomic.Value
	ws := &stubWorkspaceProvider{
		prepareFn: func(_ context.Context, req subagent.WorkspaceRequest) (subagent.WorkspaceHandle, error) {
			return subagent.WorkspaceHandle{
				Mode:         subagent.WorkspaceWorktree,
				Path:         "/tmp/fake-wt",
				ResolvedPath: "/tmp/fake-wt",
				Isolated:     true,
			}, nil
		},
		cleanupFn: func(_ context.Context, _ subagent.WorkspaceHandle) error {
			cleanedWorkspace.Store(true)
			return nil
		},
	}

	toolErr := errors.New("tool build boom")
	m, err := subagent.NewManager(subagent.ManagerConfig{
		DefaultModel: &scriptModel{steps: []modelStep{finalText("unused")}},
		Workspace:    ws,
		SessionFactory: func(_ context.Context, req subagent.SessionCreateRequest) (session.Session, error) {
			return session.Session{ID: "child_sess_" + req.SubagentID}, nil
		},
		SessionCleanup: func(_ context.Context, sess session.Session) error {
			cleanedSessionID.Store(sess.ID)
			return nil
		},
		ToolBuilder: func(_ context.Context, _ subagent.ToolBuildRequest) ([]tool.Tool, error) {
			return nil, toolErr
		},
		Profiles: []subagent.Profile{{Name: "worker", Workspace: subagent.WorkspaceWorktree, ToolNames: []string{"read_file"}}},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer func() { _ = m.Close(ctx) }()

	_, err = m.Spawn(ctx, subagent.SpawnInput{Profile: "worker", Prompt: "go"})
	if !errors.Is(err, toolErr) {
		t.Fatalf("Spawn err = %v, want %v", err, toolErr)
	}
	if !cleanedWorkspace.Load() {
		t.Fatal("expected workspace cleanup on failed Spawn")
	}
	if got, _ := cleanedSessionID.Load().(string); !strings.HasPrefix(got, "child_sess_") {
		t.Fatalf("expected SessionCleanup called with child session ID, got %q", got)
	}
}

func TestManager_FailedAutoCleanupIsRetryableAndRetainedSurvivesPruning(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var failNextCleanup atomic.Bool
	failNextCleanup.Store(true)
	var cleanupCalls atomic.Int32

	ws := &stubWorkspaceProvider{
		prepareFn: func(_ context.Context, req subagent.WorkspaceRequest) (subagent.WorkspaceHandle, error) {
			if req.Mode != subagent.WorkspaceWorktree {
				return subagent.WorkspaceHandle{Mode: subagent.WorkspaceInherit}, nil
			}
			return subagent.WorkspaceHandle{
				Mode:         subagent.WorkspaceWorktree,
				Path:         "/tmp/wt-" + req.SubagentID,
				ResolvedPath: "/tmp/wt-" + req.SubagentID,
				Isolated:     true,
			}, nil
		},
		inspectFn: func(_ context.Context, handle subagent.WorkspaceHandle) (subagent.WorkspaceSummary, error) {
			return subagent.WorkspaceSummary{Path: handle.Path, Summary: "clean"}, nil
		},
		cleanupFn: func(_ context.Context, _ subagent.WorkspaceHandle) error {
			cleanupCalls.Add(1)
			if failNextCleanup.Swap(false) {
				return errors.New("transient remove error")
			}
			return nil
		},
	}

	m, err := subagent.NewManager(subagent.ManagerConfig{
		DefaultModel: &scriptModel{steps: []modelStep{
			finalText("wt-done"),
			finalText("n1"),
			finalText("n2"),
			finalText("n3"),
			finalText("n4"),
		}},
		Workspace:   ws,
		MaxFinished: 2,
		Profiles: []subagent.Profile{
			{Name: "wt", Workspace: subagent.WorkspaceWorktree},
			{Name: "normal", Workspace: subagent.WorkspaceInherit},
		},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer func() { _ = m.Close(ctx) }()

	wtSnap, err := m.Spawn(ctx, subagent.SpawnInput{Profile: "wt", Prompt: "go"})
	if err != nil {
		t.Fatalf("Spawn wt: %v", err)
	}
	if !strings.Contains(wtSnap.WorkspaceSummary, "cleanup failed (retryable)") {
		t.Fatalf("expected retryable cleanup failure summary, got %+v", wtSnap)
	}

	// Spawn more than MaxFinished normal subagents; retained wtSnap must NOT be pruned.
	for i := range 3 {
		if _, err := m.Spawn(ctx, subagent.SpawnInput{Profile: "normal", Prompt: fmt.Sprintf("n%d", i+1)}); err != nil {
			t.Fatalf("Spawn normal %d: %v", i+1, err)
		}
	}
	if _, err := m.Status(wtSnap.SubagentID); err != nil {
		t.Fatalf("retained worktree subagent was pruned: %v", err)
	}

	// Retry explicit cleanup -> now succeeds.
	cleanedSnap, err := m.CleanupWorkspace(ctx, wtSnap.SubagentID)
	if err != nil {
		t.Fatalf("CleanupWorkspace retry: %v", err)
	}
	if cleanedSnap.WorkspaceSummary != "cleaned" || cleanupCalls.Load() != 2 {
		t.Fatalf("unexpected cleaned snapshot %+v (calls=%d)", cleanedSnap, cleanupCalls.Load())
	}

	// After cleanup, normal pruning can evict the cleaned record when MaxFinished is exceeded.
	if _, err := m.Spawn(ctx, subagent.SpawnInput{Profile: "normal", Prompt: "n4"}); err != nil {
		t.Fatalf("Spawn normal 4: %v", err)
	}
	if _, err := m.Status(wtSnap.SubagentID); !errors.Is(err, subagent.ErrSubagentNotFound) {
		t.Fatalf("expected cleaned record to be pruned after cleanup, got err=%v", err)
	}
}

func TestManager_CloseTimesOutWhenWorkerStuck(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	defer close(release)

	m, err := subagent.NewManager(subagent.ManagerConfig{
		Profiles: []subagent.Profile{{
			Name: "stuck",
			Model: &scriptModel{steps: []modelStep{{
				run: func(_ context.Context, _ *llm.Request) (*llm.Response, error) {
					close(entered)
					<-release
					return textResponse("done"), nil
				},
			}}},
		}},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	if _, err := m.Spawn(context.Background(), subagent.SpawnInput{
		Profile:    "stuck",
		Prompt:     "block",
		Background: true,
	}); err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	<-entered

	closeCtx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := m.Close(closeCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Close err = %v, want DeadlineExceeded", err)
	}
}

type stubWorkspaceProvider struct {
	prepareFn func(ctx context.Context, req subagent.WorkspaceRequest) (subagent.WorkspaceHandle, error)
	inspectFn func(ctx context.Context, handle subagent.WorkspaceHandle) (subagent.WorkspaceSummary, error)
	cleanupFn func(ctx context.Context, handle subagent.WorkspaceHandle) error
}

func (s *stubWorkspaceProvider) Prepare(ctx context.Context, req subagent.WorkspaceRequest) (subagent.WorkspaceHandle, error) {
	if s.prepareFn != nil {
		return s.prepareFn(ctx, req)
	}
	return subagent.WorkspaceHandle{Mode: req.Mode}, nil
}

func (s *stubWorkspaceProvider) Inspect(ctx context.Context, handle subagent.WorkspaceHandle) (subagent.WorkspaceSummary, error) {
	if s.inspectFn != nil {
		return s.inspectFn(ctx, handle)
	}
	return subagent.WorkspaceSummary{}, nil
}

func (s *stubWorkspaceProvider) Cleanup(ctx context.Context, handle subagent.WorkspaceHandle) error {
	if s.cleanupFn != nil {
		return s.cleanupFn(ctx, handle)
	}
	return nil
}

func TestManager_QueuedForegroundSendsReturnOwnTurnOutcomes(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	t1Started := make(chan struct{})
	t1Release := make(chan struct{})
	t2Started := make(chan struct{})
	t2Release := make(chan struct{})

	m, err := subagent.NewManager(subagent.ManagerConfig{
		DefaultModel: &scriptModel{steps: []modelStep{
			{run: func(ctx context.Context, _ *llm.Request) (*llm.Response, error) {
				close(t1Started)
				select {
				case <-t1Release:
					return textResponse("out-1"), nil
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}},
			{run: func(ctx context.Context, _ *llm.Request) (*llm.Response, error) {
				close(t2Started)
				select {
				case <-t2Release:
					return textResponse("out-2"), nil
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}},
			finalText("out-3"),
		}},
		Profiles: []subagent.Profile{{Name: "worker"}},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer func() { _ = m.Close(ctx) }()

	s1, err := m.Spawn(ctx, subagent.SpawnInput{Profile: "worker", Prompt: "p1", Background: true})
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	<-t1Started

	type sendResult struct {
		snap subagent.Snapshot
		err  error
	}
	waitQueueLen := func(want int) {
		t.Helper()
		ticker := time.NewTicker(time.Millisecond)
		defer ticker.Stop()
		for {
			st, stErr := m.Status(s1.SubagentID)
			if stErr != nil {
				t.Fatalf("Status: %v", stErr)
			}
			if st.QueuedTurns >= want {
				return
			}
			select {
			case <-ctx.Done():
				t.Fatalf("timed out waiting for queue len %d: %v", want, ctx.Err())
			case <-ticker.C:
			}
		}
	}

	res2Ch := make(chan sendResult, 1)
	go func() {
		snap, sendErr := m.Send(ctx, subagent.SendInput{SubagentID: s1.SubagentID, Prompt: "p2"})
		res2Ch <- sendResult{snap: snap, err: sendErr}
	}()
	waitQueueLen(1)

	res3Ch := make(chan sendResult, 1)
	go func() {
		snap, sendErr := m.Send(ctx, subagent.SendInput{SubagentID: s1.SubagentID, Prompt: "p3"})
		res3Ch <- sendResult{snap: snap, err: sendErr}
	}()
	waitQueueLen(2)

	// Release turn 1 -> turn 2 runs, then release turn 2 -> turn 3 runs immediately.
	close(t1Release)
	<-t2Started
	close(t2Release)

	r2 := <-res2Ch
	if r2.err != nil {
		t.Fatalf("Send 2 err = %v", r2.err)
	}
	if r2.snap.Turn != 2 || r2.snap.Output != "out-2" || r2.snap.Status != subagent.StatusRunning {
		t.Fatalf("Send 2 returned wrong turn snapshot: %+v", r2.snap)
	}

	r3 := <-res3Ch
	if r3.err != nil {
		t.Fatalf("Send 3 err = %v", r3.err)
	}
	if r3.snap.Turn != 3 || r3.snap.Output != "out-3" || r3.snap.Status != subagent.StatusCompleted {
		t.Fatalf("Send 3 returned wrong turn snapshot: %+v", r3.snap)
	}
}

func TestManager_QueuedForegroundSendReturnsErrorOnPrecedingFailure(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	t1Started := make(chan struct{})
	t1Release := make(chan struct{})
	boom := errors.New("turn 1 boom")

	m, err := subagent.NewManager(subagent.ManagerConfig{
		DefaultModel: &scriptModel{steps: []modelStep{
			{run: func(ctx context.Context, _ *llm.Request) (*llm.Response, error) {
				close(t1Started)
				select {
				case <-t1Release:
					return nil, boom
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}},
		}},
		Profiles: []subagent.Profile{{Name: "worker"}},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer func() { _ = m.Close(ctx) }()

	s1, err := m.Spawn(ctx, subagent.SpawnInput{Profile: "worker", Prompt: "p1", Background: true})
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	<-t1Started

	type sendResult struct {
		snap subagent.Snapshot
		err  error
	}
	resCh := make(chan sendResult, 1)
	go func() {
		snap, sendErr := m.Send(ctx, subagent.SendInput{SubagentID: s1.SubagentID, Prompt: "p2"})
		resCh <- sendResult{snap: snap, err: sendErr}
	}()

	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for {
		st, stErr := m.Status(s1.SubagentID)
		if stErr != nil {
			t.Fatalf("Status: %v", stErr)
		}
		if st.QueuedTurns == 1 {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatalf("timed out waiting for queue: %v", ctx.Err())
		case <-ticker.C:
		}
	}

	close(t1Release)
	res := <-resCh
	if res.err == nil || !strings.Contains(res.err.Error(), "turn 1 boom") {
		t.Fatalf("queued Send err = %v, want error mentioning turn 1 boom", res.err)
	}
	if res.snap.Status != subagent.StatusFailed {
		t.Fatalf("queued Send snapshot status = %s, want failed", res.snap.Status)
	}
}

func TestManager_DefersCleanWorktreeAutoCleanupWhileDescendantActive(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	wtPath := t.TempDir()
	var cleanupCalls atomic.Int32
	ws := &stubWorkspaceProvider{
		prepareFn: func(_ context.Context, req subagent.WorkspaceRequest) (subagent.WorkspaceHandle, error) {
			if req.Mode == subagent.WorkspaceWorktree {
				return subagent.WorkspaceHandle{
					Mode:         subagent.WorkspaceWorktree,
					Path:         wtPath,
					ResolvedPath: wtPath,
					WorktreeRoot: wtPath,
					Isolated:     true,
				}, nil
			}
			// Inherited child shares the parent's worktree directory.
			return subagent.WorkspaceHandle{
				Mode:         subagent.WorkspaceInherit,
				Path:         wtPath,
				ResolvedPath: wtPath,
				Isolated:     false,
			}, nil
		},
		inspectFn: func(_ context.Context, handle subagent.WorkspaceHandle) (subagent.WorkspaceSummary, error) {
			return subagent.WorkspaceSummary{
				Path:    handle.Path,
				Summary: "clean",
			}, nil
		},
		cleanupFn: func(_ context.Context, _ subagent.WorkspaceHandle) error {
			cleanupCalls.Add(1)
			return nil
		},
	}

	childStarted := make(chan struct{})
	childRelease := make(chan struct{})
	childIDCh := make(chan string, 1)

	var m *subagent.Manager
	parentModel := &scriptModel{steps: []modelStep{
		{run: func(ctx context.Context, _ *llm.Request) (*llm.Response, error) {
			childSnap, spawnErr := m.Spawn(ctx, subagent.SpawnInput{
				Profile:    "child",
				Prompt:     "work in shared worktree",
				Background: true,
			})
			if spawnErr != nil {
				return nil, spawnErr
			}
			childIDCh <- childSnap.SubagentID
			<-childStarted
			return textResponse("parent done early"), nil
		}},
	}}
	childModel := &scriptModel{steps: []modelStep{
		{run: func(ctx context.Context, _ *llm.Request) (*llm.Response, error) {
			close(childStarted)
			select {
			case <-childRelease:
				return textResponse("child done"), nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}},
	}}

	var err error
	m, err = subagent.NewManager(subagent.ManagerConfig{
		Workspace: ws,
		Profiles: []subagent.Profile{
			{Name: "parent", Model: parentModel, Workspace: subagent.WorkspaceWorktree, AllowNested: true},
			{Name: "child", Model: childModel, Workspace: subagent.WorkspaceInherit},
		},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer func() { _ = m.Close(ctx) }()

	parentSnap, err := m.Spawn(ctx, subagent.SpawnInput{Profile: "parent", Prompt: "spawn bg child"})
	if err != nil {
		t.Fatalf("Spawn parent: %v", err)
	}
	if parentSnap.Status != subagent.StatusCompleted {
		t.Fatalf("parent status = %s, want completed", parentSnap.Status)
	}
	var childID string
	select {
	case childID = <-childIDCh:
	case <-ctx.Done():
		t.Fatalf("timed out waiting for childID: %v", ctx.Err())
	}
	if cleanupCalls.Load() != 0 {
		t.Fatalf("Cleanup called %d times while descendant still active, want 0", cleanupCalls.Load())
	}
	if !strings.Contains(parentSnap.WorkspaceSummary, "active descendant") {
		t.Fatalf("expected retained summary mentioning active descendant, got %q", parentSnap.WorkspaceSummary)
	}

	// Let child finish, then explicit CleanupWorkspace succeeds.
	close(childRelease)
	waitRes, err := m.Wait(ctx, subagent.WaitInput{SubagentIDs: []string{childID}, Timeout: 2 * time.Second})
	if err != nil {
		t.Fatalf("Wait child: %v", err)
	}
	if waitRes.TimedOut || !slices.Contains(waitRes.CompletedIDs, childID) {
		t.Fatalf("unexpected Wait result for child %s: %+v", childID, waitRes)
	}
	cleaned, err := m.CleanupWorkspace(ctx, parentSnap.SubagentID)
	if err != nil {
		t.Fatalf("CleanupWorkspace: %v", err)
	}
	if cleaned.WorkspaceSummary != "cleaned" || cleanupCalls.Load() != 1 {
		t.Fatalf("unexpected cleaned snapshot %+v (calls=%d)", cleaned, cleanupCalls.Load())
	}
}

func TestManager_SpawnReportsSessionCleanupRollbackError(t *testing.T) {
	ctx := context.Background()
	toolErr := errors.New("tool build boom")
	rollbackErr := errors.New("delete session boom")

	m, err := subagent.NewManager(subagent.ManagerConfig{
		DefaultModel: &scriptModel{steps: []modelStep{finalText("never")}},
		SessionFactory: func(_ context.Context, req subagent.SessionCreateRequest) (session.Session, error) {
			return session.Session{ID: "sess-" + req.SubagentID}, nil
		},
		SessionCleanup: func(_ context.Context, _ session.Session) error {
			return rollbackErr
		},
		ToolBuilder: func(_ context.Context, _ subagent.ToolBuildRequest) ([]tool.Tool, error) {
			return nil, toolErr
		},
		Profiles: []subagent.Profile{{Name: "worker"}},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer func() { _ = m.Close(ctx) }()

	_, spawnErr := m.Spawn(ctx, subagent.SpawnInput{Profile: "worker", Prompt: "go"})
	if !errors.Is(spawnErr, toolErr) {
		t.Fatalf("Spawn err = %v, want wrapping toolErr", spawnErr)
	}
	if !errors.Is(spawnErr, rollbackErr) {
		t.Fatalf("Spawn err = %v, want wrapping rollbackErr", spawnErr)
	}
	if !strings.Contains(spawnErr.Error(), "sess-sub_") {
		t.Fatalf("Spawn err = %q, want orphaned session ID", spawnErr.Error())
	}
}

func TestManager_CancelDuringWakingSendDoesNotStartTurn(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var prepareCount atomic.Int32
	var cleanupCount atomic.Int32
	var modelCalls atomic.Int32
	prepareEntered := make(chan struct{})

	ws := &stubWorkspaceProvider{
		prepareFn: func(reqCtx context.Context, req subagent.WorkspaceRequest) (subagent.WorkspaceHandle, error) {
			n := prepareCount.Add(1)
			if n == 2 {
				close(prepareEntered)
				// Wait until Cancel cancels the wake context, then return a prepared
				// handle so Send must still roll it back and abort without starting turn 2.
				<-reqCtx.Done()
			}
			return subagent.WorkspaceHandle{
				Mode:         subagent.WorkspaceWorktree,
				Path:         "/tmp/wt-" + req.SubagentID,
				ResolvedPath: "/tmp/wt-" + req.SubagentID,
				WorktreeRoot: "/tmp/wt-" + req.SubagentID,
				Isolated:     true,
			}, nil
		},
		inspectFn: func(_ context.Context, handle subagent.WorkspaceHandle) (subagent.WorkspaceSummary, error) {
			return subagent.WorkspaceSummary{Path: handle.Path, Summary: "clean"}, nil
		},
		cleanupFn: func(_ context.Context, _ subagent.WorkspaceHandle) error {
			cleanupCount.Add(1)
			return nil
		},
	}

	m, err := subagent.NewManager(subagent.ManagerConfig{
		Workspace: ws,
		Profiles: []subagent.Profile{{
			Name:      "wt",
			Workspace: subagent.WorkspaceWorktree,
			Model: &scriptModel{steps: []modelStep{
				{run: func(_ context.Context, _ *llm.Request) (*llm.Response, error) {
					modelCalls.Add(1)
					return textResponse("turn-1"), nil
				}},
				{run: func(_ context.Context, _ *llm.Request) (*llm.Response, error) {
					modelCalls.Add(1)
					return textResponse("turn-2-should-not-run"), nil
				}},
			}},
		}},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer func() { _ = m.Close(ctx) }()

	snap1, err := m.Spawn(ctx, subagent.SpawnInput{Profile: "wt", Prompt: "turn 1"})
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}

	sendErrCh := make(chan error, 1)
	go func() {
		_, sendErr := m.Send(ctx, subagent.SendInput{SubagentID: snap1.SubagentID, Prompt: "turn 2"})
		sendErrCh <- sendErr
	}()

	select {
	case <-prepareEntered:
	case <-ctx.Done():
		t.Fatalf("timed out waiting for second Prepare: %v", ctx.Err())
	}

	cSnap, cancelErr := m.Cancel(snap1.SubagentID)
	if cancelErr != nil {
		t.Fatalf("Cancel: %v", cancelErr)
	}

	sendErr := <-sendErrCh
	if !errors.Is(sendErr, subagent.ErrSubagentCanceled) {
		t.Fatalf("Send err = %v, want ErrSubagentCanceled", sendErr)
	}
	if cSnap.Status != subagent.StatusCanceled {
		t.Fatalf("Cancel snapshot status = %s, want canceled", cSnap.Status)
	}
	if modelCalls.Load() != 1 {
		t.Fatalf("modelCalls = %d, want 1 (turn 2 must not start)", modelCalls.Load())
	}
	if cleanupCount.Load() != 2 {
		t.Fatalf("cleanupCount = %d, want 2 (initial clean + aborted wake)", cleanupCount.Load())
	}
}

func TestManager_CleanupWorkspaceRejectsActiveDescendantAndBlocksResumingInheritedChild(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	wtPath := t.TempDir()
	cleanupEntered := make(chan struct{})
	cleanupRelease := make(chan struct{})
	var cleanupCalls atomic.Int32

	ws := &stubWorkspaceProvider{
		prepareFn: func(_ context.Context, req subagent.WorkspaceRequest) (subagent.WorkspaceHandle, error) {
			if req.Mode == subagent.WorkspaceWorktree {
				return subagent.WorkspaceHandle{
					Mode:         subagent.WorkspaceWorktree,
					Path:         wtPath,
					ResolvedPath: wtPath,
					WorktreeRoot: wtPath,
					Isolated:     true,
				}, nil
			}
			return subagent.WorkspaceHandle{
				Mode:         subagent.WorkspaceInherit,
				Path:         wtPath,
				ResolvedPath: wtPath,
				Isolated:     false,
			}, nil
		},
		inspectFn: func(_ context.Context, handle subagent.WorkspaceHandle) (subagent.WorkspaceSummary, error) {
			return subagent.WorkspaceSummary{
				Path:    handle.Path,
				Dirty:   true,
				Summary: "1 dirty file(s)",
			}, nil
		},
		cleanupFn: func(_ context.Context, _ subagent.WorkspaceHandle) error {
			if cleanupCalls.Add(1) == 1 {
				close(cleanupEntered)
				select {
				case <-cleanupRelease:
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			return nil
		},
	}

	childStarted := make(chan struct{})
	childRelease := make(chan struct{})
	childIDCh := make(chan string, 1)
	var m *subagent.Manager

	parentModel := &scriptModel{steps: []modelStep{
		{run: func(ctx context.Context, _ *llm.Request) (*llm.Response, error) {
			childSnap, spawnErr := m.Spawn(ctx, subagent.SpawnInput{
				Profile:    "child",
				Prompt:     "run in parent worktree",
				Background: true,
			})
			if spawnErr != nil {
				return nil, spawnErr
			}
			childIDCh <- childSnap.SubagentID
			<-childStarted
			return textResponse("parent done"), nil
		}},
	}}
	childModel := &scriptModel{steps: []modelStep{
		{run: func(ctx context.Context, _ *llm.Request) (*llm.Response, error) {
			close(childStarted)
			select {
			case <-childRelease:
				return textResponse("child turn 1 done"), nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}},
		finalText("child turn 2 should not run"),
	}}

	var err error
	m, err = subagent.NewManager(subagent.ManagerConfig{
		Workspace: ws,
		Profiles: []subagent.Profile{
			{Name: "parent", Model: parentModel, Workspace: subagent.WorkspaceWorktree, AllowNested: true},
			{Name: "child", Model: childModel, Workspace: subagent.WorkspaceInherit},
		},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer func() { _ = m.Close(ctx) }()

	parentSnap, err := m.Spawn(ctx, subagent.SpawnInput{Profile: "parent", Prompt: "spawn child"})
	if err != nil {
		t.Fatalf("Spawn parent: %v", err)
	}
	if parentSnap.Status != subagent.StatusCompleted {
		t.Fatalf("parent status = %q, want %q", parentSnap.Status, subagent.StatusCompleted)
	}
	var childID string
	select {
	case childID = <-childIDCh:
	case <-ctx.Done():
		t.Fatalf("timed out waiting for childID: %v", ctx.Err())
	}

	// CleanupWorkspace must reject while descendant is still active.
	if _, err := m.CleanupWorkspace(ctx, parentSnap.SubagentID); !errors.Is(err, subagent.ErrWorkspaceActive) {
		t.Fatalf("CleanupWorkspace while descendant active err = %v, want ErrWorkspaceActive", err)
	}

	// Let child finish so parent's CleanupWorkspace can proceed and pause inside Cleanup.
	close(childRelease)
	if _, err := m.Wait(ctx, subagent.WaitInput{SubagentIDs: []string{childID}, Timeout: 2 * time.Second}); err != nil {
		t.Fatalf("Wait child: %v", err)
	}

	cleanErrCh := make(chan error, 1)
	go func() {
		_, cleanErr := m.CleanupWorkspace(ctx, parentSnap.SubagentID)
		cleanErrCh <- cleanErr
	}()

	select {
	case <-cleanupEntered:
	case <-ctx.Done():
		t.Fatalf("timed out waiting for CleanupWorkspace: %v", ctx.Err())
	}

	// While parent is cleaning up its worktree, Send on idle inherited child must reject.
	if _, err := m.Send(ctx, subagent.SendInput{SubagentID: childID, Prompt: "resume during cleanup"}); !errors.Is(err, subagent.ErrWorkspaceActive) {
		t.Fatalf("Send to child during parent cleanup err = %v, want ErrWorkspaceActive", err)
	}

	close(cleanupRelease)
	if err := <-cleanErrCh; err != nil {
		t.Fatalf("CleanupWorkspace: %v", err)
	}

	// After parent's worktree has been cleaned, Send on idle inherited child must fail closed.
	if _, err := m.Send(ctx, subagent.SendInput{SubagentID: childID, Prompt: "resume after cleanup"}); !errors.Is(err, subagent.ErrInvalidInput) {
		t.Fatalf("Send to child after parent cleanup err = %v, want ErrInvalidInput", err)
	}
}

func TestManager_WaitReturnsPostCleanupSnapshotForTerminalTarget(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	ws := &stubWorkspaceProvider{
		prepareFn: func(_ context.Context, req subagent.WorkspaceRequest) (subagent.WorkspaceHandle, error) {
			return subagent.WorkspaceHandle{
				Mode:         subagent.WorkspaceWorktree,
				Path:         "/tmp/wt-" + req.SubagentID,
				ResolvedPath: "/tmp/wt-" + req.SubagentID,
				Isolated:     true,
			}, nil
		},
		inspectFn: func(_ context.Context, handle subagent.WorkspaceHandle) (subagent.WorkspaceSummary, error) {
			return subagent.WorkspaceSummary{
				Path:    handle.Path,
				Dirty:   true,
				Summary: "1 dirty file(s)",
			}, nil
		},
	}

	m, err := subagent.NewManager(subagent.ManagerConfig{
		DefaultModel: &scriptModel{steps: []modelStep{finalText("done")}},
		Workspace:    ws,
		Profiles:     []subagent.Profile{{Name: "wt", Workspace: subagent.WorkspaceWorktree}},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer func() { _ = m.Close(ctx) }()

	snap, err := m.Spawn(ctx, subagent.SpawnInput{Profile: "wt", Prompt: "work"})
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	if _, err := m.CleanupWorkspace(ctx, snap.SubagentID); err != nil {
		t.Fatalf("CleanupWorkspace: %v", err)
	}
	waitRes, err := m.Wait(ctx, subagent.WaitInput{SubagentIDs: []string{snap.SubagentID}})
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if len(waitRes.Snapshots) != 1 || waitRes.Snapshots[0].WorkspaceSummary != "cleaned" {
		t.Fatalf("Wait snapshot = %+v, want WorkspaceSummary=cleaned", waitRes.Snapshots)
	}
}

func TestManager_SendRequiresWorktreePrepare(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var nilMgr *subagent.Manager
	if !nilMgr.SendRequiresWorktreePrepare("sub_any") {
		t.Fatal("nil Manager SendRequiresWorktreePrepare = false, want true")
	}

	wtStarted := make(chan struct{})
	wtRelease := make(chan struct{})
	defer close(wtRelease)

	ws := &stubWorkspaceProvider{
		prepareFn: func(_ context.Context, req subagent.WorkspaceRequest) (subagent.WorkspaceHandle, error) {
			if req.Mode == subagent.WorkspaceWorktree {
				return subagent.WorkspaceHandle{
					Mode:         subagent.WorkspaceWorktree,
					Path:         "/tmp/wt-" + req.SubagentID,
					ResolvedPath: "/tmp/wt-" + req.SubagentID,
					Isolated:     true,
				}, nil
			}
			return subagent.WorkspaceHandle{Mode: subagent.WorkspaceInherit}, nil
		},
	}

	m, err := subagent.NewManager(subagent.ManagerConfig{
		Workspace: ws,
		Profiles: []subagent.Profile{
			{
				Name:      "wt",
				Workspace: subagent.WorkspaceWorktree,
				Model: &scriptModel{steps: []modelStep{{run: func(ctx context.Context, _ *llm.Request) (*llm.Response, error) {
					close(wtStarted)
					select {
					case <-wtRelease:
						return textResponse("wt done"), nil
					case <-ctx.Done():
						return nil, ctx.Err()
					}
				}}}},
			},
			{
				Name:      "inherit",
				Workspace: subagent.WorkspaceInherit,
				Model:     &scriptModel{steps: []modelStep{finalText("inherit done")}},
			},
		},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer func() { _ = m.Close(ctx) }()

	if !m.SendRequiresWorktreePrepare("") {
		t.Fatal("blank ID SendRequiresWorktreePrepare = false, want true")
	}
	if !m.SendRequiresWorktreePrepare("sub_unknown") {
		t.Fatal("unknown ID SendRequiresWorktreePrepare = false, want true")
	}

	inheritSnap, err := m.Spawn(ctx, subagent.SpawnInput{Profile: "inherit", Prompt: "go"})
	if err != nil {
		t.Fatalf("Spawn inherit: %v", err)
	}
	if m.SendRequiresWorktreePrepare(inheritSnap.SubagentID) {
		t.Fatal("inherit subagent SendRequiresWorktreePrepare = true, want false")
	}

	wtSnap, err := m.Spawn(ctx, subagent.SpawnInput{Profile: "wt", Prompt: "go", Background: true})
	if err != nil {
		t.Fatalf("Spawn wt: %v", err)
	}
	select {
	case <-wtStarted:
	case <-ctx.Done():
		t.Fatalf("timed out waiting for wt start: %v", ctx.Err())
	}
	if !m.SendRequiresWorktreePrepare(wtSnap.SubagentID) {
		t.Fatal("active worktree subagent SendRequiresWorktreePrepare = false, want true")
	}
}

func TestManager_RunLoopReservesWorkspaceCleaningBeforeInspect(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	wtPath := t.TempDir()
	inspectEntered := make(chan struct{})
	inspectRelease := make(chan struct{})
	var releaseOnce sync.Once

	ws := &stubWorkspaceProvider{
		prepareFn: func(_ context.Context, req subagent.WorkspaceRequest) (subagent.WorkspaceHandle, error) {
			if req.Mode == subagent.WorkspaceWorktree {
				return subagent.WorkspaceHandle{
					Mode:         subagent.WorkspaceWorktree,
					Path:         wtPath,
					ResolvedPath: wtPath,
					WorktreeRoot: wtPath,
					Isolated:     true,
				}, nil
			}
			return subagent.WorkspaceHandle{
				Mode:         subagent.WorkspaceInherit,
				Path:         wtPath,
				ResolvedPath: wtPath,
				Isolated:     false,
			}, nil
		},
		inspectFn: func(_ context.Context, handle subagent.WorkspaceHandle) (subagent.WorkspaceSummary, error) {
			close(inspectEntered)
			select {
			case <-inspectRelease:
			case <-ctx.Done():
				return subagent.WorkspaceSummary{}, ctx.Err()
			}
			return subagent.WorkspaceSummary{
				Path:    handle.Path,
				Dirty:   true,
				Summary: "1 dirty file(s)",
			}, nil
		},
	}

	childIDCh := make(chan string, 1)
	var m *subagent.Manager
	parentModel := &scriptModel{steps: []modelStep{
		{run: func(ctx context.Context, _ *llm.Request) (*llm.Response, error) {
			childSnap, err := m.Spawn(ctx, subagent.SpawnInput{Profile: "child", Prompt: "child turn 1"})
			if err != nil {
				return nil, err
			}
			childIDCh <- childSnap.SubagentID
			return textResponse("parent done"), nil
		}},
	}}
	childModel := &scriptModel{steps: []modelStep{
		finalText("child done"),
		finalText("child turn 2 should be blocked during inspect"),
	}}

	var err error
	m, err = subagent.NewManager(subagent.ManagerConfig{
		Workspace: ws,
		Profiles: []subagent.Profile{
			{Name: "parent", Model: parentModel, Workspace: subagent.WorkspaceWorktree, AllowNested: true},
			{Name: "child", Model: childModel, Workspace: subagent.WorkspaceInherit},
		},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer func() {
		releaseOnce.Do(func() { close(inspectRelease) })
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer closeCancel()
		if closeErr := m.Close(closeCtx); closeErr != nil {
			t.Errorf("Manager.Close: %v", closeErr)
		}
	}()

	parentSnap, err := m.Spawn(ctx, subagent.SpawnInput{Profile: "parent", Prompt: "go", Background: true})
	if err != nil {
		t.Fatalf("Spawn parent: %v", err)
	}

	var childID string
	select {
	case childID = <-childIDCh:
	case <-ctx.Done():
		t.Fatalf("timed out waiting for childID: %v", ctx.Err())
	}
	select {
	case <-inspectEntered:
	case <-ctx.Done():
		t.Fatalf("timed out waiting for Inspect: %v", ctx.Err())
	}

	// Send on idle inherited child while parent is in Inspect must reject with ErrWorkspaceActive.
	if _, err := m.Send(ctx, subagent.SendInput{SubagentID: childID, Prompt: "resume during inspect"}); !errors.Is(err, subagent.ErrWorkspaceActive) {
		t.Fatalf("Send during parent Inspect err = %v, want ErrWorkspaceActive", err)
	}

	waitDoneCh := make(chan subagent.WaitResult, 1)
	waitErrCh := make(chan error, 1)
	go func() {
		res, waitErr := m.Wait(ctx, subagent.WaitInput{SubagentIDs: []string{parentSnap.SubagentID}, Timeout: 2 * time.Second})
		waitErrCh <- waitErr
		waitDoneCh <- res
	}()

	releaseOnce.Do(func() { close(inspectRelease) })
	if waitErr := <-waitErrCh; waitErr != nil {
		t.Fatalf("Wait parent: %v", waitErr)
	}
	waitRes := <-waitDoneCh
	if len(waitRes.CompletedIDs) != 1 || waitRes.CompletedIDs[0] != parentSnap.SubagentID {
		t.Fatalf("Wait CompletedIDs = %v, want [%s]", waitRes.CompletedIDs, parentSnap.SubagentID)
	}
	// Immediate CleanupWorkspace after Wait returns must not race with ErrWorkspaceActive.
	if _, err := m.CleanupWorkspace(ctx, parentSnap.SubagentID); err != nil {
		t.Fatalf("CleanupWorkspace immediately after Wait: %v", err)
	}
}

func TestManager_RunLoopAutoCleanupBlocksInheritedChildResume(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	wtPath := t.TempDir()
	cleanupEntered := make(chan struct{})
	cleanupRelease := make(chan struct{})
	var releaseOnce sync.Once

	ws := &stubWorkspaceProvider{
		prepareFn: func(_ context.Context, req subagent.WorkspaceRequest) (subagent.WorkspaceHandle, error) {
			if req.Mode == subagent.WorkspaceWorktree {
				return subagent.WorkspaceHandle{
					Mode:         subagent.WorkspaceWorktree,
					Path:         wtPath,
					ResolvedPath: wtPath,
					WorktreeRoot: wtPath,
					Isolated:     true,
				}, nil
			}
			return subagent.WorkspaceHandle{
				Mode:         subagent.WorkspaceInherit,
				Path:         wtPath,
				ResolvedPath: wtPath,
				Isolated:     false,
			}, nil
		},
		inspectFn: func(_ context.Context, handle subagent.WorkspaceHandle) (subagent.WorkspaceSummary, error) {
			return subagent.WorkspaceSummary{
				Path:    handle.Path,
				Dirty:   false,
				Summary: "clean",
			}, nil
		},
		cleanupFn: func(cleanCtx context.Context, _ subagent.WorkspaceHandle) error {
			close(cleanupEntered)
			select {
			case <-cleanupRelease:
				return nil
			case <-cleanCtx.Done():
				return cleanCtx.Err()
			}
		},
	}

	childIDCh := make(chan string, 1)
	completedEventSendErr := make(chan error, 1)
	var parentIDMu sync.Mutex
	var parentID string
	var m *subagent.Manager

	parentModel := &scriptModel{steps: []modelStep{
		{run: func(ctx context.Context, _ *llm.Request) (*llm.Response, error) {
			childSnap, err := m.Spawn(ctx, subagent.SpawnInput{Profile: "child", Prompt: "child turn 1"})
			if err != nil {
				return nil, err
			}
			childIDCh <- childSnap.SubagentID
			return textResponse("parent done"), nil
		}},
	}}
	childModel := &scriptModel{steps: []modelStep{
		finalText("child done"),
		finalText("child turn 2 must not run after auto-cleanup"),
	}}

	var err error
	m, err = subagent.NewManager(subagent.ManagerConfig{
		Workspace: ws,
		Observer: func(ev subagent.Event) {
			if ev.Kind != subagent.EventCompleted {
				return
			}
			parentIDMu.Lock()
			pid := parentID
			parentIDMu.Unlock()
			if pid == "" || ev.SubagentID != pid {
				return
			}
			// During EventCompleted, runLoop has just cleared workspaceCleaning and
			// published workspaceActive=false while s.exiting is still true.
			// Attempting to resume the inherited child here must fail closed.
			var cid string
			select {
			case cid = <-childIDCh:
				childIDCh <- cid
			default:
			}
			if cid != "" {
				_, sendErr := m.Send(ctx, subagent.SendInput{SubagentID: cid, Prompt: "resume during EventCompleted"})
				completedEventSendErr <- sendErr
			}
		},
		Profiles: []subagent.Profile{
			{Name: "parent", Model: parentModel, Workspace: subagent.WorkspaceWorktree, AllowNested: true},
			{Name: "child", Model: childModel, Workspace: subagent.WorkspaceInherit},
		},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer func() {
		releaseOnce.Do(func() { close(cleanupRelease) })
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer closeCancel()
		if closeErr := m.Close(closeCtx); closeErr != nil {
			t.Errorf("Manager.Close: %v", closeErr)
		}
	}()

	parentSnap, err := m.Spawn(ctx, subagent.SpawnInput{Profile: "parent", Prompt: "go", Background: true})
	if err != nil {
		t.Fatalf("Spawn parent: %v", err)
	}
	parentIDMu.Lock()
	parentID = parentSnap.SubagentID
	parentIDMu.Unlock()

	var childID string
	select {
	case childID = <-childIDCh:
		childIDCh <- childID
	case <-ctx.Done():
		t.Fatalf("timed out waiting for childID: %v", ctx.Err())
	}

	select {
	case <-cleanupEntered:
	case <-ctx.Done():
		t.Fatalf("timed out waiting for runLoop auto-cleanup: %v", ctx.Err())
	}

	// While auto-cleanup is running, resuming the inherited child must return ErrWorkspaceActive.
	if _, err := m.Send(ctx, subagent.SendInput{SubagentID: childID, Prompt: "resume during auto-cleanup"}); !errors.Is(err, subagent.ErrWorkspaceActive) {
		t.Fatalf("Send during runLoop auto-cleanup err = %v, want ErrWorkspaceActive", err)
	}

	releaseOnce.Do(func() { close(cleanupRelease) })

	if _, err := m.Wait(ctx, subagent.WaitInput{SubagentIDs: []string{parentSnap.SubagentID}, Timeout: 2 * time.Second}); err != nil {
		t.Fatalf("Wait parent: %v", err)
	}

	select {
	case evErr := <-completedEventSendErr:
		if !errors.Is(evErr, subagent.ErrInvalidInput) {
			t.Fatalf("Send during parent EventCompleted err = %v, want ErrInvalidInput", evErr)
		}
	case <-ctx.Done():
		t.Fatalf("timed out waiting for EventCompleted observer check: %v", ctx.Err())
	}

	// After parent auto-cleanup completes, resuming the inherited child must remain blocked.
	if _, err := m.Send(ctx, subagent.SendInput{SubagentID: childID, Prompt: "resume after auto-cleanup"}); !errors.Is(err, subagent.ErrInvalidInput) {
		t.Fatalf("Send after runLoop auto-cleanup err = %v, want ErrInvalidInput", err)
	}
}

func TestManager_CanceledWakeRollbackFailureRemainsRetryable(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	wtPath1 := t.TempDir()
	wtPath2 := t.TempDir()
	var prepareCalls atomic.Int32
	var cleanupCalls atomic.Int32
	var failSecondCleanup atomic.Bool
	failSecondCleanup.Store(true)
	rollbackErr := errors.New("rollback cleanup failed")

	wakeBuildEntered := make(chan struct{})
	var wakeBuildOnce sync.Once

	ws := &stubWorkspaceProvider{
		prepareFn: func(_ context.Context, _ subagent.WorkspaceRequest) (subagent.WorkspaceHandle, error) {
			n := prepareCalls.Add(1)
			path := wtPath1
			if n >= 2 {
				path = wtPath2
			}
			return subagent.WorkspaceHandle{
				Mode:         subagent.WorkspaceWorktree,
				Path:         path,
				ResolvedPath: path,
				WorktreeRoot: path,
				Isolated:     true,
			}, nil
		},
		inspectFn: func(_ context.Context, handle subagent.WorkspaceHandle) (subagent.WorkspaceSummary, error) {
			return subagent.WorkspaceSummary{Path: handle.Path, Summary: "clean"}, nil
		},
		cleanupFn: func(_ context.Context, _ subagent.WorkspaceHandle) error {
			n := cleanupCalls.Add(1)
			if n == 2 && failSecondCleanup.Load() {
				return rollbackErr
			}
			return nil
		},
	}

	m, err := subagent.NewManager(subagent.ManagerConfig{
		Workspace: ws,
		ToolBuilder: func(buildCtx context.Context, _ subagent.ToolBuildRequest) ([]tool.Tool, error) {
			if prepareCalls.Load() >= 2 {
				wakeBuildOnce.Do(func() { close(wakeBuildEntered) })
				<-buildCtx.Done()
			}
			return nil, nil
		},
		Profiles: []subagent.Profile{{
			Name:      "wt",
			Workspace: subagent.WorkspaceWorktree,
			Model: &scriptModel{steps: []modelStep{
				finalText("turn-1"),
				finalText("turn-2-should-not-run"),
			}},
		}},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer func() {
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer closeCancel()
		if closeErr := m.Close(closeCtx); closeErr != nil {
			t.Errorf("Manager.Close: %v", closeErr)
		}
	}()

	snap, err := m.Spawn(ctx, subagent.SpawnInput{Profile: "wt", Prompt: "turn 1"})
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	if cleanupCalls.Load() != 1 {
		t.Fatalf("cleanupCalls after turn 1 = %d, want 1", cleanupCalls.Load())
	}

	sendErrCh := make(chan error, 1)
	go func() {
		_, sendErr := m.Send(ctx, subagent.SendInput{SubagentID: snap.SubagentID, Prompt: "wake turn 2"})
		sendErrCh <- sendErr
	}()

	select {
	case <-wakeBuildEntered:
	case <-ctx.Done():
		t.Fatalf("timed out waiting for wake ToolBuilder: %v", ctx.Err())
	}

	if _, err := m.Cancel(snap.SubagentID); err != nil {
		t.Fatalf("Cancel: %v", err)
	}

	sendErr := <-sendErrCh
	if !errors.Is(sendErr, subagent.ErrSubagentCanceled) {
		t.Fatalf("Send err = %v, want ErrSubagentCanceled", sendErr)
	}
	if !errors.Is(sendErr, rollbackErr) {
		t.Fatalf("Send err = %v, want wrapped rollback cleanup err %v", sendErr, rollbackErr)
	}

	// Subsequent Send must fail closed instead of running in a partially rolled-back worktree.
	if _, err := m.Send(ctx, subagent.SendInput{SubagentID: snap.SubagentID, Prompt: "after failed rollback"}); !errors.Is(err, subagent.ErrInvalidInput) {
		t.Fatalf("Send after failed wake rollback err = %v, want ErrInvalidInput", err)
	}

	// Retry CleanupWorkspace succeeds once the underlying cleanup error resolves.
	failSecondCleanup.Store(false)
	cleaned, err := m.CleanupWorkspace(ctx, snap.SubagentID)
	if err != nil {
		t.Fatalf("CleanupWorkspace retry: %v", err)
	}
	if cleaned.WorkspaceSummary != "cleaned" {
		t.Fatalf("cleaned snapshot = %+v, want WorkspaceSummary=cleaned", cleaned)
	}
}

func TestManager_CleanedParentPrunedStillBlocksInheritedChildSend(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	wtPath := t.TempDir()
	ws := &stubWorkspaceProvider{
		prepareFn: func(_ context.Context, req subagent.WorkspaceRequest) (subagent.WorkspaceHandle, error) {
			if req.Mode == subagent.WorkspaceWorktree {
				return subagent.WorkspaceHandle{
					Mode:         subagent.WorkspaceWorktree,
					Path:         wtPath,
					ResolvedPath: wtPath,
					WorktreeRoot: wtPath,
					Isolated:     true,
				}, nil
			}
			return subagent.WorkspaceHandle{
				Mode:         subagent.WorkspaceInherit,
				Path:         wtPath,
				ResolvedPath: wtPath,
				Isolated:     false,
			}, nil
		},
		inspectFn: func(_ context.Context, handle subagent.WorkspaceHandle) (subagent.WorkspaceSummary, error) {
			return subagent.WorkspaceSummary{
				Path:    handle.Path,
				Dirty:   true,
				Summary: "1 dirty file(s)",
			}, nil
		},
	}

	childEntered := make(chan struct{})
	childRelease := make(chan struct{})
	var releaseChildOnce sync.Once
	childIDCh := make(chan string, 1)
	var m *subagent.Manager

	parentModel := &scriptModel{steps: []modelStep{{
		run: func(runCtx context.Context, _ *llm.Request) (*llm.Response, error) {
			childSnap, err := m.Spawn(runCtx, subagent.SpawnInput{Profile: "child", Prompt: "child 1", Background: true})
			if err != nil {
				return nil, err
			}
			childIDCh <- childSnap.SubagentID
			return textResponse("parent done"), nil
		},
	}}}
	childModel := &scriptModel{steps: []modelStep{
		{run: func(runCtx context.Context, _ *llm.Request) (*llm.Response, error) {
			close(childEntered)
			select {
			case <-childRelease:
				return textResponse("child done"), nil
			case <-runCtx.Done():
				return nil, runCtx.Err()
			}
		}},
		finalText("child turn 2 must be blocked"),
	}}

	var err error
	m, err = subagent.NewManager(subagent.ManagerConfig{
		MaxFinished: 2,
		Workspace:   ws,
		Profiles: []subagent.Profile{
			{Name: "parent", Model: parentModel, Workspace: subagent.WorkspaceWorktree, AllowNested: true},
			{Name: "child", Model: childModel, Workspace: subagent.WorkspaceInherit},
			{Name: "other", Model: &scriptModel{steps: []modelStep{finalText("other done")}}, Workspace: subagent.WorkspaceInherit},
		},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer func() {
		releaseChildOnce.Do(func() { close(childRelease) })
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer closeCancel()
		if closeErr := m.Close(closeCtx); closeErr != nil {
			t.Errorf("Manager.Close: %v", closeErr)
		}
	}()

	parentSnap, err := m.Spawn(ctx, subagent.SpawnInput{Profile: "parent", Prompt: "go"})
	if err != nil {
		t.Fatalf("Spawn parent: %v", err)
	}
	if parentSnap.Status != subagent.StatusCompleted {
		t.Fatalf("parent status = %s, want completed (err=%q)", parentSnap.Status, parentSnap.Error)
	}
	var childID string
	select {
	case childID = <-childIDCh:
	case <-ctx.Done():
		t.Fatalf("timed out waiting for childID: %v", ctx.Err())
	}
	select {
	case <-childEntered:
	case <-ctx.Done():
		t.Fatalf("timed out waiting for child start: %v", ctx.Err())
	}

	// Child finishes AFTER parent so parent has the older finishedAt.
	releaseChildOnce.Do(func() { close(childRelease) })
	if _, err := m.Wait(ctx, subagent.WaitInput{SubagentIDs: []string{childID}, Timeout: 2 * time.Second}); err != nil {
		t.Fatalf("Wait child: %v", err)
	}

	if _, err := m.CleanupWorkspace(ctx, parentSnap.SubagentID); err != nil {
		t.Fatalf("CleanupWorkspace parent: %v", err)
	}

	// Spawning one more finished subagent with MaxFinished=2 evicts parent (oldest) while keeping child.
	if _, err := m.Spawn(ctx, subagent.SpawnInput{Profile: "other", Prompt: "evict parent"}); err != nil {
		t.Fatalf("Spawn other: %v", err)
	}
	if _, err := m.Status(parentSnap.SubagentID); !errors.Is(err, subagent.ErrSubagentNotFound) {
		t.Fatalf("Status(parent) err = %v, want ErrSubagentNotFound (evicted)", err)
	}
	if _, err := m.Status(childID); err != nil {
		t.Fatalf("Status(child) err = %v, want tracked child", err)
	}

	if _, err := m.Send(ctx, subagent.SendInput{SubagentID: childID, Prompt: "resume after parent pruned"}); !errors.Is(err, subagent.ErrInvalidInput) {
		t.Fatalf("Send(child) after cleaned parent pruned err = %v, want ErrInvalidInput", err)
	}
}
