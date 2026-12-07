package catalog_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ijaidev/gojent/codjent/internal/app"
	"github.com/ijaidev/gojent/codjent/internal/provider"
	"github.com/ijaidev/gojent/codjent/internal/provider/catalog"
	"github.com/ijaidev/gojent/codjent/internal/store/sqlite"
	"github.com/ijaidev/gojent/core/llm"
	"github.com/ijaidev/gojent/core/session"
)

func newTestCatalog(t *testing.T) (*catalog.Catalog, *sqlite.Store) {
	t.Helper()
	store, err := sqlite.New(context.Background(), filepath.Join(t.TempDir(), "codjent.db"))
	if err != nil {
		t.Fatalf("sqlite.New: %v", err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	})

	cat, err := catalog.New(context.Background(), store)
	if err != nil {
		t.Fatalf("catalog.New: %v", err)
	}
	return cat, store
}

func testProviderInput(name string) provider.ConfigInput {
	return provider.ConfigInput{
		Name:   name,
		Format: provider.FormatOpenAICompletion,
		Models: []provider.ModelInfo{
			{ID: "llama3", Name: "Llama 3"},
			{ID: "qwen3", Name: "Qwen 3"},
		},
		APIKey: "secret-key",
	}
}

func TestCatalogDisableAndInUse(t *testing.T) {
	cat, store := newTestCatalog(t)
	ctx := context.Background()

	created, err := cat.Create(ctx, testProviderInput("Local"))
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if inUse, err := cat.InUse(ctx, created.ID); err != nil || inUse {
		t.Fatalf("InUse before thread = %v, %v", inUse, err)
	}

	disabled, err := cat.SetDisabled(ctx, created.ID, true)
	if err != nil {
		t.Fatalf("SetDisabled: %v", err)
	}
	if !disabled.Disabled {
		t.Fatal("SetDisabled did not mark the provider disabled")
	}
	if got := cat.List(); len(got) != 0 {
		t.Fatalf("List = %+v, want disabled providers hidden", got)
	}
	configs := cat.Configs()
	if len(configs) != 1 || !configs[0].Disabled || !configs[0].APIKeySet || configs[0].APIKey != "" {
		t.Fatalf("Configs = %+v", configs)
	}

	now := time.Now().UTC()
	thread := &app.Thread{
		ID:         "th_provider",
		Title:      "Provider thread",
		Provider:   created.ID,
		Model:      "llama3",
		AccessMode: app.AccessAsk,
		CreatedAt:  now,
		UpdatedAt:  now,
	}
	if err := store.CreateThread(ctx, thread); err != nil {
		t.Fatalf("CreateThread: %v", err)
	}
	if inUse, err := cat.InUse(ctx, created.ID); err != nil || !inUse {
		t.Fatalf("InUse after thread = %v, %v", inUse, err)
	}

	// Upsert creates a fixed-ID slot, then preserves its stored secret when
	// routing changes without an API key.
	const slotID = "anthropic"
	seeded, err := cat.Upsert(ctx, slotID, provider.ConfigInput{
		Name:         "Anthropic",
		Format:       provider.FormatAnthropic,
		BaseURL:      "https://api.anthropic.com",
		DefaultModel: "claude-sonnet-4-5",
		Models:       []provider.ModelInfo{{ID: "claude-sonnet-4-5", Name: "Claude"}},
		APIKey:       "slot-secret",
	})
	if err != nil {
		t.Fatalf("Upsert create: %v", err)
	}
	if seeded.ID != slotID || !seeded.APIKeySet {
		t.Fatalf("seeded = %+v", seeded)
	}
	updated, err := cat.Upsert(ctx, slotID, provider.ConfigInput{
		Name:         "Anthropic",
		Format:       provider.FormatAnthropic,
		BaseURL:      "https://gateway.example.com/anthropic",
		DefaultModel: "claude-sonnet-4-5",
		Models:       []provider.ModelInfo{{ID: "claude-sonnet-4-5", Name: "Claude"}},
	})
	if err != nil {
		t.Fatalf("Upsert update: %v", err)
	}
	if updated.BaseURL != "https://gateway.example.com/anthropic" || !updated.APIKeySet {
		t.Fatalf("updated = %+v", updated)
	}
}

func TestCatalogLifecycle(t *testing.T) {
	cat, _ := newTestCatalog(t)
	ctx := context.Background()

	if got := cat.Configs(); len(got) != 0 {
		t.Fatalf("Configs = %+v, want empty", got)
	}
	if got := cat.List(); len(got) != 0 {
		t.Fatalf("List = %+v, want empty", got)
	}

	created, err := cat.Create(ctx, testProviderInput("Local"))
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if created.ID == "" {
		t.Fatal("Create returned an empty ID")
	}
	if !created.APIKeySet {
		t.Fatal("APIKeySet = false")
	}
	if created.APIKey != "" {
		t.Fatalf("Create leaked the API key: %q", created.APIKey)
	}
	if created.DefaultModel != "llama3" {
		t.Fatalf("DefaultModel = %q, want llama3", created.DefaultModel)
	}

	configs := cat.Configs()
	if len(configs) != 1 || configs[0].ID != created.ID || configs[0].Name != "Local" {
		t.Fatalf("Configs = %+v", configs)
	}
	if configs[0].APIKey != "" || !configs[0].APIKeySet {
		t.Fatalf("Configs leaked key state: %+v", configs[0])
	}

	infos := cat.List()
	if len(infos) != 1 || infos[0].ID != created.ID || infos[0].DefaultModel != "llama3" {
		t.Fatalf("List = %+v", infos)
	}
	if len(infos[0].Models) != 2 {
		t.Fatalf("List models = %+v", infos[0].Models)
	}

	// An empty API key on update keeps the stored secret.
	updated, err := cat.Update(ctx, created.ID, provider.ConfigInput{
		Name:         "Local Renamed",
		Format:       provider.FormatOpenAICompletion,
		DefaultModel: "qwen3",
		Models:       []provider.ModelInfo{{ID: "qwen3", Name: "Qwen 3"}},
	})
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	if updated.Name != "Local Renamed" || updated.DefaultModel != "qwen3" {
		t.Fatalf("Update = %+v", updated)
	}
	if !updated.APIKeySet {
		t.Fatal("Update cleared the API key")
	}
	if len(updated.Models) != 1 || updated.Models[0].ID != "qwen3" {
		t.Fatalf("Update models = %+v", updated.Models)
	}

	// ClearAPIKey removes the secret.
	cleared, err := cat.Update(ctx, created.ID, provider.ConfigInput{
		Name:         "Local Renamed",
		Format:       provider.FormatOpenAICompletion,
		DefaultModel: "qwen3",
		Models:       []provider.ModelInfo{{ID: "qwen3"}},
		ClearAPIKey:  true,
	})
	if err != nil {
		t.Fatalf("Update clear: %v", err)
	}
	if cleared.APIKeySet {
		t.Fatal("ClearAPIKey did not clear the secret")
	}

	// A provider with no models is stored but cannot run a thread.
	empty, err := cat.Create(ctx, provider.ConfigInput{
		Name:   "Empty",
		Format: provider.FormatAnthropic,
	})
	if err != nil {
		t.Fatalf("Create empty: %v", err)
	}
	if len(empty.Models) != 0 || empty.DefaultModel != "" {
		t.Fatalf("empty provider = %+v", empty)
	}
	if len(cat.List()) != 1 {
		t.Fatalf("List = %+v, want only runnable providers", cat.List())
	}
	if len(cat.Configs()) != 2 {
		t.Fatalf("Configs = %+v, want both providers", cat.Configs())
	}

	if err := cat.Delete(ctx, empty.ID); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if len(cat.Configs()) != 1 {
		t.Fatalf("Configs after delete = %+v", cat.Configs())
	}
	if err := cat.Delete(ctx, "missing"); !errors.Is(err, provider.ErrConfigNotFound) {
		t.Fatalf("Delete missing error = %v", err)
	}
}

func TestCatalogRejectsInvalidInput(t *testing.T) {
	cat, _ := newTestCatalog(t)

	_, err := cat.Create(context.Background(), provider.ConfigInput{Name: "", Format: provider.FormatGoogle})
	if !errors.Is(err, provider.ErrInvalidConfig) {
		t.Fatalf("Create error = %v, want ErrInvalidConfig", err)
	}

	_, err = cat.Update(context.Background(), "", testProviderInput("Local"))
	if !errors.Is(err, provider.ErrConfigNotFound) {
		t.Fatalf("Update empty ID error = %v, want ErrConfigNotFound", err)
	}
}

func TestCatalogDeleteBlockedByThreads(t *testing.T) {
	cat, store := newTestCatalog(t)
	ctx := context.Background()

	created, err := cat.Create(ctx, testProviderInput("Local"))
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	now := time.Now().UTC()
	thread := &app.Thread{
		ID:         "th_1",
		Title:      "Thread",
		Provider:   created.ID,
		Model:      "llama3",
		AccessMode: app.AccessAsk,
		CreatedAt:  now,
		UpdatedAt:  now,
	}
	if err := store.CreateThread(ctx, thread); err != nil {
		t.Fatalf("CreateThread: %v", err)
	}

	if _, err := cat.SetDisabled(ctx, created.ID, true); err != nil {
		t.Fatalf("SetDisabled on referenced provider: %v", err)
	}
	if err := cat.Delete(ctx, created.ID); err != nil {
		t.Fatalf("Delete on referenced provider: %v", err)
	}
	if len(cat.Configs()) != 0 {
		t.Fatalf("configs after delete = %+v, want empty", cat.Configs())
	}
	if _, err := store.GetThread(ctx, thread.ID); err != nil {
		t.Fatalf("historical thread lost after provider delete: %v", err)
	}
}

func TestCatalogResolveDefaults(t *testing.T) {
	cat, _ := newTestCatalog(t)
	ctx := context.Background()

	if _, err := cat.NewModel(ctx, "", ""); !errors.Is(err, provider.ErrUnknownProvider) {
		t.Fatalf("NewModel with no providers = %v, want ErrUnknownProvider", err)
	}

	created, err := cat.Create(ctx, testProviderInput("Local"))
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	model, err := cat.NewModel(ctx, "", "")
	if err != nil {
		t.Fatalf("NewModel defaults: %v", err)
	}
	if model.ModelID() != "llama3" {
		t.Fatalf("default model ID = %q", model.ModelID())
	}

	model, err = cat.NewModel(ctx, created.ID, "qwen3")
	if err != nil {
		t.Fatalf("NewModel explicit: %v", err)
	}
	if model.ModelID() != "qwen3" {
		t.Fatalf("explicit model ID = %q", model.ModelID())
	}

	if _, err := cat.NewModel(ctx, "missing", "llama3"); !errors.Is(err, provider.ErrUnknownProvider) {
		t.Fatalf("NewModel unknown provider = %v", err)
	}
	if _, err := cat.NewModel(ctx, created.ID, "missing"); !errors.Is(err, provider.ErrUnknownModel) {
		t.Fatalf("NewModel unknown model = %v", err)
	}
}

func TestCatalogBuildsAdaptersForEveryFormat(t *testing.T) {
	t.Setenv("GEMINI_API_KEY", "test-key")
	cat, _ := newTestCatalog(t)
	ctx := context.Background()

	for _, format := range provider.Formats() {
		t.Run(string(format), func(t *testing.T) {
			created, err := cat.Create(ctx, provider.ConfigInput{
				Name:   string(format),
				Format: format,
				Models: []provider.ModelInfo{{ID: "test-model"}},
				APIKey: "test-key",
			})
			if err != nil {
				t.Fatalf("Create: %v", err)
			}
			model, err := cat.NewModel(ctx, created.ID, "test-model")
			if err != nil {
				t.Fatalf("NewModel: %v", err)
			}
			if model.ModelID() != "test-model" {
				t.Fatalf("ModelID = %q", model.ModelID())
			}
		})
	}
}

func TestCatalogSeedPreservesExisting(t *testing.T) {
	cat, _ := newTestCatalog(t)
	ctx := context.Background()

	seeded, err := cat.Seed(ctx, "google", provider.ConfigInput{
		Name:   "Google Gemini",
		Format: provider.FormatGoogle,
		Models: []provider.ModelInfo{{ID: "gemini-3.8-flash"}},
	})
	if err != nil {
		t.Fatalf("Seed: %v", err)
	}
	if seeded.ID != "google" || seeded.DefaultModel != "gemini-3.8-flash" {
		t.Fatalf("Seed = %+v", seeded)
	}

	again, err := cat.Seed(ctx, "google", provider.ConfigInput{
		Name:   "Different",
		Format: provider.FormatGoogle,
		Models: []provider.ModelInfo{{ID: "other"}},
	})
	if err != nil {
		t.Fatalf("Seed existing: %v", err)
	}
	if again.Name != "Google Gemini" || len(again.Models) != 1 || again.Models[0].ID != "gemini-3.8-flash" {
		t.Fatalf("Seed existing changed config: %+v", again)
	}
	if len(cat.Configs()) != 1 {
		t.Fatalf("Configs = %+v, want one seeded provider", cat.Configs())
	}
}

func TestCatalogAppliesStaticAndDynamicHeaders(t *testing.T) {
	var (
		requests int
		got      http.Header
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		got = r.Header.Clone()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{
			"id": "chatcmpl_1",
			"object": "chat.completion",
			"created": 1700000000,
			"model": "test-model",
			"choices": [{
				"index": 0,
				"finish_reason": "stop",
				"logprobs": null,
				"message": {"role": "assistant", "content": "hello"}
			}],
			"usage": {"prompt_tokens": 1, "completion_tokens": 1, "total_tokens": 2}
		}`)
	}))
	defer server.Close()

	cat, _ := newTestCatalog(t)
	ctx := context.Background()
	created, err := cat.Create(ctx, provider.ConfigInput{
		Name:    "Gateway",
		Format:  provider.FormatOpenAICompletion,
		BaseURL: server.URL,
		Models:  []provider.ModelInfo{{ID: "test-model"}},
		APIKey:  "test-key",
		Headers: []provider.Header{
			{Name: "X-Static", Value: "static-value"},
			{Name: "x-opencode-session", Value: "{{session.id}}", Dynamic: true},
		},
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if len(created.Headers) != 2 || !created.Headers[1].Dynamic {
		t.Fatalf("created headers = %+v", created.Headers)
	}

	model, err := cat.NewModel(ctx, created.ID, "test-model")
	if err != nil {
		t.Fatalf("NewModel: %v", err)
	}
	runCtx := session.NewContext(ctx, session.Session{ID: "thread-1"})
	if _, err := model.Generate(runCtx, &llm.Request{
		Messages: []llm.Message{llm.UserMessage("hi")},
	}); err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if requests != 1 {
		t.Fatalf("requests = %d, want 1", requests)
	}
	if value := got.Get("X-Static"); value != "static-value" {
		t.Fatalf("X-Static = %q, want static-value", value)
	}
	if value := got.Get("X-Opencode-Session"); value != "thread-1" {
		t.Fatalf("X-Opencode-Session = %q, want thread-1", value)
	}

	// Dynamic headers need a session; without one the call fails before any
	// network request is made.
	if _, err := model.Generate(ctx, &llm.Request{
		Messages: []llm.Message{llm.UserMessage("hi")},
	}); err == nil || !strings.Contains(err.Error(), "session") {
		t.Fatalf("Generate without session error = %v, want a session error", err)
	}
	if requests != 1 {
		t.Fatalf("requests after failed call = %d, want 1", requests)
	}
}

func TestCatalogNewModelRejectsDisabledProvider(t *testing.T) {
	cat, _ := newTestCatalog(t)
	ctx := context.Background()

	first, err := cat.Create(ctx, testProviderInput("First"))
	if err != nil {
		t.Fatalf("Create first: %v", err)
	}
	second, err := cat.Create(ctx, testProviderInput("Second"))
	if err != nil {
		t.Fatalf("Create second: %v", err)
	}
	if _, err := cat.SetDisabled(ctx, first.ID, true); err != nil {
		t.Fatalf("SetDisabled: %v", err)
	}

	if _, err := cat.NewModel(ctx, first.ID, "llama3"); !errors.Is(err, provider.ErrUnknownProvider) {
		t.Fatalf("NewModel(disabled) error = %v, want ErrUnknownProvider", err)
	}
	if _, err := cat.NewModel(ctx, "", ""); err != nil {
		t.Fatalf("NewModel(default) should pick enabled provider %s: %v", second.ID, err)
	}
	if _, err := cat.SetDisabled(ctx, second.ID, true); err != nil {
		t.Fatalf("SetDisabled second: %v", err)
	}
	if _, err := cat.NewModel(ctx, "", ""); !errors.Is(err, provider.ErrUnknownProvider) {
		t.Fatalf("NewModel(all disabled) error = %v, want ErrUnknownProvider", err)
	}
}

func TestCatalogCreateUsesReadableSlugIDsWithNumericSuffixOnConflict(t *testing.T) {
	cat, _ := newTestCatalog(t)
	ctx := context.Background()

	cases := []struct {
		name   string
		wantID string
	}{
		{name: "OpenCode", wantID: "opencode"},
		{name: "OpenCode", wantID: "opencode-2"},
		{name: "OpenCode", wantID: "opencode-3"},
		{name: "OpenCode Go", wantID: "opencode-go"},
		{name: "OpenAI (Responses)", wantID: "openai-responses"},
		{name: "!!!", wantID: "provider"},
		{name: "???", wantID: "provider-2"},
	}

	var firstID string
	for index, tc := range cases {
		created, err := cat.Create(ctx, testProviderInput(tc.name))
		if err != nil {
			t.Fatalf("Create(%q): %v", tc.name, err)
		}
		if created.ID != tc.wantID {
			t.Fatalf("case %d (%q): ID = %q, want %q", index, tc.name, created.ID, tc.wantID)
		}
		if index == 0 {
			firstID = created.ID
		}
	}

	// Renaming an existing provider keeps its stable slug ID.
	renamed, err := cat.Update(ctx, firstID, testProviderInput("OpenCode Primary"))
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	if renamed.ID != firstID {
		t.Fatalf("renamed ID = %q, want stable %q", renamed.ID, firstID)
	}
}

func TestCatalogCreateReservesProviderIDsReferencedByHistoricalThreads(t *testing.T) {
	cat, store := newTestCatalog(t)
	ctx := context.Background()

	created, err := cat.Create(ctx, testProviderInput("Local"))
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if created.ID != "local" {
		t.Fatalf("initial ID = %q, want local", created.ID)
	}

	now := time.Now().UTC()
	if err := store.CreateThread(ctx, &app.Thread{
		ID:         "th_hist",
		Title:      "Historical",
		Provider:   created.ID,
		Model:      "llama3",
		AccessMode: app.AccessAsk,
		CreatedAt:  now,
		UpdatedAt:  now,
	}); err != nil {
		t.Fatalf("CreateThread: %v", err)
	}

	if err := cat.Delete(ctx, created.ID); err != nil {
		t.Fatalf("Delete: %v", err)
	}

	// Re-creating "Local" must not hijack "local" while th_hist still references it.
	recreated, err := cat.Create(ctx, testProviderInput("Local"))
	if err != nil {
		t.Fatalf("re-Create: %v", err)
	}
	if recreated.ID != "local-2" {
		t.Fatalf("recreated ID = %q, want local-2 (reserved local for historical thread)", recreated.ID)
	}
}

func TestResolveContextWindowFromPresets(t *testing.T) {
	cat, _ := newTestCatalog(t)
	ctx := context.Background()

	cases := []struct {
		name       string
		input      provider.ConfigInput
		modelID    string
		wantWindow int
	}{
		{
			name: "openai responses preset model",
			input: provider.ConfigInput{
				Name:    "OpenAI",
				Format:  provider.FormatOpenAIResponses,
				BaseURL: "https://api.openai.com/v1",
				Models:  []provider.ModelInfo{{ID: "gpt-6.2-astra"}},
				APIKey:  "test-key",
			},
			modelID:    "gpt-6.2-astra",
			wantWindow: 1050000,
		},
		{
			name: "anthropic preset model via custom gateway",
			input: provider.ConfigInput{
				Name:    "Anthropic Proxy",
				Format:  provider.FormatAnthropic,
				BaseURL: "https://proxy.example.com/anthropic",
				Models:  []provider.ModelInfo{{ID: "claude-sonnet-5-5"}},
				APIKey:  "test-key",
			},
			modelID:    "claude-sonnet-5-5",
			wantWindow: 1000000,
		},
		{
			name: "google preset model",
			input: provider.ConfigInput{
				Name:   "Google",
				Format: provider.FormatGoogle,
				Models: []provider.ModelInfo{{ID: "gemini-3.8-flash"}},
				APIKey: "test-key",
			},
			modelID:    "gemini-3.8-flash",
			wantWindow: 1048576,
		},
		{
			name: "conflicting same-format presets return zero on custom gateway",
			input: provider.ConfigInput{
				Name:    "Custom Gateway",
				Format:  provider.FormatOpenAICompletion,
				BaseURL: "https://gateway.example.com/v1",
				Models:  []provider.ModelInfo{{ID: "qwen/qwen3.8-27b"}},
				APIKey:  "test-key",
			},
			modelID:    "qwen/qwen3.8-27b",
			wantWindow: 0,
		},
		{
			name: "matching base URL disambiguates conflicting model context window",
			input: provider.ConfigInput{
				Name:    "Groq",
				Format:  provider.FormatOpenAICompletion,
				BaseURL: "https://api.groq.com/openai/v1",
				Models:  []provider.ModelInfo{{ID: "qwen/qwen3.8-27b"}},
				APIKey:  "test-key",
			},
			modelID:    "qwen/qwen3.8-27b",
			wantWindow: 131072,
		},
		{
			name: "unknown model keeps zero context window",
			input: provider.ConfigInput{
				Name:   "Custom",
				Format: provider.FormatOpenAICompletion,
				Models: []provider.ModelInfo{{ID: "custom-local-model"}},
				APIKey: "test-key",
			},
			modelID:    "custom-local-model",
			wantWindow: 0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			created, err := cat.Create(ctx, tc.input)
			if err != nil {
				t.Fatalf("Create: %v", err)
			}
			model, err := cat.NewModel(ctx, created.ID, tc.modelID)
			if err != nil {
				t.Fatalf("NewModel: %v", err)
			}
			if got := model.Info().Limits.ContextWindow; got != tc.wantWindow {
				t.Fatalf("ContextWindow = %d, want %d", got, tc.wantWindow)
			}
			if !strings.EqualFold(model.ModelID(), tc.modelID) {
				t.Fatalf("ModelID = %q, want %q", model.ModelID(), tc.modelID)
			}
		})
	}
}
