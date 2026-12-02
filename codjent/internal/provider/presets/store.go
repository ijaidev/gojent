package presets

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	// DefaultModelsDevURL is the upstream models.dev catalog endpoint.
	DefaultModelsDevURL = "https://models.dev/api.json"
	// DefaultOpenRouterURL is the upstream OpenRouter public models endpoint.
	DefaultOpenRouterURL = "https://openrouter.ai/api/v1/models"

	defaultRefreshTimeout = 15 * time.Second
	maxCatalogBytes       = 24 << 20
)

// Manager loads provider presets from a local cache with embedded fallback and
// supports on-demand upstream refresh.
type Manager struct {
	CachePath     string
	ModelsDevURL  string
	OpenRouterURL string
	HTTPClient    *http.Client
	Timeout       time.Duration
	Now           func() time.Time
}

// NewManager creates a preset Manager using cachePath and default upstream URLs.
func NewManager(cachePath string) *Manager {
	return &Manager{
		CachePath:     strings.TrimSpace(cachePath),
		ModelsDevURL:  DefaultModelsDevURL,
		OpenRouterURL: DefaultOpenRouterURL,
		Timeout:       defaultRefreshTimeout,
		Now:           func() time.Time { return time.Now().UTC() },
	}
}

// Load returns the cached preset catalog if present and valid, otherwise the
// compiled-in embedded catalog.
func (m *Manager) Load() (Catalog, Source, error) {
	if m != nil && strings.TrimSpace(m.CachePath) != "" {
		if cached, err := readCatalogFile(m.CachePath); err == nil {
			return cached, SourceCached, nil
		}
	}
	embedded, err := Embedded()
	if err != nil {
		return Catalog{}, "", err
	}
	return embedded, SourceEmbedded, nil
}

// Refresh fetches updated upstream catalog data within a bounded timeout and
// atomically updates CachePath. On any fetch, parse, or validation error, the
// existing cache file is left untouched.
func (m *Manager) Refresh(ctx context.Context) (Catalog, error) {
	if m == nil {
		return Catalog{}, errors.New("presets: manager is required")
	}

	timeout := m.Timeout
	if timeout <= 0 {
		timeout = defaultRefreshTimeout
	}
	refreshCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	client := m.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: timeout}
	}

	modelsDevURL := strings.TrimSpace(m.ModelsDevURL)
	openRouterURL := strings.TrimSpace(m.OpenRouterURL)
	if modelsDevURL == "" && openRouterURL == "" {
		return Catalog{}, errors.New("presets: no upstream catalog URL configured")
	}

	var modelsDevJSON []byte
	if modelsDevURL != "" {
		payload, err := fetchJSON(refreshCtx, client, modelsDevURL, maxCatalogBytes)
		if err != nil {
			return Catalog{}, fmt.Errorf("presets: fetch models.dev: %w", err)
		}
		modelsDevJSON = payload
	}

	var openRouterJSON []byte
	if openRouterURL != "" {
		payload, err := fetchJSON(refreshCtx, client, openRouterURL, maxCatalogBytes)
		if err != nil {
			return Catalog{}, fmt.Errorf("presets: fetch openrouter: %w", err)
		}
		openRouterJSON = payload
	}

	now := time.Now().UTC()
	if m.Now != nil {
		now = m.Now().UTC()
	}

	catalog, err := BuildCatalog(modelsDevJSON, openRouterJSON, now)
	if err != nil {
		return Catalog{}, err
	}
	if baseline, _, loadErr := m.Load(); loadErr == nil {
		catalog = mergeMissingPresets(catalog, baseline)
	}
	if err := validateCatalog(catalog); err != nil {
		return Catalog{}, err
	}

	if path := strings.TrimSpace(m.CachePath); path != "" {
		if err := writeCatalogAtomic(path, catalog); err != nil {
			return Catalog{}, err
		}
	}
	return catalog, nil
}

// mergeMissingPresets preserves models and defaults from baseline for any
// non-local preset that an incomplete upstream refresh could not populate.
func mergeMissingPresets(rebuilt, baseline Catalog) Catalog {
	out := rebuilt.Clone()
	for index := range out.Providers {
		p := &out.Providers[index]
		if p.Local || len(p.Models) > 0 {
			continue
		}
		if prev, ok := baseline.Find(p.ID); ok && len(prev.Models) > 0 {
			p.Models = prev.Models
			p.DefaultModel = prev.DefaultModel
		}
	}
	return out
}

func fetchJSON(ctx context.Context, client *http.Client, targetURL string, limit int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, http.NoBody)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "codjent")

	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("unexpected status %d", resp.StatusCode)
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("response exceeds %d bytes", limit)
	}
	return data, nil
}

func readCatalogFile(path string) (Catalog, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Catalog{}, err
	}
	var catalog Catalog
	if err := json.Unmarshal(data, &catalog); err != nil {
		return Catalog{}, err
	}
	if err := validateCatalog(catalog); err != nil {
		return Catalog{}, err
	}
	return catalog, nil
}

func validateCatalog(catalog Catalog) error {
	if catalog.Version != CatalogVersion {
		return fmt.Errorf("presets: unsupported catalog version %d", catalog.Version)
	}
	if len(catalog.Providers) == 0 {
		return errors.New("presets: catalog contains no providers")
	}
	for index := range catalog.Providers {
		p := &catalog.Providers[index]
		if strings.TrimSpace(p.ID) == "" || strings.TrimSpace(p.Name) == "" {
			return fmt.Errorf("presets: provider %d missing id or name", index)
		}
		if !p.Format.Valid() {
			return fmt.Errorf("presets: provider %q has invalid format %q", p.ID, p.Format)
		}
		if !p.Local && p.DefaultModel != "" {
			inRecommended := false
			for _, rec := range p.RecommendedModels() {
				if rec.ID == p.DefaultModel {
					inRecommended = true
					break
				}
			}
			if !inRecommended {
				return fmt.Errorf("presets: provider %q default model %q is not in recommended models", p.ID, p.DefaultModel)
			}
		}
	}
	return nil
}

func writeCatalogAtomic(path string, catalog Catalog) (retErr error) {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("presets: create cache dir: %w", err)
	}
	data, err := json.MarshalIndent(catalog, "", "  ")
	if err != nil {
		return fmt.Errorf("presets: encode cache: %w", err)
	}
	data = append(data, '\n')

	tmp, err := os.CreateTemp(dir, "preset-catalog-*.tmp")
	if err != nil {
		return fmt.Errorf("presets: create temp cache: %w", err)
	}
	tmpPath := tmp.Name()
	closed := false
	renamed := false
	defer func() {
		if !closed {
			if closeErr := tmp.Close(); closeErr != nil && retErr == nil {
				retErr = fmt.Errorf("presets: close temp cache: %w", closeErr)
			} else if closeErr != nil {
				retErr = errors.Join(retErr, fmt.Errorf("presets: close temp cache: %w", closeErr))
			}
		}
		if !renamed {
			if rmErr := os.Remove(tmpPath); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
				retErr = errors.Join(retErr, fmt.Errorf("presets: remove temp cache: %w", rmErr))
			}
		}
	}()

	if _, err := tmp.Write(data); err != nil {
		return fmt.Errorf("presets: write temp cache: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		return fmt.Errorf("presets: sync temp cache: %w", err)
	}
	closed = true
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("presets: close temp cache: %w", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("presets: replace cache: %w", err)
	}
	renamed = true
	return nil
}
