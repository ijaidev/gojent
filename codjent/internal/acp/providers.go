package acp

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/ijaidev/gojent/codjent/internal/provider"
)

// ProviderCatalog is the provider configuration surface the ACP provider
// methods need. The concrete implementation is codjent's SQLite catalog.
type ProviderCatalog interface {
	// Configs returns every stored provider, including disabled ones, with
	// secrets masked.
	Configs() []provider.Config
	// Upsert creates or replaces a provider with a fixed ID.
	Upsert(ctx context.Context, id string, input provider.ConfigInput) (provider.Config, error)
	// SetDisabled enables or disables a stored provider.
	SetDisabled(ctx context.Context, id string, disabled bool) (provider.Config, error)
	// InUse reports whether a stored provider backs any existing thread.
	InUse(ctx context.Context, id string) (bool, error)
}

// providerSlot is one agent-defined provider that clients may configure before
// a matching catalog row exists. Slots keep one stable ID per Codjent format so
// T3 Code can configure a fresh install without opening Codjent's web UI.
type providerSlot struct {
	id           string
	name         string
	format       provider.Format
	apiType      string
	defaultModel string
}

// providerSlots are the bootstrap slots advertised on a fresh install. Each
// default model matches the repository's provider examples and gives the slot
// one runnable model before the user refines the provider through Codjent's
// settings API.
var providerSlots = []providerSlot{
	{
		id:           "openai-responses",
		name:         "OpenAI Responses",
		format:       provider.FormatOpenAIResponses,
		apiType:      "openai",
		defaultModel: "gpt-5",
	},
	{
		id:           "openai-completion",
		name:         "OpenAI Chat Completions",
		format:       provider.FormatOpenAICompletion,
		apiType:      "openai",
		defaultModel: "gpt-5",
	},
	{
		id:           "anthropic",
		name:         "Anthropic Messages",
		format:       provider.FormatAnthropic,
		apiType:      "anthropic",
		defaultModel: "claude-sonnet-4-5",
	},
	{
		id:           "google",
		name:         "Google Gen AI",
		format:       provider.FormatGoogle,
		apiType:      "_google",
		defaultModel: "gemini-3.8-flash",
	},
}

func providerProtocol(format provider.Format) (string, bool) {
	switch format {
	case provider.FormatOpenAIResponses, provider.FormatOpenAICompletion:
		return "openai", true
	case provider.FormatAnthropic:
		return "anthropic", true
	case provider.FormatGoogle:
		return "_google", true
	default:
		return "", false
	}
}

func defaultBaseURL(format provider.Format) string {
	switch format {
	case provider.FormatOpenAIResponses, provider.FormatOpenAICompletion:
		return "https://api.openai.com/v1"
	case provider.FormatAnthropic:
		return "https://api.anthropic.com"
	case provider.FormatGoogle:
		return "https://generativelanguage.googleapis.com"
	default:
		return ""
	}
}

func configuredBaseURL(config provider.Config) string {
	if baseURL := strings.TrimSpace(config.BaseURL); baseURL != "" {
		return baseURL
	}
	return defaultBaseURL(config.Format)
}

func findProviderSlot(id string) (providerSlot, bool) {
	for _, slot := range providerSlots {
		if slot.id == id {
			return slot, true
		}
	}
	return providerSlot{}, false
}

// listProviders advertises stored providers (including disabled ones so they
// can be re-enabled) plus static slots for formats that have no stored
// provider yet.
func (s *Server) listProviders(ctx context.Context) (any, *rpcError) {
	configs := s.providers.Configs()
	stored := make(map[string]struct{}, len(configs))
	configuredFormats := make(map[provider.Format]struct{}, len(configs))

	providers := make([]providerInfo, 0, len(configs)+len(providerSlots))
	for index := range configs {
		config := &configs[index]
		stored[config.ID] = struct{}{}
		apiType, ok := providerProtocol(config.Format)
		if !ok {
			continue
		}
		configuredFormats[config.Format] = struct{}{}
		required, err := s.providers.InUse(ctx, config.ID)
		if err != nil {
			return nil, internalError(err)
		}
		info := providerInfo{
			ProviderID: config.ID,
			Supported:  []string{apiType},
			Required:   required,
		}
		if !config.Disabled {
			info.Current = &providerCurrentConfig{
				APIType: apiType,
				BaseURL: configuredBaseURL(*config),
			}
		}
		providers = append(providers, info)
	}

	for _, slot := range providerSlots {
		if _, ok := configuredFormats[slot.format]; ok {
			continue
		}
		if _, ok := stored[slot.id]; ok {
			continue
		}
		providers = append(providers, providerInfo{
			ProviderID: slot.id,
			Supported:  []string{slot.apiType},
			Required:   false,
		})
	}

	return providerList{Providers: providers}, nil
}

// setProvider validates and persists routing plus write-only headers for one
// provider. Headers are never returned or logged.
func (s *Server) setProvider(ctx context.Context, raw setProviderParams) (any, *rpcError) {
	providerID := strings.TrimSpace(raw.ProviderID)
	if providerID == "" {
		return nil, invalidParams("providerId is required")
	}
	apiType := strings.TrimSpace(raw.APIType)
	if apiType == "" {
		return nil, invalidParams("apiType is required")
	}
	baseURL := strings.TrimSpace(raw.BaseURL)
	if baseURL == "" {
		return nil, invalidParams("baseUrl is required")
	}

	input := provider.ConfigInput{
		BaseURL:  baseURL,
		Disabled: boolPointer(false),
	}
	headers := raw.Headers

	configs := s.providers.Configs()
	var stored *provider.Config
	for index := range configs {
		if configs[index].ID == providerID {
			stored = &configs[index]
			break
		}
	}
	if stored != nil {
		supported, ok := providerProtocol(stored.Format)
		if !ok {
			return nil, invalidParams("provider %q has an unsupported protocol", providerID)
		}
		if supported != apiType {
			return nil, invalidParams("provider %q does not support apiType %q", providerID, apiType)
		}
		input.Name = stored.Name
		input.Format = stored.Format
		input.DefaultModel = stored.DefaultModel
		input.Models = stored.Models
	} else {
		slot, ok := findProviderSlot(providerID)
		if !ok {
			return nil, invalidParams("unknown provider %q", providerID)
		}
		if slot.apiType != apiType {
			return nil, invalidParams("provider %q does not support apiType %q", providerID, apiType)
		}
		input.Name = slot.name
		input.Format = slot.format
		input.DefaultModel = slot.defaultModel
		input.Models = []provider.ModelInfo{{ID: slot.defaultModel, Name: slot.defaultModel}}
	}

	// The Google SDK applies x-goog-api-key after request headers, so the
	// catalog rejects it as a header. Accept it here as the write-only API key
	// instead of exposing a slot that cannot be authenticated.
	if input.Format == provider.FormatGoogle {
		apiKey, remaining, rpcErr := googleAPIKey(headers)
		if rpcErr != nil {
			return nil, rpcErr
		}
		input.APIKey = apiKey
		headers = remaining
	}
	input.Headers = providerHeaders(headers)

	// Normalize before any write so invalid input cannot partially mutate the
	// catalog. Normalize checks the URL scheme/host, protocol, and headers.
	if err := input.Normalize(); err != nil {
		return nil, invalidParams("%v", err)
	}
	if _, err := s.providers.Upsert(ctx, providerID, input); err != nil {
		return nil, providerConfigError(err)
	}
	return map[string]any{}, nil
}

// disableProvider hides one provider from new sessions while keeping it
// discoverable so a client can re-enable it with providers/set.
func (s *Server) disableProvider(ctx context.Context, raw disableProviderParams) (any, *rpcError) {
	providerID := strings.TrimSpace(raw.ProviderID)
	if providerID == "" {
		return nil, invalidParams("providerId is required")
	}

	known := false
	configs := s.providers.Configs()
	for index := range configs {
		if configs[index].ID == providerID {
			known = true
			break
		}
	}
	if !known {
		return nil, invalidParams("unknown provider %q", providerID)
	}

	required, err := s.providers.InUse(ctx, providerID)
	if err != nil {
		return nil, internalError(err)
	}
	if required {
		return nil, invalidParams("provider %q is required by existing sessions", providerID)
	}
	if _, err := s.providers.SetDisabled(ctx, providerID, true); err != nil {
		return nil, providerConfigError(err)
	}
	return map[string]any{}, nil
}

func providerHeaders(values map[string]string) []provider.Header {
	names := make([]string, 0, len(values))
	for name := range values {
		names = append(names, name)
	}
	sort.Strings(names)

	headers := make([]provider.Header, 0, len(names))
	for _, name := range names {
		headers = append(headers, provider.Header{Name: name, Value: values[name]})
	}
	return headers
}

const maxGoogleAPIKeyLength = 8192

// googleAPIKey extracts x-goog-api-key from write-only headers. The Google
// adapter sends the key itself, so leaving it in the header map would be
// rejected by catalog validation. A missing header returns an empty key and
// preserves any stored secret; multiple case variants are ambiguous and
// rejected.
func googleAPIKey(headers map[string]string) (apiKey string, remaining map[string]string, rpcErr *rpcError) {
	found := false
	remaining = make(map[string]string, len(headers))
	for name, value := range headers {
		if !strings.EqualFold(name, "X-Goog-Api-Key") {
			remaining[name] = value
			continue
		}
		if found {
			return "", nil, invalidParams("multiple x-goog-api-key headers")
		}
		found = true
		apiKey = strings.TrimSpace(value)
		if apiKey == "" {
			return "", nil, invalidParams("x-goog-api-key is empty")
		}
		if len(apiKey) > maxGoogleAPIKeyLength {
			return "", nil, invalidParams("x-goog-api-key is too long")
		}
		for index := 0; index < len(apiKey); index++ {
			character := apiKey[index]
			if (character < 0x20 && character != '\t') || character == 0x7f {
				return "", nil, invalidParams("x-goog-api-key has an invalid value")
			}
		}
	}
	if !found {
		return "", headers, nil
	}
	return apiKey, remaining, nil
}

func providerConfigError(err error) *rpcError {
	switch {
	case errors.Is(err, provider.ErrInvalidConfig),
		errors.Is(err, provider.ErrConfigNotFound):
		return invalidParams("%v", err)
	default:
		return internalError(fmt.Errorf("provider configuration: %w", err))
	}
}

func boolPointer(value bool) *bool {
	return &value
}
