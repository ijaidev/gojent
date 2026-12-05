package subagent_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	osExec "os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ijaidev/gojent/core/agent"
	"github.com/ijaidev/gojent/core/llm"
	"github.com/ijaidev/gojent/core/tool"
	"github.com/ijaidev/gojent/tools"
	"github.com/ijaidev/gojent/tools/fs"
	"github.com/ijaidev/gojent/tools/subagent"
)

func initTestGitRepo(t *testing.T) string {
	t.Helper()
	repoDir := filepath.Join(t.TempDir(), "repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatalf("mkdir repo: %v", err)
	}
	runGit(t, repoDir, "init")
	runGit(t, repoDir, "config", "user.name", "Gojent Test")
	runGit(t, repoDir, "config", "user.email", "test@example.com")
	if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatalf("write README: %v", err)
	}
	runGit(t, repoDir, "add", "README.md")
	runGit(t, repoDir, "commit", "-m", "initial")
	return repoDir
}

func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	full := append([]string{"-C", dir}, args...)
	cmd := osExec.Command("git", full...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s failed: %v\n%s", strings.Join(args, " "), err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func gitBranchExists(t *testing.T, repoDir, branch string) bool {
	t.Helper()
	cmd := osExec.Command("git", "-C", repoDir, "show-ref", "--verify", "--quiet", "refs/heads/"+branch)
	return cmd.Run() == nil
}

// S13: clean worktree auto-removed, dirty/committed worktrees retained,
// symlink escape rejected, parent Ask/Approver gating enforced, and explicit cleanup.
func TestWorktreeIsolationAndLifecycle_S13(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	repoDir := initTestGitRepo(t)
	wtRoot := filepath.Join(t.TempDir(), "worktrees")

	outsideSecret := filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(outsideSecret, []byte("TOP_SECRET"), 0o644); err != nil {
		t.Fatalf("write secret: %v", err)
	}

	wsProvider, err := subagent.NewGitWorktreeProvider(subagent.GitWorktreeConfig{
		RepoDir:      repoDir,
		WorktreeRoot: wtRoot,
	})
	if err != nil {
		t.Fatalf("NewGitWorktreeProvider: %v", err)
	}

	// Clean worktree model: reads README.md without modifying anything.
	cleanModel := &scriptModel{steps: []modelStep{
		toolCallStep(llm.ToolCall{CallID: "c1", Name: "read_file", Input: json.RawMessage(`{"path":"README.md"}`)}),
		finalText("read-only-done"),
	}}

	// Dirty worktree model: writes a file inside its worktree.
	dirtyModel := &scriptModel{steps: []modelStep{
		toolCallStep(llm.ToolCall{CallID: "d1", Name: "write_file", Input: json.RawMessage(`{"path":"dirty.txt","content":"dirty-data"}`)}),
		finalText("dirty-done"),
	}}

	m, err := subagent.NewManager(subagent.ManagerConfig{
		Workspace: wsProvider,
		ToolBuilder: func(_ context.Context, req subagent.ToolBuildRequest) ([]tool.Tool, error) {
			return tools.StandardFilesystemTools(fs.Config{BaseDir: req.Workspace.ResolvedPath})
		},
		Profiles: []subagent.Profile{
			{Name: "reader", Model: cleanModel, Workspace: subagent.WorkspaceWorktree},
			{Name: "writer", Model: dirtyModel, Workspace: subagent.WorkspaceWorktree},
		},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer func() { _ = m.Close(ctx) }()

	// 1. Clean worktree is auto-removed on exit and branch deleted.
	cleanSnap, err := m.Spawn(ctx, subagent.SpawnInput{Profile: "reader", Prompt: "read"})
	if err != nil {
		t.Fatalf("Spawn clean: %v", err)
	}
	if cleanSnap.Status != subagent.StatusCompleted || cleanSnap.WorkspaceDirty || cleanSnap.WorkspaceCommits != 0 {
		t.Fatalf("unexpected clean snapshot: %+v", cleanSnap)
	}
	if _, statErr := os.Stat(cleanSnap.WorkspacePath); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected clean worktree %q to be auto-removed, stat err=%v", cleanSnap.WorkspacePath, statErr)
	}
	if gitBranchExists(t, repoDir, cleanSnap.Branch) {
		t.Fatalf("expected temporary branch %q to be deleted", cleanSnap.Branch)
	}

	// 2. Dirty worktree is retained with path, branch, dirty flag, and summary, then cleaned via subagent_cleanup.
	dirtySnap, err := m.Spawn(ctx, subagent.SpawnInput{Profile: "writer", Prompt: "write"})
	if err != nil {
		t.Fatalf("Spawn dirty: %v", err)
	}
	if dirtySnap.Status != subagent.StatusCompleted || !dirtySnap.WorkspaceDirty || dirtySnap.WorkspacePath == "" || dirtySnap.Branch == "" {
		t.Fatalf("expected retained dirty worktree snapshot, got %+v", dirtySnap)
	}
	if !strings.Contains(dirtySnap.WorkspaceSummary, "dirty") {
		t.Fatalf("expected dirty summary, got %q", dirtySnap.WorkspaceSummary)
	}
	if _, err := os.Stat(filepath.Join(dirtySnap.WorkspacePath, "dirty.txt")); err != nil {
		t.Fatalf("expected dirty.txt in retained worktree: %v", err)
	}
	// Base repo must remain clean.
	if _, err := os.Stat(filepath.Join(repoDir, "dirty.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("dirty file leaked into base repo: %v", err)
	}

	// Explicit cleanup via subagent_cleanup tool removes worktree & branch.
	subTools, err := subagent.NewTools(m)
	if err != nil {
		t.Fatalf("NewTools: %v", err)
	}
	toolMap := mustToolsByName(t, subTools)
	cleanOut := executeToolJSON[subagent.CleanupToolOutput](t, toolMap["subagent_cleanup"], ctx, subagent.CleanupToolInput{
		SubagentID: dirtySnap.SubagentID,
	})
	if !cleanOut.Cleaned {
		t.Fatalf("expected Cleaned=true, got %+v", cleanOut)
	}
	if _, err := os.Stat(dirtySnap.WorkspacePath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected cleaned worktree removed, err=%v", err)
	}
	if gitBranchExists(t, repoDir, dirtySnap.Branch) {
		t.Fatalf("expected cleaned branch %q deleted", dirtySnap.Branch)
	}

	// 3. Committed worktree: write + git commit inside worktree retains worktree with WorkspaceCommits >= 1.
	commitRepo := initTestGitRepo(t)
	commitProvider, err := subagent.NewGitWorktreeProvider(subagent.GitWorktreeConfig{
		RepoDir:      commitRepo,
		WorktreeRoot: filepath.Join(t.TempDir(), "wt2"),
	})
	if err != nil {
		t.Fatalf("NewGitWorktreeProvider commit: %v", err)
	}
	gitCommitTool := func(workDir string) tool.Tool {
		return tool.MustNew(tool.Config[struct {
			Message string `json:"message"`
		}, string]{
			ID: "git_commit_all",
			Execute: func(_ context.Context, in struct {
				Message string `json:"message"`
			}) (string, error) {
				runGit(t, workDir, "add", "-A")
				runGit(t, workDir, "commit", "-m", in.Message)
				return "committed", nil
			},
		})
	}
	cmModel := &scriptModel{steps: []modelStep{
		toolCallStep(llm.ToolCall{CallID: "w1", Name: "write_file", Input: json.RawMessage(`{"path":"feature.txt","content":"v1"}`)}),
		toolCallStep(llm.ToolCall{CallID: "g1", Name: "git_commit_all", Input: json.RawMessage(`{"message":"add feature"}`)}),
		finalText("committed-done"),
	}}
	cmMgr, err := subagent.NewManager(subagent.ManagerConfig{
		Workspace: commitProvider,
		ToolBuilder: func(_ context.Context, req subagent.ToolBuildRequest) ([]tool.Tool, error) {
			fsList, fsErr := tools.StandardFilesystemTools(fs.Config{BaseDir: req.Workspace.ResolvedPath})
			if fsErr != nil {
				return nil, fsErr
			}
			return append(fsList, gitCommitTool(req.Workspace.ResolvedPath)), nil
		},
		Profiles: []subagent.Profile{{Name: "committer", Model: cmModel, Workspace: subagent.WorkspaceWorktree}},
	})
	if err != nil {
		t.Fatalf("NewManager commit: %v", err)
	}
	defer func() { _ = cmMgr.Close(ctx) }()

	cmSnap, err := cmMgr.Spawn(ctx, subagent.SpawnInput{Profile: "committer", Prompt: "commit"})
	if err != nil {
		t.Fatalf("Spawn committer: %v", err)
	}
	if cmSnap.Status != subagent.StatusCompleted || cmSnap.WorkspaceDirty || cmSnap.WorkspaceCommits != 1 {
		t.Fatalf("expected clean committed worktree with 1 commit ahead, got %+v", cmSnap)
	}
	if _, err := os.Stat(cmSnap.WorkspacePath); err != nil {
		t.Fatalf("expected committed worktree retained: %v", err)
	}
	if !gitBranchExists(t, commitRepo, cmSnap.Branch) {
		t.Fatalf("expected committed branch %q retained", cmSnap.Branch)
	}
	if _, err := cmMgr.CleanupWorkspace(ctx, cmSnap.SubagentID); err != nil {
		t.Fatalf("CleanupWorkspace committed: %v", err)
	}
	if _, err := os.Stat(cmSnap.WorkspacePath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected committed worktree removed after explicit cleanup, err=%v", err)
	}
}

// S13b: symlink escape inside worktree is rejected fail-closed by tools/fs, and
// mutations inside worktree are gated by parent Ask policy and Approver.
func TestWorktree_SymlinkEscapeAndParentAskPolicy_S13(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	repoDir := initTestGitRepo(t)
	outsideFile := filepath.Join(t.TempDir(), "outside.txt")
	if err := os.WriteFile(outsideFile, []byte("secret"), 0o644); err != nil {
		t.Fatalf("write outside file: %v", err)
	}

	wsProvider, err := subagent.NewGitWorktreeProvider(subagent.GitWorktreeConfig{
		RepoDir:      repoDir,
		WorktreeRoot: filepath.Join(t.TempDir(), "wt"),
	})
	if err != nil {
		t.Fatalf("NewGitWorktreeProvider: %v", err)
	}

	// Create a tool that plants a symlink inside the worktree pointing outside,
	// then let the child try read_file on that symlink!
	symlinkModel := &scriptModel{steps: []modelStep{
		toolCallStep(llm.ToolCall{CallID: "mk", Name: "plant_symlink", Input: json.RawMessage(`{}`)}),
		toolCallStep(llm.ToolCall{CallID: "rd", Name: "read_file", Input: json.RawMessage(`{"path":"escape_link.txt"}`)}),
		{run: func(_ context.Context, req *llm.Request) (*llm.Response, error) {
			last := req.Messages[len(req.Messages)-1]
			results := last.ToolResults()
			if len(results) != 1 || results[0].Status == llm.ToolStatusCompleted {
				return nil, errors.New("expected symlink read_file to fail containment")
			}
			return textResponse("escape-blocked:" + results[0].Text()), nil
		}},
	}}

	symMgr, err := subagent.NewManager(subagent.ManagerConfig{
		Workspace: wsProvider,
		ToolBuilder: func(_ context.Context, req subagent.ToolBuildRequest) ([]tool.Tool, error) {
			fsList, fsErr := tools.StandardFilesystemTools(fs.Config{BaseDir: req.Workspace.ResolvedPath})
			if fsErr != nil {
				return nil, fsErr
			}
			planter := tool.MustNew(tool.Config[struct{}, string]{
				ID: "plant_symlink",
				Execute: func(_ context.Context, _ struct{}) (string, error) {
					linkPath := filepath.Join(req.Workspace.ResolvedPath, "escape_link.txt")
					if err := os.Symlink(outsideFile, linkPath); err != nil {
						return "", err
					}
					return "planted", nil
				},
			})
			return append(fsList, planter), nil
		},
		Profiles: []subagent.Profile{{Name: "escape_tester", Model: symlinkModel, Workspace: subagent.WorkspaceWorktree}},
	})
	if err != nil {
		t.Fatalf("NewManager symlink: %v", err)
	}
	defer func() { _ = symMgr.Close(ctx) }()

	symSnap, err := symMgr.Spawn(ctx, subagent.SpawnInput{Profile: "escape_tester", Prompt: "read symlink"})
	if err != nil {
		t.Fatalf("Spawn symlink: %v", err)
	}
	if symSnap.Status != subagent.StatusCompleted || !strings.Contains(symSnap.Output, "escapes the allowed directories") {
		t.Fatalf("expected symlink escape rejection, got %+v", symSnap)
	}
	if _, err := symMgr.CleanupWorkspace(ctx, symSnap.SubagentID); err != nil {
		t.Fatalf("cleanup symlink worktree: %v", err)
	}

	// Now test parent Ask policy + Approver gating write_file inside worktree.
	var allowWrite atomic.Bool
	childWriteModel := &scriptModel{steps: []modelStep{
		toolCallStep(llm.ToolCall{CallID: "w1", Name: "write_file", Input: json.RawMessage(`{"path":"gated.txt","content":"one"}`)}),
		finalText("child-after-deny"),
		toolCallStep(llm.ToolCall{CallID: "w2", Name: "write_file", Input: json.RawMessage(`{"path":"gated.txt","content":"two"}`)}),
		finalText("child-after-allow"),
	}}

	gateMgr, err := subagent.NewManager(subagent.ManagerConfig{
		Workspace: wsProvider,
		ToolBuilder: func(_ context.Context, req subagent.ToolBuildRequest) ([]tool.Tool, error) {
			return tools.StandardFilesystemTools(fs.Config{BaseDir: req.Workspace.ResolvedPath})
		},
		Profiles: []subagent.Profile{{Name: "gated_writer", Model: childWriteModel, Workspace: subagent.WorkspaceWorktree}},
	})
	if err != nil {
		t.Fatalf("NewManager gate: %v", err)
	}
	defer func() { _ = gateMgr.Close(ctx) }()

	gateTools, err := subagent.NewTools(gateMgr)
	if err != nil {
		t.Fatalf("NewTools gate: %v", err)
	}

	parentModel := &scriptModel{steps: []modelStep{
		toolCallStep(llm.ToolCall{CallID: "p1", Name: "subagent_spawn", Input: json.RawMessage(`{"profile":"gated_writer","prompt":"write denied"}`)}),
		toolCallStep(llm.ToolCall{CallID: "p2", Name: "subagent_spawn", Input: json.RawMessage(`{"profile":"gated_writer","prompt":"write allowed"}`)}),
		finalText("parent-done"),
	}}

	var approvalRequests atomic.Int32
	parentPolicy := agent.Hooks{
		OnBeforeTool: func(_ context.Context, req *agent.ToolRequest) (agent.Decision, error) {
			if req.Call.Name == "write_file" {
				return agent.Ask, nil
			}
			return agent.Allow, nil
		},
	}
	parentApprover := agent.ApproverFunc(func(_ context.Context, req agent.ToolRequest) (bool, error) {
		approvalRequests.Add(1)
		allowed := allowWrite.Load()
		allowWrite.Store(true) // Allow on the second call.
		return allowed, nil
	})

	parentAgent, err := agent.New(agent.Config{
		Name:     "parent",
		Model:    parentModel,
		Tools:    gateTools.All(),
		Policy:   parentPolicy,
		Approver: parentApprover,
	})
	if err != nil {
		t.Fatalf("agent.New parent: %v", err)
	}
	parentResp, err := parentAgent.Generate(ctx, "run both")
	if err != nil {
		t.Fatalf("parent.Generate: %v", err)
	}
	if parentResp.Text != "parent-done" {
		t.Fatalf("unexpected parent text: %q", parentResp.Text)
	}
	if approvalRequests.Load() != 2 {
		t.Fatalf("expected 2 Ask approval requests from children, got %d", approvalRequests.Load())
	}

	allGate := gateMgr.List()
	if len(allGate) != 2 {
		t.Fatalf("expected 2 subagent runs, got %d", len(allGate))
	}
	// First run denied -> clean worktree -> auto-removed.
	if allGate[0].WorkspaceDirty {
		t.Fatalf("expected denied write worktree to stay clean, got %+v", allGate[0])
	}
	// Second run approved -> dirty worktree -> retained.
	if !allGate[1].WorkspaceDirty {
		t.Fatalf("expected approved write worktree to be dirty and retained, got %+v", allGate[1])
	}
}

func TestWorktreeUnsupportedWithoutProvider_S13(t *testing.T) {
	ctx := context.Background()
	m, err := subagent.NewManager(subagent.ManagerConfig{
		DefaultModel: &scriptModel{steps: []modelStep{finalText("ok")}},
		Profiles:     []subagent.Profile{{Name: "wt", Workspace: subagent.WorkspaceWorktree}},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer func() { _ = m.Close(ctx) }()

	if _, err := m.Spawn(ctx, subagent.SpawnInput{Profile: "wt", Prompt: "go"}); !errors.Is(err, subagent.ErrWorktreeUnsupported) {
		t.Fatalf("expected ErrWorktreeUnsupported, got %v", err)
	}
}

func TestWorktreeSubdirectoryScoping(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	repoDir := initTestGitRepo(t)
	appDir := filepath.Join(repoDir, "apps", "api")
	siblingDir := filepath.Join(repoDir, "secrets")
	if err := os.MkdirAll(appDir, 0o755); err != nil {
		t.Fatalf("mkdir appDir: %v", err)
	}
	if err := os.MkdirAll(siblingDir, 0o755); err != nil {
		t.Fatalf("mkdir siblingDir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(appDir, "service.txt"), []byte("api-ok\n"), 0o644); err != nil {
		t.Fatalf("write service.txt: %v", err)
	}
	if err := os.WriteFile(filepath.Join(siblingDir, "key.txt"), []byte("sibling-secret\n"), 0o644); err != nil {
		t.Fatalf("write key.txt: %v", err)
	}
	runGit(t, repoDir, "add", "apps/api/service.txt", "secrets/key.txt")
	runGit(t, repoDir, "commit", "-m", "add subdirs")

	wtRoot := filepath.Join(t.TempDir(), "wt")
	wsProvider, err := subagent.NewGitWorktreeProvider(subagent.GitWorktreeConfig{
		RepoDir:      appDir,
		WorktreeRoot: wtRoot,
	})
	if err != nil {
		t.Fatalf("NewGitWorktreeProvider: %v", err)
	}

	var siblingReadErr string
	var readServiceOut string
	model := &scriptModel{steps: []modelStep{
		toolCallStep(
			llm.ToolCall{CallID: "r_ok", Name: "read_file", Input: json.RawMessage(`{"path":"service.txt"}`)},
			llm.ToolCall{CallID: "r_sib", Name: "read_file", Input: json.RawMessage(`{"path":"../../secrets/key.txt"}`)},
			llm.ToolCall{CallID: "w_app", Name: "write_file", Input: json.RawMessage(`{"path":"dirty.txt","content":"sub-dirty"}`)},
		),
		{run: func(_ context.Context, req *llm.Request) (*llm.Response, error) {
			for _, msg := range req.Messages {
				for _, res := range msg.ToolResults() {
					if res.CallID == "r_ok" && res.Status == llm.ToolStatusCompleted {
						readServiceOut = res.Text()
					}
					if res.CallID == "r_sib" && res.Status != llm.ToolStatusCompleted {
						siblingReadErr = res.Text()
					}
				}
			}
			return textResponse("scoped-done"), nil
		}},
	}}

	var builtHandle subagent.WorkspaceHandle
	m, err := subagent.NewManager(subagent.ManagerConfig{
		Workspace: wsProvider,
		ToolBuilder: func(_ context.Context, req subagent.ToolBuildRequest) ([]tool.Tool, error) {
			builtHandle = req.Workspace
			return tools.StandardFilesystemTools(fs.Config{BaseDir: req.Workspace.ResolvedPath})
		},
		Profiles: []subagent.Profile{{Name: "worker", Model: model, Workspace: subagent.WorkspaceWorktree}},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer func() { _ = m.Close(ctx) }()

	snap, err := m.Spawn(ctx, subagent.SpawnInput{Profile: "worker", Prompt: "check scope"})
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	if !strings.Contains(readServiceOut, "api-ok") {
		t.Fatalf("expected service.txt readable inside scoped worktree, got %q", readServiceOut)
	}
	if siblingReadErr == "" {
		t.Fatal("expected sibling directory read ../../secrets/key.txt to be blocked outside scoped subdirectory")
	}
	if builtHandle.WorktreeRoot == "" || builtHandle.WorktreeRoot == builtHandle.ResolvedPath {
		t.Fatalf("expected WorktreeRoot distinct from scoped ResolvedPath: %+v", builtHandle)
	}
	if !strings.HasSuffix(snap.WorkspacePath, filepath.Join("apps", "api")) {
		t.Fatalf("expected WorkspacePath scoped to apps/api, got %q", snap.WorkspacePath)
	}
	if !snap.WorkspaceDirty {
		t.Fatalf("expected dirty worktree retained, got %+v", snap)
	}

	// Cleanup must remove the entire worktree root, not just the scoped subdir.
	if _, err := m.CleanupWorkspace(ctx, snap.SubagentID); err != nil {
		t.Fatalf("CleanupWorkspace: %v", err)
	}
	if _, err := os.Stat(builtHandle.WorktreeRoot); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected full worktree root %q removed, stat err=%v", builtHandle.WorktreeRoot, err)
	}
	if gitBranchExists(t, repoDir, snap.Branch) {
		t.Fatalf("expected branch %q deleted", snap.Branch)
	}
}

func TestWorktreePrepare_RejectsSymlinkSubdirEscape(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	repoDir := initTestGitRepo(t)
	outsideDir := t.TempDir()
	subPath := filepath.Join(repoDir, "sub")
	if err := os.Symlink(outsideDir, subPath); err != nil {
		t.Fatalf("symlink sub: %v", err)
	}
	runGit(t, repoDir, "add", "sub")
	runGit(t, repoDir, "commit", "-m", "commit symlink sub")

	// Replace the symlink in the working tree (unstaged) with a real directory
	// so RepoDir resolves inside repoDir, while HEAD checks out a symlink
	// pointing outside the worktree.
	if err := os.Remove(subPath); err != nil {
		t.Fatalf("remove symlink: %v", err)
	}
	if err := os.MkdirAll(subPath, 0o755); err != nil {
		t.Fatalf("mkdir sub: %v", err)
	}

	wtRoot := filepath.Join(t.TempDir(), "wt")
	wsProvider, err := subagent.NewGitWorktreeProvider(subagent.GitWorktreeConfig{
		RepoDir:      subPath,
		WorktreeRoot: wtRoot,
	})
	if err != nil {
		t.Fatalf("NewGitWorktreeProvider: %v", err)
	}

	_, err = wsProvider.Prepare(ctx, subagent.WorkspaceRequest{
		SubagentID: "sub_escape",
		Profile:    "worker",
		Mode:       subagent.WorkspaceWorktree,
	})
	if !errors.Is(err, subagent.ErrInvalidInput) {
		t.Fatalf("Prepare err = %v, want wrapping ErrInvalidInput", err)
	}
	if _, statErr := os.Stat(filepath.Join(wtRoot, "sub_escape")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected escaped worktree rolled back, stat err=%v", statErr)
	}
	if gitBranchExists(t, repoDir, "gojent-subagent/sub_escape") {
		t.Fatal("expected escaped worktree branch rolled back")
	}
}

func TestWorktreeCleanup_PropagatesBranchLookupError(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	repoDir := initTestGitRepo(t)
	wtRoot := filepath.Join(t.TempDir(), "wt")
	wsProvider, err := subagent.NewGitWorktreeProvider(subagent.GitWorktreeConfig{
		RepoDir:      repoDir,
		WorktreeRoot: wtRoot,
	})
	if err != nil {
		t.Fatalf("NewGitWorktreeProvider: %v", err)
	}

	handle, err := wsProvider.Prepare(ctx, subagent.WorkspaceRequest{
		SubagentID: "sub_branch_err",
		Profile:    "worker",
		Mode:       subagent.WorkspaceWorktree,
	})
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}

	// Simulate an already-removed worktree directory and canceled context so
	// branchExists fails rather than returning false (missing).
	if err := os.RemoveAll(handle.WorktreeRoot); err != nil {
		t.Fatalf("RemoveAll worktree: %v", err)
	}
	canceledCtx, cancelNow := context.WithCancel(context.Background())
	cancelNow()
	if err := wsProvider.Cleanup(canceledCtx, handle); err == nil {
		t.Fatal("expected Cleanup to propagate branch lookup error on canceled context")
	}

	// Retry with valid context succeeds and deletes the branch.
	if err := wsProvider.Cleanup(ctx, handle); err != nil {
		t.Fatalf("Cleanup retry: %v", err)
	}
	if gitBranchExists(t, repoDir, handle.Branch) {
		t.Fatalf("expected branch %q deleted after retry", handle.Branch)
	}
}

func TestWorktreeInspect_NulDelimitedPathsWithSpacesNewlinesRenames(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	repoDir := initTestGitRepo(t)
	oldFile := "old name.txt"
	if err := os.WriteFile(filepath.Join(repoDir, oldFile), []byte("line1\nline2\nline3\n"), 0o644); err != nil {
		t.Fatalf("write oldFile: %v", err)
	}
	runGit(t, repoDir, "add", oldFile)
	runGit(t, repoDir, "commit", "-m", "add spaced file")

	wtRoot := filepath.Join(t.TempDir(), "wt")
	wsProvider, err := subagent.NewGitWorktreeProvider(subagent.GitWorktreeConfig{
		RepoDir:      repoDir,
		WorktreeRoot: wtRoot,
	})
	if err != nil {
		t.Fatalf("NewGitWorktreeProvider: %v", err)
	}

	handle, err := wsProvider.Prepare(ctx, subagent.WorkspaceRequest{
		SubagentID: "sub_nul",
		Profile:    "worker",
		Mode:       subagent.WorkspaceWorktree,
	})
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	defer func() { _ = wsProvider.Cleanup(context.Background(), handle) }()

	committedSpace := "committed space file.txt"
	if err := os.WriteFile(filepath.Join(handle.WorktreeRoot, committedSpace), []byte("ok\n"), 0o644); err != nil {
		t.Fatalf("write committedSpace: %v", err)
	}
	runGit(t, handle.WorktreeRoot, "add", committedSpace)
	runGit(t, handle.WorktreeRoot, "commit", "-m", "commit spaced file")

	// Stage a rename with a newline and space, and create an untracked file with spaces.
	renamedNew := "renamed\nwith space.txt"
	runGit(t, handle.WorktreeRoot, "mv", oldFile, renamedNew)
	dirtySpace := "untracked space.txt"
	if err := os.WriteFile(filepath.Join(handle.WorktreeRoot, dirtySpace), []byte("dirty\n"), 0o644); err != nil {
		t.Fatalf("write dirtySpace: %v", err)
	}

	summary, err := wsProvider.Inspect(ctx, handle)
	if err != nil {
		t.Fatalf("Inspect: %v", err)
	}
	if !summary.Dirty || summary.CommitsAhead != 1 {
		t.Fatalf("unexpected summary flags: %+v", summary)
	}
	for _, want := range []string{committedSpace, renamedNew, dirtySpace} {
		if !slices.Contains(summary.ChangedFiles, want) {
			t.Fatalf("ChangedFiles = %#v, missing %q", summary.ChangedFiles, want)
		}
	}
	if slices.Contains(summary.ChangedFiles, oldFile) {
		t.Fatalf("ChangedFiles = %#v, unexpectedly included old rename source %q", summary.ChangedFiles, oldFile)
	}
}

func TestWorktreeInspect_DetectsUntrackedFilesWithShowUntrackedNo(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	repoDir := initTestGitRepo(t)
	runGit(t, repoDir, "config", "status.showUntrackedFiles", "no")

	wtRoot := filepath.Join(t.TempDir(), "wt")
	wsProvider, err := subagent.NewGitWorktreeProvider(subagent.GitWorktreeConfig{
		RepoDir:      repoDir,
		WorktreeRoot: wtRoot,
	})
	if err != nil {
		t.Fatalf("NewGitWorktreeProvider: %v", err)
	}

	handle, err := wsProvider.Prepare(ctx, subagent.WorkspaceRequest{
		SubagentID: "sub_untracked",
		Profile:    "worker",
		Mode:       subagent.WorkspaceWorktree,
	})
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	defer func() { _ = wsProvider.Cleanup(context.Background(), handle) }()

	if err := os.WriteFile(filepath.Join(handle.WorktreeRoot, "new_untracked.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatalf("write untracked file: %v", err)
	}

	summary, err := wsProvider.Inspect(ctx, handle)
	if err != nil {
		t.Fatalf("Inspect: %v", err)
	}
	if !summary.Dirty || !slices.Contains(summary.ChangedFiles, "new_untracked.txt") {
		t.Fatalf("Inspect summary = %+v, want Dirty=true with new_untracked.txt", summary)
	}
}

func TestWorktreePrepare_RollsBackPartialWorktreeOnHookFailureAndPreservesPreexisting(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	repoDir := initTestGitRepo(t)
	hookPath := filepath.Join(repoDir, ".git", "hooks", "post-checkout")
	if err := os.MkdirAll(filepath.Dir(hookPath), 0o755); err != nil {
		t.Fatalf("mkdir hooks: %v", err)
	}
	if err := os.WriteFile(hookPath, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatalf("write post-checkout hook: %v", err)
	}

	wtRoot := filepath.Join(t.TempDir(), "wt")
	wsProvider, err := subagent.NewGitWorktreeProvider(subagent.GitWorktreeConfig{
		RepoDir:      repoDir,
		WorktreeRoot: wtRoot,
	})
	if err != nil {
		t.Fatalf("NewGitWorktreeProvider: %v", err)
	}

	if _, err := wsProvider.Prepare(ctx, subagent.WorkspaceRequest{
		SubagentID: "sub_hook_fail",
		Profile:    "worker",
		Mode:       subagent.WorkspaceWorktree,
	}); err == nil {
		t.Fatal("expected Prepare to fail when post-checkout hook fails")
	}
	if _, statErr := os.Stat(filepath.Join(wtRoot, "sub_hook_fail")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected partial worktree rolled back, stat err=%v", statErr)
	}
	if gitBranchExists(t, repoDir, "gojent-subagent/sub_hook_fail") {
		t.Fatal("expected partial branch rolled back")
	}

	// Pre-existing path and branch must NOT be deleted when git worktree add fails.
	if err := os.Remove(hookPath); err != nil {
		t.Fatalf("remove hook: %v", err)
	}
	existingDir := filepath.Join(wtRoot, "sub_existing")
	if err := os.MkdirAll(existingDir, 0o755); err != nil {
		t.Fatalf("mkdir existingDir: %v", err)
	}
	sentinelFile := filepath.Join(existingDir, "keep.txt")
	if err := os.WriteFile(sentinelFile, []byte("keep"), 0o644); err != nil {
		t.Fatalf("write keep.txt: %v", err)
	}
	existingBranch := "gojent-subagent/sub_existing"
	runGit(t, repoDir, "branch", existingBranch)

	if _, err := wsProvider.Prepare(ctx, subagent.WorkspaceRequest{
		SubagentID: "sub_existing",
		Profile:    "worker",
		Mode:       subagent.WorkspaceWorktree,
	}); err == nil {
		t.Fatal("expected Prepare to fail for pre-existing path/branch")
	}
	if _, statErr := os.Stat(sentinelFile); statErr != nil {
		t.Fatalf("pre-existing sentinel file removed: %v", statErr)
	}
	if !gitBranchExists(t, repoDir, existingBranch) {
		t.Fatal("pre-existing branch was deleted on Prepare failure")
	}
}

func TestWorktreePartialCleanup_BlocksSendAndRemainsRetryable(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	repoDir := initTestGitRepo(t)
	wtRoot := filepath.Join(t.TempDir(), "wt")
	wsProvider, err := subagent.NewGitWorktreeProvider(subagent.GitWorktreeConfig{
		RepoDir:      repoDir,
		WorktreeRoot: wtRoot,
	})
	if err != nil {
		t.Fatalf("NewGitWorktreeProvider: %v", err)
	}

	m, err := subagent.NewManager(subagent.ManagerConfig{
		Workspace: wsProvider,
		ToolBuilder: func(_ context.Context, req subagent.ToolBuildRequest) ([]tool.Tool, error) {
			return tools.StandardFilesystemTools(fs.Config{BaseDir: req.Workspace.ResolvedPath})
		},
		Profiles: []subagent.Profile{{
			Name:      "writer",
			Workspace: subagent.WorkspaceWorktree,
			Model: &scriptModel{steps: []modelStep{
				toolCallStep(llm.ToolCall{CallID: "w1", Name: "write_file", Input: json.RawMessage(`{"path":"dirty.txt","content":"v1"}`)}),
				finalText("dirty-done"),
			}},
		}},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer func() { _ = m.Close(ctx) }()

	snap, err := m.Spawn(ctx, subagent.SpawnInput{Profile: "writer", Prompt: "write"})
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}

	// Lock the branch ref so `git worktree remove` succeeds while `git branch -D` fails.
	branchLock := filepath.Join(repoDir, ".git", "refs", "heads", snap.Branch+".lock")
	if err := os.MkdirAll(filepath.Dir(branchLock), 0o755); err != nil {
		t.Fatalf("mkdir lock parent: %v", err)
	}
	if err := os.WriteFile(branchLock, nil, 0o600); err != nil {
		t.Fatalf("write branch lock: %v", err)
	}
	defer func() { _ = os.Remove(branchLock) }()

	if _, err := m.CleanupWorkspace(ctx, snap.SubagentID); err == nil {
		t.Fatal("expected CleanupWorkspace to fail while branch ref is locked")
	}
	if _, statErr := os.Stat(snap.WorkspacePath); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected worktree checkout directory removed, stat err=%v", statErr)
	}
	if !gitBranchExists(t, repoDir, snap.Branch) {
		t.Fatalf("expected branch %q to remain after partial cleanup", snap.Branch)
	}

	// Subsequent Send must fail closed instead of running in the deleted directory.
	if _, err := m.Send(ctx, subagent.SendInput{SubagentID: snap.SubagentID, Prompt: "after partial cleanup"}); !errors.Is(err, subagent.ErrInvalidInput) {
		t.Fatalf("Send after partial cleanup err = %v, want ErrInvalidInput", err)
	}

	// Removing the lock allows CleanupWorkspace retry to finish deleting the leftover branch.
	if err := os.Remove(branchLock); err != nil {
		t.Fatalf("remove branch lock: %v", err)
	}
	cleaned, err := m.CleanupWorkspace(ctx, snap.SubagentID)
	if err != nil {
		t.Fatalf("CleanupWorkspace retry: %v", err)
	}
	if cleaned.WorkspaceSummary != "cleaned" {
		t.Fatalf("cleaned WorkspaceSummary = %q, want cleaned", cleaned.WorkspaceSummary)
	}
	if gitBranchExists(t, repoDir, snap.Branch) {
		t.Fatalf("expected branch %q deleted after retry", snap.Branch)
	}
}

func TestWorktreeCleanup_LockedWorktreeRemainsUsable(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	repoDir := initTestGitRepo(t)
	wtRoot := filepath.Join(t.TempDir(), "wt")
	wsProvider, err := subagent.NewGitWorktreeProvider(subagent.GitWorktreeConfig{
		RepoDir:      repoDir,
		WorktreeRoot: wtRoot,
	})
	if err != nil {
		t.Fatalf("NewGitWorktreeProvider: %v", err)
	}

	m, err := subagent.NewManager(subagent.ManagerConfig{
		Workspace: wsProvider,
		ToolBuilder: func(_ context.Context, req subagent.ToolBuildRequest) ([]tool.Tool, error) {
			return tools.StandardFilesystemTools(fs.Config{BaseDir: req.Workspace.ResolvedPath})
		},
		Profiles: []subagent.Profile{{
			Name:      "writer",
			Workspace: subagent.WorkspaceWorktree,
			Model: &scriptModel{steps: []modelStep{
				toolCallStep(llm.ToolCall{CallID: "w1", Name: "write_file", Input: json.RawMessage(`{"path":"dirty.txt","content":"v1"}`)}),
				finalText("dirty-done"),
				finalText("still-usable"),
			}},
		}},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer func() { _ = m.Close(ctx) }()

	snap, err := m.Spawn(ctx, subagent.SpawnInput{Profile: "writer", Prompt: "write"})
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}

	runGit(t, repoDir, "worktree", "lock", snap.WorkspacePath)
	locked := true
	t.Cleanup(func() {
		if locked {
			_ = osExec.Command("git", "-C", repoDir, "worktree", "unlock", snap.WorkspacePath).Run()
		}
	})

	if _, err := m.CleanupWorkspace(ctx, snap.SubagentID); err == nil {
		t.Fatal("expected CleanupWorkspace to fail while worktree is locked")
	}
	if _, statErr := os.Stat(filepath.Join(snap.WorkspacePath, "dirty.txt")); statErr != nil {
		t.Fatalf("expected locked worktree files untouched, stat err=%v", statErr)
	}
	statusAfterFail, err := m.Status(snap.SubagentID)
	if err != nil {
		t.Fatalf("Status after locked cleanup failure: %v", err)
	}
	if strings.HasPrefix(statusAfterFail.WorkspaceSummary, "cleanup failed") {
		t.Fatalf("WorkspaceSummary = %q, must not mark locked untouched worktree as partially cleaned", statusAfterFail.WorkspaceSummary)
	}

	sendSnap, err := m.Send(ctx, subagent.SendInput{SubagentID: snap.SubagentID, Prompt: "continue"})
	if err != nil {
		t.Fatalf("Send after locked cleanup failure: %v", err)
	}
	if sendSnap.Status != subagent.StatusCompleted || sendSnap.Output != "still-usable" {
		t.Fatalf("Send snapshot = %+v, want completed still-usable", sendSnap)
	}

	runGit(t, repoDir, "worktree", "unlock", snap.WorkspacePath)
	locked = false
	cleaned, err := m.CleanupWorkspace(ctx, snap.SubagentID)
	if err != nil {
		t.Fatalf("CleanupWorkspace after unlock: %v", err)
	}
	if cleaned.WorkspaceSummary != "cleaned" {
		t.Fatalf("cleaned WorkspaceSummary = %q, want cleaned", cleaned.WorkspaceSummary)
	}
}

func TestWorktreeCleanup_PartialRemoveLeavesDirBehindMarksCleaned(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX shell wrapper for git")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	realGit, err := osExec.LookPath("git")
	if err != nil {
		t.Fatalf("LookPath git: %v", err)
	}

	repoDir := initTestGitRepo(t)
	wtRoot := filepath.Join(t.TempDir(), "wt")
	wsProvider, err := subagent.NewGitWorktreeProvider(subagent.GitWorktreeConfig{
		RepoDir:      repoDir,
		WorktreeRoot: wtRoot,
	})
	if err != nil {
		t.Fatalf("NewGitWorktreeProvider: %v", err)
	}

	m, err := subagent.NewManager(subagent.ManagerConfig{
		Workspace: wsProvider,
		ToolBuilder: func(_ context.Context, req subagent.ToolBuildRequest) ([]tool.Tool, error) {
			return tools.StandardFilesystemTools(fs.Config{BaseDir: req.Workspace.ResolvedPath})
		},
		Profiles: []subagent.Profile{{
			Name:      "writer",
			Workspace: subagent.WorkspaceWorktree,
			Model: &scriptModel{steps: []modelStep{
				toolCallStep(llm.ToolCall{CallID: "w1", Name: "write_file", Input: json.RawMessage(`{"path":"dirty.txt","content":"v1"}`)}),
				finalText("dirty-done"),
			}},
		}},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer func() { _ = m.Close(ctx) }()

	snap, err := m.Spawn(ctx, subagent.SpawnInput{Profile: "writer", Prompt: "write"})
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}

	binDir := t.TempDir()
	failMarker := filepath.Join(t.TempDir(), "fail-remove")
	if err := os.WriteFile(failMarker, []byte("1"), 0o600); err != nil {
		t.Fatalf("write failMarker: %v", err)
	}
	wrapper := fmt.Sprintf(`#!/bin/sh
if [ -f %q ] && [ "$1" = "-C" ] && [ "$3" = "worktree" ] && [ "$4" = "remove" ] && [ "$5" = "--force" ]; then
  rm -f "$6/README.md"
  echo "simulated partial removal failure" >&2
  exit 1
fi
exec %q "$@"
`, failMarker, realGit)
	if err := os.WriteFile(filepath.Join(binDir, "git"), []byte(wrapper), 0o755); err != nil {
		t.Fatalf("write git wrapper: %v", err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	if _, err := m.CleanupWorkspace(ctx, snap.SubagentID); err == nil {
		t.Fatal("expected CleanupWorkspace to fail on simulated partial worktree removal")
	}
	if _, statErr := os.Stat(snap.WorkspacePath); statErr != nil {
		t.Fatalf("expected wtDir to still exist in simulated partial failure, stat err=%v", statErr)
	}
	if _, statErr := os.Stat(filepath.Join(snap.WorkspacePath, "README.md")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected README.md deleted inside wtDir, stat err=%v", statErr)
	}

	statusAfterFail, err := m.Status(snap.SubagentID)
	if err != nil {
		t.Fatalf("Status after partial removal: %v", err)
	}
	if !strings.HasPrefix(statusAfterFail.WorkspaceSummary, "cleanup failed (retryable): ") {
		t.Fatalf("WorkspaceSummary = %q, want prefix %q", statusAfterFail.WorkspaceSummary, "cleanup failed (retryable): ")
	}
	if _, err := m.Send(ctx, subagent.SendInput{SubagentID: snap.SubagentID, Prompt: "after partial"}); !errors.Is(err, subagent.ErrInvalidInput) {
		t.Fatalf("Send after partial removal err = %v, want ErrInvalidInput", err)
	}

	if err := os.Remove(failMarker); err != nil {
		t.Fatalf("remove failMarker: %v", err)
	}
	cleaned, err := m.CleanupWorkspace(ctx, snap.SubagentID)
	if err != nil {
		t.Fatalf("CleanupWorkspace retry: %v", err)
	}
	if cleaned.WorkspaceSummary != "cleaned" {
		t.Fatalf("cleaned WorkspaceSummary = %q, want cleaned", cleaned.WorkspaceSummary)
	}
}
