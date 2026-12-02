package presets

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/ijaidev/gojent/codjent/internal/provider"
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
	ID               string                     `json:"id"`
	Name             string                     `json:"name"`
	Family           string                     `json:"family"`
	Reasoning        bool                       `json:"reasoning"`
	ReasoningOptions []modelsDevReasoningOption `json:"reasoning_options"`
	ToolCall         bool                       `json:"tool_call"`
	ReleaseDate      string                     `json:"release_date"`
	Status           string                     `json:"status"`
	Provider         *modelsDevModelProvider    `json:"provider"`
	Modalities       modelsDevModalities        `json:"modalities"`
	Limit            modelsDevLimit             `json:"limit"`
}

type modelsDevModelProvider struct {
	API string `json:"api"`
	NPM string `json:"npm"`
}

type modelsDevReasoningOption struct {
	Type   string   `json:"type"`
	Values []string `json:"values"`
	Min    *int     `json:"min"`
	Max    *int     `json:"max"`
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
	Reasoning           *openRouterReasoning   `json:"reasoning"`
	Architecture        openRouterArchitecture `json:"architecture"`
}

type openRouterReasoning struct {
	Mandatory        bool     `json:"mandatory"`
	DefaultEnabled   bool     `json:"default_enabled"`
	SupportedEfforts []string `json:"supported_efforts"`
	DefaultEffort    string   `json:"default_effort"`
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
	for index := range presetDefinitions {
		def := &presetDefinitions[index]
		preset := Preset{
			ID:      def.id,
			Name:    def.name,
			Format:  def.format,
			BaseURL: def.baseURL,
			EnvVars: slices.Clone(def.envVars),
			Headers: slices.Clone(def.headers),
			Local:   def.local,
			Models:  []Model{},
		}

		if !def.local {
			var models []Model
			switch {
			case def.openRouter && len(orModels) > 0:
				models = make([]Model, len(orModels))
				for index := range orModels {
					models[index] = orModels[index]
					models[index].ReasoningLevels = slices.Clone(orModels[index].ReasoningLevels)
				}
			case def.modelsDevKey != "":
				if mdProv, ok := mdProviders[def.modelsDevKey]; ok {
					expectedAPI := ""
					if def.filterByBaseURL {
						expectedAPI = def.baseURL
					}
					models = parseModelsDevProvider(&mdProv, expectedAPI)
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

func parseModelsDevProvider(p *modelsDevProvider, expectedAPI string) []Model {
	models := make([]Model, 0, len(p.Models))
	seen := make(map[string]struct{}, len(p.Models))
	expectedAPI = strings.TrimRight(strings.TrimSpace(expectedAPI), "/")
	defaultAPI := strings.TrimRight(strings.TrimSpace(p.API), "/")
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
		if expectedAPI != "" {
			modelAPI := defaultAPI
			if item.Provider != nil && strings.TrimSpace(item.Provider.API) != "" {
				modelAPI = strings.TrimRight(strings.TrimSpace(item.Provider.API), "/")
			}
			if modelAPI != "" && !strings.EqualFold(modelAPI, expectedAPI) {
				continue
			}
		}
		if !isUsableModelsDevModel(id, &item) {
			continue
		}
		seen[id] = struct{}{}
		name := strings.TrimSpace(item.Name)
		if name == "" {
			name = id
		}
		reasoningLevels := extractModelsDevReasoningLevels(&item)
		models = append(models, Model{
			ID:              id,
			Name:            name,
			Family:          strings.TrimSpace(item.Family),
			ReleaseDate:     normalizeReleaseDate(item.ReleaseDate),
			ContextWindow:   item.Limit.Context,
			Reasoning:       item.Reasoning || len(reasoningLevels) > 0,
			ReasoningLevels: reasoningLevels,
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
		reasoningLevels := extractOpenRouterReasoningLevels(item)
		models = append(models, Model{
			ID:              id,
			Name:            name,
			Family:          vendor,
			ReleaseDate:     releaseDate,
			ContextWindow:   item.ContextLength,
			Reasoning:       item.Reasoning != nil || len(reasoningLevels) > 0 || slices.Contains(item.SupportedParameters, "reasoning") || slices.Contains(item.SupportedParameters, "include_reasoning"),
			ReasoningLevels: reasoningLevels,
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
		iVar := isVariantOrNicheModel(models[i].ID)
		jVar := isVariantOrNicheModel(models[j].ID)
		if iVar != jVar {
			return !iVar
		}
		if cmp := compareModelIDsNewestFirst(models[i].ID, models[j].ID); cmp != 0 {
			return cmp < 0
		}
		if models[i].ContextWindow != models[j].ContextWindow {
			return models[i].ContextWindow > models[j].ContextWindow
		}
		return models[i].ID < models[j].ID
	})
}

// markRecommendedStandard selects up to limit newest canonical models, skipping
// variant/niche suffixes (such as -healthcare, -free, :free, -latest, and dated
// snapshots) so flagship siblings are not crowded out or replaced by older
// families.
func markRecommendedStandard(models []Model, limit int) {
	if len(models) == 0 || limit <= 0 {
		return
	}
	picked := 0
	seenCanonical := make(map[string]struct{}, limit)

	for index := range models {
		if picked >= limit {
			break
		}
		if isVariantOrNicheModel(models[index].ID) {
			continue
		}
		key := canonicalModelKey(models[index].ID)
		if _, exists := seenCanonical[key]; exists {
			continue
		}
		seenCanonical[key] = struct{}{}
		models[index].Recommended = true
		picked++
	}

	if picked == 0 {
		for index := range models {
			if picked >= limit {
				break
			}
			key := canonicalModelKey(models[index].ID)
			if _, exists := seenCanonical[key]; exists {
				continue
			}
			seenCanonical[key] = struct{}{}
			models[index].Recommended = true
			picked++
		}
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
			if models[index].Recommended || isVariantOrNicheModel(models[index].ID) {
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
		if models[index].Recommended || isVariantOrNicheModel(models[index].ID) {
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
		if models[index].Recommended || isVariantOrNicheModel(models[index].ID) {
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
		if models[index].Recommended && !isVariantOrNicheModel(models[index].ID) {
			return models[index].ID
		}
	}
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

func extractModelsDevReasoningLevels(item *modelsDevModel) []string {
	if item == nil {
		return nil
	}
	var efforts []string
	hasToggle := false
	hasBudget := false
	budgetAllowsZero := false
	for _, opt := range item.ReasoningOptions {
		switch strings.ToLower(strings.TrimSpace(opt.Type)) {
		case "effort":
			efforts = append(efforts, opt.Values...)
		case "toggle":
			hasToggle = true
		case "budget_tokens":
			hasBudget = true
			if opt.Min != nil && *opt.Min == 0 {
				budgetAllowsZero = true
			}
		}
	}
	if len(efforts) > 0 {
		return orderReasoningLevels(efforts)
	}
	if hasToggle || hasBudget {
		derived := make([]string, 0, 4)
		if hasToggle || budgetAllowsZero {
			derived = append(derived, "none")
		}
		derived = append(derived, "low", "medium", "high")
		return orderReasoningLevels(derived)
	}
	return nil
}

func extractOpenRouterReasoningLevels(item *openRouterModel) []string {
	if item == nil || item.Reasoning == nil || len(item.Reasoning.SupportedEfforts) == 0 {
		return nil
	}
	return orderReasoningLevels(item.Reasoning.SupportedEfforts)
}

var reasoningLevelRank = map[string]int{
	"none":    0,
	"minimal": 1,
	"low":     2,
	"medium":  3,
	"high":    4,
	"xhigh":   5,
	"max":     6,
}

func orderReasoningLevels(raw []string) []string {
	valid := make([]string, 0, len(raw))
	for _, entry := range raw {
		norm, err := provider.NormalizeReasoningLevels([]string{entry})
		if err != nil || len(norm) == 0 {
			continue
		}
		valid = append(valid, norm...)
	}
	deduped, err := provider.NormalizeReasoningLevels(valid)
	if err != nil || len(deduped) == 0 {
		return nil
	}
	sort.SliceStable(deduped, func(i, j int) bool {
		ri, oki := reasoningLevelRank[deduped[i]]
		rj, okj := reasoningLevelRank[deduped[j]]
		switch {
		case oki && okj:
			return ri < rj
		case oki:
			return true
		case okj:
			return false
		default:
			return false
		}
	})
	return deduped
}

func isVariantOrNicheModel(id string) bool {
	lower := strings.ToLower(strings.TrimSpace(id))
	if strings.Contains(lower, ":free") ||
		strings.Contains(lower, ":beta") ||
		strings.Contains(lower, ":extended") ||
		strings.Contains(lower, ":nitro") ||
		strings.Contains(lower, ":floor") ||
		strings.Contains(lower, ":exacto") ||
		strings.Contains(lower, ":thinking") ||
		strings.HasSuffix(lower, "-free") ||
		strings.HasSuffix(lower, "-healthcare") ||
		strings.HasSuffix(lower, "-customtools") ||
		strings.HasSuffix(lower, "-contributor") ||
		strings.HasSuffix(lower, "-latest") ||
		strings.HasSuffix(lower, "-preview-tts") {
		return true
	}
	return hasDatedSnapshotSuffix(lower)
}

func hasDatedSnapshotSuffix(lower string) bool {
	if idx := strings.LastIndexByte(lower, '-'); idx >= 0 {
		tail := lower[idx+1:]
		if len(tail) == 8 && allASCII(tail, isDigit) && (strings.HasPrefix(tail, "20") || strings.HasPrefix(tail, "19")) {
			return true
		}
	}
	// Match trailing -YYYY-MM-DD (11 bytes) or -MM-YYYY (8 bytes).
	if len(lower) > 11 && lower[len(lower)-11] == '-' && lower[len(lower)-6] == '-' && lower[len(lower)-3] == '-' {
		y := lower[len(lower)-10 : len(lower)-6]
		m := lower[len(lower)-5 : len(lower)-3]
		d := lower[len(lower)-2:]
		if allASCII(y, isDigit) && allASCII(m, isDigit) && allASCII(d, isDigit) {
			return true
		}
	}
	if len(lower) > 8 && lower[len(lower)-8] == '-' && lower[len(lower)-5] == '-' {
		m := lower[len(lower)-7 : len(lower)-5]
		y := lower[len(lower)-4:]
		if allASCII(m, isDigit) && allASCII(y, isDigit) && strings.HasPrefix(y, "20") {
			return true
		}
	}
	return false
}

func canonicalModelKey(id string) string {
	lower := strings.ToLower(strings.TrimSpace(id))
	if idx := strings.IndexByte(lower, ':'); idx >= 0 {
		lower = lower[:idx]
	}
	if hasDatedSnapshotSuffix(lower) {
		switch {
		case len(lower) > 11 && lower[len(lower)-11] == '-' && lower[len(lower)-6] == '-' && lower[len(lower)-3] == '-':
			return lower[:len(lower)-11]
		case len(lower) > 9 && lower[len(lower)-9] == '-' && allASCII(lower[len(lower)-8:], isDigit):
			return lower[:len(lower)-9]
		case len(lower) > 8 && lower[len(lower)-8] == '-' && lower[len(lower)-5] == '-':
			return lower[:len(lower)-8]
		}
	}
	return lower
}

func compareModelIDsNewestFirst(a, b string) int {
	aTokens := splitVersionTokens(strings.ToLower(a))
	bTokens := splitVersionTokens(strings.ToLower(b))
	limit := min(len(aTokens), len(bTokens))
	for i := range limit {
		at, bt := aTokens[i], bTokens[i]
		if at == bt {
			continue
		}
		an, aNum := parseIntToken(at)
		bn, bNum := parseIntToken(bt)
		if aNum && bNum {
			if an > bn {
				return -1
			}
			if an < bn {
				return 1
			}
		}
		if at < bt {
			return -1
		}
		return 1
	}
	if len(aTokens) != len(bTokens) {
		// Longer versioned suffix like "6.2" vs "6" sorts newer when the next token is numeric.
		if len(aTokens) > len(bTokens) {
			if _, ok := parseIntToken(aTokens[limit]); ok {
				return -1
			}
			return 1
		}
		if _, ok := parseIntToken(bTokens[limit]); ok {
			return 1
		}
		return -1
	}
	return strings.Compare(a, b)
}

func splitVersionTokens(s string) []string {
	var tokens []string
	start := 0
	inNum := false
	for i := range len(s) {
		ch := s[i]
		if ch == '-' || ch == '.' || ch == '/' || ch == '_' || ch == ':' {
			if i > start {
				tokens = append(tokens, s[start:i])
			}
			start = i + 1
			inNum = false
			continue
		}
		digit := isDigit(ch)
		if i > start && digit != inNum {
			tokens = append(tokens, s[start:i])
			start = i
		}
		inNum = digit
	}
	if start < len(s) {
		tokens = append(tokens, s[start:])
	}
	return tokens
}

func parseIntToken(tok string) (int, bool) {
	if tok == "" || !allASCII(tok, isDigit) {
		return 0, false
	}
	v, err := strconv.Atoi(tok)
	if err != nil {
		return 0, false
	}
	return v, true
}

func isDigit(b byte) bool {
	return b >= '0' && b <= '9'
}

func allASCII(s string, pred func(byte) bool) bool {
	if s == "" {
		return false
	}
	for i := range len(s) {
		if !pred(s[i]) {
			return false
		}
	}
	return true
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
