package acp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ijaidev/gojent/codjent/internal/app"
	"github.com/ijaidev/gojent/codjent/internal/provider"
	"github.com/ijaidev/gojent/codjent/internal/provider/catalog"
	"github.com/ijaidev/gojent/codjent/internal/store/sqlite"
	"github.com/ijaidev/gojent/core/llm"
	"github.com/ijaidev/gojent/providers/mockllm"
)

type testProvider struct {
	info     provider.Info
	newModel func() llm.Model
}

func (p *testProvider) Info() provider.Info {
	return p.info
}

func (p *testProvider) NewModel(context.Context, string) (llm.Model, error) {
	return p.newModel(), nil
}

type harness struct {
	t        *testing.T
	service  *app.Service
	server   *Server
	in       *io.PipeWriter
	out      *io.PipeWriter
	done     chan error
	readErr  chan error
	messages chan map[string]any
	logs     *lockedBuffer

	stopOnce sync.Once
	stopErr  error
	pending  []map[string]any
}

// lockedBuffer captures stderr diagnostics for tests that assert secrets never
// reach logs.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(data []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(data)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func newHarness(t *testing.T, newModel func() llm.Model) *harness {
	t.Helper()
	store, err := sqlite.New(context.Background(), filepath.Join(t.TempDir(), "codjent.db"))
	if err != nil {
		t.Fatalf("sqlite.New: %v", err)
	}
	registry, err := provider.NewRegistry(&testProvider{
		info: provider.Info{
			ID:           "mock",
			Name:         "Mock",
			DefaultModel: "mock-1",
			Models: []provider.ModelInfo{
				{ID: "mock-1", Name: "Mock One"},
				{ID: "mock-2", Name: "Mock Two"},
			},
		},
		newModel: newModel,
	})
	if err != nil {
		t.Fatalf("provider.NewRegistry: %v", err)
	}
	service, err := app.New(app.Config{
		Store:             store,
		Models:            registry,
		Workspace:         t.TempDir(),
		DefaultProvider:   "mock",
		DefaultModel:      "mock-1",
		DefaultAccessMode: app.AccessFull,
		MaxSteps:          10,
	})
	if err != nil {
		t.Fatalf("app.New: %v", err)
	}
	return newHarnessForService(t, service)
}

// newCatalogHarness starts an ACP server backed by a real SQLite provider
// catalog, so provider methods exercise persistence, model refresh, and
// session selection together.
func newCatalogHarness(t *testing.T) (*harness, *catalog.Catalog, *sqlite.Store) {
	t.Helper()
	store, err := sqlite.New(context.Background(), filepath.Join(t.TempDir(), "codjent.db"))
	if err != nil {
		t.Fatalf("sqlite.New: %v", err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Errorf("store.Close: %v", err)
		}
	})
	cat, err := catalog.New(context.Background(), store)
	if err != nil {
		t.Fatalf("catalog.New: %v", err)
	}
	service, err := app.New(app.Config{
		Store:             store,
		Models:            cat,
		Workspace:         t.TempDir(),
		DefaultAccessMode: app.AccessFull,
		MaxSteps:          10,
	})
	if err != nil {
		t.Fatalf("app.New: %v", err)
	}
	return newHarnessForService(t, service), cat, store
}

func newHarnessForService(t *testing.T, service *app.Service, options ...Option) *harness {
	t.Helper()
	inReader, inWriter := io.Pipe()
	outReader, outWriter := io.Pipe()
	logs := &lockedBuffer{}
	serverOptions := append([]Option{WithLogger(log.New(logs, "", 0))}, options...)
	server, err := New(service, inReader, outWriter, serverOptions...)
	if err != nil {
		t.Fatalf("acp.New: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	h := &harness{
		t:        t,
		service:  service,
		server:   server,
		in:       inWriter,
		out:      outWriter,
		done:     make(chan error, 1),
		readErr:  make(chan error, 1),
		messages: make(chan map[string]any, 256),
		logs:     logs,
	}
	go func() {
		h.done <- server.Serve(ctx)
		cancel()
	}()

	reader := bufio.NewReader(outReader)
	go func() {
		for {
			line, err := reader.ReadBytes('\n')
			if len(line) > 0 {
				var message map[string]any
				if unmarshalErr := json.Unmarshal(line, &message); unmarshalErr != nil {
					h.readErr <- fmt.Errorf("non-JSON stdout frame %q: %w", line, unmarshalErr)
					return
				}
				h.messages <- message
			}
			if err != nil {
				h.readErr <- err
				return
			}
		}
	}()

	t.Cleanup(func() {
		if err := h.stop(); err != nil {
			t.Errorf("harness.stop: %v", err)
		}
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer closeCancel()
		if err := service.Close(closeCtx); err != nil {
			t.Errorf("service.Close: %v", err)
		}
	})
	return h
}

func (h *harness) stop() error {
	h.stopOnce.Do(func() {
		_ = h.in.Close()
		select {
		case err := <-h.done:
			h.stopErr = err
		case <-time.After(5 * time.Second):
			h.stopErr = fmt.Errorf("server did not stop")
		}
		_ = h.out.Close()
	})
	return h.stopErr
}

func (h *harness) write(message any) {
	h.t.Helper()
	payload, err := json.Marshal(message)
	if err != nil {
		h.t.Fatalf("marshal request: %v", err)
	}
	if _, err := h.in.Write(append(payload, '\n')); err != nil {
		h.t.Fatalf("write request: %v", err)
	}
}

func (h *harness) next() map[string]any {
	h.t.Helper()
	if len(h.pending) > 0 {
		message := h.pending[0]
		h.pending = h.pending[1:]
		return message
	}
	select {
	case message := <-h.messages:
		return message
	case err := <-h.readErr:
		h.t.Fatalf("read stdout: %v", err)
	case <-time.After(10 * time.Second):
		h.t.Fatal("timed out waiting for stdout frame")
	}
	return nil
}

// call sends a request and returns its response plus any notifications that
// arrived before the response.
func (h *harness) call(id int, method string, params any) (response map[string]any, notifications []map[string]any) {
	h.t.Helper()
	h.write(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  method,
		"params":  params,
	})
	for {
		message := h.next()
		if _, ok := message["method"]; ok {
			notifications = append(notifications, message)
			continue
		}
		if got, ok := message["id"].(float64); !ok || int(got) != id {
			h.t.Fatalf("response id = %v, want %d (%v)", message["id"], id, message)
		}
		if len(notifications) > 0 {
			h.pending = append(notifications, h.pending...)
		}
		return message, notifications
	}
}

func (h *harness) notify(method string, params any) {
	h.t.Helper()
	h.write(map[string]any{
		"jsonrpc": "2.0",
		"method":  method,
		"params":  params,
	})
}

func (h *harness) nextUpdate(kind string) map[string]any {
	h.t.Helper()
	for {
		message := h.next()
		if message["method"] != "session/update" {
			continue
		}
		params, _ := message["params"].(map[string]any)
		update, _ := params["update"].(map[string]any)
		if kind == "" || update["sessionUpdate"] == kind {
			return update
		}
	}
}

// notificationsExcept returns setup notifications whose sessionUpdate is not
// in allowed, so a test can ignore expected session setup frames.
func notificationsExcept(notifications []map[string]any, allowed ...string) []map[string]any {
	allowedSet := make(map[string]struct{}, len(allowed))
	for _, kind := range allowed {
		allowedSet[kind] = struct{}{}
	}
	rest := make([]map[string]any, 0, len(notifications))
	for _, message := range notifications {
		if message["method"] == "session/update" {
			params, _ := message["params"].(map[string]any)
			update, _ := params["update"].(map[string]any)
			kind, _ := update["sessionUpdate"].(string)
			if _, ok := allowedSet[kind]; ok {
				continue
			}
		}
		rest = append(rest, message)
	}
	return rest
}

func resultOf(t *testing.T, response map[string]any) map[string]any {
	t.Helper()
	if rpcErr, ok := response["error"]; ok {
		t.Fatalf("response error = %v", rpcErr)
	}
	result, ok := response["result"].(map[string]any)
	if !ok {
		t.Fatalf("response result = %v", response["result"])
	}
	return result
}

func errorCode(t *testing.T, response map[string]any) int {
	t.Helper()
	rpcErr, ok := response["error"].(map[string]any)
	if !ok {
		t.Fatalf("response has no error: %v", response)
	}
	code, ok := rpcErr["code"].(float64)
	if !ok {
		t.Fatalf("error code = %v", rpcErr["code"])
	}
	return int(code)
}

func initializeHarness(t *testing.T, h *harness) {
	t.Helper()
	initializeHarnessWith(t, h, map[string]any{})
}

func initializeHarnessWith(t *testing.T, h *harness, capabilities map[string]any) {
	t.Helper()
	response, _ := h.call(1, "initialize", map[string]any{
		"protocolVersion": ProtocolVersion,
		"info":            map[string]any{"name": "test-client", "version": "1.0.0"},
		"capabilities":    capabilities,
	})
	resultOf(t, response)
}

func createSession(t *testing.T, h *harness, id int, cwd string, additional []string) string {
	t.Helper()
	response, _ := h.call(id, "session/new", map[string]any{
		"cwd":                   cwd,
		"additionalDirectories": additional,
	})
	result := resultOf(t, response)
	// Setup notifications describe the new session; tests that need them call
	// session/new directly.
	h.pending = nil
	sessionID, _ := result["sessionId"].(string)
	if sessionID == "" {
		t.Fatalf("session/new returned no sessionId: %v", result)
	}
	return sessionID
}

func findConfigOption(t *testing.T, options any, configID string) map[string]any {
	t.Helper()
	list, ok := options.([]any)
	if !ok {
		t.Fatalf("configOptions = %T", options)
	}
	for _, item := range list {
		option, _ := item.(map[string]any)
		if option["configId"] == configID {
			return option
		}
	}
	t.Fatalf("configOptions has no %q: %v", configID, options)
	return nil
}

func TestInitializeAndCleanShutdown(t *testing.T) {
	h := newHarness(t, func() llm.Model { return mockllm.New("hello") })
	response, _ := h.call(1, "initialize", map[string]any{
		"protocolVersion": ProtocolVersion,
		"info":            map[string]any{"name": "test-client", "version": "1.0.0"},
		"capabilities":    map[string]any{},
	})
	result := resultOf(t, response)
	if version, _ := result["protocolVersion"].(float64); int(version) != ProtocolVersion {
		t.Fatalf("protocolVersion = %v", result["protocolVersion"])
	}
	info, _ := result["info"].(map[string]any)
	if info["name"] != AgentName || info["version"] != AgentVersion {
		t.Fatalf("agent info = %v", info)
	}
	capabilities, _ := result["capabilities"].(map[string]any)
	sessionCapabilities, _ := capabilities["session"].(map[string]any)
	for _, key := range []string{"prompt", "mcp", "delete", "fork", "additionalDirectories"} {
		if _, ok := sessionCapabilities[key]; !ok {
			t.Fatalf("session capabilities missing %q: %v", key, sessionCapabilities)
		}
	}
	prompt, _ := sessionCapabilities["prompt"].(map[string]any)
	if _, ok := prompt["image"]; !ok {
		t.Fatalf("prompt capabilities missing image: %v", prompt)
	}
	mcp, _ := sessionCapabilities["mcp"].(map[string]any)
	for _, key := range []string{"stdio", "http"} {
		if _, ok := mcp[key]; !ok {
			t.Fatalf("mcp capabilities missing %q: %v", key, mcp)
		}
	}

	response, _ = h.call(2, "initialize", map[string]any{"protocolVersion": 1})
	if code := errorCode(t, response); code != codeUnsupportedVersion {
		t.Fatalf("v1 initialize error code = %d", code)
	}
	if err := h.stop(); err != nil {
		t.Fatalf("Serve after stdin EOF: %v", err)
	}
}

func TestSessionNewConfigOptionsAndMutation(t *testing.T) {
	h := newHarness(t, func() llm.Model { return mockllm.New("hello") })
	initializeHarness(t, h)

	cwdA := t.TempDir()
	extraA := t.TempDir()
	cwdB := t.TempDir()
	idA := createSession(t, h, 2, cwdA, []string{extraA})
	idB := createSession(t, h, 3, cwdB, nil)
	if idA == idB {
		t.Fatalf("session IDs are not unique")
	}

	detailA, err := h.service.GetThread(context.Background(), idA)
	if err != nil {
		t.Fatalf("GetThread A: %v", err)
	}
	if detailA.Thread.Cwd != cwdA || len(detailA.Thread.AdditionalDirs) != 1 ||
		detailA.Thread.AdditionalDirs[0] != extraA {
		t.Fatalf("session A roots = cwd %q, additional %v", detailA.Thread.Cwd, detailA.Thread.AdditionalDirs)
	}
	detailB, err := h.service.GetThread(context.Background(), idB)
	if err != nil {
		t.Fatalf("GetThread B: %v", err)
	}
	if detailB.Thread.Cwd != cwdB || len(detailB.Thread.AdditionalDirs) != 0 {
		t.Fatalf("session B roots = cwd %q, additional %v", detailB.Thread.Cwd, detailB.Thread.AdditionalDirs)
	}

	// session/new responses carry the complete initial config list.
	response, _ := h.call(4, "session/new", map[string]any{"cwd": cwdA})
	result := resultOf(t, response)
	options := result["configOptions"]
	model := findConfigOption(t, options, "model")
	if model["currentValue"] != "mock/mock-1" {
		t.Fatalf("model currentValue = %v", model["currentValue"])
	}
	thought := findConfigOption(t, options, "thought_level")
	if thought["currentValue"] != reasoningDefaultValue {
		t.Fatalf("thought_level currentValue = %v", thought["currentValue"])
	}
	mode := findConfigOption(t, options, "collaboration_mode")
	if mode["currentValue"] != string(app.CollaborationDefault) {
		t.Fatalf("collaboration_mode currentValue = %v", mode["currentValue"])
	}

	response, _ = h.call(5, "session/set_config_option", map[string]any{
		"sessionId": idA,
		"configId":  "model",
		"type":      "id",
		"value":     "mock/mock-2",
	})
	result = resultOf(t, response)
	if got := findConfigOption(t, result["configOptions"], "model")["currentValue"]; got != "mock/mock-2" {
		t.Fatalf("model after set = %v", got)
	}
	response, _ = h.call(6, "session/set_config_option", map[string]any{
		"sessionId": idA,
		"configId":  "thought_level",
		"type":      "id",
		"value":     string(llm.ReasoningLevelHigh),
	})
	resultOf(t, response)
	response, _ = h.call(7, "session/set_config_option", map[string]any{
		"sessionId": idA,
		"configId":  "collaboration_mode",
		"type":      "id",
		"value":     string(app.CollaborationPlan),
	})
	resultOf(t, response)

	detailA, err = h.service.GetThread(context.Background(), idA)
	if err != nil {
		t.Fatalf("GetThread after set: %v", err)
	}
	if detailA.Thread.Model != "mock-2" || detailA.Thread.ReasoningLevel != llm.ReasoningLevelHigh ||
		detailA.Thread.CollaborationMode != app.CollaborationPlan {
		t.Fatalf("persisted config = %+v", detailA.Thread)
	}

	response, _ = h.call(8, "session/set_config_option", map[string]any{
		"sessionId": idA,
		"configId":  "thought_level",
		"type":      "id",
		"value":     "extreme",
	})
	if code := errorCode(t, response); code != codeInvalidParams {
		t.Fatalf("invalid value error code = %d", code)
	}
	detailA, err = h.service.GetThread(context.Background(), idA)
	if err != nil {
		t.Fatalf("GetThread after invalid: %v", err)
	}
	if detailA.Thread.ReasoningLevel != llm.ReasoningLevelHigh {
		t.Fatalf("invalid value mutated state: %+v", detailA.Thread)
	}
	response, _ = h.call(9, "session/set_config_option", map[string]any{
		"sessionId": idA,
		"configId":  "bogus",
		"type":      "id",
		"value":     "x",
	})
	if code := errorCode(t, response); code != codeInvalidParams {
		t.Fatalf("unknown option error code = %d", code)
	}
	response, _ = h.call(11, "session/new", map[string]any{"cwd": "relative/path"})
	if code := errorCode(t, response); code != codeInvalidParams {
		t.Fatalf("relative cwd error code = %d", code)
	}
	response, _ = h.call(12, "session/new", map[string]any{
		"cwd":                   cwdA,
		"additionalDirectories": []string{"relative"},
	})
	if code := errorCode(t, response); code != codeInvalidParams {
		t.Fatalf("relative additional directory error code = %d", code)
	}
}

const testPNG = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNkYPhfDwAChwGA60e6kgAAAABJRU5ErkJggg=="

func TestPromptStreamsTextThoughtImageAndUsage(t *testing.T) {
	h := newHarness(t, func() llm.Model {
		return mockllm.New("hello from codjent").ApplyOptions(
			mockllm.WithReasoning("thinking about it"),
			mockllm.WithUsage(llm.Usage{
				PromptTokens:     10,
				CompletionTokens: 20,
				TotalTokens:      30,
				ReasoningTokens:  3,
				CachedTokens:     4,
			}),
		)
	})
	initializeHarness(t, h)
	sessionID := createSession(t, h, 2, t.TempDir(), nil)

	response, _ := h.call(3, "session/prompt", map[string]any{
		"sessionId": sessionID,
		"prompt": []any{
			map[string]any{"type": "text", "text": "describe this image"},
			map[string]any{"type": "image", "mimeType": "image/png", "data": testPNG},
		},
	})
	result := resultOf(t, response)
	messageID, _ := result["messageId"].(string)
	if messageID == "" {
		t.Fatalf("prompt response has no messageId: %v", result)
	}

	var sawThought, sawText, sawUsage, sawIdle bool
	usageUpdates := 0
	for !sawIdle {
		update := h.nextUpdate("")
		switch update["sessionUpdate"] {
		case "agent_thought_chunk":
			sawThought = true
		case "agent_message_chunk":
			sawText = true
		case "usage_update":
			sawUsage = true
			usageUpdates++
			if _, ok := update["used"].(float64); !ok {
				t.Fatalf("usage_update used = %v", update["used"])
			}
			if _, ok := update["size"].(float64); !ok {
				t.Fatalf("usage_update size = %v", update["size"])
			}
		case "state_update":
			if update["state"] == "idle" {
				sawIdle = true
				if update["stopReason"] != "end_turn" {
					t.Fatalf("stopReason = %v", update["stopReason"])
				}
				usage, _ := update["usage"].(map[string]any)
				if usage["inputTokens"] != float64(10) || usage["outputTokens"] != float64(20) ||
					usage["totalTokens"] != float64(30) {
					t.Fatalf("terminal usage = %v", usage)
				}
				if usage["thoughtTokens"] != float64(3) || usage["cachedReadTokens"] != float64(4) {
					t.Fatalf("terminal optional usage = %v", usage)
				}
			}
		}
	}
	if !sawThought || !sawText || !sawUsage {
		t.Fatalf("stream coverage: thought=%t text=%t usage=%t", sawThought, sawText, sawUsage)
	}
	if usageUpdates != 1 {
		t.Fatalf("usage_update count = %d, want one per-step update without a terminal duplicate", usageUpdates)
	}

	detail, err := h.service.GetThread(context.Background(), sessionID)
	if err != nil {
		t.Fatalf("GetThread: %v", err)
	}
	var foundImage bool
	for _, message := range detail.Messages {
		for _, part := range message.Payload.Content {
			if _, ok := part.(*llm.FilePart); ok {
				foundImage = true
			}
		}
	}
	if !foundImage {
		t.Fatalf("persisted prompt has no image part")
	}
}

func TestSessionRootsContainACPControlledTools(t *testing.T) {
	cwd := t.TempDir()
	extra := t.TempDir()
	outside := t.TempDir()
	notePath := filepath.Join(extra, "note.txt")
	outsidePath := filepath.Join(outside, "secret.txt")
	if err := os.WriteFile(notePath, []byte("inside\n"), 0o600); err != nil {
		t.Fatalf("write note: %v", err)
	}
	if err := os.WriteFile(outsidePath, []byte("outside\n"), 0o600); err != nil {
		t.Fatalf("write outside: %v", err)
	}

	var calls atomic.Int32
	h := newHarness(t, func() llm.Model {
		return mockllm.New("unused").ApplyOptions(mockllm.WithCustomStreamHandler(
			func(ctx context.Context, _ *llm.Request) (llm.Stream, error) {
				if calls.Add(1) == 1 {
					events := []llm.StreamEvent{
						llm.MessageStart{ID: "tools", Model: "mock-1"},
						llm.PartStart{Index: 0, Part: llm.NewToolCallPart(llm.ToolCall{
							CallID: "call_glob",
							Name:   "glob_files",
							Input:  json.RawMessage(`{"pattern":"*.txt"}`),
						})},
						llm.PartStart{Index: 1, Part: llm.NewToolCallPart(llm.ToolCall{
							CallID: "call_outside",
							Name:   "read_file",
							Input:  json.RawMessage(fmt.Sprintf(`{"path":%q}`, outsidePath)),
						})},
						llm.MessageEnd{
							FinishReason: llm.FinishReasonTool,
							Usage:        llm.Usage{PromptTokens: 5, CompletionTokens: 2, TotalTokens: 7},
						},
					}
					return llm.NewSliceStream(ctx, events), nil
				}
				events := []llm.StreamEvent{
					llm.MessageStart{ID: "answer", Model: "mock-1"},
					llm.PartStart{Index: 0, Part: llm.NewTextPart("done")},
					llm.MessageEnd{
						FinishReason: llm.FinishReasonStop,
						Usage:        llm.Usage{PromptTokens: 9, CompletionTokens: 1, TotalTokens: 10},
					},
				}
				return llm.NewSliceStream(ctx, events), nil
			},
		))
	})
	initializeHarness(t, h)
	sessionID := createSession(t, h, 2, cwd, []string{extra})

	response, _ := h.call(3, "session/prompt", map[string]any{
		"sessionId": sessionID,
		"prompt":    []any{map[string]any{"type": "text", "text": "search my roots"}},
	})
	resultOf(t, response)

	toolStatus := make(map[string]string)
	toolText := make(map[string]string)
	sawToolCall := false
	for {
		update := h.nextUpdate("")
		switch update["sessionUpdate"] {
		case "tool_call":
			sawToolCall = true
			if update["status"] != "pending" {
				t.Fatalf("initial tool_call status = %v, want pending", update["status"])
			}
			continue
		case "tool_call_update":
			id, _ := update["toolCallId"].(string)
			if status, ok := update["status"].(string); ok {
				toolStatus[id] = status
			}
			if content, ok := update["content"].([]any); ok && len(content) > 0 {
				item, _ := content[0].(map[string]any)
				inner, _ := item["content"].(map[string]any)
				toolText[id] += fmt.Sprint(inner["text"])
			}
			continue
		}
		if update["sessionUpdate"] != "state_update" || update["state"] != "idle" {
			continue
		}
		if update["stopReason"] != "end_turn" {
			t.Fatalf("stopReason = %v", update["stopReason"])
		}
		break
	}
	if !sawToolCall {
		t.Fatal("no initial tool_call session update")
	}

	if toolStatus["call_glob"] != "completed" {
		t.Fatalf("glob status = %q (%v)", toolStatus["call_glob"], toolStatus)
	}
	if !strings.Contains(toolText["call_glob"], notePath) || strings.Contains(toolText["call_glob"], outsidePath) {
		t.Fatalf("glob content escaped its root set: %q", toolText["call_glob"])
	}
	if toolStatus["call_outside"] != "failed" {
		t.Fatalf("outside read status = %q (%v)", toolStatus["call_outside"], toolStatus)
	}
	if !strings.Contains(toolText["call_outside"], "escapes") {
		t.Fatalf("outside read error = %q", toolText["call_outside"])
	}
}

type blockingStream struct {
	ctx  context.Context
	step int
}

func (s *blockingStream) Recv() (llm.StreamEvent, error) {
	switch s.step {
	case 0:
		s.step++
		return llm.MessageStart{ID: "blocking", Model: "mock-1"}, nil
	case 1:
		s.step++
		return llm.PartStart{Index: 0, Part: llm.NewTextPart("")}, nil
	case 2:
		s.step++
		return llm.PartDelta{Index: 0, Kind: llm.PartTypeText, Text: "partial output"}, nil
	default:
		<-s.ctx.Done()
		return nil, s.ctx.Err()
	}
}

func (s *blockingStream) Close() error { return nil }

func TestCancelStopsTurnAndSessionStaysUsable(t *testing.T) {
	var calls atomic.Int32
	h := newHarness(t, func() llm.Model {
		if calls.Add(1) == 1 {
			return mockllm.New("unused").ApplyOptions(mockllm.WithCustomStreamHandler(
				func(ctx context.Context, _ *llm.Request) (llm.Stream, error) {
					return &blockingStream{ctx: ctx}, nil
				},
			))
		}
		return mockllm.New("follow up")
	})
	initializeHarness(t, h)
	sessionID := createSession(t, h, 2, t.TempDir(), nil)

	response, _ := h.call(3, "session/prompt", map[string]any{
		"sessionId": sessionID,
		"prompt":    []any{map[string]any{"type": "text", "text": "start a long turn"}},
	})
	resultOf(t, response)

	update := h.nextUpdate("agent_message_chunk")
	content, _ := update["content"].(map[string]any)
	if !strings.Contains(fmt.Sprint(content["text"]), "partial") {
		t.Fatalf("streamed text = %v", content["text"])
	}

	h.notify("session/cancel", map[string]any{"sessionId": sessionID})
	update = h.nextUpdate("state_update")
	if update["state"] != "idle" || update["stopReason"] != "cancelled" { //nolint:misspell // ACP defines the British spelling.
		t.Fatalf("cancel update = %v", update)
	}

	detail, err := h.service.GetThread(context.Background(), sessionID)
	if err != nil {
		t.Fatalf("GetThread after cancel: %v", err)
	}
	var partial bool
	for _, message := range detail.Messages {
		if message.Role() == llm.RoleAssistant && strings.Contains(message.Text(), "partial output") {
			partial = true
			if message.Payload.Status != llm.MessageStatusIncomplete {
				t.Fatalf("partial assistant status = %q", message.Payload.Status)
			}
		}
	}
	if !partial {
		t.Fatalf("partial assistant text was not persisted: %+v", detail.Messages)
	}

	response, _ = h.call(4, "session/prompt", map[string]any{
		"sessionId": sessionID,
		"prompt":    []any{map[string]any{"type": "text", "text": "continue"}},
	})
	resultOf(t, response)
	for {
		update = h.nextUpdate("")
		if update["sessionUpdate"] == "state_update" && update["state"] == "idle" {
			if update["stopReason"] != "end_turn" {
				t.Fatalf("follow-up stopReason = %v", update["stopReason"])
			}
			break
		}
	}
}

func TestProvidersMethodsRemovedAndModelsRemainExposed(t *testing.T) {
	h, cat, _ := newCatalogHarness(t)
	initResp, _ := h.call(1, "initialize", map[string]any{"protocolVersion": ProtocolVersion})
	initResult := resultOf(t, initResp)
	capabilities, _ := initResult["capabilities"].(map[string]any)
	if _, exists := capabilities["providers"]; exists {
		t.Fatalf("initialize unexpectedly advertised capabilities.providers: %v", capabilities)
	}

	for index, method := range []string{"providers/list", "providers/set", "providers/disable"} {
		resp, _ := h.call(index+2, method, map[string]any{})
		errObj, _ := resp["error"].(map[string]any)
		if errObj == nil || int(errObj["code"].(float64)) != codeMethodNotFound {
			t.Fatalf("%s response = %v, want method-not-found (%d)", method, resp, codeMethodNotFound)
		}
	}

	// Zero-provider session still opens without a model option.
	cwd := t.TempDir()
	emptyResp, _ := h.call(10, "session/new", map[string]any{"cwd": cwd})
	emptySession := resultOf(t, emptyResp)
	emptyOptions, _ := emptySession["configOptions"].([]any)
	for _, item := range emptyOptions {
		option, _ := item.(map[string]any)
		if option["configId"] == "model" {
			t.Fatalf("unconfigured session unexpectedly exposed model option: %v", option)
		}
	}

	// Configuring a provider in the catalog exposes its models via configOptions.
	created, err := cat.Create(context.Background(), provider.ConfigInput{
		Name:         "OpenRouter",
		Format:       provider.FormatOpenAICompletion,
		BaseURL:      "https://openrouter.ai/api/v1",
		DefaultModel: "openai/gpt-5",
		Models: []provider.ModelInfo{
			{ID: "openai/gpt-5", Name: "GPT-5"},
			{ID: "anthropic/claude-sonnet-4.5", Name: "Claude Sonnet 4.5"},
		},
		APIKey: "sk-test",
	})
	if err != nil {
		t.Fatalf("cat.Create: %v", err)
	}

	newResp, _ := h.call(11, "session/new", map[string]any{"cwd": cwd})
	newSession := resultOf(t, newResp)
	sessionID, _ := newSession["sessionId"].(string)
	modelOpt := findConfigOption(t, newSession["configOptions"], "model")
	if modelOpt["currentValue"] != created.ID+"/openai/gpt-5" {
		t.Fatalf("initial model currentValue = %v", modelOpt["currentValue"])
	}

	switchResp, _ := h.call(12, "session/set_config_option", map[string]any{
		"sessionId": sessionID,
		"configId":  "model",
		"type":      "id",
		"value":     created.ID + "/anthropic/claude-sonnet-4.5",
	})
	switchResult := resultOf(t, switchResp)
	switched := findConfigOption(t, switchResult["configOptions"], "model")
	if switched["currentValue"] != created.ID+"/anthropic/claude-sonnet-4.5" {
		t.Fatalf("switched model currentValue = %v", switched["currentValue"])
	}
}

func TestCrossProcessCatalogReloadObservedByACP(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "codjent.db")
	acpStore, err := sqlite.New(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("sqlite.New (acp): %v", err)
	}
	t.Cleanup(func() { _ = acpStore.Close() })
	acpCatalog, err := catalog.New(context.Background(), acpStore)
	if err != nil {
		t.Fatalf("catalog.New (acp): %v", err)
	}
	service, err := app.New(app.Config{
		Store:             acpStore,
		Models:            acpCatalog,
		Workspace:         t.TempDir(),
		DefaultAccessMode: app.AccessFull,
		MaxSteps:          10,
	})
	if err != nil {
		t.Fatalf("app.New: %v", err)
	}
	h := newHarnessForService(t, service)
	initializeHarness(t, h)

	cwd := t.TempDir()
	firstResp, _ := h.call(2, "session/new", map[string]any{"cwd": cwd})
	firstSession := resultOf(t, firstResp)
	firstSessionID, _ := firstSession["sessionId"].(string)

	// Open a second independent SQLite connection simulating the TUI process.
	tuiStore, err := sqlite.New(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("sqlite.New (tui): %v", err)
	}
	t.Cleanup(func() { _ = tuiStore.Close() })
	tuiCatalog, err := catalog.New(context.Background(), tuiStore)
	if err != nil {
		t.Fatalf("catalog.New (tui): %v", err)
	}

	added, err := tuiCatalog.Create(context.Background(), provider.ConfigInput{
		Name:         "OpenAI",
		Format:       provider.FormatOpenAIResponses,
		BaseURL:      "https://api.openai.com/v1",
		DefaultModel: "gpt-5",
		Models: []provider.ModelInfo{
			{ID: "gpt-5", Name: "GPT-5"},
		},
		APIKey: "sk-tui-key",
	})
	if err != nil {
		t.Fatalf("tuiCatalog.Create: %v", err)
	}

	// Without restarting ACP, a subsequent session/new observes the new provider.
	secondResp, _ := h.call(3, "session/new", map[string]any{"cwd": cwd})
	secondSession := resultOf(t, secondResp)
	modelOpt := findConfigOption(t, secondSession["configOptions"], "model")
	if modelOpt["currentValue"] != added.ID+"/gpt-5" {
		t.Fatalf("session/new after external write currentValue = %v, want %s/gpt-5", modelOpt["currentValue"], added.ID)
	}

	// Updating models via the TUI connection is also observed on session/resume and set_config_option.
	if _, err := tuiCatalog.Update(context.Background(), added.ID, provider.ConfigInput{
		Name:         "OpenAI",
		Format:       provider.FormatOpenAIResponses,
		BaseURL:      "https://api.openai.com/v1",
		DefaultModel: "gpt-5",
		Models: []provider.ModelInfo{
			{ID: "gpt-5", Name: "GPT-5"},
			{ID: "gpt-5-mini", Name: "GPT-5 Mini"},
		},
	}); err != nil {
		t.Fatalf("tuiCatalog.Update: %v", err)
	}

	resumeResp, _ := h.call(4, "session/resume", map[string]any{"sessionId": firstSessionID})
	resumeResult := resultOf(t, resumeResp)
	resumedOpt := findConfigOption(t, resumeResult["configOptions"], "model")
	rawOptions, _ := resumedOpt["options"].([]any)
	if len(rawOptions) != 2 {
		t.Fatalf("resumed model options = %v, want 2 models", rawOptions)
	}

	setResp, _ := h.call(5, "session/set_config_option", map[string]any{
		"sessionId": firstSessionID,
		"configId":  "model",
		"type":      "id",
		"value":     added.ID + "/gpt-5-mini",
	})
	setResult := resultOf(t, setResp)
	updatedOpt := findConfigOption(t, setResult["configOptions"], "model")
	if updatedOpt["currentValue"] != added.ID+"/gpt-5-mini" {
		t.Fatalf("set_config_option after external update = %v", updatedOpt["currentValue"])
	}
}

func TestDynamicReasoningLevelsPerModelAndResetOnModelSwitch(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "codjent.db")
	store, err := sqlite.New(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("sqlite.New: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	cat, err := catalog.New(context.Background(), store)
	if err != nil {
		t.Fatalf("catalog.New: %v", err)
	}
	created, err := cat.Create(context.Background(), provider.ConfigInput{
		Name:         "Dynamic Reasoning",
		Format:       provider.FormatOpenAIResponses,
		BaseURL:      "https://api.openai.com/v1",
		DefaultModel: "model-xhigh",
		Models: []provider.ModelInfo{
			{ID: "model-xhigh", Name: "Model XHigh", ReasoningLevels: []string{"low", "medium", "high", "xhigh"}},
			{ID: "model-basic", Name: "Model Basic", ReasoningLevels: []string{"low", "high"}},
		},
		APIKey: "sk-test",
	})
	if err != nil {
		t.Fatalf("cat.Create: %v", err)
	}

	service, err := app.New(app.Config{
		Workspace: t.TempDir(),
		Store:     store,
		Models:    cat,
	})
	if err != nil {
		t.Fatalf("app.New: %v", err)
	}
	h := newHarnessForService(t, service)
	initializeHarness(t, h)

	resp, _ := h.call(2, "session/new", map[string]any{"cwd": t.TempDir()})
	session := resultOf(t, resp)
	sessionID, _ := session["sessionId"].(string)

	thoughtOpt := findConfigOption(t, session["configOptions"], "thought_level")
	optionValues := func(opt map[string]any) []string {
		raw, _ := opt["options"].([]any)
		vals := make([]string, 0, len(raw))
		for _, item := range raw {
			m, _ := item.(map[string]any)
			if v, ok := m["value"].(string); ok {
				vals = append(vals, v)
			}
		}
		return vals
	}
	gotVals := optionValues(thoughtOpt)
	if strings.Join(gotVals, ",") != "default,low,medium,high,xhigh" {
		t.Fatalf("initial thought_level options = %v, want [default low medium high xhigh]", gotVals)
	}

	// Catalog-advertised xhigh must be accepted.
	setXHigh, _ := h.call(3, "session/set_config_option", map[string]any{
		"sessionId": sessionID,
		"configId":  "thought_level",
		"type":      "id",
		"value":     "xhigh",
	})
	xhighOpt := findConfigOption(t, resultOf(t, setXHigh)["configOptions"], "thought_level")
	if xhighOpt["currentValue"] != "xhigh" {
		t.Fatalf("thought_level currentValue = %v, want xhigh", xhighOpt["currentValue"])
	}

	// Level not supported by model-xhigh (e.g. minimal) must be rejected.
	badResp, _ := h.call(4, "session/set_config_option", map[string]any{
		"sessionId": sessionID,
		"configId":  "thought_level",
		"type":      "id",
		"value":     "minimal",
	})
	if badResp["error"] == nil {
		t.Fatalf("expected invalidParams for unsupported level minimal, got %+v", badResp)
	}

	// Switching to model-basic must update thought_level options to [default low high]
	// and automatically reset currentValue from xhigh to default.
	switchResp, _ := h.call(5, "session/set_config_option", map[string]any{
		"sessionId": sessionID,
		"configId":  "model",
		"type":      "id",
		"value":     created.ID + "/model-basic",
	})
	switchedThought := findConfigOption(t, resultOf(t, switchResp)["configOptions"], "thought_level")
	if switchedThought["currentValue"] != "default" {
		t.Fatalf("thought_level after switching to model without xhigh = %v, want default", switchedThought["currentValue"])
	}
	if got := strings.Join(optionValues(switchedThought), ","); got != "default,low,high" {
		t.Fatalf("thought_level options after switch = %q, want default,low,high", got)
	}
}

type slowChunkWriter struct {
	inner     io.Writer
	blockOnce sync.Once
	blocked   chan struct{}
	release   chan struct{}
}

func (w *slowChunkWriter) Write(p []byte) (int, error) {
	if bytes.Contains(p, []byte(`"agent_message_chunk"`)) {
		w.blockOnce.Do(func() {
			close(w.blocked)
			<-w.release
		})
	}
	return w.inner.Write(p)
}

type gatedDeltaModel struct {
	totalDeltas    int
	firstDeltaGate chan struct{}
	probeReady     chan struct{}
	reachedEnd     chan struct{}
	holdBeforeEnd  chan struct{}
}

func (m *gatedDeltaModel) ModelID() string { return "mock-1" }
func (m *gatedDeltaModel) Info() llm.Info {
	return llm.Info{
		Provider: "mock",
		Model:    "mock-1",
		Features: llm.Features{Streaming: true, Tools: true},
	}
}

func (m *gatedDeltaModel) Generate(context.Context, *llm.Request) (*llm.Response, error) {
	return nil, fmt.Errorf("unexpected Generate call")
}

func (m *gatedDeltaModel) Stream(ctx context.Context, _ *llm.Request) (llm.Stream, error) {
	return &gatedDeltaStream{
		ctx:            ctx,
		total:          m.totalDeltas,
		firstDeltaGate: m.firstDeltaGate,
		probeReady:     m.probeReady,
		reachedEnd:     m.reachedEnd,
		holdBeforeEnd:  m.holdBeforeEnd,
	}, nil
}

type gatedDeltaStream struct {
	ctx            context.Context
	total          int
	firstDeltaGate chan struct{}
	probeReady     chan struct{}
	reachedEnd     chan struct{}
	holdBeforeEnd  chan struct{}
	index          int
	sentStart      bool
	sentEnd        bool
}

func (s *gatedDeltaStream) Close() error { return nil }

func (s *gatedDeltaStream) Recv() (llm.StreamEvent, error) {
	if !s.sentStart {
		s.sentStart = true
		return llm.MessageStart{ID: "msg_slow", Model: "mock-1"}, nil
	}
	if s.index == 0 && s.firstDeltaGate != nil {
		select {
		case <-s.firstDeltaGate:
		case <-s.ctx.Done():
			return nil, s.ctx.Err()
		}
	}
	if s.index == 1 && s.probeReady != nil {
		select {
		case <-s.probeReady:
		case <-s.ctx.Done():
			return nil, s.ctx.Err()
		}
	}
	if s.index < s.total {
		delta := fmt.Sprintf("d%04d ", s.index)
		s.index++
		return llm.PartDelta{Index: 0, Kind: llm.PartTypeText, Text: delta}, nil
	}
	if !s.sentEnd {
		if s.reachedEnd != nil {
			close(s.reachedEnd)
			s.reachedEnd = nil
		}
		if s.holdBeforeEnd != nil {
			select {
			case <-s.holdBeforeEnd:
			case <-s.ctx.Done():
				return nil, s.ctx.Err()
			}
		}
		s.sentEnd = true
		return llm.MessageEnd{
			FinishReason: llm.FinishReasonStop,
			Usage:        llm.Usage{PromptTokens: 5, CompletionTokens: 15, TotalTokens: 20},
		}, nil
	}
	return nil, io.EOF
}

func TestPromptSlowSubscriberReconnectsWithoutLoss(t *testing.T) {
	const totalDeltas = 1500
	firstDeltaGate := make(chan struct{})
	firstBlocked := make(chan struct{})
	releaseWriter := make(chan struct{})
	probeReady := make(chan struct{})

	store, err := sqlite.New(context.Background(), filepath.Join(t.TempDir(), "codjent.db"))
	if err != nil {
		t.Fatalf("sqlite.New: %v", err)
	}
	registry, err := provider.NewRegistry(&testProvider{
		info: provider.Info{
			ID:           "mock",
			Name:         "Mock",
			DefaultModel: "mock-1",
			Models:       []provider.ModelInfo{{ID: "mock-1", Name: "Mock One"}},
		},
		newModel: func() llm.Model {
			return &gatedDeltaModel{
				totalDeltas:    totalDeltas,
				firstDeltaGate: firstDeltaGate,
				probeReady:     probeReady,
			}
		},
	})
	if err != nil {
		t.Fatalf("provider.NewRegistry: %v", err)
	}
	service, err := app.New(app.Config{
		Store:             store,
		Models:            registry,
		Workspace:         t.TempDir(),
		DefaultProvider:   "mock",
		DefaultModel:      "mock-1",
		DefaultAccessMode: app.AccessFull,
		MaxSteps:          10,
	})
	if err != nil {
		t.Fatalf("app.New: %v", err)
	}

	inReader, inWriter := io.Pipe()
	outReader, outWriter := io.Pipe()
	writer := &slowChunkWriter{
		inner:   outWriter,
		blocked: firstBlocked,
		release: releaseWriter,
	}
	logs := &lockedBuffer{}
	server, err := New(service, inReader, writer, WithLogger(log.New(logs, "", 0)))
	if err != nil {
		t.Fatalf("acp.New: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	h := &harness{
		t:        t,
		service:  service,
		server:   server,
		in:       inWriter,
		out:      outWriter,
		done:     make(chan error, 1),
		readErr:  make(chan error, 1),
		messages: make(chan map[string]any, 2048),
		logs:     logs,
	}
	go func() {
		h.done <- server.Serve(ctx)
		cancel()
	}()
	reader := bufio.NewReader(outReader)
	go func() {
		for {
			line, readErr := reader.ReadBytes('\n')
			if len(line) > 0 {
				var message map[string]any
				if unmarshalErr := json.Unmarshal(line, &message); unmarshalErr != nil {
					h.readErr <- fmt.Errorf("non-JSON stdout frame %q: %w", line, unmarshalErr)
					return
				}
				h.messages <- message
			}
			if readErr != nil {
				h.readErr <- readErr
				return
			}
		}
	}()
	t.Cleanup(func() {
		for _, ch := range []chan struct{}{firstDeltaGate, probeReady, releaseWriter} {
			select {
			case <-ch:
			default:
				close(ch)
			}
		}
		if err := h.stop(); err != nil {
			t.Errorf("harness.stop: %v", err)
		}
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer closeCancel()
		if err := service.Close(closeCtx); err != nil {
			t.Errorf("service.Close: %v", err)
		}
	})

	initializeHarness(t, h)
	sessionID := createSession(t, h, 2, t.TempDir(), nil)

	resp, _ := h.call(3, "session/prompt", map[string]any{
		"sessionId": sessionID,
		"prompt":    []any{map[string]any{"type": "text", "text": "stream many deltas"}},
	})
	_ = resultOf(t, resp)

	// Open the first-delta gate only after session/prompt has returned its RPC
	// response so slowChunkWriter cannot block writeMu before h.call finishes.
	close(firstDeltaGate)

	// Wait until streamRun is blocked writing the first agent_message_chunk.
	select {
	case <-firstBlocked:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for slowChunkWriter to block")
	}

	detail, err := service.GetThread(context.Background(), sessionID)
	if err != nil {
		t.Fatalf("GetThread: %v", err)
	}
	if detail.ActiveRun == nil {
		t.Fatal("expected active run while streamRun is blocked")
	}
	runID := detail.ActiveRun.ID
	probeBacklog, probeLive, probeCancel, err := service.Subscribe(runID, 0)
	if err != nil {
		t.Fatalf("probe Subscribe: %v", err)
	}
	defer probeCancel()

	// Release the model to emit the remaining 1499 deltas (> maxSubscriberBuffer=1024)
	// while streamRun is blocked, guaranteeing the ACP live channel overflows and closes.
	close(probeReady)

	// Wait until EventRunCompleted is observed AND the event bus closes the
	// probe live channel (resubscribing if probeLive itself overflows).
	var lastProbeID int64
	sawProbeDone := false
	for _, ev := range probeBacklog {
		if ev.ID > lastProbeID {
			lastProbeID = ev.ID
		}
		if ev.Type == app.EventRunCompleted {
			sawProbeDone = true
		}
	}
	probeDeadline := time.After(10 * time.Second)
	busClosed := false
	for !sawProbeDone || !busClosed {
		select {
		case ev, ok := <-probeLive:
			if !ok {
				if sawProbeDone {
					busClosed = true
					break
				}
				// probeLive overflowed before EventRunCompleted; resubscribe.
				probeCancel()
				var subErr error
				probeBacklog, probeLive, probeCancel, subErr = service.Subscribe(runID, lastProbeID)
				if subErr != nil {
					t.Fatalf("probe resubscribe: %v", subErr)
				}
				for _, bEv := range probeBacklog {
					if bEv.ID > lastProbeID {
						lastProbeID = bEv.ID
					}
					if bEv.Type == app.EventRunCompleted {
						sawProbeDone = true
					}
				}
			} else {
				if ev.ID > lastProbeID {
					lastProbeID = ev.ID
				}
				if ev.Type == app.EventRunCompleted {
					sawProbeDone = true
				}
			}
		case <-probeDeadline:
			t.Fatalf("timed out waiting for EventRunCompleted and bus close (sawDone=%v busClosed=%v)", sawProbeDone, busClosed)
		}
	}

	// Unblock streamRun so it drains the closed channel, reconnects from lastEventID,
	// and replays every missed delta in order.
	close(releaseWriter)

	var (
		gotText strings.Builder
		sawIdle bool
		stopRsn string
		idleErr any
	)
	for !sawIdle {
		upd := h.nextUpdate("")
		switch upd["sessionUpdate"] {
		case "agent_message_chunk":
			content, _ := upd["content"].(map[string]any)
			txt, _ := content["text"].(string)
			gotText.WriteString(txt)
		case "state_update":
			if upd["state"] == "idle" {
				sawIdle = true
				stopRsn, _ = upd["stopReason"].(string)
				idleErr = upd["error"]
			}
		}
	}
	if stopRsn != "end_turn" || idleErr != nil {
		t.Fatalf("terminal state stopReason=%q error=%v, want end_turn/nil", stopRsn, idleErr)
	}

	var wantText strings.Builder
	for i := range totalDeltas {
		fmt.Fprintf(&wantText, "d%04d ", i)
	}
	if gotText.String() != wantText.String() {
		t.Fatalf("reconstructed text len=%d, want len=%d (first diff near prefix=%q)",
			gotText.Len(), wantText.Len(), gotText.String()[:min(80, gotText.Len())])
	}
}

func TestStreamRunMissingRunFailsCleanlyWithoutHanging(t *testing.T) {
	h := newHarness(t, func() llm.Model { return mockllm.New("unused") })
	initializeHarness(t, h)
	sessionID := createSession(t, h, 2, t.TempDir(), nil)

	sess, rpcErr := h.server.session(sessionID)
	if rpcErr != nil {
		t.Fatalf("session: %v", rpcErr)
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		h.server.streamRun(context.Background(), sess, "run_missing", newRunPermissions(false), newRunTerminals())
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("streamRun hung on missing run")
	}

	upd := h.nextUpdate("state_update")
	if upd["state"] != "idle" || upd["stopReason"] != "error" {
		t.Fatalf("missing run state_update = %v, want idle/error", upd)
	}
}

func TestCatalogModelEmitsPresetContextWindowForParentAndSubagent(t *testing.T) {
	const wantContextWindow = 1000000 // claude-sonnet-5-5 in presets/catalog.json

	writeSSE := func(w http.ResponseWriter, events ...map[string]any) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		for _, ev := range events {
			payload, _ := json.Marshal(ev)
			_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev["type"], payload)
			if flusher != nil {
				flusher.Flush()
			}
		}
	}

	anthropicServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		text := string(body)

		usage := map[string]any{
			"input_tokens":  100,
			"output_tokens": 20,
		}
		startMsg := func() map[string]any {
			return map[string]any{
				"type": "message_start",
				"message": map[string]any{
					"id":            "msg_1",
					"type":          "message",
					"role":          "assistant",
					"model":         "claude-sonnet-5-5",
					"content":       []any{},
					"stop_reason":   nil,
					"stop_sequence": nil,
					"usage":         usage,
				},
			}
		}
		switch {
		case strings.Contains(text, `"tool_result"`):
			writeSSE(w,
				startMsg(),
				map[string]any{"type": "content_block_start", "index": 0, "content_block": map[string]any{"type": "text", "text": ""}},
				map[string]any{"type": "content_block_delta", "index": 0, "delta": map[string]any{"type": "text_delta", "text": "parent complete"}},
				map[string]any{"type": "content_block_stop", "index": 0},
				map[string]any{"type": "message_delta", "delta": map[string]any{"stop_reason": "end_turn"}, "usage": usage},
				map[string]any{"type": "message_stop"},
			)
		case strings.Contains(text, "child context check"):
			writeSSE(w,
				startMsg(),
				map[string]any{"type": "content_block_start", "index": 0, "content_block": map[string]any{"type": "text", "text": ""}},
				map[string]any{"type": "content_block_delta", "index": 0, "delta": map[string]any{"type": "text_delta", "text": "child complete"}},
				map[string]any{"type": "content_block_stop", "index": 0},
				map[string]any{"type": "message_delta", "delta": map[string]any{"stop_reason": "end_turn"}, "usage": usage},
				map[string]any{"type": "message_stop"},
			)
		default:
			writeSSE(w,
				startMsg(),
				map[string]any{"type": "content_block_start", "index": 0, "content_block": map[string]any{
					"type":  "tool_use",
					"id":    "toolu_spawn_1",
					"name":  "subagent_spawn",
					"input": map[string]any{},
				}},
				map[string]any{"type": "content_block_delta", "index": 0, "delta": map[string]any{
					"type":         "input_json_delta",
					"partial_json": `{"profile":"explorer","prompt":"child context check"}`,
				}},
				map[string]any{"type": "content_block_stop", "index": 0},
				map[string]any{"type": "message_delta", "delta": map[string]any{"stop_reason": "tool_use"}, "usage": usage},
				map[string]any{"type": "message_stop"},
			)
		}
	}))
	defer anthropicServer.Close()

	h, cat, _ := newCatalogHarness(t)
	if _, err := cat.Upsert(context.Background(), "anthropic", provider.ConfigInput{
		Name:         "Anthropic",
		Format:       provider.FormatAnthropic,
		BaseURL:      anthropicServer.URL,
		DefaultModel: "claude-sonnet-5-5",
		Models:       []provider.ModelInfo{{ID: "claude-sonnet-5-5", Name: "Claude Sonnet 5.5"}},
		APIKey:       "test-key",
	}); err != nil {
		t.Fatalf("cat.Upsert: %v", err)
	}

	initializeHarness(t, h)
	sessionID := createSession(t, h, 2, t.TempDir(), nil)

	resp, _ := h.call(3, "session/prompt", map[string]any{
		"sessionId": sessionID,
		"prompt":    []any{map[string]any{"type": "text", "text": "spawn a child"}},
	})
	_ = resultOf(t, resp)

	var (
		childSessionID string
		parentSizes    []int
		childSizes     []int
		sawParentIdle  bool
	)
	for !sawParentIdle {
		frame := h.next()
		if frame["method"] != "session/update" {
			continue
		}
		params, _ := frame["params"].(map[string]any)
		sid, _ := params["sessionId"].(string)
		upd, _ := params["update"].(map[string]any)
		switch upd["sessionUpdate"] {
		case "subagent_update":
			if sid == sessionID {
				if cid, _ := upd["sessionId"].(string); cid != "" {
					childSessionID = cid
				}
			}
		case "usage_update":
			sizeVal, _ := upd["size"].(float64)
			if sid == sessionID {
				parentSizes = append(parentSizes, int(sizeVal))
			} else if childSessionID != "" && sid == childSessionID {
				childSizes = append(childSizes, int(sizeVal))
			}
		case "state_update":
			if sid == sessionID && upd["state"] == "idle" {
				sawParentIdle = true
			}
		}
	}

	if len(parentSizes) == 0 {
		t.Fatal("expected at least one parent usage_update")
	}
	for i, size := range parentSizes {
		if size != wantContextWindow {
			t.Fatalf("parent usage_update[%d] size = %d, want %d", i, size, wantContextWindow)
		}
	}
	if len(childSizes) == 0 {
		t.Fatal("expected at least one child usage_update")
	}
	for i, size := range childSizes {
		if size != wantContextWindow {
			t.Fatalf("child usage_update[%d] size = %d, want %d", i, size, wantContextWindow)
		}
	}
}
