package presets

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/ijaidev/gojent/codjent/internal/provider"
)

const (
	defaultDiscoveryTimeout = 10 * time.Second
	maxDiscoveryBytes       = 8 << 20
)

// DiscoveryRequest describes an endpoint to probe for live model listings.
type DiscoveryRequest struct {
	Format     provider.Format
	BaseURL    string
	APIKey     string
	Headers    []provider.Header
	HTTPClient *http.Client
	Timeout    time.Duration
}

// DiscoverModels queries the configured provider endpoint's models route within
// a bounded timeout and returns chat-capable models for selection. Dynamic
// session headers are skipped during setup, and secret values are never
// included in returned errors.
func DiscoverModels(ctx context.Context, req DiscoveryRequest) ([]provider.ModelInfo, error) {
	if !req.Format.Valid() {
		return nil, fmt.Errorf("discover: unsupported format %q", req.Format)
	}
	endpoint, err := discoveryEndpoint(req.Format, req.BaseURL)
	if err != nil {
		return nil, err
	}

	timeout := req.Timeout
	if timeout <= 0 {
		timeout = defaultDiscoveryTimeout
	}
	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	client := req.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: timeout}
	}

	httpReq, err := http.NewRequestWithContext(probeCtx, http.MethodGet, endpoint, http.NoBody)
	if err != nil {
		return nil, fmt.Errorf("discover: build request: %w", err)
	}
	httpReq.Header.Set("Accept", "application/json")
	httpReq.Header.Set("User-Agent", "codjent")

	for _, header := range req.Headers {
		if header.Dynamic {
			continue
		}
		if name := strings.TrimSpace(header.Name); name != "" {
			httpReq.Header.Set(name, strings.TrimSpace(header.Value))
		}
	}

	apiKey := strings.TrimSpace(req.APIKey)
	switch req.Format {
	case provider.FormatOpenAIResponses, provider.FormatOpenAICompletion:
		if apiKey != "" && httpReq.Header.Get("Authorization") == "" {
			httpReq.Header.Set("Authorization", "Bearer "+apiKey)
		}
	case provider.FormatAnthropic:
		if apiKey != "" && httpReq.Header.Get("x-api-key") == "" {
			httpReq.Header.Set("x-api-key", apiKey)
		}
		if httpReq.Header.Get("anthropic-version") == "" {
			httpReq.Header.Set("anthropic-version", "2023-06-01")
		}
	case provider.FormatGoogle:
		if apiKey != "" && httpReq.Header.Get("x-goog-api-key") == "" {
			httpReq.Header.Set("x-goog-api-key", apiKey)
		}
	}

	resp, err := client.Do(httpReq)
	if err != nil {
		return nil, sanitizeDiscoveryError(err, apiKey)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("discover: endpoint returned HTTP %d", resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxDiscoveryBytes+1))
	if err != nil {
		return nil, fmt.Errorf("discover: read response: %w", err)
	}
	if int64(len(body)) > maxDiscoveryBytes {
		return nil, fmt.Errorf("discover: response exceeds %d bytes", maxDiscoveryBytes)
	}

	var models []provider.ModelInfo
	switch req.Format {
	case provider.FormatOpenAIResponses, provider.FormatOpenAICompletion:
		models, err = parseOpenAIDiscovery(body)
	case provider.FormatAnthropic:
		models, err = parseAnthropicDiscovery(body)
	case provider.FormatGoogle:
		models, err = parseGoogleDiscovery(body)
	}
	if err != nil {
		return nil, err
	}
	if len(models) == 0 {
		return nil, errors.New("discover: endpoint returned no selectable models")
	}
	sort.Slice(models, func(i, j int) bool {
		return models[i].ID < models[j].ID
	})
	return models, nil
}

func discoveryEndpoint(format provider.Format, rawBase string) (string, error) {
	base := strings.TrimSpace(rawBase)
	if base == "" {
		switch format {
		case provider.FormatOpenAIResponses, provider.FormatOpenAICompletion:
			base = "https://api.openai.com/v1"
		case provider.FormatAnthropic:
			base = "https://api.anthropic.com"
		case provider.FormatGoogle:
			base = "https://generativelanguage.googleapis.com"
		}
	}
	parsed, err := url.Parse(base)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return "", errors.New("discover: base URL must be a valid http or https URL")
	}
	if parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", errors.New("discover: base URL must not contain credentials, query, or fragment")
	}
	clean := strings.TrimRight(parsed.String(), "/")

	switch format {
	case provider.FormatOpenAIResponses, provider.FormatOpenAICompletion:
		if strings.HasSuffix(clean, "/models") {
			return clean, nil
		}
		return clean + "/models", nil
	case provider.FormatAnthropic:
		if strings.HasSuffix(clean, "/models") {
			return clean, nil
		}
		if strings.HasSuffix(clean, "/v1") {
			return clean + "/models", nil
		}
		return clean + "/v1/models", nil
	case provider.FormatGoogle:
		if strings.HasSuffix(clean, "/models") {
			return clean, nil
		}
		if strings.HasSuffix(clean, "/v1beta") || strings.HasSuffix(clean, "/v1") {
			return clean + "/models", nil
		}
		return clean + "/v1beta/models", nil
	default:
		return "", fmt.Errorf("discover: unsupported format %q", format)
	}
}

func parseOpenAIDiscovery(body []byte) ([]provider.ModelInfo, error) {
	var payload struct {
		Data []struct {
			ID                  string   `json:"id"`
			Name                string   `json:"name"`
			SupportedParameters []string `json:"supported_parameters"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("discover: decode models response: %w", err)
	}

	filtered := make([]provider.ModelInfo, 0, len(payload.Data))
	raw := make([]provider.ModelInfo, 0, len(payload.Data))
	seen := make(map[string]struct{}, len(payload.Data))
	for _, item := range payload.Data {
		id := strings.TrimSpace(item.ID)
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		name := strings.TrimSpace(item.Name)
		if name == "" {
			name = id
		}
		info := provider.ModelInfo{ID: id, Name: name}
		raw = append(raw, info)
		if isNonChatModelID(id) {
			continue
		}
		if len(item.SupportedParameters) > 0 && !slices.Contains(item.SupportedParameters, "tools") {
			continue
		}
		filtered = append(filtered, info)
	}
	if len(filtered) > 0 {
		return filtered, nil
	}
	return raw, nil
}

func parseAnthropicDiscovery(body []byte) ([]provider.ModelInfo, error) {
	var payload struct {
		Data []struct {
			ID          string `json:"id"`
			DisplayName string `json:"display_name"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("discover: decode anthropic models: %w", err)
	}

	models := make([]provider.ModelInfo, 0, len(payload.Data))
	seen := make(map[string]struct{}, len(payload.Data))
	for _, item := range payload.Data {
		id := strings.TrimSpace(item.ID)
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		name := strings.TrimSpace(item.DisplayName)
		if name == "" {
			name = id
		}
		models = append(models, provider.ModelInfo{ID: id, Name: name})
	}
	return models, nil
}

func parseGoogleDiscovery(body []byte) ([]provider.ModelInfo, error) {
	var payload struct {
		Models []struct {
			Name                       string   `json:"name"`
			DisplayName                string   `json:"displayName"`
			SupportedGenerationMethods []string `json:"supportedGenerationMethods"`
		} `json:"models"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("discover: decode google models: %w", err)
	}

	models := make([]provider.ModelInfo, 0, len(payload.Models))
	seen := make(map[string]struct{}, len(payload.Models))
	for _, item := range payload.Models {
		id := strings.TrimPrefix(strings.TrimSpace(item.Name), "models/")
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		if len(item.SupportedGenerationMethods) > 0 && !slices.Contains(item.SupportedGenerationMethods, "generateContent") {
			continue
		}
		if isNonChatModelID(id) {
			continue
		}
		seen[id] = struct{}{}
		name := strings.TrimSpace(item.DisplayName)
		if name == "" {
			name = id
		}
		models = append(models, provider.ModelInfo{ID: id, Name: name})
	}
	return models, nil
}

func sanitizeDiscoveryError(err error, secret string) error {
	if errors.Is(err, context.DeadlineExceeded) {
		return errors.New("discover: request timed out")
	}
	if errors.Is(err, context.Canceled) {
		return errors.New("discover: request canceled")
	}
	msg := err.Error()
	if secret != "" {
		msg = strings.ReplaceAll(msg, secret, "[redacted]")
	}
	return fmt.Errorf("discover: request failed: %s", msg)
}
