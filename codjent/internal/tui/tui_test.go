package tui

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/ijaidev/gojent/codjent/internal/app"
	"github.com/ijaidev/gojent/codjent/internal/provider"
	"github.com/ijaidev/gojent/codjent/internal/provider/catalog"
	"github.com/ijaidev/gojent/codjent/internal/provider/presets"
	"github.com/ijaidev/gojent/codjent/internal/store/sqlite"
)

type fakePresetManager struct {
	cat        presets.Catalog
	source     presets.Source
	refreshCat presets.Catalog
	refreshErr error
}

func (f *fakePresetManager) Load() (presets.Catalog, presets.Source, error) {
	return f.cat.Clone(), f.source, nil
}

func (f *fakePresetManager) Refresh(_ context.Context) (presets.Catalog, error) {
	if f.refreshErr != nil {
		return presets.Catalog{}, f.refreshErr
	}
	f.cat = f.refreshCat.Clone()
	f.source = presets.SourceCached
	return f.cat.Clone(), nil
}

func newTestModel(t *testing.T, presetMgr PresetManager, discover DiscoverFunc) (*Model, *catalog.Catalog, *sqlite.Store) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "codjent.db")
	store, err := sqlite.New(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("sqlite.New: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	cat, err := catalog.New(context.Background(), store)
	if err != nil {
		t.Fatalf("catalog.New: %v", err)
	}
	if presetMgr == nil {
		presetMgr = presets.NewManager(filepath.Join(t.TempDir(), "preset-catalog.json"))
	}
	model, err := NewModel(context.Background(), Options{
		Catalog:  cat,
		Presets:  presetMgr,
		Discover: discover,
	})
	if err != nil {
		t.Fatalf("NewModel: %v", err)
	}
	return model, cat, store
}

func pressKey(m *Model, key tea.KeyMsg) tea.Cmd {
	next, cmd := m.Update(key)
	*m = *next.(*Model)
	return cmd
}

func pressRunes(m *Model, text string) {
	for _, r := range text {
		pressKey(m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
	}
}

func pressSpecial(m *Model, keyType tea.KeyType) tea.Cmd {
	return pressKey(m, tea.KeyMsg{Type: keyType})
}

func runCmd(m *Model, cmd tea.Cmd) {
	if cmd == nil {
		return
	}
	msg := cmd()
	if batch, ok := msg.(tea.BatchMsg); ok {
		for _, sub := range batch {
			if sub == nil {
				continue
			}
			inner := sub()
			if inner != nil {
				next, _ := m.Update(inner)
				*m = *next.(*Model)
			}
		}
		return
	}
	if msg != nil {
		next, _ := m.Update(msg)
		*m = *next.(*Model)
	}
}

func TestOfflineLaunchPresetsAndOpenRouterFlowWithMaskedSecret(t *testing.T) {
	model, _, store := newTestModel(t, nil, nil)

	if model.PresetSource() != presets.SourceEmbedded {
		t.Fatalf("initial source = %q, want %q", model.PresetSource(), presets.SourceEmbedded)
	}
	if !strings.Contains(model.View(), "No providers configured yet") {
		t.Fatalf("unexpected empty dashboard view:\n%s", model.View())
	}

	// Open preset picker and filter to OpenRouter.
	pressRunes(model, "a")
	if model.mode != viewPresetPicker {
		t.Fatalf("mode = %v, want preset picker", model.mode)
	}
	pressRunes(model, "openrouter")
	pressSpecial(model, tea.KeyEnter)
	if model.mode != viewProviderForm {
		t.Fatalf("mode = %v, want provider form", model.mode)
	}
	if len(model.form.models) == 0 {
		t.Fatal("expected algorithmic pre-selected default models for OpenRouter preset")
	}

	// Type API key (focused by default on cloud presets); plaintext must stay masked.
	secret := "sk-or-super-secret-value-123"
	pressRunes(model, secret)
	if strings.Contains(model.View(), secret) {
		t.Fatal("plaintext API key leaked in form view")
	}

	// Open model picker, add a custom model ID, and return.
	pressSpecial(model, tea.KeyTab) // -> Models field
	pressSpecial(model, tea.KeyEnter)
	if model.mode != viewModelPicker {
		t.Fatalf("mode = %v, want model picker", model.mode)
	}
	pressSpecial(model, tea.KeyCtrlA)
	pressRunes(model, "custom/my-coding-model")
	pressSpecial(model, tea.KeyEnter)
	pressSpecial(model, tea.KeyEsc)
	if model.mode != viewProviderForm {
		t.Fatalf("mode = %v, want provider form after model picker", model.mode)
	}

	// Add a dynamic header and return.
	pressSpecial(model, tea.KeyTab) // -> Headers field
	pressSpecial(model, tea.KeyEnter)
	if model.mode != viewHeaders {
		t.Fatalf("mode = %v, want headers editor", model.mode)
	}
	pressRunes(model, "a")
	pressRunes(model, "X-Session-Id")
	pressSpecial(model, tea.KeyEnter)               // -> Secret field
	pressSpecial(model, tea.KeyEnter)               // -> Dynamic field
	pressKey(model, tea.KeyMsg{Type: tea.KeySpace}) // toggle dynamic = true
	pressSpecial(model, tea.KeyEnter)               // -> Value field
	pressRunes(model, "{{session.id}}")
	pressSpecial(model, tea.KeyEnter) // confirm add
	pressSpecial(model, tea.KeyEsc)

	// Save provider.
	pressSpecial(model, tea.KeyCtrlS)
	if model.mode != viewDashboard {
		t.Fatalf("mode = %v, notice = %q, want dashboard after save", model.mode, model.notice.text)
	}
	if strings.Contains(model.View(), secret) {
		t.Fatal("plaintext API key leaked in dashboard view")
	}

	configs := model.Configs()
	if len(configs) != 1 {
		t.Fatalf("configs len = %d, want 1", len(configs))
	}
	if !configs[0].APIKeySet || configs[0].APIKey != "" {
		t.Fatalf("public config key state invalid: apiKeySet=%v apiKey=%q", configs[0].APIKeySet, configs[0].APIKey)
	}
	hasCustom := false
	for _, m := range configs[0].Models {
		if m.ID == "custom/my-coding-model" {
			hasCustom = true
			break
		}
	}
	if !hasCustom {
		t.Fatalf("saved models missing custom model: %+v", configs[0].Models)
	}
	if len(configs[0].Headers) != 1 || !configs[0].Headers[0].Dynamic {
		t.Fatalf("saved headers = %+v, want 1 dynamic header", configs[0].Headers)
	}

	// Reopen for edit without re-entering API key: secret stays masked and preserved in SQLite.
	pressSpecial(model, tea.KeyEnter)
	if model.mode != viewProviderForm {
		t.Fatalf("mode = %v, want edit form", model.mode)
	}
	if strings.Contains(model.View(), secret) {
		t.Fatal("plaintext API key leaked when reopening edit form")
	}
	pressRunes(model, " Team")
	pressSpecial(model, tea.KeyCtrlS)
	if model.mode != viewDashboard {
		t.Fatalf("edit save failed: %q", model.notice.text)
	}

	stored, err := store.GetProviderConfig(context.Background(), configs[0].ID)
	if err != nil {
		t.Fatalf("GetProviderConfig: %v", err)
	}
	if stored.APIKey != secret {
		t.Fatalf("stored API key was not preserved on edit")
	}
	if stored.Name != "OpenRouter Team" {
		t.Fatalf("updated name = %q, want OpenRouter Team", stored.Name)
	}
}

func TestCatalogRefreshSuccessAndFailurePreservation(t *testing.T) {
	embedded, err := presets.Embedded()
	if err != nil {
		t.Fatalf("Embedded: %v", err)
	}
	updated := embedded.Clone()
	updated.GeneratedAt = "2026-03-01T00:00:00Z"

	fake := &fakePresetManager{
		cat:        embedded,
		source:     presets.SourceEmbedded,
		refreshCat: updated,
	}
	model, _, _ := newTestModel(t, fake, nil)

	// Successful refresh updates catalog & source.
	cmd := pressKey(model, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'r'}})
	runCmd(model, cmd)
	if model.PresetSource() != presets.SourceCached {
		t.Fatalf("source after refresh = %q, want %q", model.PresetSource(), presets.SourceCached)
	}
	if model.presetCatalog.GeneratedAt != "2026-03-01T00:00:00Z" {
		t.Fatalf("GeneratedAt = %q", model.presetCatalog.GeneratedAt)
	}

	// Failed refresh reports error and keeps previous cached catalog.
	fake.refreshErr = errors.New("upstream unavailable")
	cmd = pressKey(model, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'r'}})
	runCmd(model, cmd)
	if model.notice.kind != noticeErr || !strings.Contains(model.notice.text, "upstream unavailable") {
		t.Fatalf("expected error notice, got %+v", model.notice)
	}
	if model.PresetSource() != presets.SourceCached || model.presetCatalog.GeneratedAt != "2026-03-01T00:00:00Z" {
		t.Fatal("failed refresh corrupted previous cached catalog")
	}
}

func TestLiveDiscoveryAndManualFallback(t *testing.T) {
	var failProbe bool
	discover := func(_ context.Context, _ presets.DiscoveryRequest) ([]provider.ModelInfo, error) {
		if failProbe {
			return nil, errors.New("connection refused")
		}
		return []provider.ModelInfo{
			{ID: "qwen2.5-coder:32b", Name: "qwen2.5-coder:32b"},
		}, nil
	}

	model, _, _ := newTestModel(t, nil, discover)

	// Open Ollama preset (local -> starts focused on Models field).
	pressRunes(model, "a")
	pressRunes(model, "ollama")
	pressSpecial(model, tea.KeyEnter)
	if model.mode != viewProviderForm {
		t.Fatalf("mode = %v, want provider form", model.mode)
	}

	// Live probe succeeds and auto-selects discovered models.
	cmd := pressSpecial(model, tea.KeyCtrlF)
	runCmd(model, cmd)
	if model.mode != viewModelPicker {
		t.Fatalf("mode = %v, want model picker", model.mode)
	}
	if len(model.form.models) != 1 || model.form.models[0].ID != "qwen2.5-coder:32b" {
		t.Fatalf("discovered models = %+v", model.form.models)
	}

	// Failing probe reports error and still allows manual model addition + save.
	failProbe = true
	cmd = pressSpecial(model, tea.KeyCtrlF)
	runCmd(model, cmd)
	if model.notice.kind != noticeErr || !strings.Contains(model.notice.text, "connection refused") {
		t.Fatalf("expected discovery failure notice, got %+v", model.notice)
	}
	pressSpecial(model, tea.KeyCtrlA)
	pressRunes(model, "manual-local-model")
	pressSpecial(model, tea.KeyEnter)
	pressSpecial(model, tea.KeyEsc)
	pressSpecial(model, tea.KeyCtrlS)
	if model.mode != viewDashboard || len(model.Configs()) != 1 {
		t.Fatalf("save after manual fallback failed: mode=%v configs=%d notice=%q", model.mode, len(model.Configs()), model.notice.text)
	}
}

func TestInUseProviderBlocksDeleteAndDisable(t *testing.T) {
	model, cat, store := newTestModel(t, nil, nil)

	inUseCfg, err := cat.Create(context.Background(), provider.ConfigInput{
		Name:   "Pinned Provider",
		Format: provider.FormatOpenAIResponses,
		Models: []provider.ModelInfo{{ID: "gpt-5", Name: "GPT-5"}},
	})
	if err != nil {
		t.Fatalf("Create pinned: %v", err)
	}
	unusedCfg, err := cat.Create(context.Background(), provider.ConfigInput{
		Name:   "Unused Provider",
		Format: provider.FormatAnthropic,
		Models: []provider.ModelInfo{{ID: "claude-sonnet-4-5", Name: "Claude Sonnet 4.5"}},
	})
	if err != nil {
		t.Fatalf("Create unused: %v", err)
	}

	now := time.Now().UTC()
	if err := store.CreateThread(context.Background(), &app.Thread{
		ID:         "th_1",
		Title:      "Pinned thread",
		Provider:   inUseCfg.ID,
		Model:      "gpt-5",
		AccessMode: app.AccessAsk,
		CreatedAt:  now,
		UpdatedAt:  now,
	}); err != nil {
		t.Fatalf("CreateThread: %v", err)
	}
	model.reloadConfigs()

	// Cursor is on Pinned Provider: disable succeeds with warning notice, and
	// delete prompts with an existing-threads warning before removing it.
	pressRunes(model, "t")
	if model.notice.kind != noticeOK || !strings.Contains(model.notice.text, "existing threads") {
		t.Fatalf("expected in-use disable warning notice, got %+v", model.notice)
	}
	if !model.Configs()[0].Disabled {
		t.Fatal("expected referenced provider to be disabled")
	}
	pressRunes(model, "d")
	if !model.confirmDelete || model.deleteTarget.ID != inUseCfg.ID {
		t.Fatalf("expected delete confirmation for %s, confirm=%v", inUseCfg.ID, model.confirmDelete)
	}
	if !strings.Contains(model.View(), "referenced by existing threads") {
		t.Fatalf("expected existing-threads warning in delete prompt:\n%s", model.View())
	}
	pressRunes(model, "y")
	if len(model.Configs()) != 1 || model.Configs()[0].ID != unusedCfg.ID {
		t.Fatalf("remaining configs = %+v, want only unused provider", model.Configs())
	}

	// Remaining unused provider can also be disabled and deleted.
	pressRunes(model, "t")
	if !model.Configs()[0].Disabled {
		t.Fatal("expected unused provider to be disabled")
	}
	pressRunes(model, "d")
	if !model.confirmDelete || model.deleteTarget.ID != unusedCfg.ID {
		t.Fatalf("expected delete confirmation for %s", unusedCfg.ID)
	}
	pressRunes(model, "y")
	if len(model.Configs()) != 0 {
		t.Fatalf("remaining configs = %+v, want empty", model.Configs())
	}
}

func TestSensitiveHeaderMaskedInInputAndList(t *testing.T) {
	model, _, store := newTestModel(t, nil, nil)
	pressRunes(model, "a")
	pressRunes(model, "openai")
	pressSpecial(model, tea.KeyEnter)
	pressSpecial(model, tea.KeyTab) // -> Models
	pressSpecial(model, tea.KeyTab) // -> Headers
	pressSpecial(model, tea.KeyEnter)

	headerSecret := "Bearer sk-header-secret-999"
	pressRunes(model, "a")
	pressRunes(model, "Authorization")
	pressSpecial(model, tea.KeyEnter) // -> Secret
	pressSpecial(model, tea.KeyEnter) // -> Dynamic
	pressSpecial(model, tea.KeyEnter) // -> Value
	pressRunes(model, headerSecret)
	if strings.Contains(model.View(), headerSecret) {
		t.Fatal("sensitive header value leaked while typing")
	}
	pressSpecial(model, tea.KeyEnter) // add header
	if strings.Contains(model.View(), headerSecret) {
		t.Fatal("sensitive header value leaked in headers list")
	}
	if !strings.Contains(model.View(), "••••••••") {
		t.Fatalf("expected masked dots in headers list:\n%s", model.View())
	}

	// Add an arbitrary custom header explicitly marked as Secret before typing its value.
	customSecret := "lic-private-value-42"
	pressRunes(model, "a")
	pressRunes(model, "X-License")
	pressSpecial(model, tea.KeyEnter)               // -> Secret
	pressKey(model, tea.KeyMsg{Type: tea.KeySpace}) // toggle secret = true
	pressSpecial(model, tea.KeyEnter)               // -> Dynamic
	pressSpecial(model, tea.KeyEnter)               // -> Value
	pressRunes(model, customSecret)
	if strings.Contains(model.View(), customSecret) {
		t.Fatal("custom secret header value leaked while typing")
	}
	pressSpecial(model, tea.KeyEnter) // add header
	if strings.Contains(model.View(), customSecret) {
		t.Fatal("custom secret header value leaked in headers list")
	}

	// Save provider, reopen it, and confirm both secret headers stay masked and
	// preserve their stored values across an unrelated edit.
	pressSpecial(model, tea.KeyEsc)   // -> Provider form
	pressSpecial(model, tea.KeyCtrlS) // save
	if model.mode != viewDashboard {
		t.Fatalf("save failed: %q", model.notice.text)
	}
	if len(model.Configs()) != 1 {
		t.Fatalf("configs len = %d, want 1", len(model.Configs()))
	}
	for _, h := range model.Configs()[0].Headers {
		if !h.Secret || h.Value != "" {
			t.Fatalf("public header leaked secret: %+v", h)
		}
	}

	pressSpecial(model, tea.KeyEnter) // reopen edit form
	pressRunes(model, " Edited")
	for range 5 {
		pressSpecial(model, tea.KeyTab)
	}
	pressSpecial(model, tea.KeyEnter) // reopen headers list
	if strings.Contains(model.View(), headerSecret) || strings.Contains(model.View(), customSecret) {
		t.Fatal("secret header leaked after reopening saved provider")
	}
	if strings.Count(model.View(), "••••••••") < 2 {
		t.Fatalf("expected both reopened secret headers masked:\n%s", model.View())
	}

	pressSpecial(model, tea.KeyEsc)
	pressSpecial(model, tea.KeyCtrlS) // save edit without modifying headers
	stored, err := store.GetProviderConfig(context.Background(), model.Configs()[0].ID)
	if err != nil {
		t.Fatalf("GetProviderConfig: %v", err)
	}
	if len(stored.Headers) != 2 || stored.Headers[0].Value != headerSecret || stored.Headers[1].Value != customSecret {
		t.Fatalf("stored secret headers not preserved on edit: %+v", stored.Headers)
	}
}

func TestStaleDiscoveryResultDiscardedAfterDraftSwitch(t *testing.T) {
	discover := func(_ context.Context, _ presets.DiscoveryRequest) ([]provider.ModelInfo, error) {
		return []provider.ModelInfo{{ID: "provider-a-model", Name: "Provider A Model"}}, nil
	}
	model, _, _ := newTestModel(t, nil, discover)

	// Start discovery on draft A.
	pressRunes(model, "c")
	pressRunes(model, "Provider A")
	cmd := pressSpecial(model, tea.KeyCtrlF)

	// Leave picker, cancel draft A, and open draft B before discovery completes.
	pressSpecial(model, tea.KeyEsc)
	pressSpecial(model, tea.KeyEsc)
	pressRunes(model, "c")
	pressRunes(model, "Provider B")

	// Late completion from draft A must not pollute draft B.
	runCmd(model, cmd)
	if len(model.form.models) != 0 {
		t.Fatalf("stale discovery polluted draft B: %+v", model.form.models)
	}
}

func TestLongBaseURLPreservedOnEdit(t *testing.T) {
	model, cat, _ := newTestModel(t, nil, nil)
	longURL := "https://gateway.example.com/" + strings.Repeat("segment/", 36) + "v1"
	if len(longURL) <= 256 {
		t.Fatalf("test URL too short: %d", len(longURL))
	}
	created, err := cat.Create(context.Background(), provider.ConfigInput{
		Name:    "Long Gateway",
		Format:  provider.FormatOpenAICompletion,
		BaseURL: longURL,
		Models:  []provider.ModelInfo{{ID: "m1", Name: "m1"}},
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	model.reloadConfigs()

	// Reopen, edit name only, save -> full URL must be preserved.
	pressSpecial(model, tea.KeyEnter)
	pressRunes(model, " v2")
	pressSpecial(model, tea.KeyCtrlS)
	if model.mode != viewDashboard {
		t.Fatalf("save failed: %q", model.notice.text)
	}
	if got := model.Configs()[0].BaseURL; got != longURL {
		t.Fatalf("BaseURL truncated: len=%d want len=%d (id=%s)", len(got), len(longURL), created.ID)
	}
}

type reloadFailCatalog struct {
	Catalog
	createCalls   int
	failNextLoad  bool
	committedItem provider.Config
}

func (r *reloadFailCatalog) Create(ctx context.Context, input provider.ConfigInput) (provider.Config, error) {
	r.createCalls++
	saved, err := r.Catalog.Create(ctx, input)
	if err != nil {
		return saved, err
	}
	if r.failNextLoad {
		r.failNextLoad = false
		r.committedItem = saved
		return saved, errors.New("transient reload failure")
	}
	return saved, nil
}

func TestCommittedCreateWithReloadFailureDoesNotDuplicateOnRetry(t *testing.T) {
	_, realCat, _ := newTestModel(t, nil, nil)
	wrapped := &reloadFailCatalog{Catalog: realCat, failNextLoad: true}
	model, err := NewModel(context.Background(), Options{
		Catalog: wrapped,
		Presets: presets.NewManager(filepath.Join(t.TempDir(), "preset-catalog.json")),
	})
	if err != nil {
		t.Fatalf("NewModel: %v", err)
	}

	pressRunes(model, "a")
	pressRunes(model, "openai")
	pressSpecial(model, tea.KeyEnter)
	pressRunes(model, "sk-retry-test")
	pressSpecial(model, tea.KeyCtrlS)

	if model.mode != viewProviderForm || !model.form.pendingReload {
		t.Fatalf("expected pendingReload after reload failure: mode=%v pending=%v notice=%q", model.mode, model.form.pendingReload, model.notice.text)
	}

	// Retrying Ctrl+S must reload instead of calling Create a second time.
	pressSpecial(model, tea.KeyCtrlS)
	if model.mode != viewDashboard {
		t.Fatalf("retry failed: mode=%v notice=%q", model.mode, model.notice.text)
	}
	if wrapped.createCalls != 1 {
		t.Fatalf("Create called %d times, want 1", wrapped.createCalls)
	}
	if len(realCat.Configs()) != 1 {
		t.Fatalf("persisted provider count = %d, want 1", len(realCat.Configs()))
	}
}

func TestModelConfigsReturnsDefensivePublicClone(t *testing.T) {
	model, cat, _ := newTestModel(t, nil, nil)
	_, err := cat.Create(context.Background(), provider.ConfigInput{
		Name:   "Clone Guard",
		Format: provider.FormatOpenAICompletion,
		APIKey: "sk-secret-clone-guard",
		Models: []provider.ModelInfo{{ID: "gpt-4o", Name: "GPT-4o"}},
		Headers: []provider.Header{
			{Name: "X-Tenant", Value: "acme"},
			{Name: "X-Custom-Secret", Value: "hidden", Secret: true},
		},
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	model.reloadConfigs()

	configs := model.Configs()
	if len(configs) != 1 {
		t.Fatalf("configs len = %d, want 1", len(configs))
	}
	if !configs[0].APIKeySet || configs[0].APIKey != "" {
		t.Fatalf("public API key state invalid: %+v", configs[0])
	}
	if !configs[0].Headers[1].Secret || configs[0].Headers[1].Value != "" {
		t.Fatalf("secret header leaked in Configs(): %+v", configs[0].Headers[1])
	}

	configs[0].APIKey = "tampered"
	configs[0].Models[0].ID = "tampered-model"
	configs[0].Headers[0].Name = "X-Tampered"

	again := model.Configs()
	if !again[0].APIKeySet || again[0].APIKey != "" {
		t.Fatalf("APIKeySet or APIKey mutated across Configs(): %+v", again[0])
	}
	if again[0].Models[0].ID != "gpt-4o" {
		t.Fatalf("Models slice aliased: %+v", again[0].Models)
	}
	if again[0].Headers[0].Name != "X-Tenant" {
		t.Fatalf("Headers slice aliased: %+v", again[0].Headers)
	}
}

func TestForwardActiveInputMsgRoutesOnlyToFocusedInput(t *testing.T) {
	model, _, _ := newTestModel(t, nil, nil)

	// Dashboard has no active textinput; non-key messages produce no command.
	if _, cmd := model.Update(textinput.Blink()); cmd != nil {
		t.Fatalf("expected nil cmd on dashboard for blink msg, got %v", cmd)
	}

	// Open custom provider form where nameInput is focused.
	pressRunes(model, "c")
	if model.mode != viewProviderForm || model.form.focus != fieldName {
		t.Fatalf("unexpected mode/focus: %v / %v", model.mode, model.form.focus)
	}

	// Bracketed paste routes into nameInput.
	pressKey(model, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("Gateway One"), Paste: true})
	if got := model.form.nameInput.Value(); got != "Gateway One" {
		t.Fatalf("pasted value = %q, want %q", got, "Gateway One")
	}

	// Non-key cursor blink message reaches active focused input.
	if _, cmd := model.Update(textinput.Blink()); cmd == nil {
		t.Fatal("expected blink command when nameInput cursor is focused")
	}
	// Forwarding BlurMsg blurs the active cursor and prevents further blink cmds.
	_, _ = model.Update(tea.BlurMsg{})
	if _, cmd := model.Update(textinput.Blink()); cmd != nil {
		t.Fatal("expected nil cmd after BlurMsg was forwarded to active input")
	}

	// Tab to non-text format selector: blink msg is ignored.
	pressSpecial(model, tea.KeyTab)
	if model.form.focus != fieldFormat {
		t.Fatalf("focus = %v, want fieldFormat", model.form.focus)
	}
	if _, cmd := model.Update(textinput.Blink()); cmd != nil {
		t.Fatal("expected nil cmd on non-text field")
	}
}

func TestHeaderValueOverMaxBytesRejectedWithoutTruncation(t *testing.T) {
	model, _, _ := newTestModel(t, nil, nil)
	pressRunes(model, "c")
	pressRunes(model, "Custom Provider")
	for range 6 {
		if model.form.focus == fieldHeaders {
			break
		}
		pressSpecial(model, tea.KeyTab)
	}
	pressSpecial(model, tea.KeyEnter) // -> viewHeaders
	pressRunes(model, "a")
	pressRunes(model, "X-Oversize")
	pressSpecial(model, tea.KeyEnter) // -> Secret
	pressSpecial(model, tea.KeyEnter) // -> Dynamic
	pressSpecial(model, tea.KeyEnter) // -> Value

	oversize := strings.Repeat("v", provider.MaxHeaderValueLength+5)
	pressKey(model, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(oversize), Paste: true})
	if got := len(model.headers.valueInput.Value()); got != len(oversize) {
		t.Fatalf("valueInput length = %d, want %d (must not silently truncate)", got, len(oversize))
	}

	pressSpecial(model, tea.KeyEnter) // try commit
	if !model.headers.adding {
		t.Fatal("expected add-header form to stay open on oversize value")
	}
	if model.notice.kind != noticeErr || !strings.Contains(model.notice.text, "at most") {
		t.Fatalf("unexpected notice on oversize header value: %+v", model.notice)
	}
	if len(model.form.headers) != 0 {
		t.Fatalf("oversize header should not be committed: %+v", model.form.headers)
	}
}

func TestViewportScrollingAndResizeClampsOffsets(t *testing.T) {
	model, cat, _ := newTestModel(t, nil, nil)
	for i := range 8 {
		_, err := cat.Create(context.Background(), provider.ConfigInput{
			Name:   "Provider " + string(rune('A'+i)),
			Format: provider.FormatOpenAICompletion,
			Models: []provider.ModelInfo{{ID: "m1", Name: "m1"}},
		})
		if err != nil {
			t.Fatalf("Create %d: %v", i, err)
		}
	}
	model.reloadConfigs()

	_, _ = model.Update(tea.WindowSizeMsg{Width: 80, Height: 16})
	for range 6 {
		pressSpecial(model, tea.KeyDown)
	}
	if model.offset == 0 {
		t.Fatalf("expected non-zero dashboard scroll offset after moving down, got %d", model.offset)
	}
	if !strings.Contains(model.View(), "Showing ") {
		t.Fatalf("expected dashboard pagination indicator:\n%s", model.View())
	}

	_, _ = model.Update(tea.WindowSizeMsg{Width: 80, Height: 10})
	dashPage := model.dashboardPageSize()
	if model.cursor < model.offset || model.cursor >= model.offset+dashPage {
		t.Fatalf("cursor %d outside clamped dashboard window [%d, %d)", model.cursor, model.offset, model.offset+dashPage)
	}

	// Open preset picker and scroll through built-in presets.
	pressRunes(model, "a")
	if model.mode != viewPresetPicker {
		t.Fatalf("mode = %v, want preset picker", model.mode)
	}
	for range 12 {
		pressSpecial(model, tea.KeyDown)
	}
	if model.presetOffset == 0 {
		t.Fatalf("expected non-zero presetOffset after moving down, got %d", model.presetOffset)
	}
	if !strings.Contains(model.View(), "Showing ") {
		t.Fatalf("expected preset pagination indicator:\n%s", model.View())
	}
	_, _ = model.Update(tea.WindowSizeMsg{Width: 80, Height: 12})
	presetPage := model.presetPageSize()
	if model.presetCursor < model.presetOffset || model.presetCursor >= model.presetOffset+presetPage {
		t.Fatalf("presetCursor %d outside clamped window [%d, %d)", model.presetCursor, model.presetOffset, model.presetOffset+presetPage)
	}
}

func TestDiscoveryOmitsRetainedHeadersWhenBaseURLChanges(t *testing.T) {
	var captured [][]provider.Header
	discover := func(_ context.Context, req presets.DiscoveryRequest) ([]provider.ModelInfo, error) {
		cloned := make([]provider.Header, len(req.Headers))
		copy(cloned, req.Headers)
		captured = append(captured, cloned)
		return []provider.ModelInfo{{ID: "discovered-model", Name: "Discovered"}}, nil
	}
	model, cat, _ := newTestModel(t, nil, discover)
	_, err := cat.Create(context.Background(), provider.ConfigInput{
		Name:    "Saved Endpoint",
		Format:  provider.FormatOpenAICompletion,
		BaseURL: "https://api.example.com/v1",
		Models:  []provider.ModelInfo{{ID: "m1", Name: "m1"}},
		Headers: []provider.Header{
			{Name: "X-Tenant", Value: "tenant-1"},
			{Name: "X-Static-Only", Value: "static-1"},
		},
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	model.reloadConfigs()

	// Unchanged BaseURL sends retained static headers to discovery.
	pressSpecial(model, tea.KeyEnter) // edit saved provider
	cmd := pressSpecial(model, tea.KeyCtrlF)
	runCmd(model, cmd)
	if len(captured) != 1 || len(captured[0]) != 2 {
		t.Fatalf("expected retained headers on unchanged BaseURL, got %+v", captured)
	}

	// Return to form, change BaseURL, and re-run discovery: retained headers must be omitted.
	pressSpecial(model, tea.KeyEsc)
	for range 6 {
		if model.form.focus == fieldBaseURL {
			break
		}
		pressSpecial(model, tea.KeyTab)
	}
	if model.form.focus != fieldBaseURL {
		t.Fatalf("could not focus BaseURL field, stopped on %v", model.form.focus)
	}
	pressRunes(model, "/override")
	cmd = pressSpecial(model, tea.KeyCtrlF)
	runCmd(model, cmd)
	if len(captured) != 2 {
		t.Fatalf("captured calls = %d, want 2", len(captured))
	}
	if len(captured[1]) != 0 {
		t.Fatalf("expected retained headers omitted after BaseURL edit, got %+v", captured[1])
	}
}

func TestSavedProviderDiscoveryHydratesStoredCredentialsWithoutLeaking(t *testing.T) {
	var captured []presets.DiscoveryRequest
	discover := func(_ context.Context, req presets.DiscoveryRequest) ([]provider.ModelInfo, error) {
		cloned := req
		cloned.Headers = append([]provider.Header(nil), req.Headers...)
		captured = append(captured, cloned)
		return []provider.ModelInfo{{ID: "discovered-model", Name: "Discovered"}}, nil
	}

	model, cat, _ := newTestModel(t, nil, discover)
	const (
		storedKey    = "sk-stored-discovery-key"
		storedSecret = "lic-stored-secret-99"
	)
	_, err := cat.Create(context.Background(), provider.ConfigInput{
		Name:    "Saved Auth Endpoint",
		Format:  provider.FormatOpenAICompletion,
		BaseURL: "https://api.example.com/v1",
		APIKey:  storedKey,
		Models:  []provider.ModelInfo{{ID: "m1", Name: "m1"}},
		Headers: []provider.Header{
			{Name: "X-License", Value: storedSecret, Secret: true},
			{Name: "X-Tenant", Value: "acme"},
		},
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	model.reloadConfigs()

	// Open edit form: stored credentials must stay out of form state and views.
	pressSpecial(model, tea.KeyEnter)
	if model.form.apiKeyInput.Value() != "" {
		t.Fatal("stored API key leaked into form input")
	}
	if model.form.headers[0].Value != "" {
		t.Fatal("stored secret header leaked into form headers")
	}
	if strings.Contains(model.View(), storedKey) || strings.Contains(model.View(), storedSecret) {
		t.Fatal("stored credentials leaked in edit form view")
	}

	// Trigger discovery without changing BaseURL: Catalog hydrates stored key and secret header.
	runCmd(model, pressSpecial(model, tea.KeyCtrlF))
	if len(captured) != 1 {
		t.Fatalf("captured len = %d, want 1", len(captured))
	}
	if captured[0].APIKey != storedKey {
		t.Fatalf("discovery APIKey = %q, want stored key", captured[0].APIKey)
	}
	if len(captured[0].Headers) != 2 || captured[0].Headers[0].Value != storedSecret || captured[0].Headers[1].Value != "acme" {
		t.Fatalf("discovery headers = %+v, want hydrated secret header + tenant", captured[0].Headers)
	}
	// Form state, Config.Public(), and views must remain secret-free.
	if model.form.apiKeyInput.Value() != "" || model.form.headers[0].Value != "" {
		t.Fatal("discovery mutated form state with stored secrets")
	}
	if strings.Contains(model.View(), storedKey) || strings.Contains(model.View(), storedSecret) {
		t.Fatal("stored credentials leaked in model picker view")
	}
	pub := model.Configs()[0]
	if pub.APIKey != "" || !pub.APIKeySet || pub.Headers[0].Value != "" || !pub.Headers[0].Secret {
		t.Fatalf("Config.Public() redaction violated: %+v", pub)
	}

	// Clearing the stored API key via Ctrl+K prevents hydrating it for discovery.
	pressSpecial(model, tea.KeyEsc)
	pressSpecial(model, tea.KeyCtrlK)
	runCmd(model, pressSpecial(model, tea.KeyCtrlF))
	if len(captured) != 2 {
		t.Fatalf("captured len = %d, want 2", len(captured))
	}
	if captured[1].APIKey != "" {
		t.Fatalf("expected cleared API key omitted from discovery, got %q", captured[1].APIKey)
	}
	if len(captured[1].Headers) != 2 || captured[1].Headers[0].Value != storedSecret {
		t.Fatalf("expected stored secret header still hydrated, got %+v", captured[1].Headers)
	}

	// Un-clear key, change Format while keeping non-empty BaseURL unchanged:
	// stored key and retained headers must NOT be sent to a different format.
	pressSpecial(model, tea.KeyEsc)
	pressSpecial(model, tea.KeyCtrlK)
	for range 6 {
		if model.form.focus == fieldFormat {
			break
		}
		pressSpecial(model, tea.KeyTab)
	}
	pressSpecial(model, tea.KeyRight)
	runCmd(model, pressSpecial(model, tea.KeyCtrlF))
	if len(captured) != 3 {
		t.Fatalf("captured len = %d, want 3", len(captured))
	}
	if captured[2].APIKey != "" {
		t.Fatalf("stored API key sent after Format change on non-empty BaseURL: %q", captured[2].APIKey)
	}
	if len(captured[2].Headers) != 0 {
		t.Fatalf("retained headers sent after Format change on non-empty BaseURL: %+v", captured[2].Headers)
	}

	// Restore Format, modify BaseURL, and re-run discovery: stored key and retained headers must NOT be sent.
	pressSpecial(model, tea.KeyEsc)
	pressSpecial(model, tea.KeyLeft)
	for range 6 {
		if model.form.focus == fieldBaseURL {
			break
		}
		pressSpecial(model, tea.KeyTab)
	}
	pressRunes(model, "/untrusted")
	runCmd(model, pressSpecial(model, tea.KeyCtrlF))
	if len(captured) != 4 {
		t.Fatalf("captured len = %d, want 4", len(captured))
	}
	if captured[3].APIKey != "" {
		t.Fatalf("stored API key sent to modified BaseURL: %q", captured[3].APIKey)
	}
	if len(captured[3].Headers) != 0 {
		t.Fatalf("retained headers sent to modified BaseURL: %+v", captured[3].Headers)
	}
}

func TestOpenCodePresetSeedsHeadersAndPersistsModelReasoningLevels(t *testing.T) {
	model, _, store := newTestModel(t, nil, nil)

	// Open preset picker and choose OpenCode Go.
	pressRunes(model, "a")
	pressRunes(model, "opencode-go")
	pressSpecial(model, tea.KeyEnter)
	if model.mode != viewProviderForm {
		t.Fatalf("mode = %v, want provider form", model.mode)
	}

	// Verify OpenCode default headers are pre-populated.
	if len(model.form.headers) < 3 {
		t.Fatalf("expected prebuilt OpenCode headers, got %+v", model.form.headers)
	}
	hasSession := false
	hasUserAgent := false
	for _, h := range model.form.headers {
		if strings.EqualFold(h.Name, "X-Opencode-Session") && h.Dynamic && h.Value == "{{session.id}}" {
			hasSession = true
		}
		if strings.EqualFold(h.Name, "User-Agent") && !h.Dynamic && h.Value == "codjent" {
			hasUserAgent = true
		}
	}
	if !hasSession || !hasUserAgent {
		t.Fatalf("prebuilt OpenCode headers missing session/user-agent: %+v", model.form.headers)
	}

	// Save with an API key and verify headers and model reasoning_levels persisted in SQLite.
	pressRunes(model, "sk-opencode-test")
	pressSpecial(model, tea.KeyCtrlS)
	if model.mode != viewDashboard {
		t.Fatalf("save failed: mode=%v notice=%q", model.mode, model.notice.text)
	}

	configs := model.Configs()
	if len(configs) != 1 {
		t.Fatalf("configs len = %d, want 1", len(configs))
	}
	stored, err := store.GetProviderConfig(context.Background(), configs[0].ID)
	if err != nil {
		t.Fatalf("GetProviderConfig: %v", err)
	}
	if len(stored.Headers) < 3 {
		t.Fatalf("stored headers = %+v, want >= 3", stored.Headers)
	}
	hasLevels := false
	for _, m := range stored.Models {
		if len(m.ReasoningLevels) > 0 {
			hasLevels = true
			break
		}
	}
	if !hasLevels {
		t.Fatalf("expected persisted models to retain catalog reasoning_levels: %+v", stored.Models)
	}

	// Reopen edit form -> model picker -> verify reasoning summary renders and persists.
	pressSpecial(model, tea.KeyEnter)
	for range 6 {
		if model.form.focus == fieldModels {
			break
		}
		pressSpecial(model, tea.KeyTab)
	}
	pressSpecial(model, tea.KeyEnter)
	if !strings.Contains(model.View(), "reasoning:") {
		t.Fatalf("expected model picker to render reasoning level range:\n%s", model.View())
	}
}

func TestModelPickerSelectAndClearAll(t *testing.T) {
	model, _, _ := newTestModel(t, nil, nil)

	// Open Google preset -> Models picker.
	pressRunes(model, "a")
	pressRunes(model, "google")
	pressSpecial(model, tea.KeyEnter)
	for range 6 {
		if model.form.focus == fieldModels {
			break
		}
		pressSpecial(model, tea.KeyTab)
	}
	pressSpecial(model, tea.KeyEnter)
	if model.mode != viewModelPicker {
		t.Fatalf("mode = %v, want viewModelPicker", model.mode)
	}

	total := len(model.modelPicker.options)
	if total <= len(model.form.models) {
		t.Fatalf("expected more total models (%d) than default selection (%d)", total, len(model.form.models))
	}

	// First Ctrl+T selects all models in the preset.
	pressSpecial(model, tea.KeyCtrlT)
	if len(model.form.models) != total {
		t.Fatalf("selected after Ctrl+T = %d, want all %d", len(model.form.models), total)
	}

	// Second Ctrl+T clears all models.
	pressSpecial(model, tea.KeyCtrlT)
	if len(model.form.models) != 0 {
		t.Fatalf("selected after second Ctrl+T = %d, want 0", len(model.form.models))
	}

	// With a search filter, Ctrl+T selects only matching models.
	pressRunes(model, "gemini-4")
	matching := len(model.filteredModelOptions())
	if matching == 0 || matching == total {
		t.Fatalf("unexpected filtered count %d out of %d", matching, total)
	}
	pressSpecial(model, tea.KeyCtrlT)
	if len(model.form.models) != matching {
		t.Fatalf("selected after filtered Ctrl+T = %d, want %d", len(model.form.models), matching)
	}
}
