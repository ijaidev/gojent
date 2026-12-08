package openai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/ijaidev/gojent/core/llm"
	sdk "github.com/openai/openai-go"
	"github.com/openai/openai-go/option"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return fn(r)
}

func TestSupportsPromptCacheKey(t *testing.T) {
	tests := []struct {
		name         string
		baseURL      string
		customClient bool
		override     *bool
		want         bool
	}{
		{name: "empty default", baseURL: "", want: true},
		{name: "whitespace default", baseURL: "   \t ", want: true},
		{name: "official root", baseURL: "https://api.openai.com", want: true},
		{name: "official v1", baseURL: "https://api.openai.com/v1", want: true},
		{name: "official uppercase and 443", baseURL: "HTTPS://API.OPENAI.COM:443/v1/", want: true},
		{name: "http scheme rejected", baseURL: "http://api.openai.com/v1", want: false},
		{name: "non-443 port rejected", baseURL: "https://api.openai.com:8443/v1", want: false},
		{name: "local ollama rejected", baseURL: "http://127.0.0.1:11434/v1", want: false},
		{name: "openrouter rejected", baseURL: "https://openrouter.ai/api/v1", want: false},
		{name: "invalid url rejected", baseURL: "://bad-url", want: false},
		{name: "supplied client without override rejected", baseURL: "", customClient: true, want: false},
		{name: "supplied client ignores official base url", baseURL: "https://api.openai.com/v1", customClient: true, want: false},
		{name: "supplied client with explicit true enabled", baseURL: "", customClient: true, override: boolPtr(true), want: true},
		{name: "explicit true overrides custom url", baseURL: "http://127.0.0.1:11434/v1", override: boolPtr(true), want: true},
		{name: "explicit false overrides default", baseURL: "", override: boolPtr(false), want: false},
		{name: "explicit false overrides official url", baseURL: "https://api.openai.com/v1", override: boolPtr(false), want: false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := supportsPromptCacheKey(tc.baseURL, tc.customClient, tc.override); got != tc.want {
				t.Fatalf("supportsPromptCacheKey(%q, %v, %v) = %v, want %v", tc.baseURL, tc.customClient, tc.override, got, tc.want)
			}
		})
	}
}

func TestPromptCacheInfoFeatures(t *testing.T) {
	tests := []struct {
		name     string
		baseURL  string
		envURL   string
		override *bool
		wantKey  bool
	}{
		{name: "default endpoint", wantKey: true},
		{name: "explicit official endpoint", baseURL: "https://api.openai.com/v1", wantKey: true},
		{name: "env custom endpoint", envURL: "http://127.0.0.1:11434/v1", wantKey: false},
		{name: "custom local endpoint", baseURL: "http://127.0.0.1:11434/v1", wantKey: false},
		{name: "custom openrouter endpoint", baseURL: "https://openrouter.ai/api/v1", wantKey: false},
		{name: "custom endpoint opted in", baseURL: "https://openrouter.ai/api/v1", override: boolPtr(true), wantKey: true},
		{name: "default endpoint opted out", override: boolPtr(false), wantKey: false},
		{name: "official endpoint opted out", baseURL: "https://api.openai.com/v1", override: boolPtr(false), wantKey: false},
	}

	for _, tc := range tests {
		for _, api := range []string{"responses", "chat_completions"} {
			t.Run(api+"/"+tc.name, func(t *testing.T) {
				t.Setenv("OPENAI_BASE_URL", tc.envURL)

				var info llm.Info
				if api == "responses" {
					m, err := New(context.Background(), Config{
						Model:                "gpt-test",
						APIKey:               "test-key",
						BaseURL:              tc.baseURL,
						EnablePromptCacheKey: tc.override,
					})
					if err != nil {
						t.Fatalf("New: %v", err)
					}
					info = m.Info()
				} else {
					m, err := NewChatCompletion(context.Background(), ChatCompletionConfig{
						Model:                "gpt-test",
						APIKey:               "test-key",
						BaseURL:              tc.baseURL,
						EnablePromptCacheKey: tc.override,
					})
					if err != nil {
						t.Fatalf("NewChatCompletion: %v", err)
					}
					info = m.Info()
				}

				if info.Features.PromptCaching != llm.CacheModeAutomatic {
					t.Errorf("PromptCaching = %q, want %q", info.Features.PromptCaching, llm.CacheModeAutomatic)
				}
				if info.Features.PromptCacheTTL {
					t.Error("PromptCacheTTL = true, want false")
				}
				if info.Features.PromptCacheKey != tc.wantKey {
					t.Errorf("PromptCacheKey = %v, want %v", info.Features.PromptCacheKey, tc.wantKey)
				}
			})
		}
	}
}

func TestPromptCacheConfigCloned(t *testing.T) {
	t.Setenv("OPENAI_BASE_URL", "")
	cfgCache := &llm.PromptCacheConfig{Enabled: true, Key: "initial-key"}

	respModel, err := New(context.Background(), Config{
		Model:       "gpt-test",
		APIKey:      "test-key",
		PromptCache: cfgCache,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	chatModel, err := NewChatCompletion(context.Background(), ChatCompletionConfig{
		Model:       "gpt-test",
		APIKey:      "test-key",
		PromptCache: cfgCache,
	})
	if err != nil {
		t.Fatalf("NewChatCompletion: %v", err)
	}

	cfgCache.Key = "mutated-key"
	cfgCache.Enabled = false

	req := &llm.Request{Messages: []llm.Message{llm.UserMessage("hi")}}
	respParams, err := respModel.requestParams(req)
	if err != nil {
		t.Fatalf("Model.requestParams: %v", err)
	}
	if respParams.PromptCacheKey.Value != "initial-key" {
		t.Fatalf("responses prompt_cache_key = %q, want initial-key", respParams.PromptCacheKey.Value)
	}

	chatParams, err := chatModel.requestParams(req)
	if err != nil {
		t.Fatalf("ChatCompletionModel.requestParams: %v", err)
	}
	if chatParams.PromptCacheKey.Value != "initial-key" {
		t.Fatalf("chat prompt_cache_key = %q, want initial-key", chatParams.PromptCacheKey.Value)
	}
}

type recordedPromptCacheEndpoint struct {
	model  llm.Streamer
	bodies *[]map[string]any
}

func newRecordedPromptCacheEndpoint(
	t *testing.T,
	api string,
	baseURL string,
	useHTTPTest bool,
	promptCache *llm.PromptCacheConfig,
	override *bool,
) recordedPromptCacheEndpoint {
	t.Helper()
	t.Setenv("OPENAI_BASE_URL", "")

	var bodies []map[string]any
	var baseHandler http.HandlerFunc
	if api == "responses" {
		msg := messageItem("msg_1", "ok")
		resp := responseFixture([]any{msg}, "completed")
		baseHandler = responsesHandler(t, resp,
			responseCreatedEvent(responseFixture(nil, "in_progress")),
			outputItemAddedEvent(1, 0, messageItem("msg_1", "")),
			contentPartAddedEvent(2, 0, 0, "msg_1", ""),
			textDeltaEvent(3, 0, 0, "msg_1", "ok"),
			textDoneEvent(4, 0, 0, "msg_1", "ok"),
			contentPartDoneEvent(5, 0, 0, "msg_1", "ok"),
			outputItemDoneEvent(6, 0, msg),
			responseCompletedEvent(resp),
		)
	} else {
		resp := chatCompletionFixture(map[string]any{
			"role":       "assistant",
			"content":    "ok",
			"refusal":    nil,
			"tool_calls": nil,
		}, "stop")
		baseHandler = chatHandler(t, resp,
			chatChunk(map[string]any{"role": "assistant", "content": "ok"}, "stop"),
			chatUsageChunk(),
		)
	}

	recordingHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("read request body: %v", err)
		}
		var payload map[string]any
		if err := json.Unmarshal(raw, &payload); err != nil {
			t.Fatalf("decode request body: %v", err)
		}
		bodies = append(bodies, payload)
		r.Body = io.NopCloser(bytes.NewReader(raw))
		baseHandler(w, r)
	})

	var sdkClient *sdk.Client
	resolvedURL := baseURL
	if useHTTPTest {
		server := httptest.NewServer(recordingHandler)
		t.Cleanup(server.Close)
		resolvedURL = server.URL
	} else {
		client := sdk.NewClient(
			option.WithAPIKey("test-key"),
			option.WithHTTPClient(&http.Client{
				Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					rec := httptest.NewRecorder()
					recordingHandler(rec, r)
					return rec.Result(), nil
				}),
			}),
		)
		sdkClient = &client
	}

	var model llm.Streamer
	var err error
	if api == "responses" {
		model, err = New(context.Background(), Config{
			Model:                "gpt-test",
			APIKey:               "test-key",
			BaseURL:              resolvedURL,
			Client:               sdkClient,
			PromptCache:          promptCache,
			EnablePromptCacheKey: override,
		})
	} else {
		model, err = NewChatCompletion(context.Background(), ChatCompletionConfig{
			Model:                "gpt-test",
			APIKey:               "test-key",
			BaseURL:              resolvedURL,
			Client:               sdkClient,
			PromptCache:          promptCache,
			EnablePromptCacheKey: override,
		})
	}
	if err != nil {
		t.Fatalf("construct %s model: %v", api, err)
	}
	return recordedPromptCacheEndpoint{model: model, bodies: &bodies}
}

func runBothPaths(t *testing.T, model llm.Streamer, cache *llm.PromptCacheConfig) error {
	t.Helper()
	req := &llm.Request{
		Messages:    []llm.Message{llm.UserMessage("hello")},
		PromptCache: cache,
	}
	if _, err := model.Generate(context.Background(), req); err != nil {
		return err
	}
	stream, err := model.Stream(context.Background(), req)
	if err != nil {
		return err
	}
	defer func() {
		_ = stream.Close()
	}()
	for {
		_, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func assertWireCacheKey(t *testing.T, bodies []map[string]any, wantCount int, wantKey string, wantPresent bool) {
	t.Helper()
	if len(bodies) != wantCount {
		t.Fatalf("recorded %d requests, want %d", len(bodies), wantCount)
	}
	for i, body := range bodies {
		got, exists := body["prompt_cache_key"]
		if exists != wantPresent {
			t.Fatalf("request %d prompt_cache_key present = %v, want %v (body=%v)", i, exists, wantPresent, body)
		}
		if wantPresent && got != wantKey {
			t.Fatalf("request %d prompt_cache_key = %v, want %q", i, got, wantKey)
		}
	}
}

func TestPromptCacheWireBehavior(t *testing.T) {
	for _, api := range []string{"responses", "chat_completions"} {
		t.Run(api, func(t *testing.T) {
			t.Run("S1 unset caching omits prompt_cache_key", func(t *testing.T) {
				ep := newRecordedPromptCacheEndpoint(t, api, "", false, nil, nil)
				if err := runBothPaths(t, ep.model, nil); err != nil {
					t.Fatalf("runBothPaths: %v", err)
				}
				assertWireCacheKey(t, *ep.bodies, 2, "", false)
			})

			t.Run("S7 injected client fails closed without override and serializes with opt-in", func(t *testing.T) {
				// Without explicit EnablePromptCacheKey, a pre-configured SDK client must not
				// infer support from ignored BaseURL/OPENAI_BASE_URL settings.
				for _, baseURL := range []string{"", "https://api.openai.com/v1"} {
					ep := newRecordedPromptCacheEndpoint(t, api, baseURL, false, nil, nil)
					if ep.model.Info().Features.PromptCacheKey {
						t.Fatalf("supplied client baseURL=%q: PromptCacheKey = true, want false", baseURL)
					}
					req := &llm.Request{
						Messages:    []llm.Message{llm.UserMessage("hello")},
						PromptCache: &llm.PromptCacheConfig{Enabled: true, Key: "blocked-client-key"},
					}
					if _, err := ep.model.Generate(context.Background(), req); !errors.Is(err, llm.ErrUnsupported) {
						t.Fatalf("supplied client Generate err = %v, want ErrUnsupported", err)
					}
					if _, err := ep.model.Stream(context.Background(), req); !errors.Is(err, llm.ErrUnsupported) {
						t.Fatalf("supplied client Stream err = %v, want ErrUnsupported", err)
					}
					if len(*ep.bodies) != 0 {
						t.Fatalf("expected 0 HTTP requests on supplied client failure, got %d", len(*ep.bodies))
					}
				}

				// With explicit EnablePromptCacheKey: true, the injected client serializes prompt_cache_key.
				ep := newRecordedPromptCacheEndpoint(t, api, "", false, nil, boolPtr(true))
				if !ep.model.Info().Features.PromptCacheKey {
					t.Fatal("opted-in supplied client: PromptCacheKey = false, want true")
				}
				if err := runBothPaths(t, ep.model, &llm.PromptCacheConfig{Enabled: true, Key: "session-42"}); err != nil {
					t.Fatalf("opted-in supplied client: %v", err)
				}
				assertWireCacheKey(t, *ep.bodies, 2, "session-42", true)
			})

			t.Run("S7 custom base URLs guard prompt_cache_key", func(t *testing.T) {
				t.Run("local httptest", func(t *testing.T) {
					ep := newRecordedPromptCacheEndpoint(t, api, "", true, nil, nil)
					if ep.model.Info().Features.PromptCacheKey {
						t.Fatal("PromptCacheKey = true, want false")
					}
					// Enabled without key succeeds and omits prompt_cache_key.
					if err := runBothPaths(t, ep.model, &llm.PromptCacheConfig{Enabled: true}); err != nil {
						t.Fatalf("enabled without key: %v", err)
					}
					assertWireCacheKey(t, *ep.bodies, 2, "", false)

					// Explicit key fails closed with llm.ErrUnsupported without sending HTTP requests.
					req := &llm.Request{
						Messages:    []llm.Message{llm.UserMessage("hello")},
						PromptCache: &llm.PromptCacheConfig{Enabled: true, Key: "custom-key"},
					}
					if _, err := ep.model.Generate(context.Background(), req); !errors.Is(err, llm.ErrUnsupported) {
						t.Fatalf("Generate err = %v, want ErrUnsupported", err)
					}
					if _, err := ep.model.Stream(context.Background(), req); !errors.Is(err, llm.ErrUnsupported) {
						t.Fatalf("Stream err = %v, want ErrUnsupported", err)
					}
					if len(*ep.bodies) != 2 {
						t.Fatalf("expected no additional HTTP requests on failure, got %d", len(*ep.bodies))
					}
				})

				t.Run("openrouter custom base url without injected client", func(t *testing.T) {
					t.Setenv("OPENAI_BASE_URL", "")
					reqWithKey := &llm.Request{
						Messages:    []llm.Message{llm.UserMessage("hello")},
						PromptCache: &llm.PromptCacheConfig{Enabled: true, Key: "custom-key"},
					}
					reqNoKey := &llm.Request{
						Messages:    []llm.Message{llm.UserMessage("hello")},
						PromptCache: &llm.PromptCacheConfig{Enabled: true},
					}
					if api == "responses" {
						m, err := New(context.Background(), Config{
							Model:   "gpt-test",
							APIKey:  "test-key",
							BaseURL: "https://openrouter.ai/api/v1",
						})
						if err != nil {
							t.Fatalf("New: %v", err)
						}
						if m.Info().Features.PromptCacheKey {
							t.Fatal("PromptCacheKey = true, want false")
						}
						params, err := m.requestParams(reqNoKey)
						if err != nil {
							t.Fatalf("requestParams(no key): %v", err)
						}
						if params.PromptCacheKey.Valid() {
							t.Fatalf("unexpected prompt_cache_key %q", params.PromptCacheKey.Value)
						}
						if _, err := m.Generate(context.Background(), reqWithKey); !errors.Is(err, llm.ErrUnsupported) {
							t.Fatalf("Generate err = %v, want ErrUnsupported", err)
						}
						if _, err := m.Stream(context.Background(), reqWithKey); !errors.Is(err, llm.ErrUnsupported) {
							t.Fatalf("Stream err = %v, want ErrUnsupported", err)
						}
					} else {
						m, err := NewChatCompletion(context.Background(), ChatCompletionConfig{
							Model:   "gpt-test",
							APIKey:  "test-key",
							BaseURL: "https://openrouter.ai/api/v1",
						})
						if err != nil {
							t.Fatalf("NewChatCompletion: %v", err)
						}
						if m.Info().Features.PromptCacheKey {
							t.Fatal("PromptCacheKey = true, want false")
						}
						params, err := m.requestParams(reqNoKey)
						if err != nil {
							t.Fatalf("requestParams(no key): %v", err)
						}
						if params.PromptCacheKey.Valid() {
							t.Fatalf("unexpected prompt_cache_key %q", params.PromptCacheKey.Value)
						}
						if _, err := m.Generate(context.Background(), reqWithKey); !errors.Is(err, llm.ErrUnsupported) {
							t.Fatalf("Generate err = %v, want ErrUnsupported", err)
						}
						if _, err := m.Stream(context.Background(), reqWithKey); !errors.Is(err, llm.ErrUnsupported) {
							t.Fatalf("Stream err = %v, want ErrUnsupported", err)
						}
					}
				})
			})

			t.Run("explicit EnablePromptCacheKey overrides", func(t *testing.T) {
				// Opt in on custom httptest BaseURL.
				optIn := newRecordedPromptCacheEndpoint(t, api, "", true, nil, boolPtr(true))
				if !optIn.model.Info().Features.PromptCacheKey {
					t.Fatal("opt-in PromptCacheKey = false, want true")
				}
				if err := runBothPaths(t, optIn.model, &llm.PromptCacheConfig{Enabled: true, Key: "override-key"}); err != nil {
					t.Fatalf("opt-in run: %v", err)
				}
				assertWireCacheKey(t, *optIn.bodies, 2, "override-key", true)

				// Opt out on default endpoint.
				optOut := newRecordedPromptCacheEndpoint(t, api, "", false, nil, boolPtr(false))
				if optOut.model.Info().Features.PromptCacheKey {
					t.Fatal("opt-out PromptCacheKey = true, want false")
				}
				if err := runBothPaths(t, optOut.model, &llm.PromptCacheConfig{Enabled: true}); err != nil {
					t.Fatalf("opt-out without key: %v", err)
				}
				assertWireCacheKey(t, *optOut.bodies, 2, "", false)

				req := &llm.Request{
					Messages:    []llm.Message{llm.UserMessage("hello")},
					PromptCache: &llm.PromptCacheConfig{Enabled: true, Key: "blocked-key"},
				}
				if _, err := optOut.model.Generate(context.Background(), req); !errors.Is(err, llm.ErrUnsupported) {
					t.Fatalf("opt-out Generate err = %v, want ErrUnsupported", err)
				}
				if _, err := optOut.model.Stream(context.Background(), req); !errors.Is(err, llm.ErrUnsupported) {
					t.Fatalf("opt-out Stream err = %v, want ErrUnsupported", err)
				}
				if len(*optOut.bodies) != 2 {
					t.Fatalf("expected no additional HTTP requests on opt-out failure, got %d", len(*optOut.bodies))
				}
			})

			t.Run("R3 TTL and invalid config fail closed", func(t *testing.T) {
				ep := newRecordedPromptCacheEndpoint(t, api, "", false, nil, nil)
				invalidConfigs := []*llm.PromptCacheConfig{
					{Enabled: true, TTL: llm.CacheTTL5m},
					{Enabled: true, TTL: llm.CacheTTL1h},
					{Enabled: true, TTL: "2h"},
					{Enabled: false, Key: "key-without-enabled"},
					{Enabled: false, TTL: llm.CacheTTL5m},
				}
				for _, cfg := range invalidConfigs {
					req := &llm.Request{
						Messages:    []llm.Message{llm.UserMessage("hello")},
						PromptCache: cfg,
					}
					if _, err := ep.model.Generate(context.Background(), req); !errors.Is(err, llm.ErrUnsupported) {
						t.Fatalf("Generate(%+v) err = %v, want ErrUnsupported", cfg, err)
					}
					if _, err := ep.model.Stream(context.Background(), req); !errors.Is(err, llm.ErrUnsupported) {
						t.Fatalf("Stream(%+v) err = %v, want ErrUnsupported", cfg, err)
					}
				}
				if len(*ep.bodies) != 0 {
					t.Fatalf("expected 0 HTTP requests for invalid configs, got %d", len(*ep.bodies))
				}

				// Provider-level invalid config also fails closed when request does not override it.
				badProvider := newRecordedPromptCacheEndpoint(t, api, "", false, &llm.PromptCacheConfig{
					Enabled: false,
					Key:     "bad-default",
				}, nil)
				if _, err := badProvider.model.Generate(context.Background(), &llm.Request{
					Messages: []llm.Message{llm.UserMessage("hello")},
				}); !errors.Is(err, llm.ErrUnsupported) {
					t.Fatalf("bad provider default Generate err = %v, want ErrUnsupported", err)
				}
				if len(*badProvider.bodies) != 0 {
					t.Fatalf("expected 0 HTTP requests for invalid provider default, got %d", len(*badProvider.bodies))
				}
			})

			t.Run("provider default and per-run override", func(t *testing.T) {
				ep := newRecordedPromptCacheEndpoint(t, api, "", false, &llm.PromptCacheConfig{
					Enabled: true,
					Key:     "provider-key",
				}, boolPtr(true))

				// Nil request PromptCache uses provider default.
				if err := runBothPaths(t, ep.model, nil); err != nil {
					t.Fatalf("provider default: %v", err)
				}
				// Explicit per-run key overrides provider default.
				if err := runBothPaths(t, ep.model, &llm.PromptCacheConfig{Enabled: true, Key: "run-key"}); err != nil {
					t.Fatalf("per-run override key: %v", err)
				}
				// Explicit per-run Enabled: true without key clears provider key.
				if err := runBothPaths(t, ep.model, &llm.PromptCacheConfig{Enabled: true}); err != nil {
					t.Fatalf("per-run override no key: %v", err)
				}
				// Explicit per-run Enabled: false disables provider default.
				if err := runBothPaths(t, ep.model, &llm.PromptCacheConfig{Enabled: false}); err != nil {
					t.Fatalf("per-run disable: %v", err)
				}

				bodies := *ep.bodies
				if len(bodies) != 8 {
					t.Fatalf("recorded %d requests, want 8", len(bodies))
				}
				assertWireCacheKey(t, bodies[0:2], 2, "provider-key", true)
				assertWireCacheKey(t, bodies[2:4], 2, "run-key", true)
				assertWireCacheKey(t, bodies[4:6], 2, "", false)
				assertWireCacheKey(t, bodies[6:8], 2, "", false)
			})
		})
	}
}
