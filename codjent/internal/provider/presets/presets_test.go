package presets

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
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

type countingRoundTripper struct {
	calls int
	fn    func(*http.Request) (*http.Response, error)
}

func (c *countingRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) {
	c.calls++
	return c.fn(r)
}

func jsonResponse(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func TestDiscoverModelsSecurityAndEmbeddingOnlyRejection(t *testing.T) {
	// Remote plaintext HTTP with credentials or any non-empty static header must
	// be rejected before any transport call is made.
	rt := &countingRoundTripper{
		fn: func(_ *http.Request) (*http.Response, error) {
			return jsonResponse(http.StatusOK, `{"data":[{"id":"should-not-run"}]}`), nil
		},
	}
	client := &http.Client{Transport: rt}

	if _, err := DiscoverModels(context.Background(), DiscoveryRequest{
		Format:     provider.FormatOpenAICompletion,
		BaseURL:    "http://api.example.invalid/v1",
		APIKey:     "sk-plaintext-test",
		HTTPClient: client,
	}); err == nil {
		t.Fatal("expected error for credentialed non-loopback HTTP endpoint")
	}
	if _, err := DiscoverModels(context.Background(), DiscoveryRequest{
		Format:     provider.FormatOpenAICompletion,
		BaseURL:    "http://api.example.invalid/v1",
		Headers:    []provider.Header{{Name: "Authorization", Value: "Bearer secret"}},
		HTTPClient: client,
	}); err == nil {
		t.Fatal("expected error for sensitive static header over non-loopback HTTP")
	}
	if _, err := DiscoverModels(context.Background(), DiscoveryRequest{
		Format:     provider.FormatOpenAICompletion,
		BaseURL:    "http://api.example.invalid/v1",
		Headers:    []provider.Header{{Name: "X-Custom-Header", Value: "custom-val"}},
		HTTPClient: client,
	}); err == nil {
		t.Fatal("expected error for arbitrary static header over non-loopback HTTP")
	}
	if rt.calls != 0 {
		t.Fatalf("transport was called %d times despite pre-flight HTTPS policy rejection", rt.calls)
	}

	// Cross-origin redirect from credentialed HTTPS endpoint must be blocked and
	// never leak redirect destination or credentials in errors.
	targetHit := false
	target := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		targetHit = true
		_, _ = w.Write([]byte(`{"data":[{"id":"claude-sonnet-4-5"}]}`))
	}))
	defer target.Close()

	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/v1/models?leak=secret-redirect-param", http.StatusFound)
	}))
	defer origin.Close()

	_, err := DiscoverModels(context.Background(), DiscoveryRequest{
		Format:     provider.FormatAnthropic,
		BaseURL:    origin.URL,
		APIKey:     "ant-secret-key",
		HTTPClient: origin.Client(),
	})
	if err == nil {
		t.Fatal("expected error for cross-origin redirect on credentialed discovery")
	}
	if strings.Contains(err.Error(), "secret-redirect-param") || strings.Contains(err.Error(), target.URL) || strings.Contains(err.Error(), "ant-secret-key") {
		t.Fatalf("redirect error leaked sensitive details: %v", err)
	}
	if targetHit {
		t.Fatal("cross-origin redirect target received credentialed request")
	}

	// Cross-origin redirect must also be blocked with a custom Secret header and no API key.
	_, err = DiscoverModels(context.Background(), DiscoveryRequest{
		Format:     provider.FormatOpenAICompletion,
		BaseURL:    origin.URL,
		Headers:    []provider.Header{{Name: "X-Access", Value: "custom-secret-token", Secret: true}},
		HTTPClient: origin.Client(),
	})
	if err == nil {
		t.Fatal("expected error for cross-origin redirect with custom secret header and empty API key")
	}
	if strings.Contains(err.Error(), "secret-redirect-param") || strings.Contains(err.Error(), target.URL) || strings.Contains(err.Error(), "custom-secret-token") {
		t.Fatalf("redirect error leaked sensitive details: %v", err)
	}
	if targetHit {
		t.Fatal("cross-origin redirect target received custom secret header request")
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

func TestDiscoverModelsEndpointURLHandlingAndRedactedErrors(t *testing.T) {
	// Empty-path host "https://models" must resolve to /models (OpenAI),
	// /v1/models (Anthropic), and /v1beta/models (Google) rather than matching
	// the "://models" host against "/models".
	var gotPaths []string
	rt := &countingRoundTripper{
		fn: func(r *http.Request) (*http.Response, error) {
			gotPaths = append(gotPaths, r.URL.Path)
			switch r.URL.Path {
			case "/models":
				return jsonResponse(http.StatusOK, `{"data":[{"id":"gpt-5"}]}`), nil
			case "/v1/models":
				return jsonResponse(http.StatusOK, `{"data":[{"id":"claude-sonnet-4-5"}]}`), nil
			case "/v1beta/models":
				return jsonResponse(http.StatusOK, `{"models":[{"name":"models/gemini-2.5-pro","supportedGenerationMethods":["generateContent"]}]}`), nil
			default:
				return jsonResponse(http.StatusNotFound, `{}`), nil
			}
		},
	}
	client := &http.Client{Transport: rt}

	if models, err := DiscoverModels(context.Background(), DiscoveryRequest{
		Format:     provider.FormatOpenAICompletion,
		BaseURL:    "https://models",
		HTTPClient: client,
	}); err != nil || len(models) != 1 || models[0].ID != "gpt-5" {
		t.Fatalf("OpenAI https://models discovery = %+v, err=%v", models, err)
	}
	if models, err := DiscoverModels(context.Background(), DiscoveryRequest{
		Format:     provider.FormatAnthropic,
		BaseURL:    "https://models",
		HTTPClient: client,
	}); err != nil || len(models) != 1 || models[0].ID != "claude-sonnet-4-5" {
		t.Fatalf("Anthropic https://models discovery = %+v, err=%v", models, err)
	}
	if models, err := DiscoverModels(context.Background(), DiscoveryRequest{
		Format:     provider.FormatGoogle,
		BaseURL:    "https://models",
		HTTPClient: client,
	}); err != nil || len(models) != 1 || models[0].ID != "gemini-2.5-pro" {
		t.Fatalf("Google https://models discovery = %+v, err=%v", models, err)
	}
	if len(gotPaths) != 3 || gotPaths[0] != "/models" || gotPaths[1] != "/v1/models" || gotPaths[2] != "/v1beta/models" {
		t.Fatalf("unexpected resolved discovery paths: %v", gotPaths)
	}

	// Escaped path separators (%2F) must be preserved when appending /models.
	escapedEndpoint, epErr := discoveryEndpoint(provider.FormatOpenAICompletion, "https://gateway.example/tenant/team%2Fblue/v1")
	if epErr != nil {
		t.Fatalf("discoveryEndpoint(escaped): %v", epErr)
	}
	if escapedEndpoint != "https://gateway.example/tenant/team%2Fblue/v1/models" {
		t.Fatalf("escapedEndpoint = %q, want preserved %%2F separator", escapedEndpoint)
	}

	// Trailing ForceQuery ("https://api.example.com/v1?") must be rejected before any request.
	beforeCalls := rt.calls
	if _, err := DiscoverModels(context.Background(), DiscoveryRequest{
		Format:     provider.FormatOpenAICompletion,
		BaseURL:    "https://api.example.com/v1?",
		HTTPClient: client,
	}); err == nil {
		t.Fatal("expected error for ForceQuery base URL")
	}
	if rt.calls != beforeCalls {
		t.Fatalf("ForceQuery URL triggered %d transport call(s), want 0", rt.calls-beforeCalls)
	}

	// Transport *url.Error containing secret query/user info must be redacted.
	leakRT := &countingRoundTripper{
		fn: func(_ *http.Request) (*http.Response, error) {
			return nil, &url.Error{
				Op:  "Get",
				URL: "https://user:rawpass@evil.invalid/v1/models?token=topsecret999",
				Err: errors.New("dial tcp 192.0.2.1:443: topsecret-internal"),
			}
		},
	}
	_, err := DiscoverModels(context.Background(), DiscoveryRequest{
		Format:     provider.FormatOpenAICompletion,
		BaseURL:    "https://api.example.com/v1",
		HTTPClient: &http.Client{Transport: leakRT},
	})
	if err == nil {
		t.Fatal("expected transport error")
	}
	for _, secret := range []string{"rawpass", "evil.invalid", "topsecret999", "topsecret-internal"} {
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("redacted transport error leaked %q: %v", secret, err)
		}
	}
}

func TestDiscoverModelsPaginationAnthropicAndGoogleAndCaps(t *testing.T) {
	// Anthropic cursor pagination (has_more + after_id).
	var antCalls int
	antRT := &countingRoundTripper{
		fn: func(r *http.Request) (*http.Response, error) {
			antCalls++
			after := r.URL.Query().Get("after_id")
			switch after {
			case "":
				return jsonResponse(http.StatusOK, `{"data":[{"id":"claude-sonnet-4-5","display_name":"Claude Sonnet 4.5"}],"has_more":true,"last_id":"claude-sonnet-4-5"}`), nil
			case "claude-sonnet-4-5":
				return jsonResponse(http.StatusOK, `{"data":[{"id":"claude-haiku-4-5","display_name":"Claude Haiku 4.5"}],"has_more":false}`), nil
			default:
				return jsonResponse(http.StatusBadRequest, `{}`), nil
			}
		},
	}
	antModels, err := DiscoverModels(context.Background(), DiscoveryRequest{
		Format:     provider.FormatAnthropic,
		BaseURL:    "https://api.anthropic.com",
		HTTPClient: &http.Client{Transport: antRT},
	})
	if err != nil {
		t.Fatalf("Anthropic paginated discovery error = %v", err)
	}
	if antCalls != 2 || len(antModels) != 2 {
		t.Fatalf("Anthropic calls=%d models=%+v, want 2 calls and 2 models", antCalls, antModels)
	}

	// Google pageToken pagination (nextPageToken + pageToken).
	var googleCalls int
	googleRT := &countingRoundTripper{
		fn: func(r *http.Request) (*http.Response, error) {
			googleCalls++
			tok := r.URL.Query().Get("pageToken")
			switch tok {
			case "":
				return jsonResponse(http.StatusOK, `{"models":[{"name":"models/gemini-2.5-pro","displayName":"Gemini 2.5 Pro","supportedGenerationMethods":["generateContent"]}],"nextPageToken":"page-2"}`), nil
			case "page-2":
				return jsonResponse(http.StatusOK, `{"models":[{"name":"models/gemini-2.5-flash","displayName":"Gemini 2.5 Flash","supportedGenerationMethods":["generateContent"]}]}`), nil
			default:
				return jsonResponse(http.StatusBadRequest, `{}`), nil
			}
		},
	}
	googleModels, err := DiscoverModels(context.Background(), DiscoveryRequest{
		Format:     provider.FormatGoogle,
		BaseURL:    "https://generativelanguage.googleapis.com",
		HTTPClient: &http.Client{Transport: googleRT},
	})
	if err != nil {
		t.Fatalf("Google paginated discovery error = %v", err)
	}
	if googleCalls != 2 || len(googleModels) != 2 {
		t.Fatalf("Google calls=%d models=%+v, want 2 calls and 2 models", googleCalls, googleModels)
	}

	// Unbounded pagination must stop within maxDiscoveryPages.
	var capCalls int
	capRT := &countingRoundTripper{
		fn: func(_ *http.Request) (*http.Response, error) {
			capCalls++
			id := "claude-page-" + string(rune('a'+capCalls))
			return jsonResponse(http.StatusOK, `{"data":[{"id":"`+id+`"}],"has_more":true,"last_id":"`+id+`"}`), nil
		},
	}
	capModels, err := DiscoverModels(context.Background(), DiscoveryRequest{
		Format:     provider.FormatAnthropic,
		BaseURL:    "https://api.anthropic.com",
		HTTPClient: &http.Client{Transport: capRT},
	})
	if capCalls == 0 || capCalls > 10 {
		t.Fatalf("capCalls = %d, want bounded within [1, 10]", capCalls)
	}
	if err == nil && len(capModels) == 0 {
		t.Fatal("expected discovered models or page cap error")
	}
}

func TestBuildCatalogFiltersGoogleNonChatAndOpenRouterEmptyParams(t *testing.T) {
	modelsDev := `{
  "google": {
    "name": "Google",
    "models": {
      "gemini-2.5-pro": {
        "id": "gemini-2.5-pro",
        "name": "Gemini 2.5 Pro",
        "tool_call": true,
        "release_date": "2026-01-20",
        "modalities": {"input": ["text"], "output": ["text"]}
      },
      "deep-research-pro-preview": {
        "id": "deep-research-pro-preview",
        "name": "Deep Research",
        "tool_call": true,
        "release_date": "2026-02-01",
        "modalities": {"input": ["text"], "output": ["text"]}
      },
      "gemini-2.5-flash-image": {
        "id": "gemini-2.5-flash-image",
        "name": "Gemini Flash Image",
        "tool_call": true,
        "release_date": "2026-02-01",
        "modalities": {"input": ["text"], "output": ["text"]}
      },
      "gemini-2.5-flash-live-preview": {
        "id": "gemini-2.5-flash-live-preview",
        "name": "Gemini Flash Live",
        "tool_call": true,
        "release_date": "2026-02-01",
        "modalities": {"input": ["text"], "output": ["text"]}
      }
    }
  }
}`
	openRouter := `{
  "data": [
    {
      "id": "anthropic/claude-sonnet-4.5",
      "name": "Claude Sonnet 4.5",
      "context_length": 200000,
      "created": 1769904000,
      "supported_parameters": ["tools"],
      "architecture": {"input_modalities": ["text"], "output_modalities": ["text"]}
    },
    {
      "id": "unbiased/pareto-latest",
      "name": "Pareto Latest",
      "context_length": 128000,
      "created": 1769904005,
      "supported_parameters": [],
      "architecture": {"input_modalities": ["text"], "output_modalities": ["text"]}
    }
  ]
}`
	cat, err := BuildCatalog([]byte(modelsDev), []byte(openRouter), time.Date(2026, 2, 10, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("BuildCatalog() error = %v", err)
	}
	google, ok := cat.Find("google")
	if !ok {
		t.Fatal("missing google preset")
	}
	if len(google.Models) != 1 || google.Models[0].ID != "gemini-2.5-pro" {
		t.Fatalf("google models = %+v, want only gemini-2.5-pro", google.Models)
	}

	or, ok := cat.Find("openrouter")
	if !ok {
		t.Fatal("missing openrouter preset")
	}
	if len(or.Models) != 1 || or.Models[0].ID != "anthropic/claude-sonnet-4.5" {
		t.Fatalf("openrouter models = %+v, want only tool-capable model", or.Models)
	}
}

func TestValidateCatalogRejectsDefaultMissingFromRecommended(t *testing.T) {
	cat, err := Embedded()
	if err != nil {
		t.Fatalf("Embedded() error = %v", err)
	}
	for index := range cat.Providers {
		if cat.Providers[index].ID == "openai" {
			cat.Providers[index].DefaultModel = "model-not-in-recommended"
			break
		}
	}
	if err := validateCatalog(cat); err == nil {
		t.Fatal("expected validateCatalog to reject non-local preset whose DefaultModel is missing from RecommendedModels()")
	}
}

func TestBuildCatalogRankingOpenCodeHeadersAndDynamicReasoningLevels(t *testing.T) {
	modelsDev := `{
  "openai": {
    "name": "OpenAI",
    "models": {
      "gpt-6-astra-healthcare": {
        "id": "gpt-6-astra-healthcare",
        "name": "GPT-6 Astra Healthcare",
        "family": "gpt-astra",
        "tool_call": true,
        "reasoning": true,
        "reasoning_options": [{"type": "effort", "values": ["low", "medium", "high", "xhigh", "max"]}],
        "release_date": "2026-11-24",
        "modalities": {"input": ["text"], "output": ["text"]}
      },
      "gpt-6.2-astra": {
        "id": "gpt-6.2-astra",
        "name": "GPT-6.2 Astra",
        "family": "gpt-astra",
        "tool_call": true,
        "reasoning": true,
        "reasoning_options": [{"type": "effort", "values": ["low", "medium", "high", "xhigh", "max"]}],
        "release_date": "2026-11-17",
        "modalities": {"input": ["text"], "output": ["text"]}
      },
      "gpt-6.2-sol": {
        "id": "gpt-6.2-sol",
        "name": "GPT-6.2 Sol",
        "family": "gpt-sol",
        "tool_call": true,
        "reasoning": true,
        "reasoning_options": [{"type": "effort", "values": ["low", "medium", "high", "xhigh", "ultra"]}],
        "release_date": "2026-11-17",
        "modalities": {"input": ["text"], "output": ["text"]}
      },
      "gpt-5.5": {
        "id": "gpt-5.5",
        "name": "GPT-5.5",
        "family": "gpt",
        "tool_call": true,
        "reasoning": true,
        "reasoning_options": [{"type": "effort", "values": ["none", "low", "medium", "high"]}],
        "release_date": "2026-04-23",
        "modalities": {"input": ["text"], "output": ["text"]}
      }
    }
  },
  "google": {
    "name": "Google",
    "models": {
      "gemini-4-neon": {
        "id": "gemini-4-neon",
        "name": "Gemini 4 Neon",
        "family": "gemini",
        "tool_call": true,
        "reasoning": true,
        "reasoning_options": [{"type": "effort", "values": ["low", "medium", "high", "xhigh"]}],
        "release_date": "2026-11-18",
        "modalities": {"input": ["text"], "output": ["text"]}
      },
      "gemini-4-hydrogen": {
        "id": "gemini-4-hydrogen",
        "name": "Gemini 4 Hydrogen",
        "family": "gemini",
        "tool_call": true,
        "reasoning": true,
        "reasoning_options": [{"type": "effort", "values": ["low", "medium", "high", "xhigh"]}],
        "release_date": "2026-11-12",
        "modalities": {"input": ["text"], "output": ["text"]}
      },
      "gemini-3.5-flash-lite": {
        "id": "gemini-3.5-flash-lite",
        "name": "Gemini 3.5 Flash Lite",
        "family": "gemini-flash-lite",
        "tool_call": true,
        "reasoning": true,
        "reasoning_options": [{"type": "toggle"}, {"type": "budget_tokens", "min": 0, "max": 24576}],
        "release_date": "2026-07-21",
        "modalities": {"input": ["text"], "output": ["text"]}
      }
    }
  },
  "opencode": {
    "name": "OpenCode",
    "api": "https://opencode.ai/inference/openai/v1",
    "models": {
      "gpt-6.2-astra": {
        "id": "gpt-6.2-astra",
        "name": "GPT-6.2 Astra",
        "tool_call": true,
        "reasoning": true,
        "reasoning_options": [{"type": "effort", "values": ["low", "medium", "high", "xhigh"]}],
        "release_date": "2026-11-17",
        "provider": {"api": "https://opencode.ai/inference/openai/v1"},
        "modalities": {"input": ["text"], "output": ["text"]}
      },
      "claude-anthropic-only": {
        "id": "claude-anthropic-only",
        "name": "Claude Anthropic Only",
        "tool_call": true,
        "release_date": "2026-11-20",
        "provider": {"api": "https://opencode.ai/inference/anthropic/v1"},
        "modalities": {"input": ["text"], "output": ["text"]}
      }
    }
  },
  "opencode-go": {
    "name": "OpenCode Go",
    "api": "https://opencode.ai/inference/go/openai/v1",
    "models": {
      "hy4-flash": {
        "id": "hy4-flash",
        "name": "HY4 Flash",
        "tool_call": true,
        "reasoning": true,
        "reasoning_options": [{"type": "effort", "values": ["none", "high"]}],
        "release_date": "2026-11-30",
        "provider": {"api": "https://opencode.ai/inference/go/openai/v1"},
        "modalities": {"input": ["text"], "output": ["text"]}
      }
    }
  }
}`
	openRouter := `{
  "data": [
    {
      "id": "openai/gpt-6.2-astra",
      "name": "OpenAI: GPT-6.2 Astra",
      "context_length": 1050000,
      "created": 1794873600,
      "supported_parameters": ["tools", "reasoning", "reasoning_effort"],
      "reasoning": {"supported_efforts": ["max", "xhigh", "high", "medium", "low"]},
      "architecture": {"input_modalities": ["text"], "output_modalities": ["text"]}
    }
  ]
}`

	cat, err := BuildCatalog([]byte(modelsDev), []byte(openRouter), time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("BuildCatalog: %v", err)
	}

	// OpenAI default must pick canonical gpt-6.2-astra over -healthcare variant,
	// and preserve dynamic API reasoning levels including unknown future tokens ("ultra").
	openai, ok := cat.Find("openai")
	if !ok {
		t.Fatal("missing openai preset")
	}
	if openai.DefaultModel != "gpt-6.2-astra" {
		t.Fatalf("openai DefaultModel = %q, want gpt-6.2-astra", openai.DefaultModel)
	}
	var solLevels []string
	for _, rec := range openai.RecommendedModels() {
		if rec.ID == "gpt-6.2-sol" {
			solLevels = rec.ReasoningLevels
		}
	}
	wantSol := []string{"low", "medium", "high", "xhigh", "ultra"}
	if strings.Join(solLevels, ",") != strings.Join(wantSol, ",") {
		t.Fatalf("gpt-6.2-sol reasoning_levels = %v, want %v", solLevels, wantSol)
	}

	// Google must preselect both Gemini 4 siblings instead of skipping same-family flagships.
	google, ok := cat.Find("google")
	if !ok {
		t.Fatal("missing google preset")
	}
	recs := google.RecommendedModels()
	if len(recs) < 2 || recs[0].ID != "gemini-4-neon" || recs[1].ID != "gemini-4-hydrogen" {
		t.Fatalf("google recommended = %+v, want gemini-4-neon then gemini-4-hydrogen", recs)
	}
	if strings.Join(recs[2].ReasoningLevels, ",") != "none,low,medium,high" {
		t.Fatalf("toggle/budget derived reasoning_levels = %v, want [none low medium high]", recs[2].ReasoningLevels)
	}

	// OpenRouter must reorder descending supported_efforts into low->high order.
	or, ok := cat.Find("openrouter")
	if !ok {
		t.Fatal("missing openrouter preset")
	}
	if got := strings.Join(or.Models[0].ReasoningLevels, ","); got != "low,medium,high,xhigh,max" {
		t.Fatalf("openrouter reasoning_levels = %q, want low,medium,high,xhigh,max", got)
	}

	// OpenCode & OpenCode Go must seed session + client + User-Agent headers and
	// filter out non-OpenAI protocol endpoints.
	oc, ok := cat.Find("opencode")
	if !ok {
		t.Fatal("missing opencode preset")
	}
	if len(oc.Headers) != 3 || oc.Headers[0].Name != "X-Opencode-Session" || !oc.Headers[0].Dynamic || oc.Headers[0].Value != "{{session.id}}" {
		t.Fatalf("opencode default headers = %+v", oc.Headers)
	}
	if len(oc.Models) != 1 || oc.Models[0].ID != "gpt-6.2-astra" {
		t.Fatalf("opencode models = %+v, want only openai/v1 compatible model", oc.Models)
	}
	ocGo, ok := cat.Find("opencode-go")
	if !ok || len(ocGo.Headers) != 3 || len(ocGo.Models) != 1 || ocGo.Models[0].ID != "hy4-flash" {
		t.Fatalf("opencode-go preset unexpected: %+v", ocGo)
	}
}
