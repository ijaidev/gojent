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
	maxDiscoveryPages       = 10
)

var errDiscoveryPolicy = errors.New("discover: security policy rejected redirect")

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
// session headers are skipped during setup, and remote transport error text is
// never returned verbatim so secret credentials cannot leak.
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
	hasCredentials := apiKey != "" || hasAnyStaticHeaderValue(req.Headers)
	if hasCredentials && parsedEndpoint.Scheme != "https" && !isLoopbackHost(parsedEndpoint.Hostname()) {
		return nil, errors.New("discover: credentials or custom static headers require an https base URL (except loopback endpoints)")
	}

	timeout := req.Timeout
	if timeout <= 0 {
		timeout = defaultDiscoveryTimeout
	}
	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	client := discoveryHTTPClient(req.HTTPClient, timeout, parsedEndpoint, hasCredentials)

	var models []provider.ModelInfo
	switch req.Format {
	case provider.FormatOpenAIResponses, provider.FormatOpenAICompletion:
		body, err := fetchDiscoveryPage(probeCtx, client, endpoint, req, maxDiscoveryBytes)
		if err != nil {
			return nil, err
		}
		models, err = parseOpenAIDiscovery(body)
		if err != nil {
			return nil, err
		}
	case provider.FormatAnthropic:
		models, err = discoverAnthropic(probeCtx, client, endpoint, req)
		if err != nil {
			return nil, err
		}
	case provider.FormatGoogle:
		models, err = discoverGoogle(probeCtx, client, endpoint, req)
		if err != nil {
			return nil, err
		}
	}

	if len(models) == 0 {
		return nil, errors.New("discover: endpoint returned no selectable models")
	}
	sort.Slice(models, func(i, j int) bool {
		return models[i].ID < models[j].ID
	})
	return models, nil
}

func fetchDiscoveryPage(ctx context.Context, client *http.Client, endpoint string, req DiscoveryRequest, limit int64) ([]byte, error) {
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, http.NoBody)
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
		return nil, safeDiscoveryTransportError(err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("discover: endpoint returned HTTP %d", resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, errors.New("discover: failed reading response body")
	}
	if int64(len(body)) > limit {
		return nil, fmt.Errorf("discover: response exceeds %d bytes", maxDiscoveryBytes)
	}
	return body, nil
}

func discoverAnthropic(ctx context.Context, client *http.Client, endpoint string, req DiscoveryRequest) ([]provider.ModelInfo, error) {
	models := make([]provider.ModelInfo, 0)
	seen := make(map[string]struct{})
	var (
		remainingBytes = int64(maxDiscoveryBytes)
		afterID        string
	)

	for page := 0; page < maxDiscoveryPages; page++ {
		if remainingBytes <= 0 {
			return nil, fmt.Errorf("discover: response exceeds %d bytes", maxDiscoveryBytes)
		}
		target := endpoint
		if afterID != "" {
			u, err := url.Parse(endpoint)
			if err != nil {
				return nil, fmt.Errorf("discover: build paginated url: %w", err)
			}
			q := u.Query()
			q.Set("after_id", afterID)
			u.RawQuery = q.Encode()
			target = u.String()
		}

		body, err := fetchDiscoveryPage(ctx, client, target, req, remainingBytes)
		if err != nil {
			return nil, err
		}
		remainingBytes -= int64(len(body))

		pageModels, hasMore, lastID, err := parseAnthropicDiscoveryPage(body)
		if err != nil {
			return nil, err
		}
		for _, m := range pageModels {
			if _, dup := seen[m.ID]; dup {
				continue
			}
			seen[m.ID] = struct{}{}
			models = append(models, m)
		}
		if !hasMore || lastID == "" || lastID == afterID {
			break
		}
		afterID = lastID
	}
	return models, nil
}

func discoverGoogle(ctx context.Context, client *http.Client, endpoint string, req DiscoveryRequest) ([]provider.ModelInfo, error) {
	models := make([]provider.ModelInfo, 0)
	seen := make(map[string]struct{})
	var (
		remainingBytes = int64(maxDiscoveryBytes)
		pageToken      string
	)

	for page := 0; page < maxDiscoveryPages; page++ {
		if remainingBytes <= 0 {
			return nil, fmt.Errorf("discover: response exceeds %d bytes", maxDiscoveryBytes)
		}
		target := endpoint
		if pageToken != "" {
			u, err := url.Parse(endpoint)
			if err != nil {
				return nil, fmt.Errorf("discover: build paginated url: %w", err)
			}
			q := u.Query()
			q.Set("pageToken", pageToken)
			u.RawQuery = q.Encode()
			target = u.String()
		}

		body, err := fetchDiscoveryPage(ctx, client, target, req, remainingBytes)
		if err != nil {
			return nil, err
		}
		remainingBytes -= int64(len(body))

		pageModels, nextToken, err := parseGoogleDiscoveryPage(body)
		if err != nil {
			return nil, err
		}
		for _, m := range pageModels {
			if _, dup := seen[m.ID]; dup {
				continue
			}
			seen[m.ID] = struct{}{}
			models = append(models, m)
		}
		if nextToken == "" || nextToken == pageToken {
			break
		}
		pageToken = nextToken
	}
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
	if parsed.User != nil || parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" {
		return "", errors.New("discover: base URL must not contain credentials, query, or fragment")
	}

	rawPath := strings.TrimRight(parsed.EscapedPath(), "/")
	decodedPath := strings.TrimRight(parsed.Path, "/")
	var suffix string
	switch format {
	case provider.FormatOpenAIResponses, provider.FormatOpenAICompletion:
		if !strings.HasSuffix(rawPath, "/models") {
			suffix = "/models"
		}
	case provider.FormatAnthropic:
		switch {
		case strings.HasSuffix(rawPath, "/models"):
		case strings.HasSuffix(rawPath, "/v1"):
			suffix = "/models"
		default:
			suffix = "/v1/models"
		}
	case provider.FormatGoogle:
		switch {
		case strings.HasSuffix(rawPath, "/models"):
		case strings.HasSuffix(rawPath, "/v1beta") || strings.HasSuffix(rawPath, "/v1"):
			suffix = "/models"
		default:
			suffix = "/v1beta/models"
		}
	default:
		return "", fmt.Errorf("discover: unsupported format %q", format)
	}
	parsed.Path = decodedPath + suffix
	if parsed.RawPath != "" {
		parsed.RawPath = rawPath + suffix
	}
	return parsed.String(), nil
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

func parseAnthropicDiscoveryPage(body []byte) (models []provider.ModelInfo, hasMore bool, lastID string, err error) {
	var payload struct {
		Data []struct {
			ID          string `json:"id"`
			DisplayName string `json:"display_name"`
		} `json:"data"`
		HasMore bool   `json:"has_more"`
		LastID  string `json:"last_id"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, false, "", fmt.Errorf("discover: decode anthropic models: %w", err)
	}

	models = make([]provider.ModelInfo, 0, len(payload.Data))
	for _, item := range payload.Data {
		id := strings.TrimSpace(item.ID)
		if id == "" {
			continue
		}
		name := strings.TrimSpace(item.DisplayName)
		if name == "" {
			name = id
		}
		models = append(models, provider.ModelInfo{ID: id, Name: name})
	}
	nextID := strings.TrimSpace(payload.LastID)
	if nextID == "" && len(models) > 0 {
		nextID = models[len(models)-1].ID
	}
	return models, payload.HasMore, nextID, nil
}

func parseGoogleDiscoveryPage(body []byte) (models []provider.ModelInfo, nextToken string, err error) {
	var payload struct {
		Models []struct {
			Name                       string   `json:"name"`
			DisplayName                string   `json:"displayName"`
			SupportedGenerationMethods []string `json:"supportedGenerationMethods"`
		} `json:"models"`
		NextPageToken string `json:"nextPageToken"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, "", fmt.Errorf("discover: decode google models: %w", err)
	}

	models = make([]provider.ModelInfo, 0, len(payload.Models))
	for _, item := range payload.Models {
		id := strings.TrimPrefix(strings.TrimSpace(item.Name), "models/")
		if id == "" {
			continue
		}
		if len(item.SupportedGenerationMethods) > 0 && !slices.Contains(item.SupportedGenerationMethods, "generateContent") {
			continue
		}
		if isNonChatModelID(id) {
			continue
		}
		name := strings.TrimSpace(item.DisplayName)
		if name == "" {
			name = id
		}
		models = append(models, provider.ModelInfo{ID: id, Name: name})
	}
	return models, strings.TrimSpace(payload.NextPageToken), nil
}

func safeDiscoveryTransportError(err error) error {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return errors.New("discover: request timed out")
	case errors.Is(err, context.Canceled):
		return errors.New("discover: request canceled")
	case errors.Is(err, errDiscoveryPolicy):
		return errDiscoveryPolicy
	default:
		return errors.New("discover: request failed (network or TLS error)")
	}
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
			return fmt.Errorf("%w: redirect target is missing", errDiscoveryPolicy)
		}
		if !sameOrigin(initial, req.URL) {
			return fmt.Errorf("%w: cross-origin redirect blocked", errDiscoveryPolicy)
		}
		if req.URL.Scheme != "https" && !isLoopbackHost(req.URL.Hostname()) {
			return fmt.Errorf("%w: plaintext redirect blocked", errDiscoveryPolicy)
		}
		if baseCheck != nil {
			return baseCheck(req, via)
		}
		if len(via) >= 10 {
			return fmt.Errorf("%w: too many redirects", errDiscoveryPolicy)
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

func hasAnyStaticHeaderValue(headers []provider.Header) bool {
	for _, h := range headers {
		if !h.Dynamic && strings.TrimSpace(h.Value) != "" {
			return true
		}
	}
	return false
}
