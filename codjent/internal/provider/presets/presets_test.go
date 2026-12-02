package presets

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ijaidev/gojent/codjent/internal/provider"
)

const sampleModelsDevJSON = `{
  "openai": {
    "name": "OpenAI",
    "models": {
      "gpt-5": {
        "id": "gpt-5",
        "name": "GPT-5",
        "family": "gpt-5",
        "reasoning": true,
        "tool_call": true,
        "release_date": "2026-01-15",
        "modalities": {"input": ["text", "image"], "output": ["text"]},
        "limit": {"context": 400000, "output": 128000}
      },
      "gpt-5-mini": {
        "id": "gpt-5-mini",
        "name": "GPT-5 Mini",
        "family": "gpt-5-mini",
        "reasoning": true,
        "tool_call": true,
        "release_date": "2026-01-15",
        "modalities": {"input": ["text"], "output": ["text"]},
        "limit": {"context": 400000, "output": 64000}
      },
      "gpt-4-deprecated": {
        "id": "gpt-4-deprecated",
        "name": "Deprecated GPT-4",
        "family": "gpt-4",
        "tool_call": true,
        "status": "deprecated",
        "release_date": "2023-03-01",
        "modalities": {"input": ["text"], "output": ["text"]},
        "limit": {"context": 8192, "output": 4096}
      },
      "text-embedding-3-large": {
        "id": "text-embedding-3-large",
        "name": "Embedding",
        "tool_call": true,
        "release_date": "2024-01-25",
        "modalities": {"input": ["text"], "output": ["text"]}
      },
      "o1-no-tools": {
        "id": "o1-no-tools",
        "name": "No Tools",
        "tool_call": false,
        "release_date": "2024-09-12",
        "modalities": {"input": ["text"], "output": ["text"]}
      }
    }
  },
  "anthropic": {
    "name": "Anthropic",
    "models": {
      "claude-sonnet-4-5": {
        "id": "claude-sonnet-4-5",
        "name": "Claude Sonnet 4.5",
        "family": "claude-sonnet",
        "reasoning": true,
        "tool_call": true,
        "release_date": "2026-02-01",
        "modalities": {"input": ["text", "image"], "output": ["text"]},
        "limit": {"context": 200000, "output": 64000}
      }
    }
  },
  "google": {
    "name": "Google",
    "models": {
      "gemini-2.5-pro": {
        "id": "gemini-2.5-pro",
        "name": "Gemini 2.5 Pro",
        "family": "gemini-pro",
        "reasoning": true,
        "tool_call": true,
        "release_date": "2026-01-20",
        "modalities": {"input": ["text", "image"], "output": ["text"]},
        "limit": {"context": 1048576, "output": 65536}
      }
    }
  }
}`

const sampleOpenRouterJSON = `{
  "data": [
    {
      "id": "anthropic/claude-sonnet-4.5",
      "name": "Anthropic: Claude Sonnet 4.5",
      "context_length": 200000,
      "created": 1769904000,
      "supported_parameters": ["tools", "reasoning"],
      "architecture": {"input_modalities": ["text", "image"], "output_modalities": ["text"]}
    },
    {
      "id": "openai/gpt-5",
      "name": "OpenAI: GPT-5",
      "context_length": 400000,
      "created": 1768435200,
      "supported_parameters": ["tools", "reasoning"],
      "architecture": {"input_modalities": ["text"], "output_modalities": ["text"]}
    },
    {
      "id": "google/gemini-2.5-pro:free",
      "name": "Google: Gemini 2.5 Pro (free)",
      "context_length": 1000000,
      "created": 1769904001,
      "supported_parameters": ["tools"],
      "architecture": {"input_modalities": ["text"], "output_modalities": ["text"]}
    },
    {
      "id": "vendor/no-tools-model",
      "name": "No Tools",
      "context_length": 32000,
      "created": 1769904002,
      "supported_parameters": ["temperature"],
      "architecture": {"input_modalities": ["text"], "output_modalities": ["text"]}
    }
  ]
}`

func TestEmbeddedCatalogValidAndOffline(t *testing.T) {
	cat, err := Embedded()
	if err != nil {
		t.Fatalf("Embedded() error = %v", err)
	}
	if cat.Version != CatalogVersion {
		t.Fatalf("Version = %d, want %d", cat.Version, CatalogVersion)
	}

	required := []string{"openai", "openai-chat", "anthropic", "google", "openrouter", "ollama", "lmstudio"}
	for _, id := range required {
		preset, ok := cat.Find(id)
		if !ok {
			t.Fatalf("missing required preset %q", id)
		}
		if !preset.Format.Valid() {
			t.Fatalf("preset %q has invalid format %q", id, preset.Format)
		}
		if preset.Local {
			continue
		}
		if len(preset.Models) == 0 {
			t.Fatalf("cloud preset %q has no models", id)
		}
		rec := preset.RecommendedModels()
		if len(rec) == 0 {
			t.Fatalf("cloud preset %q has no recommended models", id)
		}
		limit := MaxRecommendedStandard
		if id == "openrouter" {
			limit = MaxRecommendedAggregator
		}
		if len(rec) > limit {
			t.Fatalf("preset %q recommended count = %d, exceeds cap %d", id, len(rec), limit)
		}
		if preset.DefaultModel == "" {
			t.Fatalf("cloud preset %q has empty DefaultModel", id)
		}
	}
}

func TestBuildCatalogFiltersAndAlgorithmicDefaults(t *testing.T) {
	cat, err := BuildCatalog([]byte(sampleModelsDevJSON), []byte(sampleOpenRouterJSON), time.Date(2026, 2, 10, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("BuildCatalog() error = %v", err)
	}

	openai, ok := cat.Find("openai")
	if !ok {
		t.Fatal("missing openai preset")
	}
	if len(openai.Models) != 2 {
		t.Fatalf("openai models = %v, want 2 usable models", openai.Models)
	}
	for _, m := range openai.Models {
		if m.ID == "gpt-4-deprecated" || m.ID == "text-embedding-3-large" || m.ID == "o1-no-tools" {
			t.Fatalf("unusable model %q was not filtered out", m.ID)
		}
	}

	openrouter, ok := cat.Find("openrouter")
	if !ok {
		t.Fatal("missing openrouter preset")
	}
	if len(openrouter.Models) != 3 {
		t.Fatalf("openrouter models = %v, want 3 tool-capable models", openrouter.Models)
	}
	for _, rec := range openrouter.RecommendedModels() {
		if strings.Contains(rec.ID, ":free") {
			t.Fatalf("variant suffix model %q should not be pre-selected as recommended", rec.ID)
		}
	}
}

func TestManagerRefreshCachesAndPreservesPreviousOnFailure(t *testing.T) {
	var failUpstream bool
	var invalidJSON bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if failUpstream {
			http.Error(w, "boom", http.StatusBadGateway)
			return
		}
		if invalidJSON {
			_, _ = w.Write([]byte("{not valid json"))
			return
		}
		switch r.URL.Path {
		case "/models.dev":
			_, _ = w.Write([]byte(sampleModelsDevJSON))
		case "/openrouter":
			_, _ = w.Write([]byte(sampleOpenRouterJSON))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cachePath := filepath.Join(t.TempDir(), "preset-catalog.json")
	mgr := &Manager{
		CachePath:     cachePath,
		ModelsDevURL:  srv.URL + "/models.dev",
		OpenRouterURL: srv.URL + "/openrouter",
		HTTPClient:    srv.Client(),
		Timeout:       2 * time.Second,
		Now:           func() time.Time { return time.Date(2026, 2, 10, 12, 0, 0, 0, time.UTC) },
	}

	// Initially loads embedded snapshot.
	_, source, err := mgr.Load()
	if err != nil {
		t.Fatalf("initial Load() error = %v", err)
	}
	if source != SourceEmbedded {
		t.Fatalf("initial Load() source = %q, want %q", source, SourceEmbedded)
	}

	// Successful refresh updates cache atomically.
	refreshed, err := mgr.Refresh(context.Background())
	if err != nil {
		t.Fatalf("Refresh() error = %v", err)
	}
	if refreshed.GeneratedAt != "2026-02-10T12:00:00Z" {
		t.Fatalf("GeneratedAt = %q", refreshed.GeneratedAt)
	}
	loaded, source, err := mgr.Load()
	if err != nil {
		t.Fatalf("cached Load() error = %v", err)
	}
	if source != SourceCached {
		t.Fatalf("cached Load() source = %q, want %q", source, SourceCached)
	}
	if loaded.GeneratedAt != "2026-02-10T12:00:00Z" {
		t.Fatalf("loaded GeneratedAt = %q", loaded.GeneratedAt)
	}

	// Failed HTTP refresh preserves previous valid cache.
	failUpstream = true
	if _, err := mgr.Refresh(context.Background()); err == nil {
		t.Fatal("Refresh() with HTTP 502 succeeded, want error")
	}
	afterFail, source, err := mgr.Load()
	if err != nil || source != SourceCached || afterFail.GeneratedAt != "2026-02-10T12:00:00Z" {
		t.Fatalf("cache was not preserved after HTTP failure: source=%q gen=%q err=%v", source, afterFail.GeneratedAt, err)
	}

	// Invalid JSON refresh also preserves previous valid cache.
	failUpstream = false
	invalidJSON = true
	if _, err := mgr.Refresh(context.Background()); err == nil {
		t.Fatal("Refresh() with invalid JSON succeeded, want error")
	}
	afterBadJSON, source, err := mgr.Load()
	if err != nil || source != SourceCached || afterBadJSON.GeneratedAt != "2026-02-10T12:00:00Z" {
		t.Fatalf("cache was not preserved after invalid JSON: source=%q gen=%q err=%v", source, afterBadJSON.GeneratedAt, err)
	}

	// Corrupt cache file on disk falls back safely to embedded snapshot.
	if err := os.WriteFile(cachePath, []byte("corrupt"), 0o600); err != nil {
		t.Fatalf("corrupt cache write: %v", err)
	}
	_, source, err = mgr.Load()
	if err != nil || source != SourceEmbedded {
		t.Fatalf("Load() on corrupt cache: source=%q err=%v, want embedded fallback", source, err)
	}
}

func TestDiscoverModelsOpenAIAnthropicGoogleAndErrors(t *testing.T) {
	var lastAuth, lastCustom, lastDynamic string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastAuth = r.Header.Get("Authorization")
		lastCustom = r.Header.Get("X-Static")
		lastDynamic = r.Header.Get("X-Dynamic")
		switch r.URL.Path {
		case "/v1/models":
			if r.Header.Get("x-api-key") != "" {
				_, _ = w.Write([]byte(`{"data":[{"id":"claude-sonnet-4-5","display_name":"Claude Sonnet 4.5"}]}`))
				return
			}
			_, _ = w.Write([]byte(`{"data":[
				{"id":"qwen2.5-coder:32b"},
				{"id":"nomic-embed-text"},
				{"id":"whisper-1"}
			]}`))
		case "/v1beta/models":
			_, _ = w.Write([]byte(`{"models":[
				{"name":"models/gemini-2.5-pro","displayName":"Gemini 2.5 Pro","supportedGenerationMethods":["generateContent"]},
				{"name":"models/text-embedding-004","displayName":"Embed","supportedGenerationMethods":["embedContent"]}
			]}`))
		case "/slow/models":
			<-r.Context().Done()
		default:
			http.Error(w, "nope", http.StatusUnauthorized)
		}
	}))
	defer srv.Close()

	// OpenAI-compatible filters out embeddings/whisper and applies static headers only.
	models, err := DiscoverModels(context.Background(), DiscoveryRequest{
		Format:  provider.FormatOpenAICompletion,
		BaseURL: srv.URL + "/v1",
		APIKey:  "sk-secret-key",
		Headers: []provider.Header{
			{Name: "X-Static", Value: "yes", Dynamic: false},
			{Name: "X-Dynamic", Value: "{{session.id}}", Dynamic: true},
		},
		HTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatalf("DiscoverModels(openai) error = %v", err)
	}
	if len(models) != 1 || models[0].ID != "qwen2.5-coder:32b" {
		t.Fatalf("openai discovered = %v, want only qwen2.5-coder:32b", models)
	}
	if lastAuth != "Bearer sk-secret-key" || lastCustom != "yes" || lastDynamic != "" {
		t.Fatalf("headers mismatch: auth=%q static=%q dynamic=%q", lastAuth, lastCustom, lastDynamic)
	}

	// Anthropic parses display_name.
	anthropicModels, err := DiscoverModels(context.Background(), DiscoveryRequest{
		Format:     provider.FormatAnthropic,
		BaseURL:    srv.URL,
		APIKey:     "ant-key",
		HTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatalf("DiscoverModels(anthropic) error = %v", err)
	}
	if len(anthropicModels) != 1 || anthropicModels[0].Name != "Claude Sonnet 4.5" {
		t.Fatalf("anthropic discovered = %v", anthropicModels)
	}

	// Google strips models/ prefix and filters by generateContent.
	googleModels, err := DiscoverModels(context.Background(), DiscoveryRequest{
		Format:     provider.FormatGoogle,
		BaseURL:    srv.URL,
		APIKey:     "goog-key",
		HTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatalf("DiscoverModels(google) error = %v", err)
	}
	if len(googleModels) != 1 || googleModels[0].ID != "gemini-2.5-pro" {
		t.Fatalf("google discovered = %v", googleModels)
	}

	// Timeout returns bounded error without leaking secret.
	_, err = DiscoverModels(context.Background(), DiscoveryRequest{
		Format:     provider.FormatOpenAICompletion,
		BaseURL:    srv.URL + "/slow",
		APIKey:     "super-secret-token",
		HTTPClient: srv.Client(),
		Timeout:    40 * time.Millisecond,
	})
	if err == nil {
		t.Fatal("DiscoverModels(slow) succeeded, want timeout error")
	}
	if strings.Contains(err.Error(), "super-secret-token") {
		t.Fatalf("error leaked secret: %v", err)
	}
}

func TestRefreshPreservesMissingCloudPresetsFromBaseline(t *testing.T) {
	// sampleModelsDevJSON has openai, anthropic, google — but omits groq, deepseek, xai, mistral.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/models.dev":
			_, _ = w.Write([]byte(sampleModelsDevJSON))
		case "/openrouter":
			_, _ = w.Write([]byte(sampleOpenRouterJSON))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cachePath := filepath.Join(t.TempDir(), "preset-catalog.json")
	mgr := &Manager{
		CachePath:     cachePath,
		ModelsDevURL:  srv.URL + "/models.dev",
		OpenRouterURL: srv.URL + "/openrouter",
		HTTPClient:    srv.Client(),
		Timeout:       2 * time.Second,
	}

	refreshed, err := mgr.Refresh(context.Background())
	if err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	groq, ok := refreshed.Find("groq")
	if !ok {
		t.Fatal("missing groq preset after partial refresh")
	}
	if len(groq.Models) == 0 || groq.DefaultModel == "" {
		t.Fatalf("groq lost baseline models after partial refresh: %+v", groq)
	}
	ollama, ok := refreshed.Find("ollama")
	if !ok || !ollama.Local || len(ollama.Models) != 0 {
		t.Fatalf("local preset ollama unexpected: %+v", ollama)
	}
}

func TestDiscoverModelsSecurityAndEmbeddingOnlyRejection(t *testing.T) {
	// Remote plaintext HTTP with credentials must be rejected before any request.
	if _, err := DiscoverModels(context.Background(), DiscoveryRequest{
		Format:  provider.FormatOpenAICompletion,
		BaseURL: "http://api.example.invalid/v1",
		APIKey:  "sk-plaintext-test",
	}); err == nil {
		t.Fatal("expected error for credentialed non-loopback HTTP endpoint")
	}
	if _, err := DiscoverModels(context.Background(), DiscoveryRequest{
		Format:  provider.FormatOpenAICompletion,
		BaseURL: "http://api.example.invalid/v1",
		Headers: []provider.Header{{Name: "Authorization", Value: "Bearer secret"}},
	}); err == nil {
		t.Fatal("expected error for sensitive static header over non-loopback HTTP")
	}

	// Cross-origin redirect from credentialed HTTPS endpoint must be blocked.
	targetHit := false
	target := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		targetHit = true
		_, _ = w.Write([]byte(`{"data":[{"id":"claude-sonnet-4-5"}]}`))
	}))
	defer target.Close()

	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/v1/models", http.StatusFound)
	}))
	defer origin.Close()

	if _, err := DiscoverModels(context.Background(), DiscoveryRequest{
		Format:     provider.FormatAnthropic,
		BaseURL:    origin.URL,
		APIKey:     "ant-secret-key",
		HTTPClient: origin.Client(),
	}); err == nil {
		t.Fatal("expected error for cross-origin redirect on credentialed discovery")
	}
	if targetHit {
		t.Fatal("cross-origin redirect target received credentialed request")
	}

	// Embedding-only OpenAI-compatible endpoint must return error instead of restoring rejected models.
	embedOnly := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"data":[{"id":"nomic-embed-text"}]}`))
	}))
	defer embedOnly.Close()

	if _, err := DiscoverModels(context.Background(), DiscoveryRequest{
		Format:     provider.FormatOpenAICompletion,
		BaseURL:    embedOnly.URL + "/v1",
		HTTPClient: embedOnly.Client(),
	}); err == nil {
		t.Fatal("expected no-selectable-models error for embedding-only endpoint")
	}
}
