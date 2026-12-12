package harness

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ijaidev/gojent/core/tool"
)

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("MkdirAll %s: %v", path, err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("WriteFile %s: %v", path, err)
	}
}

func TestLoadStartupInstructionsHierarchyOverrideIgnoreAndBudget(t *testing.T) {
	userHome := t.TempDir()
	repoRoot := t.TempDir()
	subDir := filepath.Join(repoRoot, "pkg", "sub")
	extraDir := t.TempDir()
	outside := t.TempDir()

	// Create .git marker so git root is discovered cleanly.
	if err := os.MkdirAll(filepath.Join(repoRoot, ".git"), 0o755); err != nil {
		t.Fatalf("mkdir .git: %v", err)
	}
	writeFile(t, filepath.Join(userHome, ".agents", "AGENTS.md"), "GLOBAL_RULES")
	writeFile(t, filepath.Join(repoRoot, "AGENTS.md"), "ROOT_RULES")
	writeFile(t, filepath.Join(repoRoot, "CLAUDE.md"), "IGNORED_CLAUDE_RULES")
	writeFile(t, filepath.Join(repoRoot, "pkg", "AGENTS.md"), "PKG_BASE")
	writeFile(t, filepath.Join(repoRoot, "pkg", "AGENTS.override.md"), "PKG_OVERRIDE")
	writeFile(t, filepath.Join(subDir, "AGENTS.md"), "SUB_RULES")
	writeFile(t, filepath.Join(extraDir, "AGENTS.md"), "EXTRA_RULES")

	// Escaping symlink in a second extra dir must be ignored.
	extraEscape := t.TempDir()
	writeFile(t, filepath.Join(outside, "secret.md"), "ESCAPED_CONTENT")
	if err := os.Symlink(filepath.Join(outside, "secret.md"), filepath.Join(extraEscape, "AGENTS.md")); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	bundle := LoadStartupInstructions(InstructionsConfig{
		Cwd:            subDir,
		AdditionalDirs: []string{extraEscape, extraDir},
		UserHome:       userHome,
	})
	formatted := bundle.Format()

	for _, want := range []string{"GLOBAL_RULES", "ROOT_RULES", "PKG_OVERRIDE", "SUB_RULES", "EXTRA_RULES"} {
		if !strings.Contains(formatted, want) {
			t.Fatalf("formatted instructions missing %q:\n%s", want, formatted)
		}
	}
	for _, forbid := range []string{"PKG_BASE", "IGNORED_CLAUDE_RULES", "ESCAPED_CONTENT"} {
		if strings.Contains(formatted, forbid) {
			t.Fatalf("formatted instructions unexpectedly contained %q:\n%s", forbid, formatted)
		}
	}

	// Verify deterministic global -> root -> pkg -> sub -> extra ordering.
	idxGlobal := strings.Index(formatted, "GLOBAL_RULES")
	idxRoot := strings.Index(formatted, "ROOT_RULES")
	idxPkg := strings.Index(formatted, "PKG_OVERRIDE")
	idxSub := strings.Index(formatted, "SUB_RULES")
	idxExtra := strings.Index(formatted, "EXTRA_RULES")
	if idxGlobal >= idxRoot || idxRoot >= idxPkg || idxPkg >= idxSub || idxSub >= idxExtra {
		t.Fatalf("unexpected order (%d, %d, %d, %d, %d) in:\n%s",
			idxGlobal, idxRoot, idxPkg, idxSub, idxExtra, formatted)
	}

	// Enforce combined byte budget.
	capped := LoadStartupInstructions(InstructionsConfig{
		Cwd:      subDir,
		UserHome: userHome,
		MaxBytes: 30,
	})
	if capped.UsedBytes > 30 {
		t.Fatalf("UsedBytes = %d, want <= 30", capped.UsedBytes)
	}
}

func TestScopedInstructionsLazyDedupAndBudget(t *testing.T) {
	repoRoot := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repoRoot, ".git"), 0o755); err != nil {
		t.Fatalf("mkdir .git: %v", err)
	}
	writeFile(t, filepath.Join(repoRoot, "AGENTS.md"), "ROOT_ONLY")
	writeFile(t, filepath.Join(repoRoot, "core", "AGENTS.md"), "CORE_RULES")
	writeFile(t, filepath.Join(repoRoot, "core", "agent", "file.go"), "package agent\n")

	bundle := LoadStartupInstructions(InstructionsConfig{
		Cwd:      repoRoot,
		UserHome: t.TempDir(),
	})
	if strings.Contains(bundle.Format(), "CORE_RULES") {
		t.Fatalf("startup bundle should not preload nested core/AGENTS.md:\n%s", bundle.Format())
	}

	tracker := bundle.NewScopedTracker()
	first := tracker.ForFile("core/agent/file.go")
	if !strings.Contains(first, "CORE_RULES") || !strings.Contains(first, `path="core/AGENTS.md"`) {
		t.Fatalf("first ForFile = %q, want CORE_RULES", first)
	}
	if second := tracker.ForFile("core/agent/file.go"); second != "" {
		t.Fatalf("second ForFile = %q, want empty (deduplicated)", second)
	}
}

func TestDiscoverSkillsStrictOpenStandardAndPrecedence(t *testing.T) {
	ws := t.TempDir()
	userHome := t.TempDir()
	outside := t.TempDir()

	// Valid workspace skills (including collision with user skill).
	writeFile(t, filepath.Join(ws, ".agents", "skills", "review", "SKILL.md"),
		"---\nname: review\ndescription: Workspace review skill.\nlicense: Apache-2.0\ncompatibility: Go 1.25\nmetadata:\n  author: team\nallowed-tools: read_file execute_command\n---\n\nWorkspace body.")
	writeFile(t, filepath.Join(ws, ".agents", "skills", "manual-only", "SKILL.md"),
		"---\nname: manual-only\ndescription: Only manually invoked.\ndisable-model-invocation: true\n---\n\nManual body.")

	// User-global skills: one unique, one colliding with workspace "review".
	writeFile(t, filepath.Join(userHome, ".agents", "skills", "review", "SKILL.md"),
		"---\nname: review\ndescription: User review skill.\n---\n\nUser body.")
	writeFile(t, filepath.Join(userHome, ".agents", "skills", "alpha-helper", "SKILL.md"),
		"---\nname: alpha-helper\ndescription: Global alpha helper.\n---\n\nAlpha body.")

	// Non-standard and malformed entries that MUST be skipped.
	writeFile(t, filepath.Join(ws, ".claude", "skills", "claude-only", "SKILL.md"),
		"---\nname: claude-only\ndescription: Ignored claude skill.\n---\n\nIgnored.")
	writeFile(t, filepath.Join(ws, ".agents", "skills", "mismatch-dir", "SKILL.md"),
		"---\nname: other-name\ndescription: Mismatched dir.\n---\n\nBody.")
	writeFile(t, filepath.Join(ws, ".agents", "skills", "BadUpper", "SKILL.md"),
		"---\nname: BadUpper\ndescription: Uppercase rejected.\n---\n\nBody.")
	writeFile(t, filepath.Join(ws, ".agents", "skills", "double--dash", "SKILL.md"),
		"---\nname: double--dash\ndescription: Consecutive hyphens rejected.\n---\n\nBody.")
	writeFile(t, filepath.Join(outside, "escape", "SKILL.md"),
		"---\nname: escape\ndescription: Escaping symlink.\n---\n\nBody.")
	if err := os.Symlink(filepath.Join(outside, "escape"), filepath.Join(ws, ".agents", "skills", "escape")); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	catalog := DiscoverSkills(SkillsConfig{Cwd: ws, UserHome: userHome})
	skills := catalog.Skills()
	if len(skills) != 3 {
		t.Fatalf("skills = %+v, want 3 valid skills", skills)
	}
	// Deterministic sorted order: alpha-helper, manual-only, review.
	if skills[0].Name != "alpha-helper" || skills[1].Name != "manual-only" || skills[2].Name != "review" {
		t.Fatalf("unexpected skill order: %+v", skills)
	}
	if skills[2].Scope != SkillScopeWorkspace || skills[2].Description != "Workspace review skill." {
		t.Fatalf("workspace should override user skill on collision: %+v", skills[2])
	}

	// Tier-1 index omits disable-model-invocation and omits full bodies.
	index := catalog.FormatPromptIndex()
	if !strings.Contains(index, "alpha-helper: Global alpha helper.") || !strings.Contains(index, "review: Workspace review skill.") {
		t.Fatalf("missing expected entries in Tier-1 index:\n%s", index)
	}
	if strings.Contains(index, "manual-only") || strings.Contains(index, "Workspace body.") {
		t.Fatalf("Tier-1 index leaked manual-only or body:\n%s", index)
	}
}

func TestLoadSkillToolContainmentAndPromptExpansion(t *testing.T) {
	ws := t.TempDir()
	userHome := t.TempDir()

	writeFile(t, filepath.Join(userHome, ".agents", "skills", "my-skill", "SKILL.md"),
		"---\nname: my-skill\ndescription: User skill with references.\n---\n\nFollow these steps.")
	writeFile(t, filepath.Join(userHome, ".agents", "skills", "my-skill", "references", "guide.md"),
		"Reference guide content.")
	writeFile(t, filepath.Join(userHome, "secret.txt"), "HOME_SECRET")

	catalog := DiscoverSkills(SkillsConfig{Cwd: ws, UserHome: userHome})
	loadTool, err := NewLoadSkillTool(catalog)
	if err != nil {
		t.Fatalf("NewLoadSkillTool: %v", err)
	}
	if !loadTool.Spec().Annotations.ReadOnly {
		t.Fatal("load_skill must be marked ReadOnly")
	}

	// Load SKILL.md body
	res, err := loadTool.Execute(context.Background(), tool.Call{
		ID:        "1",
		Name:      "load_skill",
		Arguments: json.RawMessage(`{"name":"my-skill"}`),
	})
	if err != nil {
		t.Fatalf("load SKILL.md: %v", err)
	}
	if !strings.Contains(res.Text(), "Follow these steps.") {
		t.Fatalf("unexpected SKILL.md output: %s", res.Text())
	}

	// Load references/guide.md
	res, err = loadTool.Execute(context.Background(), tool.Call{
		ID:        "2",
		Name:      "load_skill",
		Arguments: json.RawMessage(`{"name":"my-skill","resource":"references/guide.md"}`),
	})
	if err != nil {
		t.Fatalf("load reference: %v", err)
	}
	if !strings.Contains(res.Text(), "Reference guide content.") {
		t.Fatalf("unexpected reference output: %s", res.Text())
	}

	// Reject traversal outside skill directory
	if _, err := loadTool.Execute(context.Background(), tool.Call{
		ID:        "3",
		Name:      "load_skill",
		Arguments: json.RawMessage(`{"name":"my-skill","resource":"../../../secret.txt"}`),
	}); err == nil {
		t.Fatal("expected traversal to fail closed")
	}

	// Reject non-references/assets path (e.g. scripts/)
	if _, err := loadTool.Execute(context.Background(), tool.Call{
		ID:        "4",
		Name:      "load_skill",
		Arguments: json.RawMessage(`{"name":"my-skill","resource":"scripts/run.sh"}`),
	}); err == nil {
		t.Fatal("expected scripts/ access to fail closed")
	}

	// Explicit $skill expansion vs unrecognized $unknown passthrough
	expanded, matched := ExpandSkillPrompt("$my-skill please check and ignore $unknown", catalog)
	if len(matched) != 1 || matched[0] != "my-skill" {
		t.Fatalf("matched = %v, want [my-skill]", matched)
	}
	if !strings.Contains(expanded, `<skill name="my-skill">`) || !strings.Contains(expanded, "Follow these steps.") {
		t.Fatalf("expanded missing skill body:\n%s", expanded)
	}
	untouched, none := ExpandSkillPrompt("$unknown please check", catalog)
	if len(none) != 0 || untouched != "$unknown please check" {
		t.Fatalf("unrecognized $token was modified: %q (%v)", untouched, none)
	}
}
