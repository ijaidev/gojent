package presets

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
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
	parsedEndpoint, err := url.Parse(endpoint)
	if err != nil {
		return nil, fmt.Errorf("discover: parse endpoint: %w", err)
	}

	apiKey := strings.TrimSpace(req.APIKey)
	hasCredentials := apiKey != "" || hasSensitiveStaticHeader(req.Headers)
	if hasCredentials && parsedEndpoint.Scheme != "https" && !isLoopbackHost(parsedEndpoint.Hostname()) {
		return nil, errors.New("discover: credentials require an https base URL (except loopback endpoints)")
	}

	timeout := req.Timeout
	if timeout <= 0 {
		timeout = defaultDiscoveryTimeout
	}
	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	client := discoveryHTTPClient(req.HTTPClient, timeout, parsedEndpoint, hasCredentials)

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
		if isNonChatModelID(id) {
			continue
		}
		if len(item.SupportedParameters) > 0 && !slices.Contains(item.SupportedParameters, "tools") {
			continue
		}
		name := strings.TrimSpace(item.Name)
		if name == "" {
			name = id
		}
		filtered = append(filtered, provider.ModelInfo{ID: id, Name: name})
	}
	return filtered, nil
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

func discoveryHTTPClient(base *http.Client, timeout time.Duration, initial *url.URL, hasCredentials bool) *http.Client {
	cloned := &http.Client{Timeout: timeout}
	if base != nil {
		copyVal := *base
		if copyVal.Timeout <= 0 {
			copyVal.Timeout = timeout
		}
		cloned = &copyVal
	}
	if !hasCredentials {
		return cloned
	}

	baseCheck := cloned.CheckRedirect
	cloned.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if req.URL == nil {
			return errors.New("redirect target is missing")
		}
		if !sameOrigin(initial, req.URL) {
			return errors.New("refusing cross-origin redirect for credentialed discovery")
		}
		if req.URL.Scheme != "https" && !isLoopbackHost(req.URL.Hostname()) {
			return errors.New("refusing plaintext redirect for credentialed discovery")
		}
		if baseCheck != nil {
			return baseCheck(req, via)
		}
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		return nil
	}
	return cloned
}

func sameOrigin(a, b *url.URL) bool {
	if a == nil || b == nil {
		return false
	}
	return strings.EqualFold(a.Scheme, b.Scheme) &&
		strings.EqualFold(a.Hostname(), b.Hostname()) &&
		effectivePort(a) == effectivePort(b)
}

func effectivePort(u *url.URL) string {
	if port := u.Port(); port != "" {
		return port
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		return "443"
	case "http":
		return "80"
	default:
		return ""
	}
}

func isLoopbackHost(host string) bool {
	host = strings.TrimSpace(strings.ToLower(host))
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func hasSensitiveStaticHeader(headers []provider.Header) bool {
	for _, h := range headers {
		if h.Dynamic || strings.TrimSpace(h.Value) == "" {
			continue
		}
		if h.Secret || IsSensitiveHeaderName(h.Name) {
			return true
		}
	}
	return false
}

// IsSensitiveHeaderName reports whether an HTTP header name commonly carries
// credentials or authentication tokens and must be masked and kept on HTTPS.
func IsSensitiveHeaderName(name string) bool {
	lower := strings.ToLower(strings.TrimSpace(name))
	if lower == "" {
		return false
	}
	switch lower {
	case "authorization", "proxy-authorization", "cookie", "set-cookie", "x-api-key", "api-key", "x-goog-api-key":
		return true
	}
	sensitiveTokens := []string{"auth", "token", "secret", "password", "passwd", "api-key", "apikey", "credential", "session-key"}
	for _, token := range sensitiveTokens {
		if strings.Contains(lower, token) {
			return true
		}
	}
	return false
}
