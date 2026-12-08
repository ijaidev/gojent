package llm_test

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/ijaidev/gojent/core/llm"
)

func TestPromptCacheConfig_Validate(t *testing.T) {
	tests := []struct {
		name    string
		config  *llm.PromptCacheConfig
		wantErr bool
	}{
		{name: "nil", config: nil},
		{name: "disabled zero", config: &llm.PromptCacheConfig{}},
		{name: "disabled with ttl", config: &llm.PromptCacheConfig{Enabled: false, TTL: llm.CacheTTL5m}, wantErr: true},
		{name: "disabled with key", config: &llm.PromptCacheConfig{Enabled: false, Key: "k"}, wantErr: true},
		{name: "disabled with ttl and key", config: &llm.PromptCacheConfig{Enabled: false, TTL: llm.CacheTTL1h, Key: "k"}, wantErr: true},
		{name: "enabled default ttl", config: &llm.PromptCacheConfig{Enabled: true}},
		{name: "enabled default ttl with key", config: &llm.PromptCacheConfig{Enabled: true, TTL: llm.CacheTTLDefault, Key: "k"}},
		{name: "enabled 5m", config: &llm.PromptCacheConfig{Enabled: true, TTL: llm.CacheTTL5m}},
		{name: "enabled 1h with key", config: &llm.PromptCacheConfig{Enabled: true, TTL: llm.CacheTTL1h, Key: "k"}},
		{name: "enabled invalid ttl", config: &llm.PromptCacheConfig{Enabled: true, TTL: llm.CacheTTL("2h")}, wantErr: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.config.Validate()
			if tc.wantErr {
				if !errors.Is(err, llm.ErrUnsupported) {
					t.Fatalf("Validate() = %v, want ErrUnsupported", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("Validate() = %v, want nil", err)
			}
		})
	}
}

func TestPromptCacheConfig_Active(t *testing.T) {
	var nilCfg *llm.PromptCacheConfig
	if nilCfg.Active() {
		t.Error("nil config reported Active() = true")
	}
	if (&llm.PromptCacheConfig{}).Active() {
		t.Error("disabled config reported Active() = true")
	}
	if !(&llm.PromptCacheConfig{Enabled: true}).Active() {
		t.Error("enabled config reported Active() = false")
	}
}

func TestPromptCacheConfig_Clone(t *testing.T) {
	var nilCfg *llm.PromptCacheConfig
	if nilCfg.Clone() != nil {
		t.Fatal("nil Clone() should return nil")
	}

	orig := &llm.PromptCacheConfig{
		Enabled: true,
		TTL:     llm.CacheTTL5m,
		Key:     "tenant-a",
	}
	clone := orig.Clone()
	if clone == orig {
		t.Fatal("Clone() returned same pointer")
	}
	if *clone != *orig {
		t.Fatalf("clone = %+v, want %+v", *clone, *orig)
	}

	orig.Enabled = false
	orig.TTL = llm.CacheTTL1h
	orig.Key = "tenant-b"
	if !clone.Enabled || clone.TTL != llm.CacheTTL5m || clone.Key != "tenant-a" {
		t.Errorf("clone mutated with original: %+v", *clone)
	}
}

func TestPromptCacheConfig_JSON(t *testing.T) {
	cfg := llm.PromptCacheConfig{
		Enabled: true,
		TTL:     llm.CacheTTL1h,
		Key:     "cache-key",
	}
	encoded, err := json.Marshal(cfg)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}

	var raw map[string]any
	if err := json.Unmarshal(encoded, &raw); err != nil {
		t.Fatalf("Unmarshal raw: %v", err)
	}
	if raw["enabled"] != true || raw["ttl"] != "1h" || raw["key"] != "cache-key" {
		t.Errorf("unexpected JSON keys/values: %v", raw)
	}

	var decoded llm.PromptCacheConfig
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if decoded != cfg {
		t.Errorf("round-trip = %+v, want %+v", decoded, cfg)
	}

	empty, err := json.Marshal(llm.PromptCacheConfig{})
	if err != nil {
		t.Fatalf("Marshal empty: %v", err)
	}
	if string(empty) != "{}" {
		t.Errorf("empty PromptCacheConfig = %s, want {}", empty)
	}
}

func TestFeatures_PromptCacheJSON(t *testing.T) {
	features := llm.Features{
		PromptCaching:  llm.CacheModeExplicit,
		PromptCacheTTL: true,
		PromptCacheKey: true,
	}
	encoded, err := json.Marshal(features)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	var raw map[string]any
	if err := json.Unmarshal(encoded, &raw); err != nil {
		t.Fatalf("Unmarshal raw: %v", err)
	}
	if raw["prompt_caching"] != "explicit" || raw["prompt_cache_ttl"] != true || raw["prompt_cache_key"] != true {
		t.Errorf("unexpected features JSON: %v", raw)
	}

	var decoded llm.Features
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if decoded != features {
		t.Errorf("round-trip = %+v, want %+v", decoded, features)
	}
}

func TestUsage_CacheTokensJSON(t *testing.T) {
	usage := llm.Usage{
		PromptTokens:     100,
		CompletionTokens: 25,
		TotalTokens:      125,
		ReasoningTokens:  10,
		CachedTokens:     60,
		CacheWriteTokens: 30,
	}
	encoded, err := json.Marshal(usage)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}

	var raw map[string]any
	if err := json.Unmarshal(encoded, &raw); err != nil {
		t.Fatalf("Unmarshal raw: %v", err)
	}
	if raw["prompt_tokens"] != float64(100) ||
		raw["completion_tokens"] != float64(25) ||
		raw["total_tokens"] != float64(125) ||
		raw["cached_tokens"] != float64(60) ||
		raw["cache_write_tokens"] != float64(30) {
		t.Errorf("unexpected usage JSON: %v", raw)
	}

	var decoded llm.Usage
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if decoded != usage {
		t.Errorf("round-trip = %+v, want %+v", decoded, usage)
	}

	zeroEncoded, err := json.Marshal(llm.Usage{PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15})
	if err != nil {
		t.Fatalf("Marshal zero cache: %v", err)
	}
	var zeroRaw map[string]any
	if err := json.Unmarshal(zeroEncoded, &zeroRaw); err != nil {
		t.Fatalf("Unmarshal zero raw: %v", err)
	}
	if _, ok := zeroRaw["cached_tokens"]; ok {
		t.Errorf("zero cached_tokens should be omitted: %s", zeroEncoded)
	}
	if _, ok := zeroRaw["cache_write_tokens"]; ok {
		t.Errorf("zero cache_write_tokens should be omitted: %s", zeroEncoded)
	}
}
