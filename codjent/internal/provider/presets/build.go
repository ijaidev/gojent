package presets

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"
)

const (
	// MaxRecommendedStandard caps pre-selected models for single-vendor presets.
	MaxRecommendedStandard = 6
	// MaxRecommendedAggregator caps pre-selected models for multi-vendor
	// aggregators such as OpenRouter so ACP model pickers stay focused.
	MaxRecommendedAggregator = 8
)

type modelsDevProvider struct {
	Name   string                    `json:"name"`
	API    string                    `json:"api"`
	Env    []string                  `json:"env"`
	Models map[string]modelsDevModel `json:"models"`
}

type modelsDevModel struct {
	ID          string              `json:"id"`
	Name        string              `json:"name"`
	Family      string              `json:"family"`
	Reasoning   bool                `json:"reasoning"`
	ToolCall    bool                `json:"tool_call"`
	ReleaseDate string              `json:"release_date"`
	Status      string              `json:"status"`
	Modalities  modelsDevModalities `json:"modalities"`
	Limit       modelsDevLimit      `json:"limit"`
}

type modelsDevModalities struct {
	Input  []string `json:"input"`
	Output []string `json:"output"`
}

type modelsDevLimit struct {
	Context int `json:"context"`
	Output  int `json:"output"`
}

type openRouterResponse struct {
	Data []openRouterModel `json:"data"`
}

type openRouterModel struct {
	ID                  string                 `json:"id"`
	Name                string                 `json:"name"`
	ContextLength       int                    `json:"context_length"`
	Created             int64                  `json:"created"`
	SupportedParameters []string               `json:"supported_parameters"`
	Architecture        openRouterArchitecture `json:"architecture"`
}

type openRouterArchitecture struct {
	InputModalities  []string `json:"input_modalities"`
	OutputModalities []string `json:"output_modalities"`
}

// BuildCatalog parses raw models.dev and OpenRouter catalog payloads into a
// normalized preset Catalog with algorithmically ranked default models.
func BuildCatalog(modelsDevJSON, openRouterJSON []byte, generatedAt time.Time) (Catalog, error) {
	if len(modelsDevJSON) == 0 && len(openRouterJSON) == 0 {
		return Catalog{}, errors.New("presets: at least one upstream catalog payload is required")
	}

	var mdProviders map[string]modelsDevProvider
	if len(modelsDevJSON) > 0 {
		if err := json.Unmarshal(modelsDevJSON, &mdProviders); err != nil {
			return Catalog{}, fmt.Errorf("presets: decode models.dev catalog: %w", err)
		}
	}

	var orModels []Model
	if len(openRouterJSON) > 0 {
		var parsed openRouterResponse
		if err := json.Unmarshal(openRouterJSON, &parsed); err != nil {
			return Catalog{}, fmt.Errorf("presets: decode OpenRouter catalog: %w", err)
		}
		orModels = parseOpenRouterModels(parsed.Data)
	}

	if generatedAt.IsZero() {
		generatedAt = time.Now().UTC()
	}

	providers := make([]Preset, 0, len(presetDefinitions))
	cloudModelCount := 0
	for _, def := range presetDefinitions {
		preset := Preset{
			ID:      def.id,
			Name:    def.name,
			Format:  def.format,
			BaseURL: def.baseURL,
			EnvVars: slices.Clone(def.envVars),
			Local:   def.local,
			Models:  []Model{},
		}

		if !def.local {
			var models []Model
			switch {
			case def.openRouter && len(orModels) > 0:
				models = slices.Clone(orModels)
			case def.modelsDevKey != "":
				if mdProv, ok := mdProviders[def.modelsDevKey]; ok {
					models = parseModelsDevProvider(&mdProv)
				}
			}
			if len(models) > 0 {
				sortCatalogModels(models)
				if def.openRouter {
					markRecommendedAggregator(models, MaxRecommendedAggregator)
				} else {
					markRecommendedStandard(models, MaxRecommendedStandard)
				}
				preset.Models = models
				preset.DefaultModel = firstRecommendedID(models)
				cloudModelCount += len(models)
			}
		}

		providers = append(providers, preset)
	}

	if cloudModelCount == 0 {
		return Catalog{}, errors.New("presets: upstream payloads produced no usable tool-capable models")
	}

	return Catalog{
		Version:     CatalogVersion,
		GeneratedAt: generatedAt.UTC().Format(time.RFC3339),
		Providers:   providers,
	}, nil
}

func parseModelsDevProvider(p *modelsDevProvider) []Model {
	models := make([]Model, 0, len(p.Models))
	seen := make(map[string]struct{}, len(p.Models))
	for key := range p.Models {
		item := p.Models[key]
		id := strings.TrimSpace(item.ID)
		if id == "" {
			id = strings.TrimSpace(key)
		}
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		if !isUsableModelsDevModel(id, &item) {
			continue
		}
		seen[id] = struct{}{}
		name := strings.TrimSpace(item.Name)
		if name == "" {
			name = id
		}
		models = append(models, Model{
			ID:            id,
			Name:          name,
			Family:        strings.TrimSpace(item.Family),
			ReleaseDate:   normalizeReleaseDate(item.ReleaseDate),
			ContextWindow: item.Limit.Context,
			Reasoning:     item.Reasoning,
		})
	}
	return models
}

func isUsableModelsDevModel(id string, item *modelsDevModel) bool {
	if !item.ToolCall {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(item.Status), "deprecated") {
		return false
	}
	if isNonChatModelID(id) {
		return false
	}
	if len(item.Modalities.Input) > 0 && !slices.Contains(item.Modalities.Input, "text") {
		return false
	}
	if len(item.Modalities.Output) > 0 && !slices.Contains(item.Modalities.Output, "text") {
		return false
	}
	return true
}

func parseOpenRouterModels(items []openRouterModel) []Model {
	models := make([]Model, 0, len(items))
	seen := make(map[string]struct{}, len(items))
	for index := range items {
		item := &items[index]
		id := strings.TrimSpace(item.ID)
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		if !isUsableOpenRouterModel(id, item) {
			continue
		}
		seen[id] = struct{}{}
		name := strings.TrimSpace(item.Name)
		if name == "" {
			name = id
		}
		releaseDate := ""
		if item.Created > 0 {
			releaseDate = time.Unix(item.Created, 0).UTC().Format("2006-01-02")
		}
		vendor, _, _ := strings.Cut(id, "/")
		models = append(models, Model{
			ID:            id,
			Name:          name,
			Family:        vendor,
			ReleaseDate:   releaseDate,
			ContextWindow: item.ContextLength,
			Reasoning:     slices.Contains(item.SupportedParameters, "reasoning") || slices.Contains(item.SupportedParameters, "include_reasoning"),
		})
	}
	return models
}

func isUsableOpenRouterModel(id string, item *openRouterModel) bool {
	if isNonChatModelID(id) {
		return false
	}
	if !slices.Contains(item.SupportedParameters, "tools") {
		return false
	}
	if len(item.Architecture.InputModalities) > 0 && !slices.Contains(item.Architecture.InputModalities, "text") {
		return false
	}
	if len(item.Architecture.OutputModalities) > 0 && !slices.Contains(item.Architecture.OutputModalities, "text") {
		return false
	}
	return true
}

func sortCatalogModels(models []Model) {
	sort.Slice(models, func(i, j int) bool {
		if models[i].ReleaseDate != models[j].ReleaseDate {
			return models[i].ReleaseDate > models[j].ReleaseDate
		}
		if models[i].ContextWindow != models[j].ContextWindow {
			return models[i].ContextWindow > models[j].ContextWindow
		}
		return models[i].ID < models[j].ID
	})
}

// markRecommendedStandard selects up to limit recent models, preferring
// distinct model families first so one provider's dated snapshots do not crowd
// out sibling families.
func markRecommendedStandard(models []Model, limit int) {
	if len(models) == 0 || limit <= 0 {
		return
	}
	picked := 0
	seenFamily := make(map[string]struct{}, limit)

	for index := range models {
		if picked >= limit {
			break
		}
		if hasVariantSuffix(models[index].ID) {
			continue
		}
		family := normalizedFamily(models[index])
		if _, exists := seenFamily[family]; exists {
			continue
		}
		seenFamily[family] = struct{}{}
		models[index].Recommended = true
		picked++
	}

	for index := range models {
		if picked >= limit {
			break
		}
		if models[index].Recommended || hasVariantSuffix(models[index].ID) {
			continue
		}
		models[index].Recommended = true
		picked++
	}

	if picked == 0 {
		models[0].Recommended = true
	}
}

// markRecommendedAggregator selects up to limit recent models across distinct
// upstream coding vendors before filling remaining slots by recency.
func markRecommendedAggregator(models []Model, limit int) {
	if len(models) == 0 || limit <= 0 {
		return
	}
	priorityVendors := []string{
		"anthropic",
		"openai",
		"google",
		"deepseek",
		"x-ai",
		"qwen",
		"mistralai",
		"moonshotai",
	}

	picked := 0
	pickedVendor := make(map[string]struct{}, limit)

	// Pass 1: pick the top-ranked model from each priority vendor.
	for _, vendor := range priorityVendors {
		if picked >= limit {
			break
		}
		for index := range models {
			if models[index].Recommended || hasVariantSuffix(models[index].ID) {
				continue
			}
			prefix, _, _ := strings.Cut(models[index].ID, "/")
			if prefix != vendor {
				continue
			}
			models[index].Recommended = true
			pickedVendor[vendor] = struct{}{}
			picked++
			break
		}
	}

	// Pass 2: fill any remaining slots with the newest non-variant models from
	// unseen vendors first, then overall recency.
	for index := range models {
		if picked >= limit {
			break
		}
		if models[index].Recommended || hasVariantSuffix(models[index].ID) {
			continue
		}
		vendor, _, _ := strings.Cut(models[index].ID, "/")
		if _, exists := pickedVendor[vendor]; exists {
			continue
		}
		pickedVendor[vendor] = struct{}{}
		models[index].Recommended = true
		picked++
	}

	for index := range models {
		if picked >= limit {
			break
		}
		if models[index].Recommended || hasVariantSuffix(models[index].ID) {
			continue
		}
		models[index].Recommended = true
		picked++
	}

	if picked == 0 {
		models[0].Recommended = true
	}
}

func firstRecommendedID(models []Model) string {
	for index := range models {
		if models[index].Recommended {
			return models[index].ID
		}
	}
	if len(models) > 0 {
		return models[0].ID
	}
	return ""
}

func normalizedFamily(model Model) string {
	if family := strings.ToLower(strings.TrimSpace(model.Family)); family != "" {
		return family
	}
	return strings.ToLower(model.ID)
}

func hasVariantSuffix(id string) bool {
	lower := strings.ToLower(id)
	return strings.Contains(lower, ":free") ||
		strings.Contains(lower, ":extended") ||
		strings.Contains(lower, ":nitro") ||
		strings.Contains(lower, ":floor") ||
		strings.Contains(lower, ":exacto") ||
		strings.HasSuffix(lower, "-preview-tts")
}

func normalizeReleaseDate(raw string) string {
	raw = strings.TrimSpace(raw)
	if len(raw) >= 10 {
		return raw[:10]
	}
	return raw
}

func isNonChatModelID(id string) bool {
	lower := strings.ToLower(strings.TrimSpace(id))
	if lower == "" {
		return true
	}
	if strings.HasPrefix(lower, "deep-research") || strings.HasSuffix(lower, "-image") || strings.Contains(lower, "-live-") {
		return true
	}
	// Filter non-chat utility, media, and non-GenerateContent agent IDs.
	nonChatTokens := []string{
		"embed",
		"whisper",
		"tts",
		"dall-e",
		"moderation",
		"rerank",
		"transcribe",
		"sora",
		"realtime",
		"babbage",
		"davinci",
		"imagen",
		"veo-",
		"lyria",
		"audio-preview",
		"image-generation",
		"text-to-speech",
		"speech-to-text",
	}
	for _, token := range nonChatTokens {
		if strings.Contains(lower, token) {
			return true
		}
	}
	return false
}
