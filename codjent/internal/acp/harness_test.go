package acp

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ijaidev/gojent/core/llm"
)

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("MkdirAll %s: %v", path, err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("WriteFile %s: %v", path, err)
	}
}

func TestACP_AgentsMDLazyNestedSkillsAndPromptCacheStability(t *testing.T) {
	userHome := t.TempDir()
	cwd := t.TempDir()
	if err := os.MkdirAll(filepath.Join(cwd, ".git"), 0o755); err != nil {
		t.Fatalf("mkdir .git: %v", err)
	}

	writeTestFile(t, filepath.Join(userHome, ".agents", "AGENTS.md"), "USER_GLOBAL_GUIDE")
	writeTestFile(t, filepath.Join(cwd, "AGENTS.md"), "ROOT_REPO_GUIDE")
	writeTestFile(t, filepath.Join(cwd, "CLAUDE.md"), "NON_STANDARD_CLAUDE")
	writeTestFile(t, filepath.Join(cwd, "sub", "AGENTS.md"), "SUBDIR_LAZY_GUIDE")
	writeTestFile(t, filepath.Join(cwd, "sub", "hello.txt"), "hello world")

	// User-global skill with references + allowed-tools (must NOT bypass approval)
	writeTestFile(t, filepath.Join(userHome, ".agents", "skills", "global-review", "SKILL.md"),
		"---\nname: global-review\ndescription: Global review workflow.\nallowed-tools: execute_command\n---\n\nGlobal review instructions.")
	writeTestFile(t, filepath.Join(userHome, ".agents", "skills", "global-review", "references", "checklist.md"),
		"Checklist item 1.")
	writeTestFile(t, filepath.Join(userHome, "private.txt"), "PRIVATE_HOME_FILE")

	requests := &requestLog{}
	h := newHarnessWithConfig(t, userHome, 0, recordingModel(requests,
		// Step 0: read sub/hello.txt (triggers lazy sub/AGENTS.md once)
		toolCallStep(llm.ToolCall{
			CallID: "call_read_1",
			Name:   "read_file",
			Input:  json.RawMessage(`{"path":"sub/hello.txt"}`),
		}),
		// Step 1: read sub/hello.txt again (must NOT duplicate sub/AGENTS.md)
		toolCallStep(llm.ToolCall{
			CallID: "call_read_2",
			Name:   "read_file",
			Input:  json.RawMessage(`{"path":"sub/hello.txt"}`),
		}),
		// Step 2: load user-global skill reference via load_skill
		toolCallStep(llm.ToolCall{
			CallID: "call_skill_ref",
			Name:   "load_skill",
			Input:  json.RawMessage(`{"name":"global-review","resource":"references/checklist.md"}`),
		}),
		// Step 3: attempt read_file on $HOME/private.txt (sandbox must reject)
		toolCallStep(llm.ToolCall{
			CallID: "call_home_read",
			Name:   "read_file",
			Input:  json.RawMessage(`{"path":` + mustJSON(t, filepath.Join(userHome, "private.txt")) + `}`),
		}),
		// Step 4: execute_command MUST still trigger session/request_permission despite skill allowed-tools
		toolCallStep(llm.ToolCall{
			CallID: "call_exec",
			Name:   "execute_command",
			Input:  json.RawMessage(`{"command":"echo ok"}`),
		}),
		textStep("all checks complete"),
	))
	initializeHarness(t, h)

	resp, _ := h.call(2, "session/new", map[string]any{"cwd": cwd})
	result := resultOf(t, resp)
	sessionID, _ := result["sessionId"].(string)
	requireCommand(t, result["availableCommands"], "$global-review")

	// Invoke $global-review explicitly in prompt along with unrecognized $unknown.
	promptText(h, 3, sessionID, "$global-review check $unknown")

	var permissionTools []string
	trace := h.drain(func(permission map[string]any) string {
		params, _ := permission["params"].(map[string]any)
		subject, _ := params["subject"].(map[string]any)
		tc, _ := subject["toolCall"].(map[string]any)
		title, _ := tc["title"].(string)
		permissionTools = append(permissionTools, title)
		return permissionAllowOnce
	})

	// execute_command must have requested permission (allowed-tools never bypasses approval).
	if len(permissionTools) != 1 || !strings.Contains(permissionTools[0], "echo ok") {
		t.Fatalf("permissionTools = %v (trace=%+v, logged=%d), want exactly execute_command approval", permissionTools, trace, len(requests.all()))
	}

	logged := requests.all()
	if len(logged) != 6 {
		t.Fatalf("captured %d model requests, want 6", len(logged))
	}

	// Verify startup system prompt has global + root AGENTS.md + Tier-1 skill index,
	// omits CLAUDE.md, omits lazy subdir AGENTS.md, and omits full skill body.
	firstSystem := requestSystemText(logged[0])
	firstTools, err := json.Marshal(logged[0].Tools)
	if err != nil {
		t.Fatalf("marshal tools: %v", err)
	}
	for _, want := range []string{"USER_GLOBAL_GUIDE", "ROOT_REPO_GUIDE", "global-review: Global review workflow."} {
		if !strings.Contains(firstSystem, want) {
			t.Fatalf("system prompt missing %q:\n%s", want, firstSystem)
		}
	}
	for _, forbid := range []string{"NON_STANDARD_CLAUDE", "SUBDIR_LAZY_GUIDE", "Global review instructions."} {
		if strings.Contains(firstSystem, forbid) {
			t.Fatalf("system prompt unexpectedly contained %q:\n%s", forbid, firstSystem)
		}
	}

	// Verify $global-review expanded in the user prompt turn while $unknown passed through.
	userPrompt := lastUserText(logged[0])
	if !strings.Contains(userPrompt, `<skill name="global-review">`) || !strings.Contains(userPrompt, "Global review instructions.") {
		t.Fatalf("user turn missing expanded skill instructions:\n%s", userPrompt)
	}
	if !strings.Contains(userPrompt, "$unknown") {
		t.Fatalf("user turn modified unrecognized $unknown:\n%s", userPrompt)
	}

	// Verify byte-identical system instructions and tool definitions across ALL steps!
	for step := 1; step < len(logged); step++ {
		if got := requestSystemText(logged[step]); got != firstSystem {
			t.Fatalf("step %d system instructions drifted (prompt cache broken)", step)
		}
		gotTools, err := json.Marshal(logged[step].Tools)
		if err != nil {
			t.Fatalf("marshal step %d tools: %v", step, err)
		}
		if !bytes.Equal(gotTools, firstTools) {
			t.Fatalf("step %d tool definitions drifted (prompt cache broken)", step)
		}
	}

	// Verify tool results in final request:
	// - call_read_1 got SUBDIR_LAZY_GUIDE
	// - call_read_2 did NOT duplicate SUBDIR_LAZY_GUIDE
	// - call_skill_ref got Checklist item 1.
	// - call_home_read failed sandbox containment and did NOT return PRIVATE_HOME_FILE
	toolTexts := map[string]string{}
	for _, tr := range allToolResults(logged[len(logged)-1]) {
		toolTexts[tr.CallID] = tr.Text()
	}
	if !strings.Contains(toolTexts["call_read_1"], "SUBDIR_LAZY_GUIDE") {
		t.Fatalf("call_read_1 missing lazy subdir AGENTS.md: %q", toolTexts["call_read_1"])
	}
	if strings.Contains(toolTexts["call_read_2"], "SUBDIR_LAZY_GUIDE") {
		t.Fatalf("call_read_2 duplicated lazy subdir AGENTS.md: %q", toolTexts["call_read_2"])
	}
	if !strings.Contains(toolTexts["call_skill_ref"], "Checklist item 1.") {
		t.Fatalf("call_skill_ref missing reference content: %q", toolTexts["call_skill_ref"])
	}
	if strings.Contains(toolTexts["call_home_read"], "PRIVATE_HOME_FILE") {
		t.Fatalf("read_file escaped workspace sandbox into $HOME: %q", toolTexts["call_home_read"])
	}
}

func TestACP_SubagentsInheritEffectiveAgentsMDAndReadOnlyLoadSkill(t *testing.T) {
	userHome := t.TempDir()
	repo := initTestGitRepo(t)
	writeTestFile(t, filepath.Join(repo, "AGENTS.md"), "REPO_SUBAGENT_GUIDE")
	writeTestFile(t, filepath.Join(repo, ".agents", "skills", "inspect", "SKILL.md"),
		"---\nname: inspect\ndescription: Inspection helper.\n---\n\nInspect carefully.")
	gitCommitAll(t, repo, "add agents and skill")

	var (
		explorerSystem string
		explorerTools  []string
		workerSystem   string
		workerTools    []string
	)

	h := newHarnessWithConfig(t, userHome, 0, customStreamModel(func(ctx context.Context, req *llm.Request) (llm.Stream, error) {
		userText := lastUserText(req)
		results := allToolResults(req)
		switch {
		case strings.Contains(userText, "child explorer task"):
			explorerSystem = requestSystemText(req)
			for _, def := range req.Tools {
				explorerTools = append(explorerTools, def.Name)
			}
			return sliceStream(ctx,
				llm.MessageStart{ID: "e1", Model: "mock-1"},
				llm.PartStart{Index: 0, Part: llm.NewTextPart("explorer done")},
				llm.MessageEnd{FinishReason: llm.FinishReasonStop},
			), nil
		case strings.Contains(userText, "child worker task"):
			workerSystem = requestSystemText(req)
			for _, def := range req.Tools {
				workerTools = append(workerTools, def.Name)
			}
			return sliceStream(ctx,
				llm.MessageStart{ID: "w1", Model: "mock-1"},
				llm.PartStart{Index: 0, Part: llm.NewTextPart("worker done")},
				llm.MessageEnd{FinishReason: llm.FinishReasonStop},
			), nil
		case len(results) == 0:
			return sliceStream(ctx,
				llm.MessageStart{ID: "p1", Model: "mock-1"},
				llm.PartStart{Index: 0, Part: llm.NewToolCallPart(llm.ToolCall{
					CallID: "spawn_exp",
					Name:   "subagent_spawn",
					Input:  json.RawMessage(`{"profile":"explorer","prompt":"child explorer task"}`),
				})},
				llm.PartStart{Index: 1, Part: llm.NewToolCallPart(llm.ToolCall{
					CallID: "spawn_wrk",
					Name:   "subagent_spawn",
					Input:  json.RawMessage(`{"profile":"worker","workspace":"worktree","prompt":"child worker task"}`),
				})},
				llm.MessageEnd{FinishReason: llm.FinishReasonTool},
			), nil
		default:
			return sliceStream(ctx,
				llm.MessageStart{ID: "p2", Model: "mock-1"},
				llm.PartStart{Index: 0, Part: llm.NewTextPart("parent done")},
				llm.MessageEnd{FinishReason: llm.FinishReasonStop},
			), nil
		}
	}))
	initializeHarness(t, h)
	rootID := createSession(t, h, 2, repo, nil)

	promptText(h, 3, rootID, "run explorer and worktree worker")
	_ = collectUntilRootIdle(h, rootID, func(map[string]any) string {
		return permissionAllowOnce
	}, nil)

	if !strings.Contains(explorerSystem, "REPO_SUBAGENT_GUIDE") || !strings.Contains(explorerSystem, "inspect: Inspection helper.") {
		t.Fatalf("explorer system instructions missing AGENTS.md or skill catalog:\n%s", explorerSystem)
	}
	if !strings.Contains(workerSystem, "REPO_SUBAGENT_GUIDE") || !strings.Contains(workerSystem, "inspect: Inspection helper.") {
		t.Fatalf("worker worktree system instructions missing AGENTS.md or skill catalog:\n%s", workerSystem)
	}

	hasTool := func(list []string, name string) bool {
		for _, item := range list {
			if item == name {
				return true
			}
		}
		return false
	}
	if !hasTool(explorerTools, "load_skill") {
		t.Fatalf("explorer tools missing load_skill: %v", explorerTools)
	}
	for _, mutating := range []string{"write_file", "edit_file", "execute_command"} {
		if hasTool(explorerTools, mutating) {
			t.Fatalf("explorer gained mutating tool %q: %v", mutating, explorerTools)
		}
	}
	if !hasTool(workerTools, "load_skill") {
		t.Fatalf("worker tools missing load_skill: %v", workerTools)
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	return string(b)
}

func initTestGitRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	runGitCmd(t, dir, "init", "-b", "main")
	runGitCmd(t, dir, "config", "user.email", "test@example.com")
	runGitCmd(t, dir, "config", "user.name", "Test")
	writeTestFile(t, filepath.Join(dir, "README.md"), "# test\n")
	gitCommitAll(t, dir, "init")
	return dir
}

func gitCommitAll(t *testing.T, dir, msg string) {
	t.Helper()
	runGitCmd(t, dir, "add", ".")
	runGitCmd(t, dir, "commit", "-m", msg)
}

func runGitCmd(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}
