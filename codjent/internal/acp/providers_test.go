package acp

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/ijaidev/gojent/codjent/internal/provider"
	"github.com/ijaidev/gojent/core/llm"
	"github.com/ijaidev/gojent/providers/mockllm"
)

func providerByID(t *testing.T, result map[string]any, providerID string) map[string]any {
	t.Helper()
	providers, ok := result["providers"].([]any)
	if !ok {
		t.Fatalf("providers = %T, want []any", result["providers"])
	}
	for _, item := range providers {
		info, _ := item.(map[string]any)
		if info["providerId"] == providerID {
			return info
		}
	}
	t.Fatalf("providers has no %q: %v", providerID, result["providers"])
	return nil
}

func listProviders(t *testing.T, h *harness, id int) map[string]any {
	t.Helper()
	response, _ := h.call(id, "providers/list", map[string]any{})
	return resultOf(t, response)
}

func sessionResult(t *testing.T, h *harness, id int, cwd string) map[string]any {
	t.Helper()
	response, _ := h.call(id, "session/new", map[string]any{"cwd": cwd})
	return resultOf(t, response)
}

func currentRouting(t *testing.T, info map[string]any) (apiType, baseURL string) {
	t.Helper()
	current, ok := info["current"].(map[string]any)
	if !ok {
		t.Fatalf("current = %v, want an object", info["current"])
	}
	apiType, _ = current["apiType"].(string)
	baseURL, _ = current["baseUrl"].(string)
	return apiType, baseURL
}

func assertNoSecret(t *testing.T, value any, secret string) {
	t.Helper()
	payload, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if strings.Contains(string(payload), secret) {
		t.Fatalf("response leaked %q: %s", secret, payload)
	}
}

func TestInitializeAdvertisesProviderSlots(t *testing.T) {
	h, _, _ := newCatalogHarness(t)
	response, _ := h.call(1, "initialize", map[string]any{
		"protocolVersion": ProtocolVersion,
		"info":            map[string]any{"name": "test-client", "version": "1.0.0"},
		"capabilities":    map[string]any{},
	})
	result := resultOf(t, response)
	capabilities, _ := result["capabilities"].(map[string]any)
	if _, ok := capabilities["providers"].(map[string]any); !ok {
		t.Fatalf("capabilities.providers = %v", capabilities["providers"])
	}

	listed := listProviders(t, h, 2)
	want := map[string]string{
		"openai-responses":  "openai",
		"openai-completion": "openai",
		"anthropic":         "anthropic",
		"google":            "_google",
	}
	for providerID, apiType := range want {
		info := providerByID(t, listed, providerID)
		supported, _ := info["supported"].([]any)
		if len(supported) != 1 || supported[0] != apiType {
			t.Fatalf("%s supported = %v", providerID, info["supported"])
		}
		if info["required"] != false {
			t.Fatalf("%s required = %v", providerID, info["required"])
		}
		if current, ok := info["current"]; !ok || current != nil {
			t.Fatalf("%s current = %v, want explicit null", providerID, info["current"])
		}
	}
	if len(listed["providers"].([]any)) != len(want) {
		t.Fatalf("providers = %v", listed["providers"])
	}
}

func TestProviderSetPersistsRoutingAndKeepsHeadersWriteOnly(t *testing.T) {
	h, cat, _ := newCatalogHarness(t)
	initializeHarness(t, h)

	const secret = "Bearer super-secret-token"
	response, _ := h.call(2, "providers/set", map[string]any{
		"providerId": "openai-responses",
		"apiType":    "openai",
		"baseUrl":    "https://gateway.example.com/v1",
		"headers": map[string]string{
			"Authorization": secret,
			"X-Route":       "blue",
		},
	})
	resultOf(t, response)

	listed := listProviders(t, h, 3)
	info := providerByID(t, listed, "openai-responses")
	apiType, baseURL := currentRouting(t, info)
	if apiType != "openai" || baseURL != "https://gateway.example.com/v1" {
		t.Fatalf("current = %q %q", apiType, baseURL)
	}
	assertNoSecret(t, listed, secret)

	configs := cat.Configs()
	if len(configs) != 1 {
		t.Fatalf("configs = %+v", configs)
	}
	stored := configs[0]
	if stored.ID != "openai-responses" || stored.Format != provider.FormatOpenAIResponses ||
		stored.BaseURL != "https://gateway.example.com/v1" {
		t.Fatalf("stored = %+v", stored)
	}
	if stored.DefaultModel != "gpt-5" || len(stored.Models) != 1 || stored.Models[0].ID != "gpt-5" {
		t.Fatalf("stored models = %+v", stored)
	}
	if len(stored.Headers) != 2 || stored.Headers[0].Name != "Authorization" ||
		stored.Headers[0].Value != secret || stored.Headers[1].Name != "X-Route" {
		t.Fatalf("stored headers = %+v", stored.Headers)
	}

	session := sessionResult(t, h, 4, t.TempDir())
	modelOption := findConfigOption(t, session["configOptions"], "model")
	options, _ := modelOption["options"].([]any)
	found := false
	for _, item := range options {
		option, _ := item.(map[string]any)
		if option["value"] == "openai-responses/gpt-5" {
			found = true
		}
	}
	if !found {
		t.Fatalf("model options = %v", options)
	}

	// Invalid input must not mutate the stored provider.
	before := cat.Configs()
	response, _ = h.call(5, "providers/set", map[string]any{
		"providerId": "openai-responses",
		"apiType":    "openai",
		"baseUrl":    "ftp://gateway.example.com/v1",
		"headers":    map[string]string{"Authorization": secret},
	})
	if code := errorCode(t, response); code != codeInvalidParams {
		t.Fatalf("invalid URL error code = %d", code)
	}
	assertNoSecret(t, response, secret)

	response, _ = h.call(6, "providers/set", map[string]any{
		"providerId": "openai-responses",
		"apiType":    "anthropic",
		"baseUrl":    "https://gateway.example.com/v1",
	})
	if code := errorCode(t, response); code != codeInvalidParams {
		t.Fatalf("unsupported apiType error code = %d", code)
	}

	response, _ = h.call(7, "providers/set", map[string]any{
		"providerId": "openai-responses",
		"apiType":    "openai",
		"baseUrl":    "https://gateway.example.com/v1",
		"headers":    map[string]string{"X-Secret": "leak\x00me"},
	})
	if code := errorCode(t, response); code != codeInvalidParams {
		t.Fatalf("invalid header error code = %d", code)
	}
	rpcErr, _ := response["error"].(map[string]any)
	message, _ := rpcErr["message"].(string)
	for _, secret := range []string{"leak\x00me", "leak"} {
		if strings.Contains(message, secret) {
			t.Fatalf("error message leaked %q: %s", secret, message)
		}
	}
	assertNoSecret(t, response, "leak\x00me")
	assertNoSecret(t, response, "leak")

	response, _ = h.call(8, "providers/set", map[string]any{
		"providerId": "missing",
		"apiType":    "openai",
		"baseUrl":    "https://gateway.example.com/v1",
	})
	if code := errorCode(t, response); code != codeInvalidParams {
		t.Fatalf("unknown provider error code = %d", code)
	}
	if after := cat.Configs(); !reflect.DeepEqual(before, after) {
		t.Fatalf("invalid set mutated configs:\nbefore %+v\nafter  %+v", before, after)
	}
}

func TestProviderSetGoogleAPIKeyIsWriteOnly(t *testing.T) {
	h, cat, store := newCatalogHarness(t)
	initializeHarness(t, h)
	ctx := context.Background()

	response, _ := h.call(2, "providers/set", map[string]any{
		"providerId": "google",
		"apiType":    "_google",
		"baseUrl":    "https://generativelanguage.googleapis.com",
		"headers": map[string]string{
			"x-goog-api-key": "google-secret",
			"X-Route":        "blue",
		},
	})
	resultOf(t, response)

	stored, err := store.GetProviderConfig(ctx, "google")
	if err != nil {
		t.Fatalf("GetProviderConfig: %v", err)
	}
	if stored.APIKey != "google-secret" {
		t.Fatalf("stored API key = %q", stored.APIKey)
	}
	if len(stored.Headers) != 1 || stored.Headers[0].Name != "X-Route" {
		t.Fatalf("stored headers = %+v", stored.Headers)
	}

	listed := listProviders(t, h, 3)
	assertNoSecret(t, listed, "google-secret")
	session := sessionResult(t, h, 4, t.TempDir())
	modelOption := findConfigOption(t, session["configOptions"], "model")
	options, _ := modelOption["options"].([]any)
	found := false
	for _, item := range options {
		option, _ := item.(map[string]any)
		if option["value"] == "google/gemini-3.8-flash" {
			found = true
		}
	}
	if !found {
		t.Fatalf("model options = %v", options)
	}

	// Case-variant duplicates are ambiguous and must not mutate the key.
	before := cat.Configs()
	response, _ = h.call(5, "providers/set", map[string]any{
		"providerId": "google",
		"apiType":    "_google",
		"baseUrl":    "https://generativelanguage.googleapis.com",
		"headers": map[string]string{
			"x-goog-api-key": "first-secret",
			"X-Goog-Api-Key": "second-secret",
		},
	})
	if code := errorCode(t, response); code != codeInvalidParams {
		t.Fatalf("duplicate key error code = %d", code)
	}
	assertNoSecret(t, response, "first-secret")
	assertNoSecret(t, response, "second-secret")
	if after := cat.Configs(); !reflect.DeepEqual(before, after) {
		t.Fatalf("duplicate key mutated configs")
	}

	response, _ = h.call(6, "providers/set", map[string]any{
		"providerId": "google",
		"apiType":    "_google",
		"baseUrl":    "https://generativelanguage.googleapis.com",
		"headers":    map[string]string{"X-Goog-Api-Key": "   "},
	})
	if code := errorCode(t, response); code != codeInvalidParams {
		t.Fatalf("empty key error code = %d", code)
	}
	stored, err = store.GetProviderConfig(ctx, "google")
	if err != nil {
		t.Fatalf("GetProviderConfig after invalid set: %v", err)
	}
	if stored.APIKey != "google-secret" {
		t.Fatalf("invalid set changed API key to %q", stored.APIKey)
	}
}

func TestProviderDisableExcludesNewSessionsAndRejectsRequired(t *testing.T) {
	h, cat, _ := newCatalogHarness(t)
	ctx := context.Background()
	primary, err := cat.Create(ctx, provider.ConfigInput{
		Name:         "Primary",
		Format:       provider.FormatOpenAICompletion,
		BaseURL:      "http://localhost:11434/v1",
		DefaultModel: "llama3",
		Models:       []provider.ModelInfo{{ID: "llama3", Name: "Llama 3"}},
		APIKey:       "primary-secret",
	})
	if err != nil {
		t.Fatalf("Create primary: %v", err)
	}
	secondary, err := cat.Create(ctx, provider.ConfigInput{
		Name:         "Secondary",
		Format:       provider.FormatAnthropic,
		DefaultModel: "claude-sonnet-4-5",
		Models:       []provider.ModelInfo{{ID: "claude-sonnet-4-5", Name: "Claude"}},
	})
	if err != nil {
		t.Fatalf("Create secondary: %v", err)
	}
	initializeHarness(t, h)

	session := sessionResult(t, h, 2, t.TempDir())
	if _, ok := session["sessionId"].(string); !ok {
		t.Fatalf("session/new = %v", session)
	}

	listed := listProviders(t, h, 3)
	info := providerByID(t, listed, primary.ID)
	if info["required"] != true {
		t.Fatalf("primary required = %v", info["required"])
	}
	if info := providerByID(t, listed, secondary.ID); info["required"] != false {
		t.Fatalf("secondary required = %v", info["required"])
	}
	if _, baseURL := currentRouting(t, providerByID(t, listed, primary.ID)); baseURL != primary.BaseURL {
		t.Fatalf("primary baseUrl = %q", baseURL)
	}
	if _, baseURL := currentRouting(t, providerByID(t, listed, secondary.ID)); baseURL != "https://api.anthropic.com" {
		t.Fatalf("secondary default baseUrl = %q", baseURL)
	}
	assertNoSecret(t, listed, "primary-secret")

	beforeDisable := cat.Configs()
	response, _ := h.call(4, "providers/disable", map[string]any{"providerId": primary.ID})
	if code := errorCode(t, response); code != codeInvalidParams {
		t.Fatalf("required disable error code = %d", code)
	}
	if after := cat.Configs(); !reflect.DeepEqual(beforeDisable, after) {
		t.Fatalf("required disable mutated configs")
	}
	listed = listProviders(t, h, 5)
	if _, baseURL := currentRouting(t, providerByID(t, listed, primary.ID)); baseURL != primary.BaseURL {
		t.Fatalf("required provider was disabled")
	}

	response, _ = h.call(6, "providers/disable", map[string]any{"providerId": secondary.ID})
	resultOf(t, response)
	listed = listProviders(t, h, 7)
	info = providerByID(t, listed, secondary.ID)
	if current, ok := info["current"]; !ok || current != nil {
		t.Fatalf("disabled provider current = %v", info["current"])
	}
	session = sessionResult(t, h, 8, t.TempDir())
	modelOption := findConfigOption(t, session["configOptions"], "model")
	options, _ := modelOption["options"].([]any)
	for _, item := range options {
		option, _ := item.(map[string]any)
		if value, _ := option["value"].(string); strings.HasPrefix(value, secondary.ID+"/") {
			t.Fatalf("disabled provider remained in new-session models: %v", options)
		}
	}

	response, _ = h.call(9, "providers/disable", map[string]any{"providerId": "missing"})
	if code := errorCode(t, response); code != codeInvalidParams {
		t.Fatalf("unknown disable error code = %d", code)
	}

	// Re-enabling with set restores current routing.
	response, _ = h.call(10, "providers/set", map[string]any{
		"providerId": secondary.ID,
		"apiType":    "anthropic",
		"baseUrl":    "https://api.anthropic.com",
	})
	resultOf(t, response)
	listed = listProviders(t, h, 11)
	if _, baseURL := currentRouting(t, providerByID(t, listed, secondary.ID)); baseURL != "https://api.anthropic.com" {
		t.Fatalf("re-enabled provider baseUrl = %q", baseURL)
	}
}

func TestProviderMethodsAbsentWithoutCatalog(t *testing.T) {
	h := newHarness(t, func() llm.Model { return mockllm.New("hello") })
	initializeHarness(t, h)
	response, _ := h.call(2, "providers/list", map[string]any{})
	if code := errorCode(t, response); code != codeMethodNotFound {
		t.Fatalf("providers/list without catalog error code = %d", code)
	}
}

func TestNewSessionSucceedsBeforeProvidersConfigured(t *testing.T) {
	h, _, store := newCatalogHarness(t)
	initializeHarness(t, h)

	// A fresh install with zero providers still opens a probe session so T3
	// Code reads capabilities.providers and surfaces in-UI provider setup.
	cwd := t.TempDir()
	session := sessionResult(t, h, 2, cwd)
	sessionID, _ := session["sessionId"].(string)
	if sessionID == "" {
		t.Fatalf("sessionId = %v", session)
	}
	options, _ := session["configOptions"].([]any)
	for _, item := range options {
		option, _ := item.(map[string]any)
		if option["configId"] == "model" {
			t.Fatalf("unconfigured session unexpectedly exposed model option: %v", option)
		}
	}
	findConfigOption(t, session["configOptions"], "thought_level")
	findConfigOption(t, session["configOptions"], "collaboration_mode")

	// Non-model config options remain updatable before providers exist.
	response, _ := h.call(3, "session/set_config_option", map[string]any{
		"sessionId": sessionID,
		"configId":  "thought_level",
		"type":      "id",
		"value":     "high",
	})
	updated := resultOf(t, response)
	thoughtOption := findConfigOption(t, updated["configOptions"], "thought_level")
	if thoughtOption["currentValue"] != "high" {
		t.Fatalf("thought_level = %v, want high", thoughtOption["currentValue"])
	}

	// Prompting before configuring a provider fails cleanly without persisting
	// an orphan user message.
	response, _ = h.call(4, "session/prompt", map[string]any{
		"sessionId": sessionID,
		"prompt":    []map[string]any{{"type": "text", "text": "hello"}},
	})
	if code := errorCode(t, response); code != codeInvalidParams {
		t.Fatalf("prompt without provider error code = %d, want %d", code, codeInvalidParams)
	}
	messages, err := store.ListMessages(context.Background(), sessionID)
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	if len(messages) != 0 {
		t.Fatalf("messages persisted after failed prompt = %d, want 0", len(messages))
	}

	// Configuring a provider via providers/set immediately exposes models in
	// subsequent sessions and allows cleaning up the disposable probe session.
	response, _ = h.call(5, "providers/set", map[string]any{
		"providerId": "openai-responses",
		"apiType":    "openai",
		"baseUrl":    "https://gateway.example.com/v1",
		"headers":    map[string]string{"Authorization": "Bearer test-token"},
	})
	resultOf(t, response)

	nextSession := sessionResult(t, h, 6, cwd)
	modelOption := findConfigOption(t, nextSession["configOptions"], "model")
	if modelOption["currentValue"] != "openai-responses/gpt-5" {
		t.Fatalf("current model = %v, want openai-responses/gpt-5", modelOption["currentValue"])
	}

	response, _ = h.call(7, "session/delete", map[string]any{"sessionId": sessionID})
	resultOf(t, response)
}
