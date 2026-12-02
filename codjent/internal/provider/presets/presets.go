// Package presets provides embedded and refreshable provider templates,
// algorithmically selected default coding models, and live model discovery for
// custom or local endpoints.
package presets

import (
	"os"
	"slices"
	"strings"

	"github.com/ijaidev/gojent/codjent/internal/provider"
)

// CatalogVersion is the current schema version for embedded and cached preset
// catalogs.
const CatalogVersion = 2

// Source identifies where a loaded preset catalog came from.
type Source string

const (
	// SourceEmbedded indicates the compiled-in catalog snapshot.
	SourceEmbedded Source = "embedded"
	// SourceCached indicates a locally refreshed catalog on disk.
	SourceCached Source = "cached"
)

// Catalog is a normalized snapshot of provider presets and their models.
type Catalog struct {
	Version     int      `json:"version"`
	GeneratedAt string   `json:"generated_at"`
	Providers   []Preset `json:"providers"`
}

// Preset describes one pre-configured model provider template.
type Preset struct {
	ID           string            `json:"id"`
	Name         string            `json:"name"`
	Format       provider.Format   `json:"format"`
	BaseURL      string            `json:"base_url"`
	EnvVars      []string          `json:"env_vars,omitempty"`
	Headers      []provider.Header `json:"headers,omitempty"`
	Local        bool              `json:"local,omitempty"`
	DefaultModel string            `json:"default_model,omitempty"`
	Models       []Model           `json:"models"`
}

// Model is one selectable model entry inside a preset catalog.
type Model struct {
	ID              string   `json:"id"`
	Name            string   `json:"name"`
	Family          string   `json:"family,omitempty"`
	ReleaseDate     string   `json:"release_date,omitempty"`
	ContextWindow   int      `json:"context_window,omitempty"`
	Reasoning       bool     `json:"reasoning,omitempty"`
	ReasoningLevels []string `json:"reasoning_levels,omitempty"`
	Recommended     bool     `json:"recommended,omitempty"`
}

// Find returns the preset with the given ID, if present.
func (c Catalog) Find(id string) (Preset, bool) {
	for index := range c.Providers {
		if c.Providers[index].ID == id {
			return c.Providers[index].Clone(), true
		}
	}
	return Preset{}, false
}

// Clone returns a deep copy of the catalog.
func (c Catalog) Clone() Catalog {
	out := c
	out.Providers = make([]Preset, len(c.Providers))
	for index := range c.Providers {
		out.Providers[index] = c.Providers[index].Clone()
	}
	return out
}

// Clone returns a deep copy of the preset.
func (p Preset) Clone() Preset {
	out := p
	out.EnvVars = slices.Clone(p.EnvVars)
	out.Headers = slices.Clone(p.Headers)
	out.Models = make([]Model, len(p.Models))
	for index := range p.Models {
		out.Models[index] = p.Models[index]
		out.Models[index].ReasoningLevels = slices.Clone(p.Models[index].ReasoningLevels)
	}
	return out
}

// RecommendedModels returns the algorithmically pre-selected models for this
// preset. If no model is flagged recommended, it falls back to the first model.
func (p Preset) RecommendedModels() []provider.ModelInfo {
	selected := make([]provider.ModelInfo, 0, len(p.Models))
	for index := range p.Models {
		model := p.Models[index]
		if !model.Recommended {
			continue
		}
		selected = append(selected, model.ModelInfo())
	}
	if len(selected) == 0 && len(p.Models) > 0 {
		selected = append(selected, p.Models[0].ModelInfo())
	}
	return selected
}

// AllModelInfos returns every model in the preset as provider.ModelInfo.
func (p Preset) AllModelInfos() []provider.ModelInfo {
	out := make([]provider.ModelInfo, len(p.Models))
	for index := range p.Models {
		out[index] = p.Models[index].ModelInfo()
	}
	return out
}

// DetectedEnvVar returns the first non-empty environment variable name listed
// for this preset, without exposing its value.
func (p Preset) DetectedEnvVar() string {
	for _, name := range p.EnvVars {
		if strings.TrimSpace(os.Getenv(name)) != "" {
			return name
		}
	}
	return ""
}

// ModelInfo converts a catalog Model to provider.ModelInfo.
func (m Model) ModelInfo() provider.ModelInfo {
	name := strings.TrimSpace(m.Name)
	if name == "" {
		name = m.ID
	}
	return provider.ModelInfo{
		ID:              m.ID,
		Name:            name,
		ReasoningLevels: slices.Clone(m.ReasoningLevels),
	}
}

type presetDefinition struct {
	id              string
	name            string
	format          provider.Format
	baseURL         string
	envVars         []string
	headers         []provider.Header
	modelsDevKey    string
	filterByBaseURL bool
	openRouter      bool
	local           bool
}

var openCodeDefaultHeaders = []provider.Header{
	{Name: "X-Opencode-Session", Value: "{{session.id}}", Dynamic: true},
	{Name: "X-Opencode-Client", Value: "codjent"},
	{Name: "User-Agent", Value: "codjent"},
}

var presetDefinitions = []presetDefinition{
	{
		id:           "openai",
		name:         "OpenAI (Responses)",
		format:       provider.FormatOpenAIResponses,
		baseURL:      "https://api.openai.com/v1",
		envVars:      []string{"OPENAI_API_KEY"},
		modelsDevKey: "openai",
	},
	{
		id:           "openai-chat",
		name:         "OpenAI (Chat Completions)",
		format:       provider.FormatOpenAICompletion,
		baseURL:      "https://api.openai.com/v1",
		envVars:      []string{"OPENAI_API_KEY"},
		modelsDevKey: "openai",
	},
	{
		id:           "anthropic",
		name:         "Anthropic",
		format:       provider.FormatAnthropic,
		baseURL:      "https://api.anthropic.com",
		envVars:      []string{"ANTHROPIC_API_KEY"},
		modelsDevKey: "anthropic",
	},
	{
		id:           "google",
		name:         "Google Gemini",
		format:       provider.FormatGoogle,
		baseURL:      "https://generativelanguage.googleapis.com",
		envVars:      []string{"GEMINI_API_KEY", "GOOGLE_API_KEY"},
		modelsDevKey: "google",
	},
	{
		id:           "openrouter",
		name:         "OpenRouter",
		format:       provider.FormatOpenAICompletion,
		baseURL:      "https://openrouter.ai/api/v1",
		envVars:      []string{"OPENROUTER_API_KEY"},
		modelsDevKey: "openrouter",
		openRouter:   true,
	},
	{
		id:              "opencode",
		name:            "OpenCode",
		format:          provider.FormatOpenAICompletion,
		baseURL:         "https://opencode.ai/inference/openai/v1",
		envVars:         []string{"OPENCODE_API_KEY"},
		headers:         openCodeDefaultHeaders,
		modelsDevKey:    "opencode",
		filterByBaseURL: true,
	},
	{
		id:              "opencode-go",
		name:            "OpenCode Go",
		format:          provider.FormatOpenAICompletion,
		baseURL:         "https://opencode.ai/inference/go/openai/v1",
		envVars:         []string{"OPENCODE_API_KEY"},
		headers:         openCodeDefaultHeaders,
		modelsDevKey:    "opencode-go",
		filterByBaseURL: true,
	},
	{
		id:           "deepseek",
		name:         "DeepSeek",
		format:       provider.FormatOpenAICompletion,
		baseURL:      "https://api.deepseek.com",
		envVars:      []string{"DEEPSEEK_API_KEY"},
		modelsDevKey: "deepseek",
	},
	{
		id:           "groq",
		name:         "Groq",
		format:       provider.FormatOpenAICompletion,
		baseURL:      "https://api.groq.com/openai/v1",
		envVars:      []string{"GROQ_API_KEY"},
		modelsDevKey: "groq",
	},
	{
		id:           "xai",
		name:         "xAI",
		format:       provider.FormatOpenAICompletion,
		baseURL:      "https://api.x.ai/v1",
		envVars:      []string{"XAI_API_KEY"},
		modelsDevKey: "xai",
	},
	{
		id:           "mistral",
		name:         "Mistral",
		format:       provider.FormatOpenAICompletion,
		baseURL:      "https://api.mistral.ai/v1",
		envVars:      []string{"MISTRAL_API_KEY"},
		modelsDevKey: "mistral",
	},
	{
		id:      "ollama",
		name:    "Ollama (Local)",
		format:  provider.FormatOpenAICompletion,
		baseURL: "http://localhost:11434/v1",
		local:   true,
	},
	{
		id:      "lmstudio",
		name:    "LM Studio (Local)",
		format:  provider.FormatOpenAICompletion,
		baseURL: "http://localhost:1234/v1",
		local:   true,
	},
}
