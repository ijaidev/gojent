// Package catalog persists provider configurations and exposes them through the
// provider.ModelSource seam.
//
// The catalog keeps an in-memory snapshot so List and NewModel never touch the
// database on the request path. Every create, update, or delete reloads the
// snapshot before returning.
package catalog

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ijaidev/gojent/codjent/internal/provider"
	"github.com/ijaidev/gojent/codjent/internal/provider/presets"
	"github.com/ijaidev/gojent/core/llm"
	"github.com/ijaidev/gojent/core/session"
	anthropic "github.com/ijaidev/gojent/providers/anthropic"
	google "github.com/ijaidev/gojent/providers/google"
	openai "github.com/ijaidev/gojent/providers/openai"
	"google.golang.org/genai"
)

// Store is the persistence surface the catalog needs.
type Store interface {
	ListProviderConfigs(ctx context.Context) ([]*provider.Config, error)
	GetProviderConfig(ctx context.Context, id string) (*provider.Config, error)
	CreateProviderConfig(ctx context.Context, config *provider.Config) error
	UpdateProviderConfig(ctx context.Context, config *provider.Config) error
	DeleteProviderConfig(ctx context.Context, id string) error
	CountThreadsByProvider(ctx context.Context, providerID string) (int, error)
}

type versionedStore interface {
	DataVersion(ctx context.Context) (int64, error)
}

// Catalog is a SQLite-backed provider.ModelSource.
type Catalog struct {
	store Store

	mu              sync.RWMutex
	configs         []provider.Config
	hasDataVersion  bool
	lastDataVersion int64
}

var _ provider.ModelSource = (*Catalog)(nil)

// New loads every persisted provider configuration.
func New(ctx context.Context, store Store) (*Catalog, error) {
	if store == nil {
		return nil, errors.New("catalog: store is required")
	}
	c := &Catalog{store: store}
	if err := c.Reload(ctx); err != nil {
		return nil, err
	}
	return c, nil
}

// Reload replaces the snapshot with the persisted configurations.
func (c *Catalog) Reload(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.reloadLocked(ctx)
}

// Sync refreshes the in-memory snapshot if another process has committed writes
// to the underlying store. Stores without a version probe reload unconditionally.
func (c *Catalog) Sync(ctx context.Context) error {
	versioned, ok := c.store.(versionedStore)
	if !ok {
		return c.Reload(ctx)
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	version, err := versioned.DataVersion(ctx)
	if err != nil {
		return err
	}
	if c.hasDataVersion && version == c.lastDataVersion {
		return nil
	}
	if err := c.reloadLocked(ctx); err != nil {
		return err
	}
	c.lastDataVersion = version
	c.hasDataVersion = true
	return nil
}

// List implements provider.ModelSource. Providers without models are omitted
// because they cannot run a thread yet.
func (c *Catalog) List() []provider.Info {
	c.mu.RLock()
	defer c.mu.RUnlock()

	infos := make([]provider.Info, 0, len(c.configs))
	for index := range c.configs {
		config := &c.configs[index]
		if config.Disabled || len(config.Models) == 0 {
			continue
		}
		infos = append(infos, provider.Info{
			ID:           config.ID,
			Name:         config.Name,
			DefaultModel: config.DefaultModel,
			Models:       provider.CloneModelInfos(config.Models),
		})
	}
	return infos
}

// NewModel implements provider.ModelSource.
func (c *Catalog) NewModel(ctx context.Context, providerID, modelID string) (llm.Model, error) {
	config, resolvedModel, err := c.resolve(providerID, modelID)
	if err != nil {
		return nil, err
	}
	return newModel(ctx, config, resolvedModel)
}

// Configs returns every stored configuration with its secret masked.
func (c *Catalog) Configs() []provider.Config {
	c.mu.RLock()
	defer c.mu.RUnlock()

	configs := make([]provider.Config, 0, len(c.configs))
	for index := range c.configs {
		configs = append(configs, c.configs[index].Public())
	}
	return configs
}

// Create validates and persists a new provider configuration. If persistence
// commits but reloading the in-memory snapshot fails, the committed public
// configuration (including its ID) is returned alongside the reload error so
// callers can retry Reload without inserting a duplicate row.
func (c *Catalog) Create(ctx context.Context, input provider.ConfigInput) (provider.Config, error) {
	if err := input.Normalize(); err != nil {
		return provider.Config{}, err
	}

	now := time.Now().UTC()
	baseID := slugifyProviderID(input.Name)
	config := &provider.Config{
		Name:         input.Name,
		Format:       input.Format,
		BaseURL:      input.BaseURL,
		DefaultModel: input.DefaultModel,
		Models:       provider.CloneModelInfos(input.Models),
		Headers:      slices.Clone(input.Headers),
		APIKey:       input.APIKey,
		Disabled:     input.Disabled != nil && *input.Disabled,
		CreatedAt:    now,
		UpdatedAt:    now,
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	const maxIDAttempts = 16
	var createErr error
	for range maxIDAttempts {
		id, err := c.nextAvailableIDLocked(ctx, baseID)
		if err != nil {
			return provider.Config{}, err
		}
		config.ID = id
		createErr = c.store.CreateProviderConfig(ctx, config)
		if createErr == nil {
			break
		}
		// If another process concurrently claimed the same slug, pick the next suffix.
		if _, existsErr := c.store.GetProviderConfig(ctx, id); existsErr == nil {
			continue
		}
		return provider.Config{}, createErr
	}
	if createErr != nil {
		return provider.Config{}, createErr
	}
	if err := c.reloadLocked(ctx); err != nil {
		return config.Public(), err
	}
	return config.Public(), nil
}

// Seed persists a provider configuration with a fixed ID. It is used to
// migrate the former static Google provider, whose ID is referenced by
// existing threads. An existing configuration is returned unchanged.
func (c *Catalog) Seed(ctx context.Context, id string, input provider.ConfigInput) (provider.Config, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return provider.Config{}, errors.New("catalog: seed ID is required")
	}
	if err := input.Normalize(); err != nil {
		return provider.Config{}, err
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	existing, err := c.store.GetProviderConfig(ctx, id)
	switch {
	case err == nil:
		return existing.Public(), nil
	case !errors.Is(err, provider.ErrConfigNotFound):
		return provider.Config{}, err
	}

	now := time.Now().UTC()
	config := &provider.Config{
		ID:           id,
		Name:         input.Name,
		Format:       input.Format,
		BaseURL:      input.BaseURL,
		DefaultModel: input.DefaultModel,
		Models:       provider.CloneModelInfos(input.Models),
		Headers:      slices.Clone(input.Headers),
		APIKey:       input.APIKey,
		Disabled:     input.Disabled != nil && *input.Disabled,
		CreatedAt:    now,
		UpdatedAt:    now,
	}
	if err := c.store.CreateProviderConfig(ctx, config); err != nil {
		return provider.Config{}, err
	}
	if err := c.reloadLocked(ctx); err != nil {
		return provider.Config{}, err
	}
	return config.Public(), nil
}

// Update replaces a provider configuration. An empty API key keeps the stored
// secret; ClearAPIKey removes it.
func (c *Catalog) Update(ctx context.Context, id string, input provider.ConfigInput) (provider.Config, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return provider.Config{}, fmt.Errorf("%w: ID is required", provider.ErrConfigNotFound)
	}
	if err := input.Normalize(); err != nil {
		return provider.Config{}, err
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	config, err := c.store.GetProviderConfig(ctx, id)
	if err != nil {
		return provider.Config{}, err
	}
	applyConfigInput(config, input)
	config.UpdatedAt = time.Now().UTC()

	if err := c.store.UpdateProviderConfig(ctx, config); err != nil {
		return provider.Config{}, err
	}
	if err := c.reloadLocked(ctx); err != nil {
		return provider.Config{}, err
	}
	return config.Public(), nil
}

// Upsert creates a provider with a fixed ID or replaces its configuration. ACP
// provider slots use stable IDs so clients can configure a slot before its
// catalog row exists. An empty API key keeps an existing stored secret.
func (c *Catalog) Upsert(ctx context.Context, id string, input provider.ConfigInput) (provider.Config, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return provider.Config{}, fmt.Errorf("%w: ID is required", provider.ErrConfigNotFound)
	}
	if err := input.Normalize(); err != nil {
		return provider.Config{}, err
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	now := time.Now().UTC()
	config, err := c.store.GetProviderConfig(ctx, id)
	switch {
	case err == nil:
		applyConfigInput(config, input)
		config.UpdatedAt = now
		if err := c.store.UpdateProviderConfig(ctx, config); err != nil {
			return provider.Config{}, err
		}
	case errors.Is(err, provider.ErrConfigNotFound):
		config = &provider.Config{
			ID:           id,
			Name:         input.Name,
			Format:       input.Format,
			BaseURL:      input.BaseURL,
			DefaultModel: input.DefaultModel,
			Models:       provider.CloneModelInfos(input.Models),
			Headers:      slices.Clone(input.Headers),
			APIKey:       input.APIKey,
			Disabled:     input.Disabled != nil && *input.Disabled,
			CreatedAt:    now,
			UpdatedAt:    now,
		}
		if err := c.store.CreateProviderConfig(ctx, config); err != nil {
			return provider.Config{}, err
		}
	default:
		return provider.Config{}, err
	}
	if err := c.reloadLocked(ctx); err != nil {
		return provider.Config{}, err
	}
	return config.Public(), nil
}

func applyConfigInput(config *provider.Config, input provider.ConfigInput) {
	existingSecrets := make(map[string]string, len(config.Headers))
	for _, h := range config.Headers {
		if (h.Secret || provider.IsSensitiveHeaderName(h.Name)) && h.Value != "" {
			existingSecrets[strings.ToLower(h.Name)] = h.Value
		}
	}

	headers := slices.Clone(input.Headers)
	for index := range headers {
		isSecret := headers[index].Secret || provider.IsSensitiveHeaderName(headers[index].Name)
		if isSecret && headers[index].Value == "" {
			if prev, ok := existingSecrets[strings.ToLower(headers[index].Name)]; ok {
				headers[index].Value = prev
			}
		}
	}

	config.Name = input.Name
	config.Format = input.Format
	config.BaseURL = input.BaseURL
	config.DefaultModel = input.DefaultModel
	config.Models = provider.CloneModelInfos(input.Models)
	config.Headers = headers
	switch {
	case input.ClearAPIKey:
		config.APIKey = ""
	case input.APIKey != "":
		config.APIKey = input.APIKey
	}
	if input.Disabled != nil {
		config.Disabled = *input.Disabled
	}
}

// Delete removes a provider configuration. Historical threads referencing the
// removed provider stay readable in the store and can be switched to another
// configured model if resumed.
func (c *Catalog) Delete(ctx context.Context, id string) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return fmt.Errorf("%w: ID is required", provider.ErrConfigNotFound)
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if err := c.store.DeleteProviderConfig(ctx, id); err != nil {
		return err
	}
	return c.reloadLocked(ctx)
}

// SetDisabled enables or disables a provider configuration. Disabled
// configurations stay in Configs so clients can list and re-enable them, but
// List omits them so new sessions cannot select them.
func (c *Catalog) SetDisabled(ctx context.Context, id string, disabled bool) (provider.Config, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return provider.Config{}, fmt.Errorf("%w: ID is required", provider.ErrConfigNotFound)
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	config, err := c.store.GetProviderConfig(ctx, id)
	if err != nil {
		return provider.Config{}, err
	}
	if config.Disabled == disabled {
		if err := c.reloadLocked(ctx); err != nil {
			return provider.Config{}, err
		}
		return config.Public(), nil
	}
	config.Disabled = disabled
	config.UpdatedAt = time.Now().UTC()
	if err := c.store.UpdateProviderConfig(ctx, config); err != nil {
		return provider.Config{}, err
	}
	if err := c.reloadLocked(ctx); err != nil {
		return provider.Config{}, err
	}
	return config.Public(), nil
}

// InUse reports whether any persisted thread references a provider
// configuration, so the UI can warn before deleting or disabling it.
func (c *Catalog) InUse(ctx context.Context, id string) (bool, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return false, nil
	}
	count, err := c.store.CountThreadsByProvider(ctx, id)
	if err != nil {
		return false, err
	}
	return count > 0, nil
}

// DiscoverModels resolves stored credentials for an existing saved provider
// when providerID matches and the discovery target still points at the saved
// endpoint, then runs discover. Stored secrets are never returned to the caller.
func (c *Catalog) DiscoverModels(
	ctx context.Context,
	providerID string,
	clearAPIKey bool,
	req presets.DiscoveryRequest,
	discover func(context.Context, presets.DiscoveryRequest) ([]provider.ModelInfo, error),
) ([]provider.ModelInfo, error) {
	if discover == nil {
		discover = presets.DiscoverModels
	}
	req.Headers = slices.Clone(req.Headers)

	if id := strings.TrimSpace(providerID); id != "" {
		c.mu.RLock()
		var (
			stored provider.Config
			found  bool
		)
		for index := range c.configs {
			if c.configs[index].ID == id {
				stored = c.configs[index]
				stored.Headers = slices.Clone(c.configs[index].Headers)
				found = true
				break
			}
		}
		c.mu.RUnlock()

		if found && sameDiscoveryTarget(stored, req) {
			if strings.TrimSpace(req.APIKey) == "" && !clearAPIKey {
				req.APIKey = stored.APIKey
			}
			storedSecrets := make(map[string]string, len(stored.Headers))
			for _, h := range stored.Headers {
				if !h.Dynamic && h.Value != "" && (h.Secret || provider.IsSensitiveHeaderName(h.Name)) {
					storedSecrets[strings.ToLower(strings.TrimSpace(h.Name))] = h.Value
				}
			}
			for index := range req.Headers {
				h := &req.Headers[index]
				if !h.Dynamic && strings.TrimSpace(h.Value) == "" && (h.Secret || provider.IsSensitiveHeaderName(h.Name)) {
					if val, ok := storedSecrets[strings.ToLower(strings.TrimSpace(h.Name))]; ok {
						h.Value = val
					}
				}
			}
		}
	}

	filtered := make([]provider.Header, 0, len(req.Headers))
	for _, h := range req.Headers {
		if !h.Dynamic && strings.TrimSpace(h.Value) == "" && (h.Secret || provider.IsSensitiveHeaderName(h.Name)) {
			continue
		}
		filtered = append(filtered, h)
	}
	req.Headers = filtered
	return discover(ctx, req)
}

func sameDiscoveryTarget(stored provider.Config, req presets.DiscoveryRequest) bool {
	storedBase := strings.TrimRight(strings.TrimSpace(stored.BaseURL), "/")
	reqBase := strings.TrimRight(strings.TrimSpace(req.BaseURL), "/")
	return storedBase == reqBase && stored.Format == req.Format
}

func (c *Catalog) reloadLocked(ctx context.Context) error {
	// Probe data_version BEFORE listing configs so the recorded version can
	// never be newer than the loaded snapshot if another process commits
	// concurrently during ListProviderConfigs.
	var (
		probedVersion int64
		hasProbe      bool
	)
	if versioned, ok := c.store.(versionedStore); ok {
		if version, err := versioned.DataVersion(ctx); err == nil {
			probedVersion = version
			hasProbe = true
		}
	}

	configs, err := c.store.ListProviderConfigs(ctx)
	if err != nil {
		return err
	}
	snapshot := make([]provider.Config, len(configs))
	for index, config := range configs {
		if config == nil {
			return errors.New("catalog: store returned a nil provider configuration")
		}
		snapshot[index] = *config
		snapshot[index].Models = provider.CloneModelInfos(config.Models)
		snapshot[index].Headers = slices.Clone(config.Headers)
		if snapshot[index].Headers == nil {
			snapshot[index].Headers = []provider.Header{}
		}
	}
	c.configs = snapshot
	if hasProbe {
		c.lastDataVersion = probedVersion
		c.hasDataVersion = true
	}
	return nil
}

// resolve returns a copy of the configuration for one provider/model pair and
// the resolved model ID. Empty IDs select the first runnable provider and its
// default model.
func (c *Catalog) resolve(providerID, modelID string) (provider.Config, string, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	if len(c.configs) == 0 {
		return provider.Config{}, "", provider.ErrUnknownProvider
	}
	if providerID == "" {
		for index := range c.configs {
			if !c.configs[index].Disabled && len(c.configs[index].Models) > 0 {
				providerID = c.configs[index].ID
				break
			}
		}
		if providerID == "" {
			return provider.Config{}, "", provider.ErrUnknownProvider
		}
	}

	index := slices.IndexFunc(c.configs, func(config provider.Config) bool {
		return config.ID == providerID
	})
	if index < 0 {
		return provider.Config{}, "", fmt.Errorf("%w: %s", provider.ErrUnknownProvider, providerID)
	}
	config := c.configs[index]
	if config.Disabled {
		return provider.Config{}, "", fmt.Errorf("%w: %s", provider.ErrUnknownProvider, providerID)
	}
	if modelID == "" {
		modelID = config.DefaultModel
	}
	if !hasModel(config.Models, modelID) {
		return provider.Config{}, "", fmt.Errorf("%w: %s/%s", provider.ErrUnknownModel, providerID, modelID)
	}
	config.Models = provider.CloneModelInfos(config.Models)
	return config, modelID, nil
}

func newModel(ctx context.Context, config provider.Config, modelID string) (llm.Model, error) {
	headers, headerFunc, err := headerConfig(config.Headers)
	if err != nil {
		return nil, err
	}

	var model llm.Model
	switch config.Format {
	case provider.FormatOpenAIResponses:
		model, err = openai.New(ctx, openai.Config{
			Model:      modelID,
			APIKey:     config.APIKey,
			BaseURL:    config.BaseURL,
			Headers:    headers,
			HeaderFunc: headerFunc,
		})
	case provider.FormatOpenAICompletion:
		model, err = openai.NewChatCompletion(ctx, openai.ChatCompletionConfig{
			Model:      modelID,
			APIKey:     config.APIKey,
			BaseURL:    config.BaseURL,
			Headers:    headers,
			HeaderFunc: headerFunc,
		})
	case provider.FormatAnthropic:
		model, err = anthropic.New(ctx, anthropic.Config{
			Model:      modelID,
			APIKey:     config.APIKey,
			BaseURL:    config.BaseURL,
			Headers:    headers,
			HeaderFunc: headerFunc,
		})
	case provider.FormatGoogle:
		googleConfig := google.Config{
			Model:      modelID,
			APIKey:     config.APIKey,
			Headers:    headers,
			HeaderFunc: headerFunc,
		}
		if config.BaseURL != "" {
			googleConfig.ClientConfig = &genai.ClientConfig{
				HTTPOptions: genai.HTTPOptions{BaseURL: config.BaseURL},
			}
		}
		model, err = google.New(ctx, googleConfig)
	default:
		return nil, fmt.Errorf("%w: format %q", provider.ErrInvalidConfig, config.Format)
	}
	if err != nil {
		return nil, err
	}
	return wrapModel(model, resolveContextWindow(config, modelID)), nil
}

func wrapReasoningCompat(model llm.Model) llm.Model {
	return wrapModel(model, 0)
}

func wrapModel(model llm.Model, contextWindow int) llm.Model {
	if model == nil {
		return nil
	}
	if streamer, ok := model.(llm.Streamer); ok {
		return &reasoningCompatStreamer{
			reasoningCompatModel: reasoningCompatModel{inner: model, contextWindow: contextWindow},
			streamer:             streamer,
		}
	}
	return &reasoningCompatModel{inner: model, contextWindow: contextWindow}
}

type reasoningCompatModel struct {
	inner         llm.Model
	contextWindow int
}

func (m *reasoningCompatModel) ModelID() string { return m.inner.ModelID() }

func (m *reasoningCompatModel) Info() llm.Info {
	info := m.inner.Info()
	if m.contextWindow > 0 && info.Limits.ContextWindow <= 0 {
		info.Limits.ContextWindow = m.contextWindow
	}
	return info
}

func (m *reasoningCompatModel) Generate(ctx context.Context, req *llm.Request) (*llm.Response, error) {
	current := req
	for {
		resp, err := m.inner.Generate(ctx, current)
		if err == nil || !errors.Is(err, llm.ErrUnsupported) {
			return resp, err
		}
		fallback, ok := fallbackReasoningRequest(current)
		if !ok {
			return resp, err
		}
		current = fallback
	}
}

type reasoningCompatStreamer struct {
	reasoningCompatModel
	streamer llm.Streamer
}

func (m *reasoningCompatStreamer) Stream(ctx context.Context, req *llm.Request) (llm.Stream, error) {
	current := req
	for {
		stream, err := m.streamer.Stream(ctx, current)
		if err == nil || !errors.Is(err, llm.ErrUnsupported) {
			return stream, err
		}
		fallback, ok := fallbackReasoningRequest(current)
		if !ok {
			return stream, err
		}
		current = fallback
	}
}

// fallbackReasoningRequest degrades catalog-advertised effort levels (such as
// "xhigh", "max", or OpenAI "none") or default thought-summary requests only
// when the underlying provider adapter rejects them with llm.ErrUnsupported
// before sending a request.
func fallbackReasoningRequest(req *llm.Request) (*llm.Request, bool) {
	if req == nil || req.Reasoning == nil {
		return nil, false
	}
	cloned := req.Clone()
	switch cloned.Reasoning.Level {
	case "":
		if cloned.Reasoning.IncludeThoughts == nil {
			return nil, false
		}
		cloned.Reasoning = nil
		return cloned, true
	case llm.ReasoningLevelNone:
		cloned.Reasoning = nil
		return cloned, true
	case llm.ReasoningLevelMinimal, llm.ReasoningLevelLow,
		llm.ReasoningLevelMedium, llm.ReasoningLevelHigh:
		if cloned.Reasoning.IncludeThoughts == nil {
			return nil, false
		}
		cloned.Reasoning.IncludeThoughts = nil
		return cloned, true
	default:
		cloned.Reasoning.Level = llm.ReasoningLevelHigh
		return cloned, true
	}
}

var (
	embeddedPresetsOnce    sync.Once
	embeddedPresetsCatalog presets.Catalog
	embeddedPresetsErr     error
)

func cachedEmbeddedPresets() (presets.Catalog, error) {
	embeddedPresetsOnce.Do(func() {
		embeddedPresetsCatalog, embeddedPresetsErr = presets.Embedded()
	})
	return embeddedPresetsCatalog, embeddedPresetsErr
}

func resolveContextWindow(config provider.Config, modelID string) int {
	modelID = strings.TrimSpace(modelID)
	if modelID == "" {
		return 0
	}
	catalog, err := cachedEmbeddedPresets()
	if err != nil {
		return 0
	}

	base := strings.TrimRight(strings.TrimSpace(config.BaseURL), "/")
	if base != "" {
		for index := range catalog.Providers {
			p := &catalog.Providers[index]
			if p.Format != config.Format {
				continue
			}
			presetBase := strings.TrimRight(strings.TrimSpace(p.BaseURL), "/")
			if presetBase != "" && strings.EqualFold(base, presetBase) {
				if cw := presetModelContextWindow(p, modelID); cw > 0 {
					return cw
				}
			}
		}
	}

	if config.ID != "" {
		for index := range catalog.Providers {
			p := &catalog.Providers[index]
			if p.ID == config.ID && p.Format == config.Format {
				if cw := presetModelContextWindow(p, modelID); cw > 0 {
					return cw
				}
			}
		}
	}

	formatResolved := 0
	for index := range catalog.Providers {
		p := &catalog.Providers[index]
		if p.Format != config.Format {
			continue
		}
		cw := presetModelContextWindow(p, modelID)
		if cw <= 0 {
			continue
		}
		if formatResolved == 0 {
			formatResolved = cw
		} else if formatResolved != cw {
			return 0
		}
	}
	if formatResolved > 0 {
		return formatResolved
	}

	resolved := 0
	for index := range catalog.Providers {
		cw := presetModelContextWindow(&catalog.Providers[index], modelID)
		if cw <= 0 {
			continue
		}
		if resolved == 0 {
			resolved = cw
		} else if resolved != cw {
			return 0
		}
	}
	return resolved
}

func presetModelContextWindow(p *presets.Preset, modelID string) int {
	for index := range p.Models {
		if p.Models[index].ID == modelID {
			return p.Models[index].ContextWindow
		}
	}
	return 0
}

// headerConfig splits stored headers into the static map and a dynamic
// resolver. Dynamic values are templates resolved from the session carried by
// the run context, so every model call sees the current conversation identity.
func headerConfig(headers []provider.Header) (http.Header, func(context.Context) (http.Header, error), error) {
	var (
		static  http.Header
		dynamic []provider.Header
	)
	for _, header := range headers {
		if header.Dynamic {
			dynamic = append(dynamic, header)
			continue
		}
		if static == nil {
			static = make(http.Header, len(headers))
		}
		static.Set(header.Name, header.Value)
	}
	if len(dynamic) == 0 {
		return static, nil, nil
	}

	headerFunc := func(ctx context.Context) (http.Header, error) {
		sess, ok := session.FromContext(ctx)
		if !ok {
			return nil, errors.New("provider: dynamic headers require a session in the run context")
		}
		resolved := make(http.Header, len(dynamic))
		for _, header := range dynamic {
			value, err := provider.ResolveHeaderValue(header.Value, sess)
			if err != nil {
				return nil, fmt.Errorf("provider: header %q: %w", header.Name, err)
			}
			resolved.Set(header.Name, value)
		}
		return resolved, nil
	}
	return static, headerFunc, nil
}

func hasModel(models []provider.ModelInfo, id string) bool {
	for _, model := range models {
		if model.ID == id {
			return true
		}
	}
	return false
}

func (c *Catalog) nextAvailableIDLocked(ctx context.Context, base string) (string, error) {
	existing, err := c.store.ListProviderConfigs(ctx)
	if err != nil {
		return "", err
	}
	used := make(map[string]struct{}, len(existing))
	for _, cfg := range existing {
		if cfg != nil {
			used[cfg.ID] = struct{}{}
		}
	}
	available := func(id string) (bool, error) {
		if _, exists := used[id]; exists {
			return false, nil
		}
		count, err := c.store.CountThreadsByProvider(ctx, id)
		if err != nil {
			return false, err
		}
		return count == 0, nil
	}
	ok, err := available(base)
	if err != nil {
		return "", err
	}
	if ok {
		return base, nil
	}
	for n := 2; ; n++ {
		candidate := fmt.Sprintf("%s-%d", base, n)
		ok, err := available(candidate)
		if err != nil {
			return "", err
		}
		if ok {
			return candidate, nil
		}
	}
}

func slugifyProviderID(name string) string {
	const maxSlugLen = 48
	lower := strings.ToLower(strings.TrimSpace(name))
	var b strings.Builder
	b.Grow(min(len(lower), maxSlugLen))
	lastDash := true
	for i := range len(lower) {
		ch := lower[i]
		isAlphaNum := (ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9')
		if isAlphaNum {
			if b.Len() >= maxSlugLen {
				break
			}
			b.WriteByte(ch)
			lastDash = false
			continue
		}
		if !lastDash && b.Len() < maxSlugLen {
			b.WriteByte('-')
			lastDash = true
		}
	}
	slug := strings.Trim(b.String(), "-")
	if slug == "" {
		return "provider"
	}
	return slug
}
