package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ijaidev/gojent/codjent/internal/provider"
	"github.com/ijaidev/gojent/core/llm"
	"github.com/ijaidev/gojent/tools/exec"
)

func TestThreadCRUD(t *testing.T) {
	svc, _, _, _ := newTestService(t, AccessAsk, scriptedStep{text: "hello"})
	ctx := context.Background()

	thread, err := svc.CreateThread(ctx, CreateThreadInput{})
	if err != nil {
		t.Fatalf("CreateThread: %v", err)
	}
	if thread.ID == "" || thread.Title != defaultThreadTitle {
		t.Fatalf("thread defaults = %+v", thread)
	}
	if thread.Provider != "google" || thread.Model != "test-model" || thread.AccessMode != AccessAsk {
		t.Fatalf("thread settings = %+v", thread)
	}

	full, err := svc.CreateThread(ctx, CreateThreadInput{
		Title:      "Full access",
		AccessMode: AccessFull,
	})
	if err != nil {
		t.Fatalf("CreateThread full: %v", err)
	}
	if full.AccessMode != AccessFull {
		t.Fatalf("access mode = %q", full.AccessMode)
	}

	threads, err := svc.ListThreads(ctx)
	if err != nil {
		t.Fatalf("ListThreads: %v", err)
	}
	if len(threads) != 2 {
		t.Fatalf("ListThreads len = %d", len(threads))
	}

	title := "Renamed"
	detail, err := svc.UpdateThread(ctx, thread.ID, UpdateThreadInput{Title: &title})
	if err != nil {
		t.Fatalf("UpdateThread: %v", err)
	}
	if detail.Title != title {
		t.Fatalf("title = %q", detail.Title)
	}

	got, err := svc.GetThread(ctx, thread.ID)
	if err != nil {
		t.Fatalf("GetThread: %v", err)
	}
	if got.Thread.Title != title || got.Messages == nil {
		t.Fatalf("thread detail = %+v", got)
	}

	if err := svc.DeleteThread(ctx, thread.ID); err != nil {
		t.Fatalf("DeleteThread: %v", err)
	}
	if _, err := svc.GetThread(ctx, thread.ID); !errors.Is(err, ErrThreadNotFound) {
		t.Fatalf("GetThread after delete = %v", err)
	}

	bad := AccessMode("root")
	if _, err := svc.CreateThread(ctx, CreateThreadInput{AccessMode: bad}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("invalid access mode error = %v", err)
	}
	if _, err := svc.CreateThread(ctx, CreateThreadInput{Provider: "nope"}); !errors.Is(err, provider.ErrUnknownProvider) {
		t.Fatalf("unknown provider error = %v", err)
	}
	if _, err := svc.CreateThread(ctx, CreateThreadInput{Model: "nope"}); !errors.Is(err, provider.ErrUnknownModel) {
		t.Fatalf("unknown model error = %v", err)
	}
}

func TestStartMessageWithConcurrentTitleReads(t *testing.T) {
	base := newFakeStore()
	store := &blockingUpdateStore{
		fakeStore: base,
		started:   make(chan struct{}),
		release:   make(chan struct{}),
	}
	models := &fakeModels{
		info: provider.Info{
			ID:           "google",
			Name:         "Test Google",
			DefaultModel: "test-model",
			Models:       []provider.ModelInfo{{ID: "test-model", Name: "Test Model"}},
		},
		model: &scriptedModel{steps: []scriptedStep{{text: "hello"}}},
	}
	svc, err := New(Config{
		Store:             store,
		Models:            models,
		Workspace:         t.TempDir(),
		DefaultProvider:   "google",
		DefaultModel:      "test-model",
		DefaultAccessMode: AccessFull,
		MaxSteps:          5,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := svc.Close(ctx); err != nil {
			t.Errorf("Close: %v", err)
		}
	})

	ctx := context.Background()
	thread, err := svc.CreateThread(ctx, CreateThreadInput{})
	if err != nil {
		t.Fatalf("CreateThread: %v", err)
	}

	runErr := make(chan error, 1)
	var startedInfo *RunInfo
	var readers sync.WaitGroup
	stop := make(chan struct{})
	for range 16 {
		readers.Add(1)
		go func() {
			defer readers.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				detail, err := svc.GetThread(ctx, thread.ID)
				if err != nil {
					t.Errorf("GetThread: %v", err)
					return
				}
				if detail.ActiveRun == nil {
					continue
				}
				if _, err := svc.GetRun(detail.ActiveRun.ID); err != nil {
					t.Errorf("GetRun: %v", err)
					return
				}
			}
		}()
	}

	go func() {
		info, err := svc.StartMessageWith(ctx, thread.ID, StartMessageInput{Content: "race title"})
		startedInfo = info
		runErr <- err
	}()

	select {
	case <-store.started:
	case <-time.After(5 * time.Second):
		close(store.release)
		close(stop)
		readers.Wait()
		t.Fatal("StartMessageWith never persisted the title update")
	}

	close(store.release)
	if err := <-runErr; err != nil {
		close(stop)
		readers.Wait()
		t.Fatalf("StartMessageWith: %v", err)
	}
	close(stop)
	readers.Wait()
	if startedInfo == nil || startedInfo.ThreadTitle != "race title" {
		t.Fatalf("run title = %+v, want race title", startedInfo)
	}
}

func TestReleaseWorkspaceClosesIdleToolsAndSkipsActiveRuns(t *testing.T) {
	svc, _, _, workspace := newTestService(t, AccessAsk, scriptedStep{
		stream: func(ctx context.Context) llm.Stream { return &scriptedStream{ctx: ctx} },
	})
	ctx := context.Background()
	key := workspaceKey{cwd: workspace}

	svc.workspaceMu.Lock()
	initial := svc.workspaces[key]
	svc.workspaceMu.Unlock()
	if initial == nil || initial.execTools == nil {
		t.Fatal("workspace tools were not initialized")
	}

	if err := svc.ReleaseWorkspace(ctx, workspace, nil); err != nil {
		t.Fatalf("ReleaseWorkspace: %v", err)
	}
	svc.workspaceMu.Lock()
	_, exists := svc.workspaces[key]
	svc.workspaceMu.Unlock()
	if exists {
		t.Fatal("ReleaseWorkspace kept the idle tool set")
	}
	rebuilt, err := svc.toolsFor(workspace, nil)
	if err != nil || len(rebuilt) == 0 {
		t.Fatalf("toolsFor after release = %d tools, %v", len(rebuilt), err)
	}

	thread, err := svc.CreateThread(ctx, CreateThreadInput{})
	if err != nil {
		t.Fatalf("CreateThread: %v", err)
	}
	run, err := svc.StartMessage(ctx, thread.ID, "hold the run open")
	if err != nil {
		t.Fatalf("StartMessage: %v", err)
	}
	reader := subscribe(t, svc, run.ID)
	defer reader.cancel()

	if err := svc.ReleaseWorkspace(ctx, workspace, nil); err != nil {
		t.Fatalf("ReleaseWorkspace during run: %v", err)
	}
	svc.workspaceMu.Lock()
	_, exists = svc.workspaces[key]
	svc.workspaceMu.Unlock()
	if !exists {
		t.Fatal("ReleaseWorkspace evicted the tool set of an active run")
	}

	if err := svc.CancelRun(run.ID); err != nil {
		t.Fatalf("CancelRun: %v", err)
	}
	reader.drain(t)
}

func TestManagedExecToolsRegistered(t *testing.T) {
	svc, _, model, _ := newTestService(t, AccessAsk, scriptedStep{text: "ok"})

	thread, err := svc.CreateThread(context.Background(), CreateThreadInput{})
	if err != nil {
		t.Fatalf("CreateThread: %v", err)
	}
	run, err := svc.StartMessage(context.Background(), thread.ID, "hello")
	if err != nil {
		t.Fatalf("StartMessage: %v", err)
	}
	reader := subscribe(t, svc, run.ID)
	reader.drain(t)
	reader.cancel()

	requests := model.snapshotRequests()
	if len(requests) == 0 {
		t.Fatal("model received no request")
	}
	found := make(map[string]bool, len(requests[0].Tools))
	for _, candidate := range requests[0].Tools {
		found[candidate.Name] = true
	}
	for _, name := range []string{
		"execute_command",
		"process_status",
		"read_process_output",
		"wait_process",
		"kill_process",
	} {
		if !found[name] {
			t.Errorf("tool %q is not exposed to the model (have %v)", name, found)
		}
	}
}

func TestRequiresApproval(t *testing.T) {
	for _, name := range []string{"execute_command", "kill_process"} {
		if !requiresApproval(name) {
			t.Errorf("requiresApproval(%q) = false, want true", name)
		}
	}
	for _, name := range []string{"process_status", "read_process_output", "wait_process"} {
		if requiresApproval(name) {
			t.Errorf("requiresApproval(%q) = true, want false", name)
		}
	}
}

func TestBackgroundCommandThroughService(t *testing.T) {
	svc, _, _, _ := newTestService(t, AccessFull,
		scriptedStep{
			toolCalls: []llm.ToolCall{{
				CallID: "call_1",
				Name:   "execute_command",
				Input:  json.RawMessage(`{"command":"printf ready; sleep 30","background":true}`),
			}},
		},
		scriptedStep{
			toolCalls: []llm.ToolCall{{
				CallID: "call_2",
				Name:   "process_status",
				Input:  json.RawMessage(`{}`),
			}},
		},
		scriptedStep{text: "Background command started."},
	)

	thread, err := svc.CreateThread(context.Background(), CreateThreadInput{AccessMode: AccessFull})
	if err != nil {
		t.Fatalf("CreateThread: %v", err)
	}
	run, err := svc.StartMessage(context.Background(), thread.ID, "start it")
	if err != nil {
		t.Fatalf("StartMessage: %v", err)
	}
	reader := subscribe(t, svc, run.ID)
	events := reader.drain(t)
	reader.cancel()

	var executeResult, statusResult *ToolResultEvent
	for _, event := range events {
		if event.Type != EventToolResult {
			continue
		}
		data := event.Data.(ToolResultEvent)
		switch data.Name {
		case "execute_command":
			executeResult = &data
		case "process_status":
			statusResult = &data
		}
	}
	if executeResult == nil || executeResult.Error != "" {
		t.Fatalf("execute result = %+v", executeResult)
	}
	if !strings.Contains(executeResult.Output, `"status":"running"`) {
		t.Fatalf("execute output = %s", executeResult.Output)
	}
	if !strings.Contains(executeResult.Output, `"process_id":"proc_`) {
		t.Fatalf("execute output has no process id: %s", executeResult.Output)
	}
	if statusResult == nil || statusResult.Error != "" {
		t.Fatalf("status result = %+v", statusResult)
	}
	if !strings.Contains(statusResult.Output, `"processes"`) {
		t.Fatalf("status output = %s", statusResult.Output)
	}

	execTools := svc.workspaces[workspaceKey{cwd: svc.workspace}].execTools
	var running *exec.Snapshot
	for _, snapshot := range execTools.Manager().List() {
		if snapshot.Kind == exec.ProcessBackground && snapshot.Status == exec.ProcessRunning {
			candidate := snapshot
			running = &candidate
			break
		}
	}
	if running == nil {
		t.Fatal("background process is not tracked by the service manager")
	}
	_, confirmed, err := execTools.Manager().Kill(context.Background(), running.ProcessID, exec.SignalTerm, time.Second)
	if err != nil {
		t.Fatalf("Kill: %v", err)
	}
	if !confirmed {
		t.Fatal("background process kill was not confirmed")
	}
}

func TestKillProcessRequiresApproval(t *testing.T) {
	svc, _, _, _ := newTestService(t, AccessAsk,
		scriptedStep{
			toolCalls: []llm.ToolCall{{
				CallID: "call_1",
				Name:   "kill_process",
				Input:  json.RawMessage(`{"process_id":"proc_missing"}`),
			}},
		},
		scriptedStep{text: "The kill was denied."},
	)

	thread, err := svc.CreateThread(context.Background(), CreateThreadInput{})
	if err != nil {
		t.Fatalf("CreateThread: %v", err)
	}
	run, err := svc.StartMessage(context.Background(), thread.ID, "kill it")
	if err != nil {
		t.Fatalf("StartMessage: %v", err)
	}
	reader := subscribe(t, svc, run.ID)
	defer reader.cancel()
	approvalEvent := reader.until(t, func(event Event) bool {
		return event.Type == EventApprovalRequired
	})
	approval := approvalEvent.Data.(ApprovalRequiredEvent).Approval
	if approval.ToolName != "kill_process" {
		t.Fatalf("approval tool = %q, want kill_process", approval.ToolName)
	}
	if err := svc.ResolveApproval(run.ID, approval.ID, ApprovalDecision{Allow: false}); err != nil {
		t.Fatalf("ResolveApproval: %v", err)
	}
	events := reader.drain(t)
	result := assertEvent(t, events, EventToolResult)
	if resultData := result.Data.(ToolResultEvent); !resultData.Skipped {
		t.Fatalf("kill result = %+v, want skipped", resultData)
	}
	assertEvent(t, events, EventRunCompleted)
}

func TestDynamicProviderDefaults(t *testing.T) {
	store := newFakeStore()
	models := &fakeModels{model: &scriptedModel{}}
	svc, err := New(Config{
		Store:             store,
		Models:            models,
		Workspace:         t.TempDir(),
		DefaultProvider:   "removed",
		DefaultModel:      "old-model",
		DefaultAccessMode: AccessAsk,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := svc.Close(ctx); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	ctx := context.Background()

	// A fresh install has no providers and cannot create threads yet.
	if _, err := svc.CreateThread(ctx, CreateThreadInput{}); !errors.Is(err, provider.ErrUnknownProvider) {
		t.Fatalf("create without providers = %v, want ErrUnknownProvider", err)
	}

	// Adding a provider after startup makes empty input resolve to it, even
	// though the startup default no longer exists.
	models.info = provider.Info{
		ID:           "first",
		Name:         "First",
		DefaultModel: "m1",
		Models:       []provider.ModelInfo{{ID: "m1", Name: "M1"}},
	}
	thread, err := svc.CreateThread(ctx, CreateThreadInput{})
	if err != nil {
		t.Fatalf("CreateThread: %v", err)
	}
	if thread.Provider != "first" || thread.Model != "m1" {
		t.Fatalf("thread selection = %s/%s", thread.Provider, thread.Model)
	}

	// Replacing the default provider also works; the stale startup default is
	// not pinned.
	models.info = provider.Info{
		ID:           "second",
		Name:         "Second",
		DefaultModel: "m2",
		Models:       []provider.ModelInfo{{ID: "m2", Name: "M2"}},
	}
	thread, err = svc.CreateThread(ctx, CreateThreadInput{})
	if err != nil {
		t.Fatalf("CreateThread after switch: %v", err)
	}
	if thread.Provider != "second" || thread.Model != "m2" {
		t.Fatalf("thread selection after switch = %s/%s", thread.Provider, thread.Model)
	}

	// An explicit provider is still validated as given.
	if _, err := svc.CreateThread(ctx, CreateThreadInput{Provider: "first", Model: "m1"}); !errors.Is(err, provider.ErrUnknownProvider) {
		t.Fatalf("explicit stale provider = %v, want ErrUnknownProvider", err)
	}
}

func TestFullAccessRunPersistsTranscript(t *testing.T) {
	svc, _, model, _ := newTestService(t, AccessFull,
		scriptedStep{
			text: "Running the command.",
			toolCalls: []llm.ToolCall{{
				CallID: "call_1",
				Name:   "execute_command",
				Input:  json.RawMessage(`{"command":"printf codjent-ok"}`),
			}},
		},
		scriptedStep{text: "Finished."},
		scriptedStep{text: "Second turn."},
	)

	thread, err := svc.CreateThread(context.Background(), CreateThreadInput{AccessMode: AccessFull})
	if err != nil {
		t.Fatalf("CreateThread: %v", err)
	}
	run, err := svc.StartMessage(context.Background(), thread.ID, "run it")
	if err != nil {
		t.Fatalf("StartMessage: %v", err)
	}

	reader := subscribe(t, svc, run.ID)
	events := reader.drain(t)
	reader.cancel()

	for _, event := range events {
		if event.Type == EventApprovalRequired {
			t.Fatalf("full access emitted approval event: %+v", event)
		}
	}
	assertEvent(t, events, EventToolCall)
	result := assertEvent(t, events, EventToolResult)
	resultData, ok := result.Data.(ToolResultEvent)
	if !ok {
		t.Fatalf("tool result data type = %T", result.Data)
	}
	if resultData.Error != "" || !strings.Contains(resultData.Output, "codjent-ok") {
		t.Fatalf("tool result = %+v", resultData)
	}
	completed := assertEvent(t, events, EventRunCompleted)
	completedData := completed.Data.(RunCompletedEvent)
	if completedData.Usage.TotalTokens != 4 {
		t.Fatalf("usage = %+v", completedData.Usage)
	}

	detail, err := svc.GetThread(context.Background(), thread.ID)
	if err != nil {
		t.Fatalf("GetThread: %v", err)
	}
	if detail.Thread.Title != "run it" {
		t.Fatalf("auto title = %q", detail.Thread.Title)
	}
	if len(detail.Messages) != 4 {
		t.Fatalf("message count = %d: %+v", len(detail.Messages), detail.Messages)
	}
	wantRoles := []llm.Role{llm.RoleUser, llm.RoleAssistant, llm.RoleUser, llm.RoleAssistant}
	for i, role := range wantRoles {
		if got := detail.Messages[i].Role(); got != role {
			t.Fatalf("message %d role = %q, want %q", i, got, role)
		}
	}
	results := detail.Messages[2].ToolResults()
	if len(results) != 1 || !strings.Contains(results[0].Text(), "codjent-ok") {
		t.Fatalf("persisted tool output = %+v", results)
	}

	secondRun, err := svc.StartMessage(context.Background(), thread.ID, "again")
	if err != nil {
		t.Fatalf("second StartMessage: %v", err)
	}
	reader = subscribe(t, svc, secondRun.ID)
	secondEvents := reader.drain(t)
	reader.cancel()
	assertEvent(t, secondEvents, EventRunCompleted)
	if len(secondEvents) == 0 {
		t.Fatal("no second-run events")
	}

	requests := model.snapshotRequests()
	if len(requests) != 3 {
		t.Fatalf("model requests = %d, want 3", len(requests))
	}
	last := requests[len(requests)-1]
	if len(last.Messages) < 4 {
		t.Fatalf("second-run history = %+v", last.Messages)
	}
	var sawTool bool
	for _, message := range last.Messages {
		if len(message.ToolResults()) > 0 {
			sawTool = true
		}
	}
	if !sawTool {
		t.Fatalf("second-run request did not include tool history: %+v", last.Messages)
	}
}

func TestStartMessageWithImage(t *testing.T) {
	svc, _, model, _ := newTestService(t, AccessAsk, scriptedStep{text: "I can see it."})

	thread, err := svc.CreateThread(context.Background(), CreateThreadInput{})
	if err != nil {
		t.Fatalf("CreateThread: %v", err)
	}
	run, err := svc.StartMessageWith(context.Background(), thread.ID, StartMessageInput{
		Content: "  what is this?  ",
		Attachments: []AttachmentInput{{
			Filename: "screen.png",
			MIMEType: "image/png",
			Data:     testPNG,
		}},
	})
	if err != nil {
		t.Fatalf("StartMessageWith: %v", err)
	}

	reader := subscribe(t, svc, run.ID)
	events := reader.drain(t)
	reader.cancel()
	assertEvent(t, events, EventRunCompleted)

	detail, err := svc.GetThread(context.Background(), thread.ID)
	if err != nil {
		t.Fatalf("GetThread: %v", err)
	}
	if detail.Thread.Title != "what is this?" {
		t.Fatalf("auto title = %q", detail.Thread.Title)
	}
	if len(detail.Messages) != 2 {
		t.Fatalf("message count = %d", len(detail.Messages))
	}

	user := detail.Messages[0]
	if user.Role() != llm.RoleUser {
		t.Fatalf("user role = %q", user.Role())
	}
	if len(user.Payload.Content) != 2 {
		t.Fatalf("user content = %+v", user.Payload.Content)
	}
	file, ok := user.Payload.Content[0].(*llm.FilePart)
	if !ok {
		t.Fatalf("first part type = %T", user.Payload.Content[0])
	}
	if file.MIMEType != "image/png" || file.Filename != "screen.png" ||
		!bytes.Equal(file.Data, testPNG) {
		t.Fatalf("file part = %+v", file)
	}
	text, ok := user.Payload.Content[1].(*llm.TextPart)
	if !ok || text.Text != "what is this?" {
		t.Fatalf("text part = %+v", user.Payload.Content[1])
	}

	view := user.Views()[0]
	if len(view.Content) != 2 ||
		view.Content[0].Type != llm.PartTypeFile ||
		view.Content[0].Filename != "screen.png" ||
		!bytes.Equal(view.Content[0].Data, testPNG) {
		t.Fatalf("user view = %+v", view)
	}

	requests := model.snapshotRequests()
	if len(requests) != 1 {
		t.Fatalf("model requests = %d, want 1", len(requests))
	}
	var requestFile *llm.FilePart
	for _, message := range requests[0].Messages {
		for _, part := range message.Content {
			if candidate, ok := part.(*llm.FilePart); ok {
				requestFile = candidate
			}
		}
	}
	if requestFile == nil || requestFile.Filename != "screen.png" ||
		!bytes.Equal(requestFile.Data, testPNG) {
		t.Fatalf("model request image = %+v", requestFile)
	}
}

func TestStartMessageWithImageOnly(t *testing.T) {
	svc, _, _, _ := newTestService(t, AccessAsk, scriptedStep{text: "Got it."})

	thread, err := svc.CreateThread(context.Background(), CreateThreadInput{})
	if err != nil {
		t.Fatalf("CreateThread: %v", err)
	}
	run, err := svc.StartMessageWith(context.Background(), thread.ID, StartMessageInput{
		Attachments: []AttachmentInput{{
			Filename: "screen.png",
			MIMEType: "image/png",
			Data:     testPNG,
		}},
	})
	if err != nil {
		t.Fatalf("StartMessageWith: %v", err)
	}
	reader := subscribe(t, svc, run.ID)
	reader.drain(t)
	reader.cancel()

	detail, err := svc.GetThread(context.Background(), thread.ID)
	if err != nil {
		t.Fatalf("GetThread: %v", err)
	}
	if detail.Thread.Title != "screen.png" {
		t.Fatalf("auto title = %q", detail.Thread.Title)
	}
	user := detail.Messages[0]
	if len(user.Payload.Content) != 1 {
		t.Fatalf("user content = %+v", user.Payload.Content)
	}
	if _, ok := user.Payload.Content[0].(*llm.FilePart); !ok {
		t.Fatalf("part type = %T", user.Payload.Content[0])
	}
}

func TestStartMessageWithRejectsInvalidInput(t *testing.T) {
	svc, store, _, _ := newTestService(t, AccessAsk, scriptedStep{text: "unused"})
	thread, err := svc.CreateThread(context.Background(), CreateThreadInput{})
	if err != nil {
		t.Fatalf("CreateThread: %v", err)
	}

	tests := []struct {
		name  string
		input StartMessageInput
	}{
		{name: "empty", input: StartMessageInput{}},
		{
			name:  "oversized text",
			input: StartMessageInput{Content: strings.Repeat("a", maxMessageContentBytes+1)},
		},
		{
			name: "invalid image",
			input: StartMessageInput{
				Attachments: []AttachmentInput{{MIMEType: "image/png"}},
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if _, err := svc.StartMessageWith(context.Background(), thread.ID, test.input); !errors.Is(err, ErrInvalidInput) {
				t.Fatalf("error = %v, want ErrInvalidInput", err)
			}
		})
	}

	store.mu.Lock()
	store.messages[thread.ID] = append(store.messages[thread.ID], &Message{
		ID:       "msg_existing",
		ThreadID: thread.ID,
		Payload: llm.UserMessageWithParts(
			llm.FileFromBytes(make([]byte, maxThreadImageBytes), "image/png"),
		),
	})
	store.mu.Unlock()

	if _, err := svc.StartMessageWith(context.Background(), thread.ID, StartMessageInput{
		Attachments: []AttachmentInput{{
			MIMEType: "image/png",
			Data:     testPNG,
		}},
	}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("thread image limit error = %v, want ErrInvalidInput", err)
	}
}

func TestApprovalAllow(t *testing.T) {
	svc, _, _, workspace := newTestService(t, AccessAsk,
		scriptedStep{
			toolCalls: []llm.ToolCall{{
				CallID: "call_1",
				Name:   "execute_command",
				Input:  json.RawMessage(`{"command":"touch approved-marker"}`),
			}},
		},
		scriptedStep{text: "Command finished."},
	)

	thread, err := svc.CreateThread(context.Background(), CreateThreadInput{})
	if err != nil {
		t.Fatalf("CreateThread: %v", err)
	}
	run, err := svc.StartMessage(context.Background(), thread.ID, "create the marker")
	if err != nil {
		t.Fatalf("StartMessage: %v", err)
	}

	reader := subscribe(t, svc, run.ID)
	defer reader.cancel()
	approvalEvent := reader.until(t, func(event Event) bool {
		return event.Type == EventApprovalRequired
	})
	approval := approvalEvent.Data.(ApprovalRequiredEvent).Approval
	if approval.ToolName != "execute_command" || !strings.Contains(approval.Arguments, "approved-marker") {
		t.Fatalf("approval = %+v", approval)
	}

	info, err := svc.GetRun(run.ID)
	if err != nil {
		t.Fatalf("GetRun: %v", err)
	}
	if info.Status != RunWaitingApproval || info.PendingApproval == nil {
		t.Fatalf("run info = %+v", info)
	}
	if _, err := svc.StartMessage(context.Background(), thread.ID, "another"); !errors.Is(err, ErrThreadBusy) {
		t.Fatalf("busy StartMessage error = %v", err)
	}
	if _, err := svc.UpdateThread(context.Background(), thread.ID, UpdateThreadInput{}); !errors.Is(err, ErrThreadBusy) {
		t.Fatalf("busy UpdateThread error = %v", err)
	}

	if err := svc.ResolveApproval(run.ID, approval.ID, ApprovalDecision{Allow: true}); err != nil {
		t.Fatalf("ResolveApproval: %v", err)
	}
	events := reader.drain(t)
	assertEvent(t, events, EventApprovalResolved)
	assertEvent(t, events, EventToolResult)
	assertEvent(t, events, EventRunCompleted)

	if _, err := os.Stat(filepath.Join(workspace, "approved-marker")); err != nil {
		t.Fatalf("approved command did not run: %v", err)
	}

	info, err = svc.GetRun(run.ID)
	if err != nil {
		t.Fatalf("GetRun completed: %v", err)
	}
	if info.Status != RunCompleted || info.PendingApproval != nil {
		t.Fatalf("completed run info = %+v", info)
	}
	if err := svc.ResolveApproval(run.ID, approval.ID, ApprovalDecision{Allow: true}); !errors.Is(err, ErrRunFinished) {
		t.Fatalf("resolve after completion = %v", err)
	}
}

func TestApprovalDeny(t *testing.T) {
	svc, _, _, workspace := newTestService(t, AccessAsk,
		scriptedStep{
			toolCalls: []llm.ToolCall{{
				CallID: "call_1",
				Name:   "execute_command",
				Input:  json.RawMessage(`{"command":"touch denied-marker"}`),
			}},
		},
		scriptedStep{text: "The command was denied."},
	)

	thread, err := svc.CreateThread(context.Background(), CreateThreadInput{})
	if err != nil {
		t.Fatalf("CreateThread: %v", err)
	}
	run, err := svc.StartMessage(context.Background(), thread.ID, "do not run")
	if err != nil {
		t.Fatalf("StartMessage: %v", err)
	}

	reader := subscribe(t, svc, run.ID)
	defer reader.cancel()
	approvalEvent := reader.until(t, func(event Event) bool {
		return event.Type == EventApprovalRequired
	})
	approval := approvalEvent.Data.(ApprovalRequiredEvent).Approval

	if err := svc.ResolveApproval(run.ID, approval.ID, ApprovalDecision{Allow: false, Note: "not this one"}); err != nil {
		t.Fatalf("ResolveApproval: %v", err)
	}
	events := reader.drain(t)
	result := assertEvent(t, events, EventToolResult)
	resultData := result.Data.(ToolResultEvent)
	if !resultData.Skipped || !strings.Contains(resultData.Error, "denied by user") {
		t.Fatalf("denied tool result = %+v", resultData)
	}
	assertEvent(t, events, EventRunCompleted)

	if _, err := os.Stat(filepath.Join(workspace, "denied-marker")); !os.IsNotExist(err) {
		t.Fatalf("denied command ran: %v", err)
	}
}

func TestCancelRun(t *testing.T) {
	svc, _, _, _ := newTestService(t, AccessAsk,
		scriptedStep{
			toolCalls: []llm.ToolCall{{
				CallID: "call_1",
				Name:   "execute_command",
				Input:  json.RawMessage(`{"command":"printf never"}`),
			}},
		},
		scriptedStep{text: "unreachable"},
	)

	thread, err := svc.CreateThread(context.Background(), CreateThreadInput{})
	if err != nil {
		t.Fatalf("CreateThread: %v", err)
	}
	run, err := svc.StartMessage(context.Background(), thread.ID, "wait for approval")
	if err != nil {
		t.Fatalf("StartMessage: %v", err)
	}

	reader := subscribe(t, svc, run.ID)
	defer reader.cancel()
	reader.until(t, func(event Event) bool {
		return event.Type == EventApprovalRequired
	})

	detail, err := svc.GetThread(context.Background(), thread.ID)
	if err != nil {
		t.Fatalf("GetThread: %v", err)
	}
	if detail.ActiveRun == nil || detail.ActiveRun.ID != run.ID ||
		detail.ActiveRun.Status != RunWaitingApproval ||
		detail.ActiveRun.PendingApproval == nil {
		t.Fatalf("active run = %+v", detail.ActiveRun)
	}

	if err := svc.CancelRun(run.ID); err != nil {
		t.Fatalf("CancelRun: %v", err)
	}
	events := reader.drain(t)
	assertEvent(t, events, EventRunCanceled)

	info, err := svc.GetRun(run.ID)
	if err != nil {
		t.Fatalf("GetRun: %v", err)
	}
	if info.Status != RunCanceled {
		t.Fatalf("status = %q", info.Status)
	}
	if err := svc.CancelRun(run.ID); !errors.Is(err, ErrRunFinished) {
		t.Fatalf("second CancelRun = %v", err)
	}

	detail, err = svc.GetThread(context.Background(), thread.ID)
	if err != nil {
		t.Fatalf("GetThread after cancel: %v", err)
	}
	if len(detail.Messages) != 3 {
		t.Fatalf("canceled transcript = %d messages: %+v", len(detail.Messages), detail.Messages)
	}
	caller := detail.Messages[1]
	if caller.Role() != llm.RoleAssistant || len(caller.ToolCalls()) != 1 {
		t.Fatalf("canceled assistant = %+v", caller)
	}
	result := detail.Messages[2]
	results := result.ToolResults()
	if len(results) != 1 || results[0].Status != llm.ToolStatusIncomplete ||
		!strings.Contains(results[0].Text(), "canceled") {
		t.Fatalf("canceled tool result = %+v", results)
	}
}

func TestCancelRunPersistsStreamedText(t *testing.T) {
	svc, _, _, _ := newTestService(t, AccessFull, scriptedStep{
		stream: func(ctx context.Context) llm.Stream {
			return &scriptedStream{ctx: ctx, events: []llm.StreamEvent{
				llm.PartStart{Index: 0, Part: llm.NewTextPart("")},
				llm.PartDelta{Index: 0, Kind: llm.PartTypeText, Text: "partial answer", Replace: true},
				llm.PartDelta{Index: 0, Kind: llm.PartTypeText, Text: "partial answer with more", Replace: true},
			}}
		},
	})

	thread, err := svc.CreateThread(context.Background(), CreateThreadInput{})
	if err != nil {
		t.Fatalf("CreateThread: %v", err)
	}
	run, err := svc.StartMessage(context.Background(), thread.ID, "stream a long answer")
	if err != nil {
		t.Fatalf("StartMessage: %v", err)
	}

	reader := subscribe(t, svc, run.ID)
	defer reader.cancel()
	reader.until(t, func(event Event) bool {
		if event.Type != EventTextDelta {
			return false
		}
		return strings.Contains(event.Data.(TextDeltaEvent).Text, "with more")
	})

	if err := svc.CancelRun(run.ID); err != nil {
		t.Fatalf("CancelRun: %v", err)
	}
	events := reader.drain(t)
	assertEvent(t, events, EventRunCanceled)

	// The persistence must complete before the terminal event is emitted, so
	// a client refresh triggered by run_canceled sees the partial transcript.
	detail, err := svc.GetThread(context.Background(), thread.ID)
	if err != nil {
		t.Fatalf("GetThread after cancel: %v", err)
	}
	if len(detail.Messages) != 2 {
		t.Fatalf("canceled transcript = %d messages: %+v", len(detail.Messages), detail.Messages)
	}
	assistant := detail.Messages[1]
	if assistant.Role() != llm.RoleAssistant {
		t.Fatalf("assistant role = %q", assistant.Role())
	}
	if got := assistant.Text(); got != "partial answer with more" {
		t.Fatalf("persisted partial text = %q", got)
	}
	if assistant.Payload.Status != llm.MessageStatusIncomplete {
		t.Fatalf("persisted status = %q", assistant.Payload.Status)
	}
}

func TestFailedRunPersistsPartialTranscript(t *testing.T) {
	svc, _, _, _ := newTestService(t, AccessFull, scriptedStep{
		stream: func(context.Context) llm.Stream {
			return &scriptedStream{
				events: []llm.StreamEvent{
					llm.PartStart{Index: 0, Part: llm.NewTextPart("")},
					llm.PartDelta{Index: 0, Kind: llm.PartTypeText, Text: "before the failure", Replace: true},
				},
				err: errors.New("stream exploded"),
			}
		},
	})

	thread, err := svc.CreateThread(context.Background(), CreateThreadInput{})
	if err != nil {
		t.Fatalf("CreateThread: %v", err)
	}
	run, err := svc.StartMessage(context.Background(), thread.ID, "fail midway")
	if err != nil {
		t.Fatalf("StartMessage: %v", err)
	}

	reader := subscribe(t, svc, run.ID)
	defer reader.cancel()
	events := reader.drain(t)
	assertEvent(t, events, EventRunFailed)

	detail, err := svc.GetThread(context.Background(), thread.ID)
	if err != nil {
		t.Fatalf("GetThread after failure: %v", err)
	}
	if len(detail.Messages) != 2 {
		t.Fatalf("failed transcript = %d messages: %+v", len(detail.Messages), detail.Messages)
	}
	assistant := detail.Messages[1]
	if got := assistant.Text(); got != "before the failure" {
		t.Fatalf("persisted partial text = %q", got)
	}
	if assistant.Payload.Status != llm.MessageStatusFailed {
		t.Fatalf("persisted status = %q", assistant.Payload.Status)
	}
}

func TestRunFailure(t *testing.T) {
	svc, _, _, _ := newTestService(t, AccessAsk,
		scriptedStep{err: errors.New("model unavailable")},
	)

	thread, err := svc.CreateThread(context.Background(), CreateThreadInput{})
	if err != nil {
		t.Fatalf("CreateThread: %v", err)
	}
	run, err := svc.StartMessage(context.Background(), thread.ID, "hello")
	if err != nil {
		t.Fatalf("StartMessage: %v", err)
	}

	reader := subscribe(t, svc, run.ID)
	defer reader.cancel()
	events := reader.drain(t)
	failed := assertEvent(t, events, EventRunFailed)
	if !strings.Contains(failed.Data.(RunFailedEvent).Error, "model unavailable") {
		t.Fatalf("failure = %+v", failed.Data)
	}
	info, err := svc.GetRun(run.ID)
	if err != nil {
		t.Fatalf("GetRun: %v", err)
	}
	if info.Status != RunFailed || !strings.Contains(info.Error, "model unavailable") {
		t.Fatalf("run info = %+v", info)
	}
	detail, err := svc.GetThread(context.Background(), thread.ID)
	if err != nil {
		t.Fatalf("GetThread: %v", err)
	}
	if len(detail.Messages) != 1 || detail.Messages[0].Role() != llm.RoleUser {
		t.Fatalf("messages after failure = %+v", detail.Messages)
	}
}

func TestEventsReplay(t *testing.T) {
	svc, _, _, _ := newTestService(t, AccessAsk, scriptedStep{text: "hello"})
	thread, err := svc.CreateThread(context.Background(), CreateThreadInput{})
	if err != nil {
		t.Fatalf("CreateThread: %v", err)
	}
	run, err := svc.StartMessage(context.Background(), thread.ID, "hi")
	if err != nil {
		t.Fatalf("StartMessage: %v", err)
	}
	reader := subscribe(t, svc, run.ID)
	events := reader.drain(t)
	reader.cancel()
	if len(events) < 2 {
		t.Fatalf("events = %+v", events)
	}

	backlog, live, cancel, err := svc.Subscribe(run.ID, 0)
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	defer cancel()
	if len(backlog) != len(events) {
		t.Fatalf("backlog len = %d, want %d", len(backlog), len(events))
	}
	if _, open := <-live; open {
		t.Fatal("live channel should be closed after run completion")
	}

	lastID := events[len(events)-1].ID
	backlog, _, cancel, err = svc.Subscribe(run.ID, lastID)
	if err != nil {
		t.Fatalf("Subscribe after: %v", err)
	}
	cancel()
	if len(backlog) != 0 {
		t.Fatalf("backlog after %d = %+v", lastID, backlog)
	}
}

func TestRunStreamsIndexedDeltas(t *testing.T) {
	svc, _, _, _ := newTestService(t, AccessFull, scriptedStep{events: []llm.StreamEvent{
		llm.PartStart{Index: 0, Part: llm.NewTextPart("")},
		llm.PartDelta{Index: 0, Kind: llm.PartTypeText, Text: "Hel", Replace: true},
		llm.PartDelta{Index: 0, Kind: llm.PartTypeText, Text: "Hello", Replace: true},
		llm.PartDelta{Index: 0, Kind: llm.PartTypeText, Text: "Hello world", Replace: true},
		llm.PartStart{Index: 1, Part: llm.NewReasoningPart("")},
		llm.PartDelta{Index: 1, Kind: llm.PartTypeReasoning, Text: "think", Replace: true},
		llm.PartDelta{Index: 1, Kind: llm.PartTypeReasoning, Text: "thinking", Replace: true},
		llm.MessageEnd{FinishReason: llm.FinishReasonStop},
	}})

	thread, err := svc.CreateThread(context.Background(), CreateThreadInput{})
	if err != nil {
		t.Fatalf("CreateThread: %v", err)
	}
	run, err := svc.StartMessage(context.Background(), thread.ID, "stream")
	if err != nil {
		t.Fatalf("StartMessage: %v", err)
	}

	reader := subscribe(t, svc, run.ID)
	events := reader.drain(t)
	reader.cancel()

	if len(events) == 0 || events[0].Type != EventRunStarted {
		t.Fatalf("first event = %+v", events)
	}
	if last := events[len(events)-1]; last.Type != EventRunCompleted {
		t.Fatalf("last event = %+v", last)
	}

	var text, thinking strings.Builder
	textIndex, thinkingIndex := -1, -1
	for i, event := range events {
		if i > 0 && event.ID <= events[i-1].ID {
			t.Fatalf("event IDs are not increasing: %+v", events)
		}
		switch event.Type {
		case EventTextDelta:
			data := event.Data.(TextDeltaEvent)
			textIndex = data.Index
			text.WriteString(data.Text)
		case EventThinkingDelta:
			data := event.Data.(ThinkingDeltaEvent)
			thinkingIndex = data.Index
			thinking.WriteString(data.Text)
		}
	}
	if got := text.String(); got != "Hello world" {
		t.Fatalf("text deltas = %q, want %q", got, "Hello world")
	}
	if got := thinking.String(); got != "thinking" {
		t.Fatalf("thinking deltas = %q, want %q", got, "thinking")
	}
	if textIndex != 0 || thinkingIndex != 1 {
		t.Fatalf("part indices = %d, %d, want 0, 1", textIndex, thinkingIndex)
	}

	detail, err := svc.GetThread(context.Background(), thread.ID)
	if err != nil {
		t.Fatalf("GetThread: %v", err)
	}
	assistant := detail.Messages[1]
	if got := assistant.Text(); got != "Hello world" {
		t.Fatalf("persisted text = %q", got)
	}
	if got := assistant.Thinking(); got != "thinking" {
		t.Fatalf("persisted thinking = %q", got)
	}
}

func TestCloseCancelsAndRejectsWork(t *testing.T) {
	svc, _, _, _ := newTestService(t, AccessAsk, scriptedStep{text: "hello"})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := svc.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := svc.CreateThread(context.Background(), CreateThreadInput{}); !errors.Is(err, ErrClosed) {
		t.Fatalf("CreateThread after close = %v", err)
	}
	if err := svc.Close(ctx); err != nil {
		t.Fatalf("second Close: %v", err)
	}
}

type scriptedStep struct {
	text      string
	thinking  string
	toolCalls []llm.ToolCall
	events    []llm.StreamEvent
	err       error
	stream    func(context.Context) llm.Stream
}

type scriptedModel struct {
	mu       sync.Mutex
	steps    []scriptedStep
	calls    int
	requests []*llm.Request
}

func (m *scriptedModel) Generate(context.Context, *llm.Request) (*llm.Response, error) {
	return nil, errors.New("not implemented")
}

func (m *scriptedModel) Stream(ctx context.Context, req *llm.Request) (llm.Stream, error) {
	m.mu.Lock()
	index := m.calls
	m.calls++
	m.requests = append(m.requests, req.Clone())
	if index >= len(m.steps) {
		m.mu.Unlock()
		return nil, fmt.Errorf("scripted model exhausted after %d calls", index)
	}
	step := m.steps[index]
	m.mu.Unlock()

	if step.err != nil {
		return nil, step.err
	}
	if step.stream != nil {
		return step.stream(ctx), nil
	}
	if step.events != nil {
		return llm.NewSliceStream(ctx, step.events), nil
	}

	events := make([]llm.StreamEvent, 0, 4+len(step.toolCalls))
	partIndex := 0
	if step.thinking != "" {
		events = append(events, llm.PartStart{
			Index: partIndex,
			Part:  llm.NewReasoningPart(step.thinking),
		})
		partIndex++
	}
	if step.text != "" {
		events = append(events, llm.PartStart{
			Index: partIndex,
			Part:  llm.NewTextPart(step.text),
		})
		partIndex++
	}
	for _, call := range step.toolCalls {
		events = append(events, llm.PartStart{
			Index: partIndex,
			Part:  llm.NewToolCallPart(call),
		})
		partIndex++
	}
	finish := llm.FinishReasonStop
	if len(step.toolCalls) > 0 {
		finish = llm.FinishReasonTool
	}
	events = append(events, llm.MessageEnd{
		FinishReason: finish,
		Usage:        llm.Usage{PromptTokens: 1, CompletionTokens: 1, TotalTokens: 2},
	})
	return llm.NewSliceStream(ctx, events), nil
}

func (m *scriptedModel) ModelID() string {
	return "test-model"
}

func (m *scriptedModel) Info() llm.Info {
	return llm.Info{
		Provider: "test",
		Model:    "test-model",
		Features: llm.Features{
			Streaming:         true,
			Tools:             true,
			ParallelToolCalls: true,
			Reasoning:         true,
			Vision:            true,
		},
	}
}

func (m *scriptedModel) snapshotRequests() []*llm.Request {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.requests)
}

// scriptedStream yields the configured events, then either returns err or
// blocks until the run context is canceled. It lets tests cancel a run at a
// precise point in the stream.
type scriptedStream struct {
	ctx    context.Context
	events []llm.StreamEvent
	err    error
	index  int
}

func (s *scriptedStream) Recv() (llm.StreamEvent, error) {
	if s.index < len(s.events) {
		event := s.events[s.index]
		s.index++
		return event, nil
	}
	if s.err != nil {
		return nil, s.err
	}
	if s.ctx == nil {
		return nil, errors.New("scripted stream exhausted")
	}
	<-s.ctx.Done()
	return nil, s.ctx.Err()
}

func (s *scriptedStream) Close() error {
	return nil
}

type fakeModels struct {
	info  provider.Info
	model *scriptedModel
}

func (f *fakeModels) List() []provider.Info {
	if f.info.ID == "" {
		return nil
	}
	info := f.info
	info.Models = slices.Clone(f.info.Models)
	return []provider.Info{info}
}

func (f *fakeModels) NewModel(_ context.Context, providerID, modelID string) (llm.Model, error) {
	if providerID != f.info.ID {
		return nil, provider.ErrUnknownProvider
	}
	if modelID != f.info.Models[0].ID {
		return nil, provider.ErrUnknownModel
	}
	return f.model, nil
}

type fakeStore struct {
	mu       sync.Mutex
	threads  map[string]*Thread
	messages map[string][]*Message
	closed   bool
}

// blockingUpdateStore pauses the first UpdateThread call so a test can read a
// run concurrently with the in-memory title update.
type blockingUpdateStore struct {
	*fakeStore
	once    sync.Once
	started chan struct{}
	release chan struct{}
}

func (s *blockingUpdateStore) UpdateThread(ctx context.Context, thread *Thread) error {
	s.once.Do(func() { close(s.started) })
	<-s.release
	return s.fakeStore.UpdateThread(ctx, thread)
}

func newFakeStore() *fakeStore {
	return &fakeStore{
		threads:  make(map[string]*Thread),
		messages: make(map[string][]*Message),
	}
}

func (s *fakeStore) CreateThread(_ context.Context, thread *Thread) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ErrClosed
	}
	if _, exists := s.threads[thread.ID]; exists {
		return fmt.Errorf("duplicate thread")
	}
	s.threads[thread.ID] = cloneThread(thread)
	return nil
}

func (s *fakeStore) GetThread(_ context.Context, id string) (*Thread, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	thread, ok := s.threads[id]
	if !ok {
		return nil, ErrThreadNotFound
	}
	return cloneThread(thread), nil
}

func (s *fakeStore) ListThreads(_ context.Context) ([]*Thread, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	threads := make([]*Thread, 0, len(s.threads))
	for _, thread := range s.threads {
		if thread.ParentThreadID != "" {
			continue
		}
		threads = append(threads, cloneThread(thread))
	}
	sort.Slice(threads, func(i, j int) bool {
		return threads[i].UpdatedAt.After(threads[j].UpdatedAt)
	})
	return threads, nil
}

func (s *fakeStore) ListThreadsFiltered(_ context.Context, filter ThreadFilter) (*ThreadPage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	threads := make([]*Thread, 0, len(s.threads))
	for _, thread := range s.threads {
		threads = append(threads, cloneThread(thread))
	}
	sort.Slice(threads, func(i, j int) bool {
		if threads[i].UpdatedAt.Equal(threads[j].UpdatedAt) {
			return threads[i].ID > threads[j].ID
		}
		return threads[i].UpdatedAt.After(threads[j].UpdatedAt)
	})

	limit := filter.Limit
	if limit <= 0 {
		limit = DefaultThreadPageLimit
	}
	if limit > MaxThreadPageLimit {
		limit = MaxThreadPageLimit
	}
	page := &ThreadPage{Threads: make([]*Thread, 0, limit)}
	for _, thread := range threads {
		if filter.ParentThreadID != "" {
			if thread.ParentThreadID != filter.ParentThreadID {
				continue
			}
		} else if !filter.IncludeChildren && thread.ParentThreadID != "" {
			continue
		}
		assigned := filter.Cwd == "" || thread.Cwd == filter.Cwd
		unassigned := filter.IncludeUnassigned && thread.Cwd == ""
		if !assigned && !unassigned {
			continue
		}
		if filter.After != nil && !threadAfterCursor(thread, filter.After) {
			continue
		}
		if len(page.Threads) == limit {
			last := page.Threads[limit-1]
			page.Next = &ThreadCursor{UpdatedAt: last.UpdatedAt, ID: last.ID}
			break
		}
		page.Threads = append(page.Threads, thread)
	}
	return page, nil
}

func threadAfterCursor(thread *Thread, cursor *ThreadCursor) bool {
	if thread.UpdatedAt.Equal(cursor.UpdatedAt) {
		return thread.ID < cursor.ID
	}
	return thread.UpdatedAt.Before(cursor.UpdatedAt)
}

func (s *fakeStore) UpdateThread(_ context.Context, thread *Thread) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.threads[thread.ID]; !ok {
		return ErrThreadNotFound
	}
	s.threads[thread.ID] = cloneThread(thread)
	return nil
}

func (s *fakeStore) CloneThread(_ context.Context, sourceID string, clone *Thread) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.threads[sourceID]; !ok {
		return ErrThreadNotFound
	}
	if _, exists := s.threads[clone.ID]; exists {
		return fmt.Errorf("duplicate thread")
	}
	s.threads[clone.ID] = cloneThread(clone)
	for _, message := range s.messages[sourceID] {
		copied := cloneMessage(message)
		copied.ID = newID("msg")
		copied.ThreadID = clone.ID
		s.messages[clone.ID] = append(s.messages[clone.ID], copied)
	}
	return nil
}

func (s *fakeStore) DeleteThread(_ context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.threads[id]; !ok {
		return ErrThreadNotFound
	}
	queue := []string{id}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for candidateID, candidate := range s.threads {
			if candidate.ParentThreadID == cur {
				queue = append(queue, candidateID)
			}
		}
		delete(s.threads, cur)
		delete(s.messages, cur)
	}
	return nil
}

func (s *fakeStore) AppendMessages(_ context.Context, messages ...*Message) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(messages) == 0 {
		return nil
	}
	threadID := messages[0].ThreadID
	thread, ok := s.threads[threadID]
	if !ok {
		return ErrThreadNotFound
	}
	for _, message := range messages {
		s.messages[threadID] = append(s.messages[threadID], cloneMessage(message))
		thread.UpdatedAt = time.Now().UTC()
	}
	return nil
}

func (s *fakeStore) ReplaceMessages(_ context.Context, threadID string, messages ...*Message) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	thread, ok := s.threads[threadID]
	if !ok {
		return ErrThreadNotFound
	}
	if len(messages) == 0 {
		return fmt.Errorf("%w: replacement messages are required", ErrInvalidInput)
	}
	replacement := make([]*Message, 0, len(messages))
	for _, message := range messages {
		if message == nil || message.ID == "" || message.ThreadID != threadID {
			return fmt.Errorf("%w: invalid replacement message", ErrInvalidInput)
		}
		if err := message.Payload.Validate(); err != nil {
			return fmt.Errorf("%w: %w", ErrInvalidInput, err)
		}
		replacement = append(replacement, cloneMessage(message))
	}
	s.messages[threadID] = replacement
	thread.UpdatedAt = time.Now().UTC()
	return nil
}

func (s *fakeStore) ListMessages(_ context.Context, threadID string) ([]*Message, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.threads[threadID]; !ok {
		return nil, ErrThreadNotFound
	}
	messages := make([]*Message, 0, len(s.messages[threadID]))
	for _, message := range s.messages[threadID] {
		messages = append(messages, cloneMessage(message))
	}
	return messages, nil
}

func (s *fakeStore) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	return nil
}

func cloneThread(thread *Thread) *Thread {
	clone := *thread
	return &clone
}

func cloneMessage(message *Message) *Message {
	clone := *message
	clone.Payload = message.Payload.Clone()
	return &clone
}

func newTestService(t *testing.T, mode AccessMode, steps ...scriptedStep) (*Service, *fakeStore, *scriptedModel, string) {
	t.Helper()
	store := newFakeStore()
	model := &scriptedModel{steps: steps}
	models := &fakeModels{
		info: provider.Info{
			ID:           "google",
			Name:         "Test Google",
			DefaultModel: "test-model",
			Models:       []provider.ModelInfo{{ID: "test-model", Name: "Test Model"}},
		},
		model: model,
	}
	workspace := t.TempDir()
	svc, err := New(Config{
		Store:             store,
		Models:            models,
		Workspace:         workspace,
		DefaultProvider:   "google",
		DefaultModel:      "test-model",
		DefaultAccessMode: mode,
		MaxSteps:          5,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := svc.Close(ctx); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	return svc, store, model, workspace
}

type eventReader struct {
	backlog []Event
	live    <-chan Event
	cancel  func()
}

func subscribe(t *testing.T, svc *Service, runID string) *eventReader {
	t.Helper()
	backlog, live, cancel, err := svc.Subscribe(runID, 0)
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	return &eventReader{backlog: backlog, live: live, cancel: cancel}
}

func (r *eventReader) next(t *testing.T) Event {
	t.Helper()
	if len(r.backlog) > 0 {
		event := r.backlog[0]
		r.backlog = r.backlog[1:]
		return event
	}
	select {
	case event, ok := <-r.live:
		if !ok {
			t.Fatal("event stream closed before terminal event")
		}
		return event
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for run event")
		return Event{}
	}
}

func (r *eventReader) until(t *testing.T, predicate func(Event) bool) Event {
	t.Helper()
	for {
		event := r.next(t)
		if predicate(event) {
			return event
		}
	}
}

func (r *eventReader) drain(t *testing.T) []Event {
	t.Helper()
	var events []Event
	for {
		event := r.next(t)
		events = append(events, event)
		switch event.Type {
		case EventRunCompleted, EventRunFailed, EventRunCanceled:
			return events
		}
	}
}

func assertEvent(t *testing.T, events []Event, eventType string) Event {
	t.Helper()
	for _, event := range events {
		if event.Type == eventType {
			return event
		}
	}
	t.Fatalf("event %q not found in %+v", eventType, events)
	return Event{}
}

func TestThreadPerThreadMetadata(t *testing.T) {
	svc, store, _, workspace := newTestService(t, AccessAsk)
	ctx := context.Background()

	thread, err := svc.CreateThread(ctx, CreateThreadInput{})
	if err != nil {
		t.Fatalf("CreateThread: %v", err)
	}
	if thread.Cwd != workspace {
		t.Fatalf("default cwd = %q, want %q", thread.Cwd, workspace)
	}
	if thread.ReasoningLevel != "" {
		t.Fatalf("default reasoning level = %q, want empty", thread.ReasoningLevel)
	}
	if thread.CollaborationMode != DefaultCollaborationMode {
		t.Fatalf("default collaboration mode = %q", thread.CollaborationMode)
	}

	explicitCwd := t.TempDir()
	explicitExtra := t.TempDir()
	explicit, err := svc.CreateThread(ctx, CreateThreadInput{
		Cwd:               explicitCwd,
		AdditionalDirs:    []string{explicitExtra},
		ReasoningLevel:    llm.ReasoningLevelHigh,
		CollaborationMode: CollaborationPlan,
	})
	if err != nil {
		t.Fatalf("CreateThread explicit: %v", err)
	}
	if explicit.Cwd != explicitCwd || explicit.ReasoningLevel != llm.ReasoningLevelHigh ||
		explicit.CollaborationMode != CollaborationPlan {
		t.Fatalf("explicit thread = %+v", explicit)
	}
	if len(explicit.AdditionalDirs) != 1 || explicit.AdditionalDirs[0] != explicitExtra {
		t.Fatalf("explicit additional dirs = %+v", explicit.AdditionalDirs)
	}
	detail, err := svc.GetThread(ctx, explicit.ID)
	if err != nil {
		t.Fatalf("GetThread: %v", err)
	}
	if detail.Thread.Cwd != explicitCwd || detail.Thread.ReasoningLevel != llm.ReasoningLevelHigh ||
		detail.Thread.CollaborationMode != CollaborationPlan {
		t.Fatalf("persisted thread = %+v", detail.Thread)
	}
	if len(detail.Thread.AdditionalDirs) != 1 || detail.Thread.AdditionalDirs[0] != explicitExtra {
		t.Fatalf("persisted additional dirs = %+v", detail.Thread.AdditionalDirs)
	}

	file := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatalf("write file: %v", err)
	}
	invalid := []struct {
		name  string
		input CreateThreadInput
	}{
		{name: "missing cwd", input: CreateThreadInput{Cwd: filepath.Join(t.TempDir(), "missing")}},
		{name: "cwd is a file", input: CreateThreadInput{Cwd: file}},
		{name: "missing additional dir", input: CreateThreadInput{AdditionalDirs: []string{filepath.Join(t.TempDir(), "missing")}}},
		{name: "additional dir is a file", input: CreateThreadInput{AdditionalDirs: []string{file}}},
		{name: "empty additional dir", input: CreateThreadInput{AdditionalDirs: []string{" "}}},
		{name: "reasoning", input: CreateThreadInput{ReasoningLevel: llm.ReasoningLevel("extreme")}},
		{name: "collaboration", input: CreateThreadInput{CollaborationMode: CollaborationMode("yolo")}},
	}
	for _, tc := range invalid {
		if _, err := svc.CreateThread(ctx, tc.input); !errors.Is(err, ErrInvalidInput) {
			t.Fatalf("%s error = %v, want ErrInvalidInput", tc.name, err)
		}
	}

	updatedCwd := t.TempDir()
	level := llm.ReasoningLevelLow
	mode := CollaborationPlan
	updated, err := svc.UpdateThread(ctx, thread.ID, UpdateThreadInput{
		Cwd:               &updatedCwd,
		ReasoningLevel:    &level,
		CollaborationMode: &mode,
	})
	if err != nil {
		t.Fatalf("UpdateThread: %v", err)
	}
	if updated.Cwd != updatedCwd || updated.ReasoningLevel != level || updated.CollaborationMode != mode {
		t.Fatalf("updated thread = %+v", updated)
	}

	emptyLevel := llm.ReasoningLevel("")
	emptyMode := CollaborationMode("")
	cleared, err := svc.UpdateThread(ctx, thread.ID, UpdateThreadInput{
		ReasoningLevel:    &emptyLevel,
		CollaborationMode: &emptyMode,
	})
	if err != nil {
		t.Fatalf("UpdateThread clear: %v", err)
	}
	if cleared.ReasoningLevel != "" || cleared.CollaborationMode != DefaultCollaborationMode {
		t.Fatalf("cleared thread = %+v", cleared)
	}

	badLevel := llm.ReasoningLevel("extreme")
	badMode := CollaborationMode("yolo")
	if _, err := svc.UpdateThread(ctx, thread.ID, UpdateThreadInput{ReasoningLevel: &badLevel}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("bad reasoning update = %v", err)
	}
	if _, err := svc.UpdateThread(ctx, thread.ID, UpdateThreadInput{CollaborationMode: &badMode}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("bad collaboration update = %v", err)
	}

	legacy := &Thread{
		ID:         "th_legacy",
		Title:      "Legacy",
		Provider:   "google",
		Model:      "test-model",
		AccessMode: AccessAsk,
		CreatedAt:  time.Now().UTC(),
		UpdatedAt:  time.Now().UTC(),
	}
	if err := store.CreateThread(ctx, legacy); err != nil {
		t.Fatalf("CreateThread legacy: %v", err)
	}
	legacyDetail, err := svc.GetThread(ctx, legacy.ID)
	if err != nil {
		t.Fatalf("GetThread legacy: %v", err)
	}
	if legacyDetail.Thread.Cwd != workspace || legacyDetail.Thread.CollaborationMode != DefaultCollaborationMode {
		t.Fatalf("legacy defaults = %+v", legacyDetail.Thread)
	}
}

func TestPerThreadWorkspaceTools(t *testing.T) {
	svc, _, model, defaultWorkspace := newTestService(t, AccessFull,
		scriptedStep{toolCalls: []llm.ToolCall{{
			CallID: "call_write",
			Name:   "write_file",
			Input:  json.RawMessage(`{"path":"note.txt","content":"alpha"}`),
		}}},
		scriptedStep{text: "written"},
		scriptedStep{toolCalls: []llm.ToolCall{{
			CallID: "call_read",
			Name:   "read_file",
			Input:  json.RawMessage(`{"path":"note.txt"}`),
		}}},
		scriptedStep{text: "read done"},
	)
	ctx := context.Background()
	dirA := t.TempDir()
	dirB := t.TempDir()

	threadA, err := svc.CreateThread(ctx, CreateThreadInput{Cwd: dirA, AccessMode: AccessFull})
	if err != nil {
		t.Fatalf("CreateThread A: %v", err)
	}
	threadB, err := svc.CreateThread(ctx, CreateThreadInput{Cwd: dirB, AccessMode: AccessFull})
	if err != nil {
		t.Fatalf("CreateThread B: %v", err)
	}

	run := func(threadID, content string) []Event {
		t.Helper()
		started, err := svc.StartMessage(ctx, threadID, content)
		if err != nil {
			t.Fatalf("StartMessage: %v", err)
		}
		reader := subscribe(t, svc, started.ID)
		events := reader.drain(t)
		reader.cancel()
		return events
	}

	eventsA := run(threadA.ID, "write a note")
	writeResult := assertEvent(t, eventsA, EventToolResult).Data.(ToolResultEvent)
	if writeResult.Error != "" {
		t.Fatalf("write result = %+v", writeResult)
	}
	data, err := os.ReadFile(filepath.Join(dirA, "note.txt"))
	if err != nil {
		t.Fatalf("read written note: %v", err)
	}
	if string(data) != "alpha" {
		t.Fatalf("written note = %q", data)
	}
	if _, err := os.Stat(filepath.Join(dirB, "note.txt")); !os.IsNotExist(err) {
		t.Fatalf("note leaked into dir B: %v", err)
	}

	eventsB := run(threadB.ID, "read a note")
	var readResult *ToolResultEvent
	for _, event := range eventsB {
		if event.Type != EventToolResult {
			continue
		}
		result := event.Data.(ToolResultEvent)
		if result.Name == "read_file" {
			readResult = &result
		}
	}
	if readResult == nil || readResult.Error == "" {
		t.Fatalf("read in dir B result = %+v, want a containment/missing-file error", readResult)
	}

	requests := model.snapshotRequests()
	if len(requests) != 4 {
		t.Fatalf("model requests = %d, want 4", len(requests))
	}
	if got := requests[0].Messages[0].Text(); !strings.Contains(got, dirA) || strings.Contains(got, defaultWorkspace) {
		t.Fatalf("thread A instructions = %q", got)
	}
	if got := requests[2].Messages[0].Text(); !strings.Contains(got, dirB) {
		t.Fatalf("thread B instructions = %q", got)
	}
}

func TestThreadAdditionalDirectoryTools(t *testing.T) {
	extra := t.TempDir()
	outside := t.TempDir()
	svc, _, _, defaultWorkspace := newTestService(t, AccessFull,
		scriptedStep{toolCalls: []llm.ToolCall{
			{
				CallID: "call_glob",
				Name:   "glob_files",
				Input:  json.RawMessage(`{"pattern":"*.txt"}`),
			},
			{
				CallID: "call_grep",
				Name:   "grep_files",
				Input:  json.RawMessage(`{"query":"needle"}`),
			},
			{
				CallID: "call_exec",
				Name:   "execute_command",
				Input:  json.RawMessage(fmt.Sprintf(`{"command":"pwd","working_dir":%q}`, extra)),
			},
		}},
		scriptedStep{text: "searched"},
	)
	ctx := context.Background()
	if err := os.WriteFile(filepath.Join(extra, "note.txt"), []byte("a needle here\n"), 0o600); err != nil {
		t.Fatalf("write extra note: %v", err)
	}
	if err := os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("a needle here\n"), 0o600); err != nil {
		t.Fatalf("write outside note: %v", err)
	}

	thread, err := svc.CreateThread(ctx, CreateThreadInput{
		Cwd:            t.TempDir(),
		AdditionalDirs: []string{extra},
		AccessMode:     AccessFull,
	})
	if err != nil {
		t.Fatalf("CreateThread: %v", err)
	}
	run, err := svc.StartMessage(ctx, thread.ID, "find the note")
	if err != nil {
		t.Fatalf("StartMessage: %v", err)
	}
	reader := subscribe(t, svc, run.ID)
	events := reader.drain(t)
	reader.cancel()

	results := make(map[string]ToolResultEvent)
	for _, event := range events {
		if event.Type != EventToolResult {
			continue
		}
		result := event.Data.(ToolResultEvent)
		results[result.Name] = result
	}
	glob, ok := results["glob_files"]
	if !ok || glob.Error != "" {
		t.Fatalf("glob_files result = %+v", glob)
	}
	if !strings.Contains(glob.Output, filepath.Join(extra, "note.txt")) {
		t.Fatalf("glob output does not include additional root: %q", glob.Output)
	}
	if strings.Contains(glob.Output, outside) || strings.Contains(glob.Output, defaultWorkspace) {
		t.Fatalf("glob escaped its root set: %q", glob.Output)
	}
	grep, ok := results["grep_files"]
	if !ok || grep.Error != "" {
		t.Fatalf("grep_files result = %+v", grep)
	}
	if !strings.Contains(grep.Output, filepath.Join(extra, "note.txt")) {
		t.Fatalf("grep output does not include additional root: %q", grep.Output)
	}
	execResult, ok := results["execute_command"]
	if !ok || execResult.Error != "" {
		t.Fatalf("execute_command result = %+v", execResult)
	}
	if !strings.Contains(execResult.Output, extra) {
		t.Fatalf("execute_command working dir = %q, want %q", execResult.Output, extra)
	}
	if len(events) == 0 || events[len(events)-1].Type != EventRunCompleted {
		t.Fatalf("run did not complete: %+v", events)
	}
	if assertEvent(t, events, EventUsage).Data.(UsageEvent).Usage.TotalTokens == 0 {
		t.Fatalf("usage event has no tokens")
	}
}

func TestThreadReasoningPassedToRun(t *testing.T) {
	svc, _, model, _ := newTestService(t, AccessFull,
		scriptedStep{text: "high"},
		scriptedStep{text: "default"},
	)
	ctx := context.Background()

	high, err := svc.CreateThread(ctx, CreateThreadInput{ReasoningLevel: llm.ReasoningLevelHigh})
	if err != nil {
		t.Fatalf("CreateThread high: %v", err)
	}
	plain, err := svc.CreateThread(ctx, CreateThreadInput{})
	if err != nil {
		t.Fatalf("CreateThread plain: %v", err)
	}
	for _, thread := range []*Thread{high, plain} {
		run, err := svc.StartMessage(ctx, thread.ID, "hello")
		if err != nil {
			t.Fatalf("StartMessage: %v", err)
		}
		reader := subscribe(t, svc, run.ID)
		reader.drain(t)
		reader.cancel()
	}

	requests := model.snapshotRequests()
	if len(requests) != 2 {
		t.Fatalf("model requests = %d, want 2", len(requests))
	}
	if requests[0].Reasoning == nil || requests[0].Reasoning.Level != llm.ReasoningLevelHigh ||
		requests[0].Reasoning.IncludeThoughts == nil || !*requests[0].Reasoning.IncludeThoughts {
		t.Fatalf("high reasoning = %+v", requests[0].Reasoning)
	}
	if requests[1].Reasoning != nil {
		t.Fatalf("default reasoning = %+v, want nil", requests[1].Reasoning)
	}
}

type providerReasoningSource struct {
	infos  []provider.Info
	models map[string]*scriptedModel
	wire   map[string]string
}

func (s *providerReasoningSource) List() []provider.Info {
	out := make([]provider.Info, len(s.infos))
	for i, info := range s.infos {
		info.Models = provider.CloneModelInfos(info.Models)
		out[i] = info
	}
	return out
}

func (s *providerReasoningSource) NewModel(_ context.Context, providerID, modelID string) (llm.Model, error) {
	key := providerID + "/" + modelID
	m, ok := s.models[key]
	if !ok {
		return nil, provider.ErrUnknownModel
	}
	return &wireTaggedModel{
		scriptedModel: m,
		wireProvider:  s.wire[providerID],
		modelID:       modelID,
	}, nil
}

type wireTaggedModel struct {
	*scriptedModel
	wireProvider string
	modelID      string
}

func (m *wireTaggedModel) ModelID() string { return m.modelID }
func (m *wireTaggedModel) Info() llm.Info {
	info := m.scriptedModel.Info()
	info.Provider = m.wireProvider
	info.Model = m.modelID
	return info
}

func TestReasoningIncludeThoughtsAcrossProviders(t *testing.T) {
	newModel := func() *scriptedModel {
		return &scriptedModel{steps: []scriptedStep{{text: "ok"}}}
	}
	source := &providerReasoningSource{
		infos: []provider.Info{
			{
				ID:           "openai-prov",
				Name:         "OpenAI",
				DefaultModel: "gpt-6.2-astra",
				Models: []provider.ModelInfo{
					{ID: "gpt-6.2-astra", Name: "GPT-6.2 Astra", ReasoningLevels: []string{"low", "high", "xhigh"}},
					{ID: "custom-non-reasoning", Name: "Custom Plain"},
				},
			},
			{
				ID:           "google-prov",
				Name:         "Google",
				DefaultModel: "gemini-3.8-flash",
				Models: []provider.ModelInfo{
					// Omit ReasoningLevels to verify preset catalog fallback.
					{ID: "gemini-3.8-flash", Name: "Gemini 3.8 Flash"},
					{ID: "custom-non-reasoning", Name: "Custom Plain"},
				},
			},
			{
				ID:           "anthropic-prov",
				Name:         "Anthropic",
				DefaultModel: "claude-sonnet-5-5",
				Models: []provider.ModelInfo{
					{ID: "claude-sonnet-5-5", Name: "Claude Sonnet 5.5", ReasoningLevels: []string{"none", "low", "medium", "high"}},
				},
			},
			{
				ID:           "chat-prov",
				Name:         "OpenAI Chat",
				DefaultModel: "gpt-6.2-astra",
				Models: []provider.ModelInfo{
					{ID: "gpt-6.2-astra", Name: "GPT-6.2 Astra", ReasoningLevels: []string{"low", "high"}},
				},
			},
		},
		models: map[string]*scriptedModel{
			"openai-prov/gpt-6.2-astra":        newModel(),
			"openai-prov/custom-non-reasoning": newModel(),
			"google-prov/gemini-3.8-flash":     newModel(),
			"google-prov/custom-non-reasoning": newModel(),
			"anthropic-prov/claude-sonnet-5-5": newModel(),
			"chat-prov/gpt-6.2-astra":          newModel(),
		},
		wire: map[string]string{
			"openai-prov":    "openai",
			"google-prov":    "google",
			"anthropic-prov": "anthropic",
			"chat-prov":      "openai-completion",
		},
	}

	// Extra scripted steps for openai-prov/gpt-6.2-astra (default, xhigh) and anthropic-prov (default, medium, none).
	source.models["openai-prov/gpt-6.2-astra"].steps = []scriptedStep{{text: "1"}, {text: "2"}}
	source.models["anthropic-prov/claude-sonnet-5-5"].steps = []scriptedStep{{text: "1"}, {text: "2"}, {text: "3"}}

	svc, err := New(Config{
		Workspace:         t.TempDir(),
		Store:             newFakeStore(),
		Models:            source,
		DefaultAccessMode: AccessFull,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = svc.Close(context.Background()) })

	ctx := context.Background()
	runTurn := func(providerID, modelID string, level llm.ReasoningLevel) *llm.ReasoningConfig {
		t.Helper()
		thread, err := svc.CreateThread(ctx, CreateThreadInput{
			Provider:       providerID,
			Model:          modelID,
			ReasoningLevel: level,
		})
		if err != nil {
			t.Fatalf("CreateThread(%s/%s, %q): %v", providerID, modelID, level, err)
		}
		run, err := svc.StartMessage(ctx, thread.ID, "hello")
		if err != nil {
			t.Fatalf("StartMessage: %v", err)
		}
		reader := subscribe(t, svc, run.ID)
		reader.drain(t)
		reader.cancel()
		reqs := source.models[providerID+"/"+modelID].snapshotRequests()
		return reqs[len(reqs)-1].Reasoning
	}

	// Default effort on reasoning-capable OpenAI Responses requests IncludeThoughts: true without forcing a level.
	if got := runTurn("openai-prov", "gpt-6.2-astra", ""); got == nil || got.Level != "" || got.IncludeThoughts == nil || !*got.IncludeThoughts {
		t.Fatalf("openai default = %+v, want {Level:\"\", IncludeThoughts:true}", got)
	}
	// Explicit non-none effort sets Level and IncludeThoughts: true.
	if got := runTurn("openai-prov", "gpt-6.2-astra", llm.ReasoningLevel("xhigh")); got == nil || got.Level != "xhigh" || got.IncludeThoughts == nil || !*got.IncludeThoughts {
		t.Fatalf("openai xhigh = %+v, want {Level:xhigh, IncludeThoughts:true}", got)
	}
	// Default effort on reasoning-capable Google preset model requests IncludeThoughts: true.
	if got := runTurn("google-prov", "gemini-3.8-flash", ""); got == nil || got.Level != "" || got.IncludeThoughts == nil || !*got.IncludeThoughts {
		t.Fatalf("google preset default = %+v, want {Level:\"\", IncludeThoughts:true}", got)
	}
	// Non-reasoning models on OpenAI Responses and Google stay nil at default effort.
	if got := runTurn("openai-prov", "custom-non-reasoning", ""); got != nil {
		t.Fatalf("openai non-reasoning default = %+v, want nil", got)
	}
	if got := runTurn("google-prov", "custom-non-reasoning", ""); got != nil {
		t.Fatalf("google non-reasoning default = %+v, want nil", got)
	}
	// Anthropic stays nil at default effort (never forces thinking on), sets IncludeThoughts on explicit non-none, and omits it on none.
	if got := runTurn("anthropic-prov", "claude-sonnet-5-5", ""); got != nil {
		t.Fatalf("anthropic default = %+v, want nil", got)
	}
	if got := runTurn("anthropic-prov", "claude-sonnet-5-5", llm.ReasoningLevelMedium); got == nil || got.Level != llm.ReasoningLevelMedium || got.IncludeThoughts == nil || !*got.IncludeThoughts {
		t.Fatalf("anthropic medium = %+v, want {Level:medium, IncludeThoughts:true}", got)
	}
	if got := runTurn("anthropic-prov", "claude-sonnet-5-5", llm.ReasoningLevelNone); got == nil || got.Level != llm.ReasoningLevelNone || got.IncludeThoughts != nil {
		t.Fatalf("anthropic none = %+v, want {Level:none, IncludeThoughts:nil}", got)
	}
	// OpenAI Chat Completions stays nil at default effort.
	if got := runTurn("chat-prov", "gpt-6.2-astra", ""); got != nil {
		t.Fatalf("openai-completion default = %+v, want nil", got)
	}
}

type mutableReasoningSource struct {
	provider.ModelSource
	mu     sync.RWMutex
	levels []string
}

func (m *mutableReasoningSource) List() []provider.Info {
	infos := m.ModelSource.List()
	m.mu.RLock()
	levels := append([]string(nil), m.levels...)
	m.mu.RUnlock()
	for i := range infos {
		for j := range infos[i].Models {
			infos[i].Models[j].ReasoningLevels = levels
		}
	}
	return infos
}

func TestThreadReasoningFallsBackToDefaultWhenRemovedFromCatalog(t *testing.T) {
	model := &scriptedModel{steps: []scriptedStep{{text: "ok"}}}
	base := &fakeModels{
		info: provider.Info{
			ID:           "mock",
			Name:         "Mock",
			DefaultModel: "test-model",
			Models:       []provider.ModelInfo{{ID: "test-model", Name: "Test Model"}},
		},
		model: model,
	}
	source := &mutableReasoningSource{
		ModelSource: base,
		levels:      []string{"low", "high"},
	}
	svc, err := New(Config{
		Workspace: t.TempDir(),
		Store:     newFakeStore(),
		Models:    source,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = svc.Close(context.Background()) })

	ctx := context.Background()
	thread, err := svc.CreateThread(ctx, CreateThreadInput{ReasoningLevel: llm.ReasoningLevelLow})
	if err != nil {
		t.Fatalf("CreateThread: %v", err)
	}

	// Simulate another process removing "low" from the model's supported reasoning levels.
	source.mu.Lock()
	source.levels = []string{"high"}
	source.mu.Unlock()

	run, err := svc.StartMessage(ctx, thread.ID, "hello")
	if err != nil {
		t.Fatalf("StartMessage: %v", err)
	}
	reader := subscribe(t, svc, run.ID)
	reader.drain(t)
	reader.cancel()

	requests := model.snapshotRequests()
	if len(requests) != 1 {
		t.Fatalf("requests = %d, want 1", len(requests))
	}
	if requests[0].Reasoning != nil {
		t.Fatalf("expected unsupported stored reasoning level to fall back to default (nil), got %+v", requests[0].Reasoning)
	}
}

func TestForkThread(t *testing.T) {
	svc, _, _, _ := newTestService(t, AccessFull,
		scriptedStep{text: "source turn"},
		scriptedStep{text: "fork turn"},
	)
	ctx := context.Background()
	source, err := svc.CreateThread(ctx, CreateThreadInput{
		Cwd:               t.TempDir(),
		ReasoningLevel:    llm.ReasoningLevelLow,
		CollaborationMode: CollaborationPlan,
	})
	if err != nil {
		t.Fatalf("CreateThread: %v", err)
	}
	run, err := svc.StartMessage(ctx, source.ID, "start")
	if err != nil {
		t.Fatalf("StartMessage: %v", err)
	}
	reader := subscribe(t, svc, run.ID)
	reader.drain(t)
	reader.cancel()

	sourceDetail, err := svc.GetThread(ctx, source.ID)
	if err != nil {
		t.Fatalf("GetThread source: %v", err)
	}

	fork, err := svc.ForkThread(ctx, source.ID)
	if err != nil {
		t.Fatalf("ForkThread: %v", err)
	}
	if fork.ID == source.ID || fork.Title != sourceDetail.Thread.Title || fork.Cwd != sourceDetail.Thread.Cwd ||
		fork.ReasoningLevel != sourceDetail.Thread.ReasoningLevel ||
		fork.CollaborationMode != sourceDetail.Thread.CollaborationMode {
		t.Fatalf("fork = %+v, source = %+v", fork, sourceDetail.Thread)
	}
	forkDetail, err := svc.GetThread(ctx, fork.ID)
	if err != nil {
		t.Fatalf("GetThread fork: %v", err)
	}
	if len(forkDetail.Messages) != len(sourceDetail.Messages) {
		t.Fatalf("fork messages = %d, source = %d", len(forkDetail.Messages), len(sourceDetail.Messages))
	}
	for i := range sourceDetail.Messages {
		if forkDetail.Messages[i].ID == sourceDetail.Messages[i].ID {
			t.Fatalf("fork message %d reused the source ID", i)
		}
		if forkDetail.Messages[i].Text() != sourceDetail.Messages[i].Text() {
			t.Fatalf("fork message %d text = %q, want %q", i,
				forkDetail.Messages[i].Text(), sourceDetail.Messages[i].Text())
		}
	}

	forkRun, err := svc.StartMessage(ctx, fork.ID, "continue")
	if err != nil {
		t.Fatalf("StartMessage fork: %v", err)
	}
	reader = subscribe(t, svc, forkRun.ID)
	reader.drain(t)
	reader.cancel()

	sourceAfter, err := svc.GetThread(ctx, source.ID)
	if err != nil {
		t.Fatalf("GetThread source after fork turn: %v", err)
	}
	if len(sourceAfter.Messages) != len(sourceDetail.Messages) {
		t.Fatalf("source messages changed after fork turn: %d -> %d",
			len(sourceDetail.Messages), len(sourceAfter.Messages))
	}
}

func TestListThreadsFilteredNormalizesWorkspace(t *testing.T) {
	svc, store, _, workspace := newTestService(t, AccessAsk)
	ctx := context.Background()

	legacy := &Thread{
		ID:         "th_legacy",
		Title:      "Legacy",
		Provider:   "google",
		Model:      "test-model",
		AccessMode: AccessAsk,
		CreatedAt:  time.Now().UTC(),
		UpdatedAt:  time.Now().UTC(),
	}
	if err := store.CreateThread(ctx, legacy); err != nil {
		t.Fatalf("CreateThread legacy: %v", err)
	}

	dir := t.TempDir()
	modern, err := svc.CreateThread(ctx, CreateThreadInput{Cwd: dir})
	if err != nil {
		t.Fatalf("CreateThread modern: %v", err)
	}

	page, err := svc.ListThreadsFiltered(ctx, ThreadFilter{Cwd: workspace})
	if err != nil {
		t.Fatalf("ListThreadsFiltered workspace: %v", err)
	}
	if len(page.Threads) != 1 || page.Threads[0].ID != legacy.ID {
		t.Fatalf("workspace page = %+v, want the legacy thread", page.Threads)
	}
	if page.Threads[0].Cwd != workspace {
		t.Fatalf("legacy cwd = %q, want %q", page.Threads[0].Cwd, workspace)
	}

	wd, err := os.Getwd()
	if err != nil {
		t.Fatalf("Getwd: %v", err)
	}
	relative, err := filepath.Rel(wd, dir)
	if err != nil {
		t.Fatalf("Rel: %v", err)
	}
	page, err = svc.ListThreadsFiltered(ctx, ThreadFilter{Cwd: relative})
	if err != nil {
		t.Fatalf("ListThreadsFiltered relative: %v", err)
	}
	if len(page.Threads) != 1 || page.Threads[0].ID != modern.ID {
		t.Fatalf("relative page = %+v, want the modern thread", page.Threads)
	}

	dotThread, err := svc.CreateThread(ctx, CreateThreadInput{Cwd: "."})
	if err != nil {
		t.Fatalf("CreateThread dot: %v", err)
	}
	page, err = svc.ListThreadsFiltered(ctx, ThreadFilter{Cwd: "."})
	if err != nil {
		t.Fatalf("ListThreadsFiltered dot: %v", err)
	}
	if len(page.Threads) != 1 || page.Threads[0].ID != dotThread.ID {
		t.Fatalf("dot page = %+v, want the dot thread", page.Threads)
	}

	other := t.TempDir()
	page, err = svc.ListThreadsFiltered(ctx, ThreadFilter{Cwd: other})
	if err != nil {
		t.Fatalf("ListThreadsFiltered other: %v", err)
	}
	if len(page.Threads) != 0 {
		t.Fatalf("other page = %+v, want empty", page.Threads)
	}
}

func TestToolApprovalHookReplacesAccessMode(t *testing.T) {
	for _, testCase := range []struct {
		name  string
		allow bool
	}{
		{name: "allowed", allow: true},
		{name: "denied", allow: false},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			svc, _, _, workspace := newTestService(t, AccessFull,
				scriptedStep{
					toolCalls: []llm.ToolCall{{
						CallID: "call_1",
						Name:   "execute_command",
						Input:  json.RawMessage(`{"command":"touch hook-marker"}`),
					}},
				},
				scriptedStep{text: "The command finished."},
			)

			thread, err := svc.CreateThread(context.Background(), CreateThreadInput{})
			if err != nil {
				t.Fatalf("CreateThread: %v", err)
			}
			var requests []ToolApprovalRequest
			run, err := svc.StartMessageWith(context.Background(), thread.ID, StartMessageInput{
				Content: "run the command",
				Approval: func(_ context.Context, req ToolApprovalRequest) (ToolApprovalDecision, error) {
					requests = append(requests, req)
					if testCase.allow {
						return ToolApprovalDecision{Allow: true}, nil
					}
					return ToolApprovalDecision{Allow: false, Note: "transport said no"}, nil
				},
			})
			if err != nil {
				t.Fatalf("StartMessageWith: %v", err)
			}

			reader := subscribe(t, svc, run.ID)
			defer reader.cancel()
			events := reader.drain(t)
			for _, event := range events {
				if event.Type == EventApprovalRequired {
					t.Fatalf("approval hook still used the built-in approval channel: %+v", event)
				}
			}
			if len(requests) != 1 || requests[0].Name != "execute_command" ||
				requests[0].ToolCallID != "call_1" || !strings.Contains(requests[0].Arguments, "hook-marker") {
				t.Fatalf("approval hook requests = %+v", requests)
			}
			result := assertEvent(t, events, EventToolResult).Data.(ToolResultEvent)
			assertEvent(t, events, EventRunCompleted)

			_, statErr := os.Stat(filepath.Join(workspace, "hook-marker"))
			if testCase.allow {
				if statErr != nil {
					t.Fatalf("allowed command did not run: %v", statErr)
				}
				if result.Skipped || result.Error != "" {
					t.Fatalf("allowed tool result = %+v", result)
				}
			} else {
				if !os.IsNotExist(statErr) {
					t.Fatalf("denied command ran: %v", statErr)
				}
				if !result.Skipped || !strings.Contains(result.Error, "transport said no") {
					t.Fatalf("denied tool result = %+v", result)
				}
			}
		})
	}
}
