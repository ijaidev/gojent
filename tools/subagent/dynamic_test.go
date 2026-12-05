package subagent_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ijaidev/gojent/core/agent"
	"github.com/ijaidev/gojent/core/llm"
	"github.com/ijaidev/gojent/core/tool"
	"github.com/ijaidev/gojent/tools"
	"github.com/ijaidev/gojent/tools/fs"
	"github.com/ijaidev/gojent/tools/subagent"
)

// S14: capability-attenuated dynamic subagent definition & fail-closed enforcement.
func TestDynamicSubagentDefinition_S14(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// 1. Disabled by default when Dynamic == nil.
	disabledMgr, err := subagent.NewManager(subagent.ManagerConfig{
		DefaultModel: &scriptModel{steps: []modelStep{finalText("ok")}},
	})
	if err != nil {
		t.Fatalf("NewManager disabled: %v", err)
	}
	defer func() { _ = disabledMgr.Close(ctx) }()
	if _, err := disabledMgr.Define(ctx, subagent.DefineInput{Name: "spec", Instructions: "hi"}); !errors.Is(err, subagent.ErrDynamicDisabled) {
		t.Fatalf("expected ErrDynamicDisabled, got %v", err)
	}
	disabledTools, err := subagent.NewTools(disabledMgr)
	if err != nil {
		t.Fatalf("NewTools disabled: %v", err)
	}
	if _, hasDefine := mustToolsByName(t, disabledTools)["subagent_define"]; hasDefine {
		t.Fatal("subagent_define must not be exposed when Dynamic is nil")
	}

	// 2. Dynamic enabled with read-only allowlist ceiling, budget cap, and ceiling policy.
	workDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(workDir, "notes.txt"), []byte("read-only-content"), 0o644); err != nil {
		t.Fatalf("write notes: %v", err)
	}

	readOnlyTools, err := tools.StandardFilesystemTools(fs.Config{BaseDir: workDir})
	if err != nil {
		t.Fatalf("StandardFilesystemTools: %v", err)
	}
	var readFileTool, listFilesTool tool.Tool
	for _, tl := range readOnlyTools {
		switch tl.Spec().Name {
		case "read_file":
			readFileTool = tl
		case "list_files":
			listFilesTool = tl
		}
	}

	dynModel := &scriptModel{steps: []modelStep{
		toolCallStep(llm.ToolCall{CallID: "r1", Name: "read_file", Input: json.RawMessage(`{"path":"notes.txt"}`)}),
		{run: func(_ context.Context, req *llm.Request) (*llm.Response, error) {
			// Ensure disallowed tools were never exposed to the model.
			for _, td := range req.Tools {
				if td.Name == "write_file" || td.Name == "execute_command" {
					return nil, errors.New("disallowed tool exposed to dynamic subagent")
				}
			}
			last := req.Messages[len(req.Messages)-1]
			results := last.ToolResults()
			if len(results) != 1 || !strings.Contains(results[0].Text(), "read-only-content") {
				return nil, errors.New("expected read_file result")
			}
			return textResponse("specialist-report:read-only-content"), nil
		}},
	}}

	var dynamicPolicyObserved bool
	dynPolicy := agent.Hooks{
		OnBeforeTool: func(_ context.Context, _ *agent.ToolRequest) (agent.Decision, error) {
			dynamicPolicyObserved = true
			return agent.Allow, nil
		},
	}

	repoDir := initTestGitRepo(t)
	wsProvider, err := subagent.NewGitWorktreeProvider(subagent.GitWorktreeConfig{
		RepoDir:      repoDir,
		WorktreeRoot: filepath.Join(t.TempDir(), "wt"),
	})
	if err != nil {
		t.Fatalf("NewGitWorktreeProvider: %v", err)
	}

	m, err := subagent.NewManager(subagent.ManagerConfig{
		DefaultModel: dynModel,
		Workspace:    wsProvider,
		Profiles:     []subagent.Profile{{Name: "builtin_worker"}},
		Dynamic: &subagent.DynamicConfig{
			AllowedTools: []tool.Tool{readFileTool, listFilesTool},
			MaxProfiles:  2,
			MaxBudget: agent.Budget{
				MaxSteps:       3,
				MaxToolCalls:   4,
				MaxTotalTokens: 1000,
			},
			AllowWorktree: false,
			AllowNested:   false,
			Policy:        dynPolicy,
		},
	})
	if err != nil {
		t.Fatalf("NewManager dynamic: %v", err)
	}
	defer func() { _ = m.Close(ctx) }()

	ts, err := subagent.NewTools(m)
	if err != nil {
		t.Fatalf("NewTools dynamic: %v", err)
	}
	toolMap := mustToolsByName(t, ts)

	// Defining with disallowed tools fails closed.
	for _, disallowed := range []string{"write_file", "execute_command", "unknown_tool"} {
		_, err := m.Define(ctx, subagent.DefineInput{
			Name:         "bad_" + disallowed,
			Instructions: "bad",
			ToolNames:    []string{"read_file", disallowed},
		})
		if !errors.Is(err, subagent.ErrCapabilityDenied) {
			t.Fatalf("expected ErrCapabilityDenied for %q, got %v", disallowed, err)
		}
	}

	// Defining with disallowed worktree fails closed.
	if _, err := m.Define(ctx, subagent.DefineInput{
		Name:         "bad_wt",
		Instructions: "bad",
		ToolNames:    []string{"read_file"},
		Workspace:    subagent.WorkspaceWorktree,
	}); !errors.Is(err, subagent.ErrCapabilityDenied) {
		t.Fatalf("expected ErrCapabilityDenied for worktree, got %v", err)
	}

	// Defining with disallowed nesting fails closed.
	if _, err := m.Define(ctx, subagent.DefineInput{
		Name:         "bad_nest",
		Instructions: "bad",
		AllowNested:  true,
	}); !errors.Is(err, subagent.ErrCapabilityDenied) {
		t.Fatalf("expected ErrCapabilityDenied for allow_nested, got %v", err)
	}

	// Collision with built-in profile fails with ErrProfileExists.
	if _, err := m.Define(ctx, subagent.DefineInput{
		Name:         "builtin_worker",
		Instructions: "collide",
	}); !errors.Is(err, subagent.ErrProfileExists) {
		t.Fatalf("expected ErrProfileExists on builtin collision, got %v", err)
	}

	// Valid read-only specialist via subagent_define tool; requested MaxSteps=10 gets capped to 3.
	defOut := executeToolJSON[subagent.DefineToolOutput](t, toolMap["subagent_define"], ctx, subagent.DefineToolInput{
		Name:         "reader_spec",
		Description:  "Read-only specialist",
		Instructions: "Only read files",
		Tools:        []string{"read_file"},
		MaxSteps:     10,
	})
	if !defOut.Defined || defOut.MaxSteps != 3 || defOut.Workspace != subagent.WorkspaceInherit {
		t.Fatalf("unexpected DefineToolOutput: %+v", defOut)
	}

	// Trying to escalate to worktree at Spawn time fails closed with ErrCapabilityDenied.
	if _, err := m.Spawn(ctx, subagent.SpawnInput{
		Profile:   "reader_spec",
		Prompt:    "escape",
		Workspace: subagent.WorkspaceWorktree,
	}); !errors.Is(err, subagent.ErrCapabilityDenied) {
		t.Fatalf("expected ErrCapabilityDenied on worktree spawn override, got %v", err)
	}

	// Spawning the read-only dynamic specialist succeeds and triggers Dynamic.Policy.
	spawnSnap := executeToolJSON[subagent.Snapshot](t, toolMap["subagent_spawn"], ctx, subagent.SpawnToolInput{
		Profile: "reader_spec",
		Prompt:  "inspect notes.txt",
	})
	if spawnSnap.Status != subagent.StatusCompleted || spawnSnap.Output != "specialist-report:read-only-content" {
		t.Fatalf("unexpected dynamic spawn snapshot: %+v", spawnSnap)
	}
	if !dynamicPolicyObserved {
		t.Fatal("expected Dynamic.Policy to be invoked during dynamic subagent run")
	}

	// MaxProfiles (2): second succeeds, third fails with ErrProfileLimit.
	if _, err := m.Define(ctx, subagent.DefineInput{Name: "second_spec", Instructions: "ok"}); err != nil {
		t.Fatalf("Define second_spec: %v", err)
	}
	if _, err := m.Define(ctx, subagent.DefineInput{Name: "third_spec", Instructions: "over limit"}); !errors.Is(err, subagent.ErrProfileLimit) {
		t.Fatalf("expected ErrProfileLimit, got %v", err)
	}
}
