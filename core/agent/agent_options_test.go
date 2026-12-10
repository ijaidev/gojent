package agent_test

import (
	"context"
	"testing"
	"time"

	"github.com/ijaidev/gojent/core/agent"
	"github.com/ijaidev/gojent/core/llm"
)

type stubPolicy struct{}

func (*stubPolicy) BeforeModel(context.Context, *agent.ModelRequest) error { return nil }
func (*stubPolicy) AfterModel(context.Context, *agent.ModelResult) error   { return nil }
func (*stubPolicy) BeforeTool(context.Context, *agent.ToolRequest) (agent.Decision, error) {
	return agent.Allow, nil
}
func (*stubPolicy) AfterTool(context.Context, *agent.ToolResult) error { return nil }

type stubApprover struct{}

func (*stubApprover) Approve(context.Context, agent.ToolRequest) (bool, error) {
	return true, nil
}

type stubCompactor struct{}

func (*stubCompactor) Compact(context.Context, agent.CompactionRequest) (agent.CompactionResult, error) {
	return agent.CompactionResult{}, nil
}

func TestAgent_ApplyAgentOptions(t *testing.T) {
	temperature := 0.4
	maxTokens := 64
	topP := 0.7
	model := &scriptModel{}
	policy := &stubPolicy{}
	approver := &stubApprover{}
	compactor := &stubCompactor{}
	store := &recordingStore{}
	a := mustAgent(t, agent.Config{
		Name:           "assistant",
		Model:          model,
		Policy:         policy,
		Approver:       approver,
		Compactor:      compactor,
		Store:          store,
		Budget:         agent.Budget{MaxSteps: 4, MaxToolCalls: 2, MaxTotalTokens: 100, MaxDuration: time.Minute},
		Retry:          agent.RetryPolicy{MaxAttempts: 3, InitialDelay: time.Second, MaxDelay: time.Minute},
		ToolTimeout:    30 * time.Second,
		Reasoning:      &llm.ReasoningConfig{Level: llm.ReasoningLevelHigh},
		PromptCache:    &llm.PromptCacheConfig{Enabled: true, TTL: llm.CacheTTL5m, Key: "agent-key"},
		ResponseFormat: &llm.ResponseFormat{Type: llm.ResponseFormatJSON},
		Temperature:    &temperature,
		MaxTokens:      &maxTokens,
		TopP:           &topP,
		ToolChoice:     llm.ToolChoice{Mode: llm.ToolChoiceRequired},
	})

	got := a.ApplyAgentOptions(agent.RunOptions{})
	if got.Model != model {
		t.Errorf("Model = %v, want the agent model", got.Model)
	}
	if got.Policy != policy {
		t.Errorf("Policy = %v, want the agent policy", got.Policy)
	}
	if got.Approver != approver {
		t.Errorf("Approver = %v, want the agent approver", got.Approver)
	}
	if got.Compactor != compactor {
		t.Errorf("Compactor = %v, want the agent compactor", got.Compactor)
	}
	if got.Store != store {
		t.Errorf("Store = %v, want the agent store", got.Store)
	}
	if want := (agent.Budget{MaxSteps: 4, MaxToolCalls: 2, MaxTotalTokens: 100, MaxDuration: time.Minute}); got.Budget != want {
		t.Errorf("Budget = %+v, want %+v", got.Budget, want)
	}
	if want := (agent.RetryPolicy{MaxAttempts: 3, InitialDelay: time.Second, MaxDelay: time.Minute}); got.Retry != want {
		t.Errorf("Retry = %+v, want %+v", got.Retry, want)
	}
	if got.ToolTimeout != 30*time.Second {
		t.Errorf("ToolTimeout = %v, want 30s", got.ToolTimeout)
	}
	if got.Reasoning == nil || got.Reasoning.Level != llm.ReasoningLevelHigh {
		t.Errorf("Reasoning = %+v, want high", got.Reasoning)
	}
	if got.PromptCache == nil || !got.PromptCache.Enabled || got.PromptCache.TTL != llm.CacheTTL5m || got.PromptCache.Key != "agent-key" {
		t.Errorf("PromptCache = %+v, want enabled 5m agent-key", got.PromptCache)
	}
	if got.ResponseFormat == nil || got.ResponseFormat.Type != llm.ResponseFormatJSON {
		t.Errorf("ResponseFormat = %+v, want JSON", got.ResponseFormat)
	}
	if got.Temperature == nil || *got.Temperature != temperature {
		t.Errorf("Temperature = %v, want %v", got.Temperature, temperature)
	}
	if got.MaxTokens == nil || *got.MaxTokens != maxTokens {
		t.Errorf("MaxTokens = %v, want %v", got.MaxTokens, maxTokens)
	}
	if got.TopP == nil || *got.TopP != topP {
		t.Errorf("TopP = %v, want %v", got.TopP, topP)
	}
	if got.ToolChoice.Mode != llm.ToolChoiceRequired {
		t.Errorf("ToolChoice = %+v, want required", got.ToolChoice)
	}

	// The returned pointer fields belong to the caller, not the agent.
	*got.Temperature = 0.9
	*got.MaxTokens = 5
	*got.TopP = 0.1
	got.Reasoning.Level = llm.ReasoningLevelLow
	got.PromptCache.Enabled = false
	got.PromptCache.Key = "mutated"
	got.ResponseFormat.Type = llm.ResponseFormatText

	again := a.ApplyAgentOptions(agent.RunOptions{})
	if again.Temperature == nil || *again.Temperature != temperature {
		t.Errorf("Temperature after mutation = %v, want %v", again.Temperature, temperature)
	}
	if again.MaxTokens == nil || *again.MaxTokens != maxTokens {
		t.Errorf("MaxTokens after mutation = %v, want %v", again.MaxTokens, maxTokens)
	}
	if again.TopP == nil || *again.TopP != topP {
		t.Errorf("TopP after mutation = %v, want %v", again.TopP, topP)
	}
	if again.Reasoning == nil || again.Reasoning.Level != llm.ReasoningLevelHigh {
		t.Errorf("Reasoning after mutation = %+v, want high", again.Reasoning)
	}
	if again.PromptCache == nil || !again.PromptCache.Enabled || again.PromptCache.TTL != llm.CacheTTL5m || again.PromptCache.Key != "agent-key" {
		t.Errorf("PromptCache after mutation = %+v, want enabled 5m agent-key", again.PromptCache)
	}
	if again.ResponseFormat == nil || again.ResponseFormat.Type != llm.ResponseFormatJSON {
		t.Errorf("ResponseFormat after mutation = %+v, want JSON", again.ResponseFormat)
	}
}

func TestAgent_ApplyAgentOptionsRunOverrides(t *testing.T) {
	agentTemperature := 0.4
	agentMaxTokens := 64
	agentTopP := 0.7
	runTemperature := 0.1
	runMaxTokens := 5
	runTopP := 0.2
	runModel := &scriptModel{}
	runPolicy := &stubPolicy{}
	runApprover := &stubApprover{}
	runCompactor := &stubCompactor{}
	runStore := &recordingStore{}
	a := mustAgent(t, agent.Config{
		Name:           "assistant",
		Model:          &scriptModel{},
		Policy:         &stubPolicy{},
		Approver:       &stubApprover{},
		Compactor:      &stubCompactor{},
		Store:          &recordingStore{},
		Budget:         agent.Budget{MaxSteps: 4, MaxToolCalls: 2, MaxTotalTokens: 100, MaxDuration: time.Minute},
		Retry:          agent.RetryPolicy{MaxAttempts: 3, InitialDelay: time.Second, MaxDelay: time.Minute},
		ToolTimeout:    30 * time.Second,
		Reasoning:      &llm.ReasoningConfig{Level: llm.ReasoningLevelHigh},
		PromptCache:    &llm.PromptCacheConfig{Enabled: true, TTL: llm.CacheTTL5m, Key: "agent-key"},
		ResponseFormat: &llm.ResponseFormat{Type: llm.ResponseFormatJSON},
		Temperature:    &agentTemperature,
		MaxTokens:      &agentMaxTokens,
		TopP:           &agentTopP,
		ToolChoice:     llm.ToolChoice{Mode: llm.ToolChoiceRequired},
	})

	got := a.ApplyAgentOptions(agent.RunOptions{
		Model:          runModel,
		Policy:         runPolicy,
		Approver:       runApprover,
		Compactor:      runCompactor,
		Store:          runStore,
		Budget:         agent.Budget{MaxSteps: 8},
		Retry:          agent.RetryPolicy{MaxAttempts: 1},
		ToolTimeout:    -1,
		Reasoning:      &llm.ReasoningConfig{Level: llm.ReasoningLevelLow},
		PromptCache:    &llm.PromptCacheConfig{Enabled: false},
		ResponseFormat: &llm.ResponseFormat{Type: llm.ResponseFormatText},
		Temperature:    &runTemperature,
		MaxTokens:      &runMaxTokens,
		TopP:           &runTopP,
		ToolChoice:     llm.ToolChoice{Mode: llm.ToolChoiceNone},
	})

	if got.Model != runModel {
		t.Errorf("Model = %v, want the run model", got.Model)
	}
	if got.Policy != runPolicy {
		t.Errorf("Policy = %v, want the run policy", got.Policy)
	}
	if got.Approver != runApprover {
		t.Errorf("Approver = %v, want the run approver", got.Approver)
	}
	if got.Compactor != runCompactor {
		t.Errorf("Compactor = %v, want the run compactor", got.Compactor)
	}
	if got.Store != runStore {
		t.Errorf("Store = %v, want the run store", got.Store)
	}
	if want := (agent.Budget{MaxSteps: 8, MaxToolCalls: 2, MaxTotalTokens: 100, MaxDuration: time.Minute}); got.Budget != want {
		t.Errorf("Budget = %+v, want %+v", got.Budget, want)
	}
	if want := (agent.RetryPolicy{MaxAttempts: 1, InitialDelay: time.Second, MaxDelay: time.Minute}); got.Retry != want {
		t.Errorf("Retry = %+v, want %+v", got.Retry, want)
	}
	if got.ToolTimeout != -1 {
		t.Errorf("ToolTimeout = %v, want -1", got.ToolTimeout)
	}
	if got.Reasoning == nil || got.Reasoning.Level != llm.ReasoningLevelLow {
		t.Errorf("Reasoning = %+v, want low", got.Reasoning)
	}
	if got.PromptCache == nil || got.PromptCache.Enabled {
		t.Errorf("PromptCache = %+v, want explicitly disabled", got.PromptCache)
	}
	if got.ResponseFormat == nil || got.ResponseFormat.Type != llm.ResponseFormatText {
		t.Errorf("ResponseFormat = %+v, want text", got.ResponseFormat)
	}
	if got.Temperature == nil || *got.Temperature != runTemperature {
		t.Errorf("Temperature = %v, want %v", got.Temperature, runTemperature)
	}
	if got.MaxTokens == nil || *got.MaxTokens != runMaxTokens {
		t.Errorf("MaxTokens = %v, want %v", got.MaxTokens, runMaxTokens)
	}
	if got.TopP == nil || *got.TopP != runTopP {
		t.Errorf("TopP = %v, want %v", got.TopP, runTopP)
	}
	if got.ToolChoice.Mode != llm.ToolChoiceNone {
		t.Errorf("ToolChoice = %+v, want none", got.ToolChoice)
	}
}

func TestAgent_ApplyAgentOptionsNilAgent(t *testing.T) {
	var a *agent.Agent
	got := a.ApplyAgentOptions(agent.RunOptions{ToolTimeout: time.Second})
	if got.ToolTimeout != time.Second {
		t.Errorf("ToolTimeout = %v, want 1s", got.ToolTimeout)
	}
	if got.Model != nil {
		t.Errorf("Model = %v, want nil", got.Model)
	}
}

func TestAgent_OptionsAreSnapshotted(t *testing.T) {
	temperature := 0.1
	thinking := &llm.ReasoningConfig{Level: llm.ReasoningLevelLow}
	cache := &llm.PromptCacheConfig{Enabled: true, TTL: llm.CacheTTL5m, Key: "snap"}
	format := &llm.ResponseFormat{Type: llm.ResponseFormatJSON}
	model := &cacheFeatureModel{
		scriptModel: &scriptModel{steps: []step{finalText("ok")}},
		features:    fullPromptCacheFeatures(),
	}
	a := mustAgent(t, agent.Config{
		Name:           "assistant",
		Model:          model,
		Reasoning:      thinking,
		PromptCache:    cache,
		ResponseFormat: format,
		Temperature:    &temperature,
	})

	temperature = 0.9
	thinking.Level = llm.ReasoningLevelHigh
	cache.Enabled = false
	cache.Key = "mutated"
	format.Type = llm.ResponseFormatText

	if _, err := a.Generate(context.Background(), "hi"); err != nil {
		t.Fatalf("Generate: %v", err)
	}
	request := model.Calls()[0]
	if request.Temperature == nil || *request.Temperature != 0.1 {
		t.Errorf("Temperature = %v, want 0.1", request.Temperature)
	}
	if request.Reasoning == nil || request.Reasoning.Level != llm.ReasoningLevelLow {
		t.Errorf("Reasoning = %+v, want low", request.Reasoning)
	}
	if request.PromptCache == nil || !request.PromptCache.Enabled || request.PromptCache.TTL != llm.CacheTTL5m || request.PromptCache.Key != "snap" {
		t.Errorf("PromptCache = %+v, want enabled 5m snap", request.PromptCache)
	}
	if request.ResponseFormat == nil || request.ResponseFormat.Type != llm.ResponseFormatJSON {
		t.Errorf("ResponseFormat = %+v, want JSON", request.ResponseFormat)
	}
}

func TestAgent_RunOverridesDoNotLeak(t *testing.T) {
	temperature := 0.2
	model := &scriptModel{steps: []step{finalText("first"), finalText("second")}}
	a := mustAgent(t, agent.Config{
		Name:        "assistant",
		Model:       model,
		Temperature: &temperature,
	})

	if _, err := a.Generate(context.Background(), "first", agent.WithTemperature(0.9)); err != nil {
		t.Fatalf("Generate first: %v", err)
	}
	if _, err := a.Generate(context.Background(), "second"); err != nil {
		t.Fatalf("Generate second: %v", err)
	}

	calls := model.Calls()
	if calls[0].Temperature == nil || *calls[0].Temperature != 0.9 {
		t.Errorf("first Temperature = %v, want 0.9", calls[0].Temperature)
	}
	if calls[1].Temperature == nil || *calls[1].Temperature != 0.2 {
		t.Errorf("second Temperature = %v, want the agent option 0.2", calls[1].Temperature)
	}
}
