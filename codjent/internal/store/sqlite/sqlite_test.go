package sqlite

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ijaidev/gojent/codjent/internal/app"
	"github.com/ijaidev/gojent/compaction"
	"github.com/ijaidev/gojent/core/llm"
	"github.com/ijaidev/gojent/core/session"
)

func newTestStore(t *testing.T) (store *Store, path string) {
	t.Helper()
	path = filepath.Join(t.TempDir(), "codjent.db")
	var err error
	store, err = New(context.Background(), path)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	return store, path
}

func testThread() *app.Thread {
	now := time.Date(2026, 10, 21, 12, 0, 0, 123, time.UTC)
	return &app.Thread{
		ID:         "th_test",
		Title:      "Test thread",
		Provider:   "google",
		Model:      "gemini-3.8-flash",
		AccessMode: app.AccessAsk,
		CreatedAt:  now,
		UpdatedAt:  now,
	}
}

func TestThreadLifecycle(t *testing.T) {
	store, _ := newTestStore(t)
	ctx := context.Background()
	thread := testThread()

	if err := store.CreateThread(ctx, thread); err != nil {
		t.Fatalf("CreateThread: %v", err)
	}

	got, err := store.GetThread(ctx, thread.ID)
	if err != nil {
		t.Fatalf("GetThread: %v", err)
	}
	if got.ID != thread.ID || got.Title != thread.Title || got.Provider != thread.Provider || got.Model != thread.Model {
		t.Fatalf("GetThread = %+v, want %+v", got, thread)
	}
	if got.AccessMode != app.AccessAsk {
		t.Fatalf("AccessMode = %q, want %q", got.AccessMode, app.AccessAsk)
	}
	if !got.CreatedAt.Equal(thread.CreatedAt) {
		t.Fatalf("CreatedAt = %v, want %v", got.CreatedAt, thread.CreatedAt)
	}

	threads, err := store.ListThreads(ctx)
	if err != nil {
		t.Fatalf("ListThreads: %v", err)
	}
	if len(threads) != 1 || threads[0].ID != thread.ID {
		t.Fatalf("ListThreads = %+v", threads)
	}

	updated := time.Now().UTC()
	thread.Title = "Renamed"
	thread.AccessMode = app.AccessFull
	thread.AdditionalDirs = []string{"/workspace/extra"}
	thread.UpdatedAt = updated
	if err := store.UpdateThread(ctx, thread); err != nil {
		t.Fatalf("UpdateThread: %v", err)
	}
	got, err = store.GetThread(ctx, thread.ID)
	if err != nil {
		t.Fatalf("GetThread after update: %v", err)
	}
	if got.Title != "Renamed" || got.AccessMode != app.AccessFull {
		t.Fatalf("updated thread = %+v", got)
	}
	if len(got.AdditionalDirs) != 1 || got.AdditionalDirs[0] != "/workspace/extra" {
		t.Fatalf("updated additional dirs = %+v", got.AdditionalDirs)
	}

	if err := store.DeleteThread(ctx, thread.ID); err != nil {
		t.Fatalf("DeleteThread: %v", err)
	}
	if _, err := store.GetThread(ctx, thread.ID); !errors.Is(err, app.ErrThreadNotFound) {
		t.Fatalf("GetThread after delete error = %v, want ErrThreadNotFound", err)
	}
	threads, err = store.ListThreads(ctx)
	if err != nil {
		t.Fatalf("ListThreads after delete: %v", err)
	}
	if len(threads) != 0 {
		t.Fatalf("ListThreads after delete = %+v, want empty", threads)
	}
}

func TestMessageLifecycle(t *testing.T) {
	store, _ := newTestStore(t)
	ctx := context.Background()
	thread := testThread()
	if err := store.CreateThread(ctx, thread); err != nil {
		t.Fatalf("CreateThread: %v", err)
	}

	now := time.Now().UTC()
	user := &app.Message{
		ID:        "msg_user",
		ThreadID:  thread.ID,
		Payload:   llm.UserMessage("run the tests"),
		CreatedAt: now,
	}
	assistant := &app.Message{
		ID:       "msg_assistant",
		ThreadID: thread.ID,
		Payload: llm.AssistantMessageWithParts(
			llm.NewTextPart("I will run them."),
			llm.NewToolCallPart(llm.ToolCall{
				CallID: "call_1",
				Name:   "execute_command",
				Input:  json.RawMessage(`{"command":"go test ./..."}`),
			}),
		),
		CreatedAt: now.Add(time.Millisecond),
	}
	tool := &app.Message{
		ID:       "msg_tool",
		ThreadID: thread.ID,
		Payload: llm.ToolResultsMessage(llm.ToolResult{
			CallID:  "call_1",
			Name:    "execute_command",
			Status:  llm.ToolStatusCompleted,
			Content: []llm.Part{llm.NewTextPart("ok")},
		}),
		CreatedAt: now.Add(2 * time.Millisecond),
	}
	if err := store.AppendMessages(ctx, user, assistant, tool); err != nil {
		t.Fatalf("AppendMessages: %v", err)
	}

	messages, err := store.ListMessages(ctx, thread.ID)
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	if len(messages) != 3 {
		t.Fatalf("ListMessages len = %d, want 3", len(messages))
	}
	if messages[0].ID != user.ID || messages[1].ID != assistant.ID || messages[2].ID != tool.ID {
		t.Fatalf("message order = %q, %q, %q", messages[0].ID, messages[1].ID, messages[2].ID)
	}
	if got := messages[1].Text(); got != "I will run them." {
		t.Fatalf("assistant text = %q", got)
	}
	calls := messages[1].ToolCalls()
	if len(calls) != 1 || calls[0].Name != "execute_command" || calls[0].CallID != "call_1" {
		t.Fatalf("tool calls = %+v", calls)
	}
	results := messages[2].ToolResults()
	if len(results) != 1 || results[0].CallID != "call_1" || results[0].Name != "execute_command" {
		t.Fatalf("tool results = %+v", results)
	}

	if err := store.DeleteThread(ctx, thread.ID); err != nil {
		t.Fatalf("DeleteThread: %v", err)
	}
	messages, err = store.ListMessages(ctx, thread.ID)
	if err != nil {
		t.Fatalf("ListMessages after delete: %v", err)
	}
	if len(messages) != 0 {
		t.Fatalf("messages after cascade delete = %+v", messages)
	}
}

func TestReplaceMessagesAtomic(t *testing.T) {
	store, _ := newTestStore(t)
	ctx := context.Background()
	thread := testThread()
	if err := store.CreateThread(ctx, thread); err != nil {
		t.Fatalf("CreateThread: %v", err)
	}

	old := &app.Message{
		ID:        "msg_old",
		ThreadID:  thread.ID,
		Payload:   llm.UserMessage("old context"),
		CreatedAt: time.Now().UTC(),
	}
	if err := store.AppendMessages(ctx, old); err != nil {
		t.Fatalf("AppendMessages: %v", err)
	}

	summary := &app.Message{
		ID:        "msg_summary",
		ThreadID:  thread.ID,
		Payload:   llm.UserMessage("compacted summary"),
		CreatedAt: time.Now().UTC().Add(time.Second),
	}
	if err := store.ReplaceMessages(ctx, thread.ID, summary); err != nil {
		t.Fatalf("ReplaceMessages: %v", err)
	}
	messages, err := store.ListMessages(ctx, thread.ID)
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	if len(messages) != 1 || messages[0].ID != summary.ID || messages[0].Text() != "compacted summary" {
		t.Fatalf("messages after replace = %+v", messages)
	}

	// An invalid replacement rolls back the delete, leaving the summary.
	invalid := &app.Message{
		ID:       "msg_invalid",
		ThreadID: thread.ID,
		Payload:  llm.Message{Role: llm.RoleUser},
	}
	if err := store.ReplaceMessages(ctx, thread.ID, invalid); !errors.Is(err, app.ErrInvalidInput) {
		t.Fatalf("invalid ReplaceMessages error = %v", err)
	}
	messages, err = store.ListMessages(ctx, thread.ID)
	if err != nil {
		t.Fatalf("ListMessages after rollback: %v", err)
	}
	if len(messages) != 1 || messages[0].ID != summary.ID {
		t.Fatalf("messages after rolled-back replace = %+v", messages)
	}

	if err := store.ReplaceMessages(ctx, thread.ID); !errors.Is(err, app.ErrInvalidInput) {
		t.Fatalf("empty ReplaceMessages error = %v", err)
	}
	if err := store.ReplaceMessages(ctx, "missing", summary); !errors.Is(err, app.ErrThreadNotFound) {
		t.Fatalf("missing ReplaceMessages error = %v", err)
	}
	updated, err := store.GetThread(ctx, thread.ID)
	if err != nil {
		t.Fatalf("GetThread: %v", err)
	}
	if !updated.UpdatedAt.After(thread.UpdatedAt) {
		t.Fatalf("UpdatedAt = %v, want after %v", updated.UpdatedAt, thread.UpdatedAt)
	}
}

func TestMessageReplayStateRoundTrip(t *testing.T) {
	store, _ := newTestStore(t)
	ctx := context.Background()
	thread := testThread()
	if err := store.CreateThread(ctx, thread); err != nil {
		t.Fatalf("CreateThread: %v", err)
	}

	reasoning := llm.NewReasoningPart("considering")
	reasoning.Summary = []string{"first", "second"}
	if err := reasoning.Set("google", map[string]string{"thought_signature": "c2lnbmF0dXJl"}); err != nil {
		t.Fatalf("reasoning.Set: %v", err)
	}
	call := llm.NewToolCallPart(llm.ToolCall{
		ItemID: "item_1",
		CallID: "call_1",
		Name:   "lookup",
		Kind:   llm.ToolKindFunction,
		Input:  json.RawMessage(`{"query":"go"}`),
		Status: llm.ToolStatusCompleted,
	})
	if err := call.Set("openai", map[string]string{"item_id": "item_1"}); err != nil {
		t.Fatalf("call.Set: %v", err)
	}
	file := llm.FileFromBytes([]byte("image-bytes"), "image/png")
	file.Filename = "diagram.png"

	assistant := &app.Message{
		ID:       "msg_assistant",
		ThreadID: thread.ID,
		Payload: llm.Message{
			Role:    llm.RoleAssistant,
			Content: []llm.Part{reasoning, llm.NewTextPart("calling the tool"), call, file},
			Status:  llm.MessageStatusCompleted,
			Phase:   "final_answer",
		},
		CreatedAt: time.Now().UTC(),
	}

	success := llm.NewToolResultPart(llm.ToolResult{
		CallID:     "call_1",
		Name:       "lookup",
		Kind:       llm.ToolKindFunction,
		Status:     llm.ToolStatusCompleted,
		Content:    []llm.Part{llm.NewTextPart("found"), llm.FileFromURL("https://example.test/out.png", "image/png")},
		Structured: json.RawMessage(`{"count":1}`),
	})
	if err := success.Set("google", map[string]string{"function_response_id": "resp_1"}); err != nil {
		t.Fatalf("success.Set: %v", err)
	}
	missing := llm.NewToolResultPart(llm.ToolResult{
		CallID:        "call_2",
		Name:          "ask",
		Status:        llm.ToolStatusInputRequired,
		InputRequests: json.RawMessage(`{"prompt":"name"}`),
	})
	results := &app.Message{
		ID:        "msg_results",
		ThreadID:  thread.ID,
		Payload:   llm.Message{Role: llm.RoleUser, Content: []llm.Part{success, missing}},
		CreatedAt: time.Now().UTC(),
	}

	if err := store.AppendMessages(ctx, assistant, results); err != nil {
		t.Fatalf("AppendMessages: %v", err)
	}
	messages, err := store.ListMessages(ctx, thread.ID)
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	if len(messages) != 2 {
		t.Fatalf("messages = %+v", messages)
	}
	assertSamePayload(t, assistant, messages[0])
	assertSamePayload(t, results, messages[1])

	gotResults := messages[1].ToolResults()
	if len(gotResults) != 2 {
		t.Fatalf("tool results = %+v", gotResults)
	}
	if gotResults[0].Status != llm.ToolStatusCompleted ||
		string(gotResults[0].Structured) != `{"count":1}` {
		t.Fatalf("structured result = %+v", gotResults[0])
	}
	if gotResults[1].Status != llm.ToolStatusInputRequired ||
		string(gotResults[1].InputRequests) != `{"prompt":"name"}` {
		t.Fatalf("input-required result = %+v", gotResults[1])
	}
	var signature map[string]string
	if err := messages[0].Payload.Content[0].Meta().Get("google", &signature); err != nil {
		t.Fatalf("read reasoning metadata: %v", err)
	}
	if signature["thought_signature"] != "c2lnbmF0dXJl" {
		t.Fatalf("reasoning metadata = %+v", signature)
	}
}

func TestListMessagesRejectsUnknownFormatVersion(t *testing.T) {
	current, err := llm.MarshalMessage(llm.UserMessage("current"))
	if err != nil {
		t.Fatalf("MarshalMessage: %v", err)
	}
	legacy, err := json.Marshal(llm.UserMessage("legacy"))
	if err != nil {
		t.Fatalf("marshal legacy message: %v", err)
	}

	cases := []struct {
		name          string
		columnVersion int
		payload       string
	}{
		{name: "column", columnVersion: llm.FormatVersion + 1, payload: string(current)},
		{name: "payload", columnVersion: llm.FormatVersion, payload: string(legacy)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store, _ := newTestStore(t)
			ctx := context.Background()
			thread := testThread()
			if err := store.CreateThread(ctx, thread); err != nil {
				t.Fatalf("CreateThread: %v", err)
			}
			if _, err := store.db.ExecContext(ctx, `
				INSERT INTO messages (id, thread_id, format_version, message, created_at)
				VALUES (?, ?, ?, ?, ?)`,
				"msg_old", thread.ID, tc.columnVersion, tc.payload,
				formatTime(time.Now().UTC()),
			); err != nil {
				t.Fatalf("insert legacy message: %v", err)
			}

			_, err := store.ListMessages(ctx, thread.ID)
			if !errors.Is(err, llm.ErrUnsupportedFormatVersion) {
				t.Fatalf("ListMessages error = %v, want %v", err, llm.ErrUnsupportedFormatVersion)
			}
		})
	}
}

func assertSamePayload(t *testing.T, want, got *app.Message) {
	t.Helper()
	wantJSON, err := llm.MarshalMessage(want.Payload)
	if err != nil {
		t.Fatalf("marshal want payload: %v", err)
	}
	gotJSON, err := llm.MarshalMessage(got.Payload)
	if err != nil {
		t.Fatalf("marshal got payload: %v", err)
	}
	if !bytes.Equal(wantJSON, gotJSON) {
		t.Fatalf("payload mismatch:\nwant %s\n got %s", wantJSON, gotJSON)
	}
}

func TestNotFound(t *testing.T) {
	store, _ := newTestStore(t)
	ctx := context.Background()

	if _, err := store.GetThread(ctx, "missing"); !errors.Is(err, app.ErrThreadNotFound) {
		t.Fatalf("GetThread error = %v", err)
	}
	thread := testThread()
	if err := store.UpdateThread(ctx, thread); !errors.Is(err, app.ErrThreadNotFound) {
		t.Fatalf("UpdateThread error = %v", err)
	}
	if err := store.DeleteThread(ctx, "missing"); !errors.Is(err, app.ErrThreadNotFound) {
		t.Fatalf("DeleteThread error = %v", err)
	}
	err := store.AppendMessages(ctx, &app.Message{
		ID:       "msg_missing",
		ThreadID: "missing",
		Payload:  llm.UserMessage("hello"),
	})
	if !errors.Is(err, app.ErrThreadNotFound) {
		t.Fatalf("AppendMessages error = %v", err)
	}
	if err := store.AppendMessages(ctx, nil); !errors.Is(err, app.ErrInvalidInput) {
		t.Fatalf("AppendMessages nil error = %v", err)
	}
}

func TestPersistenceAcrossReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "codjent.db")
	ctx := context.Background()

	store, err := New(ctx, path)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	thread := testThread()
	if err := store.CreateThread(ctx, thread); err != nil {
		t.Fatalf("CreateThread: %v", err)
	}
	if err := store.AppendMessages(ctx, &app.Message{
		ID:        "msg_1",
		ThreadID:  thread.ID,
		Payload:   llm.UserMessage("persist me"),
		CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("AppendMessages: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	reopened, err := New(ctx, path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = reopened.Close() }()

	got, err := reopened.GetThread(ctx, thread.ID)
	if err != nil {
		t.Fatalf("GetThread after reopen: %v", err)
	}
	if got.Title != thread.Title {
		t.Fatalf("thread title = %q", got.Title)
	}
	messages, err := reopened.ListMessages(ctx, thread.ID)
	if err != nil {
		t.Fatalf("ListMessages after reopen: %v", err)
	}
	if len(messages) != 1 || messages[0].Text() != "persist me" {
		t.Fatalf("messages after reopen = %+v", messages)
	}
}

func TestDatabaseFilePermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX permissions")
	}
	store, path := newTestStore(t)
	_ = store
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("database mode = %o, want 600", perm)
	}
}

func TestNewRejectsLegacySchema(t *testing.T) {
	path := filepath.Join(t.TempDir(), "codjent.db")
	db, err := sql.Open("sqlite", dataSourceName(path, false))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	_, err = db.Exec(`
		CREATE TABLE messages (
			seq INTEGER PRIMARY KEY AUTOINCREMENT,
			id TEXT NOT NULL UNIQUE,
			thread_id TEXT NOT NULL,
			role TEXT NOT NULL,
			content TEXT NOT NULL DEFAULT '[]',
			created_at TEXT NOT NULL
		)`)
	if err != nil {
		t.Fatalf("create legacy table: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	store, err := New(context.Background(), path)
	if err == nil {
		_ = store.Close()
		t.Fatal("New accepted a v1 database")
	}
	if !strings.Contains(err.Error(), "v1 message layout") {
		t.Fatalf("error = %v, want a v1 layout message", err)
	}
	if !strings.Contains(err.Error(), path) {
		t.Fatalf("error = %v, want the database path", err)
	}
}

func TestMigrationAddsPerThreadColumnsInPlace(t *testing.T) {
	path := filepath.Join(t.TempDir(), "codjent.db")
	legacySchema := `
CREATE TABLE threads (
    id TEXT PRIMARY KEY,
    title TEXT NOT NULL,
    provider TEXT NOT NULL,
    model TEXT NOT NULL,
    access_mode TEXT NOT NULL,
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);
CREATE TABLE messages (
    seq INTEGER PRIMARY KEY AUTOINCREMENT,
    id TEXT NOT NULL UNIQUE,
    thread_id TEXT NOT NULL REFERENCES threads(id) ON DELETE CASCADE,
    format_version INTEGER NOT NULL,
    message TEXT NOT NULL,
    created_at TEXT NOT NULL
);
CREATE TABLE providers (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL,
    format TEXT NOT NULL,
    base_url TEXT NOT NULL DEFAULT '',
    default_model TEXT NOT NULL DEFAULT '',
    api_key TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);`

	db, err := sql.Open("sqlite", dataSourceName(path, false))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if _, err := db.Exec(legacySchema); err != nil {
		t.Fatalf("create legacy schema: %v", err)
	}
	now := time.Date(2026, 11, 1, 12, 0, 0, 123456789, time.UTC)
	if _, err := db.Exec(`
		INSERT INTO threads (id, title, provider, model, access_mode, created_at, updated_at)
		VALUES ('th_legacy', 'Legacy thread', 'google', 'gemini-3.8-flash', 'ask', ?, ?)`,
		formatTime(now), formatTime(now),
	); err != nil {
		t.Fatalf("insert legacy thread: %v", err)
	}
	payload, err := llm.MarshalMessage(llm.UserMessage("before acp"))
	if err != nil {
		t.Fatalf("marshal message: %v", err)
	}
	if _, err := db.Exec(`
		INSERT INTO messages (id, thread_id, format_version, message, created_at)
		VALUES ('msg_legacy', 'th_legacy', ?, ?, ?)`,
		llm.FormatVersion, string(payload), formatTime(now),
	); err != nil {
		t.Fatalf("insert legacy message: %v", err)
	}
	if _, err := db.Exec(`
		INSERT INTO providers (id, name, format, default_model, created_at, updated_at)
		VALUES ('google', 'Google', 'google', 'gemini-3.8-flash', ?, ?)`,
		formatTime(now), formatTime(now),
	); err != nil {
		t.Fatalf("insert legacy provider: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close raw database: %v", err)
	}

	store, err := New(context.Background(), path)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx := context.Background()

	thread, err := store.GetThread(ctx, "th_legacy")
	if err != nil {
		t.Fatalf("GetThread: %v", err)
	}
	if thread.Title != "Legacy thread" || thread.Provider != "google" || thread.Model != "gemini-3.8-flash" ||
		thread.AccessMode != app.AccessAsk {
		t.Fatalf("legacy thread = %+v", thread)
	}
	if thread.Cwd != "" || thread.ReasoningLevel != "" || thread.CollaborationMode != app.CollaborationDefault {
		t.Fatalf("legacy thread ACP defaults = cwd %q, reasoning %q, mode %q",
			thread.Cwd, thread.ReasoningLevel, thread.CollaborationMode)
	}
	if len(thread.AdditionalDirs) != 0 {
		t.Fatalf("legacy additional dirs = %+v", thread.AdditionalDirs)
	}
	messages, err := store.ListMessages(ctx, "th_legacy")
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	if len(messages) != 1 || messages[0].Text() != "before acp" {
		t.Fatalf("legacy messages = %+v", messages)
	}
	providers, err := store.ListProviderConfigs(ctx)
	if err != nil {
		t.Fatalf("ListProviderConfigs: %v", err)
	}
	if len(providers) != 1 || providers[0].ID != "google" || providers[0].DefaultModel != "gemini-3.8-flash" {
		t.Fatalf("legacy providers = %+v", providers)
	}

	newThread := testThread()
	newThread.ID = "th_new"
	newThread.Cwd = "/workspace/new"
	newThread.ReasoningLevel = llm.ReasoningLevelHigh
	newThread.CollaborationMode = app.CollaborationPlan
	if err := store.CreateThread(ctx, newThread); err != nil {
		t.Fatalf("CreateThread after migration: %v", err)
	}
	gotNew, err := store.GetThread(ctx, newThread.ID)
	if err != nil {
		t.Fatalf("GetThread after migration: %v", err)
	}
	if gotNew.Cwd != newThread.Cwd || gotNew.ReasoningLevel != newThread.ReasoningLevel ||
		gotNew.CollaborationMode != newThread.CollaborationMode {
		t.Fatalf("new thread metadata = %+v", gotNew)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	reopened, err := New(ctx, path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = reopened.Close() }()
	if _, err := reopened.GetThread(ctx, "th_legacy"); err != nil {
		t.Fatalf("GetThread after reopen: %v", err)
	}
	if _, err := reopened.GetThread(ctx, newThread.ID); err != nil {
		t.Fatalf("GetThread new after reopen: %v", err)
	}
}

func TestListThreadsFilteredPagination(t *testing.T) {
	store, _ := newTestStore(t)
	ctx := context.Background()
	base := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	for i := 0; i < 5; i++ {
		thread := testThread()
		thread.ID = fmt.Sprintf("th_%d", i)
		thread.Title = fmt.Sprintf("Thread %d", i)
		if i%2 == 0 {
			thread.Cwd = "/work/a"
		} else {
			thread.Cwd = "/work/b"
		}
		thread.CreatedAt = base.Add(time.Duration(i) * time.Minute)
		thread.UpdatedAt = thread.CreatedAt
		if err := store.CreateThread(ctx, thread); err != nil {
			t.Fatalf("CreateThread %d: %v", i, err)
		}
	}

	page, err := store.ListThreadsFiltered(ctx, app.ThreadFilter{Cwd: "/work/a", Limit: 2})
	if err != nil {
		t.Fatalf("ListThreadsFiltered page 1: %v", err)
	}
	if len(page.Threads) != 2 || page.Threads[0].ID != "th_4" || page.Threads[1].ID != "th_2" {
		t.Fatalf("page 1 = %+v", page.Threads)
	}
	if page.Next == nil || !page.Next.UpdatedAt.Equal(base.Add(2*time.Minute)) || page.Next.ID != "th_2" {
		t.Fatalf("page 1 next = %+v", page.Next)
	}

	page2, err := store.ListThreadsFiltered(ctx, app.ThreadFilter{Cwd: "/work/a", Limit: 2, After: page.Next})
	if err != nil {
		t.Fatalf("ListThreadsFiltered page 2: %v", err)
	}
	if len(page2.Threads) != 1 || page2.Threads[0].ID != "th_0" {
		t.Fatalf("page 2 = %+v", page2.Threads)
	}
	if page2.Next != nil {
		t.Fatalf("page 2 next = %+v, want nil", page2.Next)
	}

	all, err := store.ListThreadsFiltered(ctx, app.ThreadFilter{})
	if err != nil {
		t.Fatalf("ListThreadsFiltered all: %v", err)
	}
	if len(all.Threads) != 5 {
		t.Fatalf("all threads = %d, want 5", len(all.Threads))
	}
	for i, want := range []string{"th_4", "th_3", "th_2", "th_1", "th_0"} {
		if all.Threads[i].ID != want {
			t.Fatalf("all threads[%d] = %q, want %q", i, all.Threads[i].ID, want)
		}
	}

	if _, err := store.ListThreadsFiltered(ctx, app.ThreadFilter{
		After: &app.ThreadCursor{ID: "th_4"},
	}); !errors.Is(err, app.ErrInvalidInput) {
		t.Fatalf("incomplete cursor error = %v, want ErrInvalidInput", err)
	}
}

func TestCloneThreadCopiesMessages(t *testing.T) {
	store, _ := newTestStore(t)
	ctx := context.Background()
	source := testThread()
	source.Cwd = "/work/source"
	source.ReasoningLevel = llm.ReasoningLevelMedium
	source.CollaborationMode = app.CollaborationPlan
	if err := store.CreateThread(ctx, source); err != nil {
		t.Fatalf("CreateThread: %v", err)
	}
	now := time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)
	user := &app.Message{
		ID:        "msg_user",
		ThreadID:  source.ID,
		Payload:   llm.UserMessage("fork me"),
		CreatedAt: now,
	}
	assistant := &app.Message{
		ID:        "msg_assistant",
		ThreadID:  source.ID,
		Payload:   llm.AssistantMessage("forked"),
		CreatedAt: now.Add(time.Millisecond),
	}
	if err := store.AppendMessages(ctx, user, assistant); err != nil {
		t.Fatalf("AppendMessages: %v", err)
	}

	clone := *source
	clone.ID = "th_clone"
	clone.Title = "Fork"
	clone.CreatedAt = now.Add(time.Hour)
	clone.UpdatedAt = clone.CreatedAt
	if err := store.CloneThread(ctx, source.ID, &clone); err != nil {
		t.Fatalf("CloneThread: %v", err)
	}

	got, err := store.GetThread(ctx, clone.ID)
	if err != nil {
		t.Fatalf("GetThread clone: %v", err)
	}
	if got.Title != "Fork" || got.Cwd != source.Cwd ||
		got.ReasoningLevel != source.ReasoningLevel || got.CollaborationMode != source.CollaborationMode {
		t.Fatalf("clone = %+v", got)
	}

	sourceMessages, err := store.ListMessages(ctx, source.ID)
	if err != nil {
		t.Fatalf("ListMessages source: %v", err)
	}
	cloneMessages, err := store.ListMessages(ctx, clone.ID)
	if err != nil {
		t.Fatalf("ListMessages clone: %v", err)
	}
	if len(cloneMessages) != len(sourceMessages) {
		t.Fatalf("clone messages = %d, want %d", len(cloneMessages), len(sourceMessages))
	}
	for i := range sourceMessages {
		if cloneMessages[i].ID == sourceMessages[i].ID {
			t.Fatalf("message %d kept the source ID %q", i, sourceMessages[i].ID)
		}
		assertSamePayload(t, sourceMessages[i], cloneMessages[i])
	}

	extra := &app.Message{
		ID:        "msg_clone_extra",
		ThreadID:  clone.ID,
		Payload:   llm.UserMessage("independent turn"),
		CreatedAt: now.Add(2 * time.Hour),
	}
	if err := store.AppendMessages(ctx, extra); err != nil {
		t.Fatalf("AppendMessages clone: %v", err)
	}
	sourceMessages, err = store.ListMessages(ctx, source.ID)
	if err != nil {
		t.Fatalf("ListMessages source after clone append: %v", err)
	}
	if len(sourceMessages) != 2 {
		t.Fatalf("source messages after clone append = %d, want 2", len(sourceMessages))
	}

	missing := *source
	missing.ID = "th_missing_clone"
	if err := store.CloneThread(ctx, "missing", &missing); !errors.Is(err, app.ErrThreadNotFound) {
		t.Fatalf("CloneThread missing source error = %v, want ErrThreadNotFound", err)
	}
}

func TestListThreadsFilteredIncludesUnassignedLegacyRows(t *testing.T) {
	store, _ := newTestStore(t)
	ctx := context.Background()
	base := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)

	legacy := testThread()
	legacy.ID = "th_legacy"
	legacy.Cwd = ""
	legacy.CreatedAt = base
	legacy.UpdatedAt = base
	if err := store.CreateThread(ctx, legacy); err != nil {
		t.Fatalf("CreateThread legacy: %v", err)
	}
	modern := testThread()
	modern.ID = "th_modern"
	modern.Cwd = "/work/a"
	modern.CreatedAt = base.Add(time.Minute)
	modern.UpdatedAt = modern.CreatedAt
	if err := store.CreateThread(ctx, modern); err != nil {
		t.Fatalf("CreateThread modern: %v", err)
	}

	page, err := store.ListThreadsFiltered(ctx, app.ThreadFilter{Cwd: "/work/a"})
	if err != nil {
		t.Fatalf("ListThreadsFiltered assigned: %v", err)
	}
	if len(page.Threads) != 1 || page.Threads[0].ID != modern.ID {
		t.Fatalf("assigned page = %+v, want only the modern thread", page.Threads)
	}

	page, err = store.ListThreadsFiltered(ctx, app.ThreadFilter{Cwd: "/work/a", IncludeUnassigned: true})
	if err != nil {
		t.Fatalf("ListThreadsFiltered unassigned: %v", err)
	}
	if len(page.Threads) != 2 || page.Threads[0].ID != modern.ID || page.Threads[1].ID != legacy.ID {
		t.Fatalf("unassigned page = %+v, want modern then legacy", page.Threads)
	}
}

func TestConcurrentOpenMigratesLegacySchema(t *testing.T) {
	path := filepath.Join(t.TempDir(), "codjent.db")
	db, err := sql.Open("sqlite", dataSourceName(path, false))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if _, err := db.Exec(`
		CREATE TABLE threads (
			id TEXT PRIMARY KEY,
			title TEXT NOT NULL,
			provider TEXT NOT NULL,
			model TEXT NOT NULL,
			access_mode TEXT NOT NULL,
			created_at TEXT NOT NULL,
			updated_at TEXT NOT NULL
		)`); err != nil {
		t.Fatalf("create legacy threads table: %v", err)
	}
	now := formatTime(time.Now().UTC())
	if _, err := db.Exec(`
		INSERT INTO threads (id, title, provider, model, access_mode, created_at, updated_at)
		VALUES ('th_legacy', 'Legacy', 'google', 'gemini-3.8-flash', 'ask', ?, ?)`,
		now, now,
	); err != nil {
		t.Fatalf("insert legacy thread: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close raw database: %v", err)
	}

	const workers = 8
	errs := make(chan error, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			store, err := New(context.Background(), path)
			if err != nil {
				errs <- err
				return
			}
			errs <- store.Close()
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent New: %v", err)
		}
	}

	store, err := New(context.Background(), path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = store.Close() }()
	thread, err := store.GetThread(context.Background(), "th_legacy")
	if err != nil {
		t.Fatalf("GetThread: %v", err)
	}
	if thread.Cwd != "" || thread.CollaborationMode != app.CollaborationDefault {
		t.Fatalf("legacy thread after concurrent migration = %+v", thread)
	}
}

func TestSubagentLineageMigrationListingAndCascadingDelete(t *testing.T) {
	path := filepath.Join(t.TempDir(), "codjent.db")
	// Legacy pre-subagent database that already has ACP columns but lacks
	// parent_thread_id / subagent_* columns.
	legacySchema := `
CREATE TABLE threads (
    id TEXT PRIMARY KEY,
    title TEXT NOT NULL,
    provider TEXT NOT NULL,
    model TEXT NOT NULL,
    access_mode TEXT NOT NULL,
    cwd TEXT NOT NULL DEFAULT '',
    additional_dirs TEXT NOT NULL DEFAULT '',
    reasoning_level TEXT NOT NULL DEFAULT '',
    collaboration_mode TEXT NOT NULL DEFAULT 'default',
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);
CREATE TABLE messages (
    seq INTEGER PRIMARY KEY AUTOINCREMENT,
    id TEXT NOT NULL UNIQUE,
    thread_id TEXT NOT NULL REFERENCES threads(id) ON DELETE CASCADE,
    format_version INTEGER NOT NULL,
    message TEXT NOT NULL,
    created_at TEXT NOT NULL
);`

	db, err := sql.Open("sqlite", dataSourceName(path, false))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if _, err := db.Exec(legacySchema); err != nil {
		t.Fatalf("create legacy schema: %v", err)
	}
	base := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	if _, err := db.Exec(`
		INSERT INTO threads (id, title, provider, model, access_mode, cwd, created_at, updated_at)
		VALUES ('th_root', 'Root Thread', 'mock', 'mock-1', 'ask', '/work/root', ?, ?)`,
		formatTime(base), formatTime(base),
	); err != nil {
		t.Fatalf("insert root thread: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close raw db: %v", err)
	}

	ctx := context.Background()
	store, err := New(ctx, path)
	if err != nil {
		t.Fatalf("New first open: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("Close first open: %v", err)
	}

	// Idempotent reopen must succeed without migration/index errors.
	store, err = New(ctx, path)
	if err != nil {
		t.Fatalf("New second open: %v", err)
	}
	defer func() { _ = store.Close() }()

	root, err := store.GetThread(ctx, "th_root")
	if err != nil {
		t.Fatalf("GetThread root: %v", err)
	}
	if root.Title != "Root Thread" || root.ParentThreadID != "" || root.SubagentProfile != "" {
		t.Fatalf("migrated root = %+v", root)
	}

	child := &app.Thread{
		ID:                  "th_child",
		Title:               "Child Worker",
		Provider:            "mock",
		Model:               "mock-1",
		AccessMode:          app.AccessAsk,
		Cwd:                 "/work/root",
		CollaborationMode:   app.CollaborationDefault,
		ParentThreadID:      "th_root",
		SubagentProfile:     "worker",
		SubagentDescription: "Implement feature",
		SubagentBranch:      "gojent-subagent/sub_1",
		CreatedAt:           base.Add(time.Minute),
		UpdatedAt:           base.Add(time.Minute),
	}
	if err := store.CreateThread(ctx, child); err != nil {
		t.Fatalf("CreateThread child: %v", err)
	}

	grandchild := &app.Thread{
		ID:                  "th_grandchild",
		Title:               "Grandchild Explorer",
		Provider:            "mock",
		Model:               "mock-1",
		AccessMode:          app.AccessAsk,
		Cwd:                 "/work/root",
		CollaborationMode:   app.CollaborationDefault,
		ParentThreadID:      "th_child",
		SubagentProfile:     "explorer",
		SubagentDescription: "Inspect helpers",
		CreatedAt:           base.Add(2 * time.Minute),
		UpdatedAt:           base.Add(2 * time.Minute),
	}
	if err := store.CreateThread(ctx, grandchild); err != nil {
		t.Fatalf("CreateThread grandchild: %v", err)
	}

	for _, pair := range []struct {
		msgID    string
		threadID string
		text     string
	}{
		{"msg_root", "th_root", "root msg"},
		{"msg_child", "th_child", "child msg"},
		{"msg_grandchild", "th_grandchild", "grandchild msg"},
	} {
		if err := store.AppendMessages(ctx, &app.Message{
			ID:        pair.msgID,
			ThreadID:  pair.threadID,
			Payload:   llm.UserMessage(pair.text),
			CreatedAt: base,
		}); err != nil {
			t.Fatalf("AppendMessages %s: %v", pair.msgID, err)
		}
	}

	gotChild, err := store.GetThread(ctx, "th_child")
	if err != nil {
		t.Fatalf("GetThread child: %v", err)
	}
	if gotChild.ParentThreadID != "th_root" || gotChild.SubagentProfile != "worker" ||
		gotChild.SubagentDescription != "Implement feature" || gotChild.SubagentBranch != "gojent-subagent/sub_1" {
		t.Fatalf("gotChild lineage = %+v", gotChild)
	}

	// Default ListThreads and ListThreadsFiltered omit child threads.
	listed, err := store.ListThreads(ctx)
	if err != nil {
		t.Fatalf("ListThreads: %v", err)
	}
	if len(listed) != 1 || listed[0].ID != "th_root" {
		t.Fatalf("ListThreads = %+v, want only th_root", listed)
	}

	filteredDefault, err := store.ListThreadsFiltered(ctx, app.ThreadFilter{})
	if err != nil {
		t.Fatalf("ListThreadsFiltered default: %v", err)
	}
	if len(filteredDefault.Threads) != 1 || filteredDefault.Threads[0].ID != "th_root" {
		t.Fatalf("ListThreadsFiltered default = %+v, want only th_root", filteredDefault.Threads)
	}

	// IncludeChildren finds root, child, and grandchild.
	allPage, err := store.ListThreadsFiltered(ctx, app.ThreadFilter{IncludeChildren: true})
	if err != nil {
		t.Fatalf("ListThreadsFiltered IncludeChildren: %v", err)
	}
	if len(allPage.Threads) != 3 {
		t.Fatalf("IncludeChildren len = %d, want 3", len(allPage.Threads))
	}

	// ParentThreadID returns direct children only.
	childrenOfRoot, err := store.ListThreadsFiltered(ctx, app.ThreadFilter{ParentThreadID: "th_root"})
	if err != nil {
		t.Fatalf("ListThreadsFiltered ParentThreadID: %v", err)
	}
	if len(childrenOfRoot.Threads) != 1 || childrenOfRoot.Threads[0].ID != "th_child" {
		t.Fatalf("ParentThreadID=th_root = %+v, want [th_child]", childrenOfRoot.Threads)
	}

	// Cascade delete on root removes root, child, grandchild, and all messages.
	if err := store.DeleteThread(ctx, "th_root"); err != nil {
		t.Fatalf("DeleteThread root: %v", err)
	}
	for _, id := range []string{"th_root", "th_child", "th_grandchild"} {
		if _, err := store.GetThread(ctx, id); !errors.Is(err, app.ErrThreadNotFound) {
			t.Fatalf("GetThread(%q) after cascade delete = %v, want ErrThreadNotFound", id, err)
		}
		msgs, err := store.ListMessages(ctx, id)
		if err != nil {
			t.Fatalf("ListMessages(%q) after delete: %v", id, err)
		}
		if len(msgs) != 0 {
			t.Fatalf("ListMessages(%q) after delete = %d, want 0", id, len(msgs))
		}
	}
	if err := store.DeleteThread(ctx, "th_root"); !errors.Is(err, app.ErrThreadNotFound) {
		t.Fatalf("DeleteThread missing = %v, want ErrThreadNotFound", err)
	}
}

func TestCreateThreadFailsClosedWhenParentMissing(t *testing.T) {
	store, _ := newTestStore(t)
	ctx := context.Background()
	now := time.Now().UTC()

	orphan := &app.Thread{
		ID:             "th_orphan",
		Title:          "Orphan child",
		Provider:       "google",
		Model:          "gemini-3.8-flash",
		AccessMode:     app.AccessAsk,
		ParentThreadID: "th_deleted_parent",
		CreatedAt:      now,
		UpdatedAt:      now,
	}
	if err := store.CreateThread(ctx, orphan); !errors.Is(err, app.ErrThreadNotFound) {
		t.Fatalf("CreateThread missing parent = %v, want ErrThreadNotFound", err)
	}
	if _, err := store.GetThread(ctx, orphan.ID); !errors.Is(err, app.ErrThreadNotFound) {
		t.Fatalf("orphan thread was persisted despite missing parent: %v", err)
	}
}

func TestCompactionCheckpointsLifecycleAndMigration(t *testing.T) {
	ctx := context.Background()
	store, dbPath := newTestStore(t)

	// Simulate reopening an older database that lacks compaction_checkpoints,
	// verifying idempotent migration across repeated New calls.
	if _, err := store.db.ExecContext(ctx, `DROP TABLE compaction_checkpoints`); err != nil {
		t.Fatalf("DROP TABLE compaction_checkpoints: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("Close before migrate: %v", err)
	}

	migrated1, err := New(ctx, dbPath)
	if err != nil {
		t.Fatalf("New (migration 1): %v", err)
	}
	if err := migrated1.Close(); err != nil {
		t.Fatalf("Close migrated1: %v", err)
	}
	store, err = New(ctx, dbPath)
	if err != nil {
		t.Fatalf("New (migration 2): %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	thread := testThread()
	if err := store.CreateThread(ctx, thread); err != nil {
		t.Fatalf("CreateThread: %v", err)
	}
	sess := session.Session{ID: thread.ID}

	if _, ok, err := store.LoadCheckpoint(ctx, sess); err != nil || ok {
		t.Fatalf("initial LoadCheckpoint = (_, %v, %v), want (_, false, nil)", ok, err)
	}

	rawMsgs := []*app.Message{
		{ID: "msg_1", ThreadID: thread.ID, Payload: llm.UserMessage("u1"), CreatedAt: time.Now().UTC()},
		{ID: "msg_2", ThreadID: thread.ID, Payload: llm.AssistantMessage("a1"), CreatedAt: time.Now().UTC()},
	}
	if err := store.AppendMessages(ctx, rawMsgs...); err != nil {
		t.Fatalf("AppendMessages: %v", err)
	}

	call := llm.NewToolCallPart(llm.ToolCall{
		CallID: "call_1",
		Name:   "read_file",
		Input:  json.RawMessage(`{"path":"go.mod"}`),
	})
	if err := call.Set("openai", map[string]string{"item_id": "fc_1"}); err != nil {
		t.Fatalf("call.Set: %v", err)
	}
	cp := compaction.Checkpoint{
		Offset:     2,
		PrefixHash: "abc123",
		Messages: []llm.Message{
			llm.UserMessage("Summary of earlier turns"),
			llm.AssistantMessageWithParts(call),
			llm.ToolResultsMessage(llm.ToolResult{
				CallID:  "call_1",
				Name:    "read_file",
				Status:  llm.ToolStatusCompleted,
				Content: []llm.Part{llm.NewTextPart("[pruned tool output: read_file (1200 bytes)]")},
			}),
		},
	}
	if err := store.SaveCheckpoint(ctx, sess, cp); err != nil {
		t.Fatalf("SaveCheckpoint: %v", err)
	}

	loaded, ok, err := store.LoadCheckpoint(ctx, sess)
	if err != nil || !ok {
		t.Fatalf("LoadCheckpoint = (%+v, %v, %v), want ok=true", loaded, ok, err)
	}
	if loaded.Offset != 2 || loaded.PrefixHash != "abc123" || len(loaded.Messages) != 3 {
		t.Fatalf("loaded checkpoint = %+v", loaded)
	}
	var itemMeta map[string]string
	loadedCall := loaded.Messages[1].Content[0].(*llm.ToolCallPart)
	if err := loadedCall.Get("openai", &itemMeta); err != nil || itemMeta["item_id"] != "fc_1" {
		t.Fatalf("loaded call metadata = %v (err=%v), want item_id=fc_1", itemMeta, err)
	}

	// Raw messages remain completely intact.
	listed, err := store.ListMessages(ctx, thread.ID)
	if err != nil || len(listed) != 2 {
		t.Fatalf("ListMessages = (%d, %v), want (2, nil)", len(listed), err)
	}

	// Validation fails closed and leaves existing checkpoint untouched.
	var typedNilText *llm.TextPart
	for _, bad := range []compaction.Checkpoint{
		{Offset: 0, Messages: []llm.Message{llm.UserMessage("x")}},
		{Offset: 1, Messages: nil},
		{Offset: 1, Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.Part{typedNilText}}}},
		{Offset: 1, Messages: []llm.Message{llm.AssistantMessageWithParts(call)}},
	} {
		if err := store.SaveCheckpoint(ctx, sess, bad); !errors.Is(err, compaction.ErrInvalidCheckpoint) {
			t.Fatalf("SaveCheckpoint(%+v) = %v, want ErrInvalidCheckpoint", bad, err)
		}
	}
	if err := store.SaveCheckpoint(ctx, session.Session{ID: "th_missing"}, cp); !errors.Is(err, app.ErrThreadNotFound) {
		t.Fatalf("SaveCheckpoint missing thread = %v, want ErrThreadNotFound", err)
	}

	// CloneThread copies the active checkpoint atomically.
	clone := testThread()
	clone.ID = "th_clone"
	if err := store.CloneThread(ctx, thread.ID, clone); err != nil {
		t.Fatalf("CloneThread: %v", err)
	}
	clonedCP, ok, err := store.LoadCheckpoint(ctx, session.Session{ID: clone.ID})
	if err != nil || !ok || clonedCP.Offset != 2 || clonedCP.PrefixHash != "abc123" || len(clonedCP.Messages) != 3 {
		t.Fatalf("cloned checkpoint = (%+v, %v, %v), want copy of offset 2", clonedCP, ok, err)
	}

	// DeleteThread cascade-deletes the checkpoint for the deleted thread without affecting the clone.
	if err := store.DeleteThread(ctx, thread.ID); err != nil {
		t.Fatalf("DeleteThread: %v", err)
	}
	if _, ok, err := store.LoadCheckpoint(ctx, sess); err != nil || ok {
		t.Fatalf("LoadCheckpoint after delete = (_, %v, %v), want (_, false, nil)", ok, err)
	}
	if _, ok, err := store.LoadCheckpoint(ctx, session.Session{ID: clone.ID}); err != nil || !ok {
		t.Fatalf("clone checkpoint after parent delete = (_, %v, %v), want ok=true", ok, err)
	}

	// ReplaceMessages clears any stale checkpoint in the same transaction.
	if err := store.ReplaceMessages(ctx, clone.ID, &app.Message{
		ID:        "msg_replaced",
		ThreadID:  clone.ID,
		Payload:   llm.UserMessage("replaced"),
		CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("ReplaceMessages: %v", err)
	}
	if _, ok, err := store.LoadCheckpoint(ctx, session.Session{ID: clone.ID}); err != nil || ok {
		t.Fatalf("LoadCheckpoint after ReplaceMessages = (_, %v, %v), want (_, false, nil)", ok, err)
	}
}
