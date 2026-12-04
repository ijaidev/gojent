package subagent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	osExec "os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

const defaultWorktreeBranchPrefix = "gojent-subagent/"

var errPartialWorkspaceCleanup = errors.New("partial workspace cleanup")

// GitWorktreeConfig configures GitWorktreeProvider.
type GitWorktreeConfig struct {
	// RepoDir is the path to the base git repository. Required.
	RepoDir string
	// WorktreeRoot is the parent directory where isolated worktrees are created.
	// Defaults to filepath.Join(os.TempDir(), "gojent-worktrees").
	WorktreeRoot string
	// BranchPrefix is prepended to the subagent ID to form temporary branch names.
	// Defaults to "gojent-subagent/".
	BranchPrefix string
}

// GitWorktreeProvider implements WorkspaceProvider using real git worktrees.
type GitWorktreeProvider struct {
	repoDir      string
	worktreeRoot string
	branchPrefix string
}

var _ WorkspaceProvider = (*GitWorktreeProvider)(nil)

// NewGitWorktreeProvider validates cfg and returns a GitWorktreeProvider.
func NewGitWorktreeProvider(cfg GitWorktreeConfig) (*GitWorktreeProvider, error) {
	repo := strings.TrimSpace(cfg.RepoDir)
	if repo == "" {
		return nil, fmt.Errorf("%w: repo directory is required", ErrInvalidInput)
	}
	absRepo, err := filepath.Abs(filepath.Clean(repo))
	if err != nil {
		return nil, fmt.Errorf("subagent: resolve repo directory: %w", err)
	}

	root := strings.TrimSpace(cfg.WorktreeRoot)
	if root == "" {
		root = filepath.Join(os.TempDir(), "gojent-worktrees")
	}
	absRoot, err := filepath.Abs(filepath.Clean(root))
	if err != nil {
		return nil, fmt.Errorf("subagent: resolve worktree root: %w", err)
	}

	prefix := strings.TrimSpace(cfg.BranchPrefix)
	if prefix == "" {
		prefix = defaultWorktreeBranchPrefix
	}
	if strings.HasPrefix(prefix, "-") || strings.HasPrefix(prefix, "/") || strings.Contains(prefix, "..") || strings.ContainsAny(prefix, " \t\r\n") {
		return nil, fmt.Errorf("%w: invalid branch prefix %q", ErrInvalidInput, prefix)
	}

	return &GitWorktreeProvider{
		repoDir:      absRepo,
		worktreeRoot: absRoot,
		branchPrefix: prefix,
	}, nil
}

// Prepare provisions an inherited directory or an isolated git worktree.
func (p *GitWorktreeProvider) Prepare(ctx context.Context, req WorkspaceRequest) (WorkspaceHandle, error) {
	mode := req.Mode
	if mode == "" {
		mode = WorkspaceInherit
	}
	switch mode {
	case WorkspaceInherit:
		resolved, err := filepath.EvalSymlinks(p.repoDir)
		if err != nil {
			return WorkspaceHandle{}, fmt.Errorf("subagent: resolve repo directory: %w", err)
		}
		info, err := os.Stat(resolved)
		if err != nil {
			return WorkspaceHandle{}, fmt.Errorf("subagent: stat repo directory: %w", err)
		}
		if !info.IsDir() {
			return WorkspaceHandle{}, fmt.Errorf("%w: repo path %q is not a directory", ErrInvalidInput, p.repoDir)
		}
		return WorkspaceHandle{
			Mode:         WorkspaceInherit,
			Path:         resolved,
			ResolvedPath: resolved,
			Isolated:     false,
		}, nil

	case WorkspaceWorktree:
		id, err := validateProfileName(req.SubagentID)
		if err != nil {
			return WorkspaceHandle{}, fmt.Errorf("%w: invalid subagent id %q", ErrInvalidInput, req.SubagentID)
		}
		topLevel, err := gitOutput(ctx, p.repoDir, "rev-parse", "--show-toplevel")
		if err != nil {
			return WorkspaceHandle{}, fmt.Errorf("%w: not a git repository: %w", ErrWorktreeUnsupported, err)
		}
		resolvedTop, err := filepath.EvalSymlinks(topLevel)
		if err != nil {
			return WorkspaceHandle{}, fmt.Errorf("subagent: resolve git top-level: %w", err)
		}
		resolvedRepo, err := filepath.EvalSymlinks(p.repoDir)
		if err != nil {
			return WorkspaceHandle{}, fmt.Errorf("subagent: resolve repo directory: %w", err)
		}
		rel, err := filepath.Rel(resolvedTop, resolvedRepo)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return WorkspaceHandle{}, fmt.Errorf("%w: repo directory %q outside git top-level %q", ErrWorktreeUnsupported, resolvedRepo, resolvedTop)
		}
		baseCommit, err := gitOutput(ctx, resolvedTop, "rev-parse", "HEAD")
		if err != nil {
			return WorkspaceHandle{}, fmt.Errorf("%w: resolve HEAD: %w", ErrWorktreeUnsupported, err)
		}

		if err := os.MkdirAll(p.worktreeRoot, 0o755); err != nil {
			return WorkspaceHandle{}, fmt.Errorf("subagent: create worktree root: %w", err)
		}
		resolvedRoot, err := filepath.EvalSymlinks(p.worktreeRoot)
		if err != nil {
			return WorkspaceHandle{}, fmt.Errorf("subagent: resolve worktree root: %w", err)
		}

		wtPath := filepath.Join(resolvedRoot, id)
		branch := p.branchPrefix + id
		_, statErr := os.Stat(wtPath)
		existedBefore := statErr == nil || !errors.Is(statErr, os.ErrNotExist)
		branchExisted, branchCheckErr := branchExists(ctx, resolvedTop, branch)
		if _, err := gitOutput(ctx, resolvedTop, "worktree", "add", "-b", branch, wtPath, baseCommit); err != nil {
			cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), defaultCleanupTimeout)
			defer cancel()
			if !existedBefore {
				_, _ = gitOutput(cleanupCtx, resolvedTop, "worktree", "remove", "--force", wtPath)
				if _, remStatErr := os.Stat(wtPath); remStatErr == nil {
					_ = os.RemoveAll(wtPath)
				}
				_, _ = gitOutput(cleanupCtx, resolvedTop, "worktree", "prune")
			}
			if branchCheckErr == nil && !branchExisted {
				if exists, checkErr := branchExists(cleanupCtx, resolvedTop, branch); checkErr == nil && exists {
					_, _ = gitOutput(cleanupCtx, resolvedTop, "branch", "-D", "--", branch)
				}
			}
			return WorkspaceHandle{}, fmt.Errorf("subagent: create git worktree: %w", err)
		}

		rollbackWorktree := func(path string, baseErr error) error {
			cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), defaultCleanupTimeout)
			defer cancel()
			var errs []error
			if _, rmErr := gitOutput(cleanupCtx, resolvedTop, "worktree", "remove", "--force", path); rmErr != nil {
				errs = append(errs, fmt.Errorf("remove worktree %q: %w", path, rmErr))
			}
			_, _ = gitOutput(cleanupCtx, resolvedTop, "worktree", "prune")
			if exists, brCheckErr := branchExists(cleanupCtx, resolvedTop, branch); brCheckErr != nil {
				errs = append(errs, fmt.Errorf("check branch %q: %w", branch, brCheckErr))
			} else if exists {
				if _, brErr := gitOutput(cleanupCtx, resolvedTop, "branch", "-D", "--", branch); brErr != nil {
					errs = append(errs, fmt.Errorf("delete branch %q: %w", branch, brErr))
				}
			}
			if len(errs) > 0 {
				return errors.Join(baseErr, fmt.Errorf("subagent: rollback worktree %q (branch %q): %w", path, branch, errors.Join(errs...)))
			}
			return baseErr
		}

		resolvedWT, err := filepath.EvalSymlinks(wtPath)
		if err != nil {
			return WorkspaceHandle{}, rollbackWorktree(wtPath, fmt.Errorf("subagent: resolve worktree path: %w", err))
		}

		scopedPath := resolvedWT
		if rel != "." && rel != "" {
			candidate := filepath.Join(resolvedWT, rel)
			info, statErr := os.Stat(candidate)
			if statErr != nil || !info.IsDir() {
				if statErr != nil {
					return WorkspaceHandle{}, rollbackWorktree(resolvedWT, fmt.Errorf("%w: worktree missing subdirectory %q: %w", ErrInvalidInput, rel, statErr))
				}
				return WorkspaceHandle{}, rollbackWorktree(resolvedWT, fmt.Errorf("%w: worktree path %q is not a directory", ErrInvalidInput, rel))
			}
			resolvedCandidate, evalErr := filepath.EvalSymlinks(candidate)
			if evalErr != nil {
				return WorkspaceHandle{}, rollbackWorktree(resolvedWT, fmt.Errorf("subagent: resolve worktree subdirectory: %w", evalErr))
			}
			relCheck, relErr := filepath.Rel(resolvedWT, resolvedCandidate)
			if relErr != nil || relCheck == ".." || strings.HasPrefix(relCheck, ".."+string(filepath.Separator)) || filepath.IsAbs(relCheck) {
				return WorkspaceHandle{}, rollbackWorktree(resolvedWT, fmt.Errorf("%w: worktree subdirectory %q escapes worktree %q", ErrInvalidInput, rel, resolvedWT))
			}
			scopedPath = resolvedCandidate
		}

		return WorkspaceHandle{
			Mode:         WorkspaceWorktree,
			Path:         scopedPath,
			ResolvedPath: scopedPath,
			WorktreeRoot: resolvedWT,
			Branch:       branch,
			BaseCommit:   baseCommit,
			Isolated:     true,
		}, nil

	default:
		return WorkspaceHandle{}, fmt.Errorf("%w: unsupported workspace mode %q", ErrWorktreeUnsupported, mode)
	}
}

// Inspect checks a worktree for uncommitted changes and commits ahead of BaseCommit.
func (p *GitWorktreeProvider) Inspect(ctx context.Context, handle WorkspaceHandle) (WorkspaceSummary, error) {
	if !handle.Isolated {
		return WorkspaceSummary{
			Path:    handle.Path,
			Summary: "inherited workspace",
		}, nil
	}

	wtDir := worktreeDir(handle)
	if wtDir == "" {
		return WorkspaceSummary{}, nil
	}
	if _, err := os.Stat(wtDir); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return WorkspaceSummary{
				Path:       wtDir,
				Branch:     handle.Branch,
				BaseCommit: handle.BaseCommit,
				Summary:    "missing",
			}, nil
		}
		return WorkspaceSummary{}, fmt.Errorf("subagent: stat worktree: %w", err)
	}

	statusRaw, err := gitOutputRaw(ctx, wtDir, "status", "--porcelain", "-z", "--untracked-files=all")
	if err != nil {
		return WorkspaceSummary{}, fmt.Errorf("subagent: inspect worktree status: %w", err)
	}
	dirtyFiles := parsePorcelainFiles(statusRaw)
	dirty := len(dirtyFiles) > 0

	commitsAhead := 0
	var committedFiles []string
	if handle.BaseCommit != "" {
		revRange := handle.BaseCommit + "..HEAD"
		countStr, err := gitOutput(ctx, wtDir, "rev-list", "--count", revRange, "--")
		if err != nil {
			return WorkspaceSummary{}, fmt.Errorf("subagent: inspect worktree commits: %w", err)
		}
		n, err := strconv.Atoi(countStr)
		if err != nil {
			return WorkspaceSummary{}, fmt.Errorf("subagent: parse commit count %q: %w", countStr, err)
		}
		commitsAhead = n
		if commitsAhead > 0 {
			diffRaw, err := gitOutputRaw(ctx, wtDir, "diff", "--name-only", "-z", revRange, "--")
			if err != nil {
				return WorkspaceSummary{}, fmt.Errorf("subagent: inspect worktree diff: %w", err)
			}
			committedFiles = parseNulPaths(diffRaw)
		}
	}

	changed := mergeUniqueStrings(committedFiles, dirtyFiles)
	summary := formatWorkspaceSummary(dirty, len(dirtyFiles), commitsAhead)
	return WorkspaceSummary{
		Path:         wtDir,
		Branch:       handle.Branch,
		BaseCommit:   handle.BaseCommit,
		Dirty:        dirty,
		CommitsAhead: commitsAhead,
		ChangedFiles: changed,
		Summary:      summary,
	}, nil
}

// Cleanup removes an isolated worktree and its temporary branch.
func (p *GitWorktreeProvider) Cleanup(ctx context.Context, handle WorkspaceHandle) error {
	if !handle.Isolated {
		return nil
	}
	topLevel, err := gitOutput(ctx, p.repoDir, "rev-parse", "--show-toplevel")
	if err != nil {
		topLevel = p.repoDir
	}

	wtDir := worktreeDir(handle)
	wtRemovedOrMissing := false
	if wtDir != "" {
		if _, statErr := os.Stat(wtDir); statErr == nil {
			before := captureWorktreeState(ctx, wtDir)
			if _, err := gitOutput(ctx, topLevel, "worktree", "remove", "--force", wtDir); err != nil {
				if worktreeMutatedAfterRemoveFailure(ctx, wtDir, before) {
					return fmt.Errorf("subagent: remove git worktree (%w): %w", errPartialWorkspaceCleanup, err)
				}
				return fmt.Errorf("subagent: remove git worktree: %w", err)
			}
			wtRemovedOrMissing = true
		} else if !errors.Is(statErr, os.ErrNotExist) {
			return fmt.Errorf("subagent: stat worktree for cleanup: %w", statErr)
		} else {
			wtRemovedOrMissing = true
		}
		_, _ = gitOutput(ctx, topLevel, "worktree", "prune")
	}

	if handle.Branch != "" {
		exists, err := branchExists(ctx, topLevel, handle.Branch)
		if err != nil {
			if wtRemovedOrMissing {
				return fmt.Errorf("subagent: check worktree branch (%w): %w", errPartialWorkspaceCleanup, err)
			}
			return fmt.Errorf("subagent: check worktree branch: %w", err)
		}
		if exists {
			if _, err := gitOutput(ctx, topLevel, "branch", "-D", "--", handle.Branch); err != nil {
				if wtRemovedOrMissing {
					return fmt.Errorf("subagent: delete worktree branch (%w): %w", errPartialWorkspaceCleanup, err)
				}
				return fmt.Errorf("subagent: delete worktree branch: %w", err)
			}
		}
	}
	return nil
}

func worktreeDir(handle WorkspaceHandle) string {
	if handle.WorktreeRoot != "" {
		return handle.WorktreeRoot
	}
	if handle.ResolvedPath != "" {
		return handle.ResolvedPath
	}
	return handle.Path
}

type worktreePreRemoveState struct {
	gitEntryExists bool
	entries        []string
	entriesErr     error
	status         string
	statusErr      error
}

func captureWorktreeState(ctx context.Context, wtDir string) worktreePreRemoveState {
	_, gitErr := os.Lstat(filepath.Join(wtDir, ".git"))
	entries, entriesErr := readSortedDirNames(wtDir)
	status, statusErr := gitOutputRaw(ctx, wtDir, "status", "--porcelain", "-z", "--untracked-files=all")
	return worktreePreRemoveState{
		gitEntryExists: gitErr == nil,
		entries:        entries,
		entriesErr:     entriesErr,
		status:         status,
		statusErr:      statusErr,
	}
}

func worktreeMutatedAfterRemoveFailure(ctx context.Context, wtDir string, before worktreePreRemoveState) bool {
	if _, missingErr := os.Stat(wtDir); errors.Is(missingErr, os.ErrNotExist) {
		return true
	}
	if before.gitEntryExists {
		if _, gitErr := os.Lstat(filepath.Join(wtDir, ".git")); errors.Is(gitErr, os.ErrNotExist) {
			return true
		}
	}
	entriesAfter, entriesAfterErr := readSortedDirNames(wtDir)
	if before.entriesErr != nil || entriesAfterErr != nil || !slices.Equal(before.entries, entriesAfter) {
		return true
	}
	if before.statusErr == nil {
		checkCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), defaultCleanupTimeout)
		defer cancel()
		statusAfter, statusAfterErr := gitOutputRaw(checkCtx, wtDir, "status", "--porcelain", "-z", "--untracked-files=all")
		if statusAfterErr != nil || statusAfter != before.status {
			return true
		}
	}
	return false
}

func readSortedDirNames(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	names := make([]string, len(entries))
	for i, entry := range entries {
		names[i] = entry.Name()
	}
	slices.Sort(names)
	return names, nil
}

func branchExists(ctx context.Context, repoDir, branch string) (bool, error) {
	cmd := osExec.CommandContext(ctx, "git", "-C", repoDir, "show-ref", "--verify", "--quiet", "refs/heads/"+branch)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err == nil {
		return true, nil
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return false, ctxErr
	}
	var exitErr *osExec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 && stderr.Len() == 0 {
		return false, nil
	}
	errMsg := strings.TrimSpace(stderr.String())
	if errMsg != "" {
		return false, fmt.Errorf("git show-ref: %w: %s", err, errMsg)
	}
	return false, fmt.Errorf("git show-ref: %w", err)
}

func gitOutput(ctx context.Context, dir string, args ...string) (string, error) {
	raw, err := gitOutputRaw(ctx, dir, args...)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(raw), nil
}

func gitOutputRaw(ctx context.Context, dir string, args ...string) (string, error) {
	fullArgs := make([]string, 0, len(args)+2)
	fullArgs = append(fullArgs, "-C", dir)
	fullArgs = append(fullArgs, args...)
	cmd := osExec.CommandContext(ctx, "git", fullArgs...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		errMsg := strings.TrimSpace(stderr.String())
		if errMsg != "" {
			return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, errMsg)
		}
		return "", fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	return stdout.String(), nil
}

func parsePorcelainFiles(raw string) []string {
	if raw == "" {
		return nil
	}
	parts := strings.Split(raw, "\x00")
	var files []string
	for i := 0; i < len(parts); i++ {
		entry := parts[i]
		if len(entry) < 4 {
			continue
		}
		x, y := entry[0], entry[1]
		path := entry[3:]
		if path != "" {
			files = append(files, path)
		}
		if x == 'R' || x == 'C' || y == 'R' || y == 'C' {
			i++
		}
	}
	return files
}

func parseNulPaths(raw string) []string {
	if raw == "" {
		return nil
	}
	parts := strings.Split(raw, "\x00")
	var files []string
	for _, part := range parts {
		if part != "" {
			files = append(files, part)
		}
	}
	return files
}

func mergeUniqueStrings(a, b []string) []string {
	if len(a) == 0 && len(b) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(a)+len(b))
	out := make([]string, 0, len(a)+len(b))
	for _, item := range a {
		if _, ok := seen[item]; ok {
			continue
		}
		seen[item] = struct{}{}
		out = append(out, item)
	}
	for _, item := range b {
		if _, ok := seen[item]; ok {
			continue
		}
		seen[item] = struct{}{}
		out = append(out, item)
	}
	return out
}

func formatWorkspaceSummary(dirty bool, dirtyCount, commitsAhead int) string {
	switch {
	case !dirty && commitsAhead == 0:
		return "clean"
	case dirty && commitsAhead > 0:
		return fmt.Sprintf("%d commit(s) ahead, %d dirty file(s)", commitsAhead, dirtyCount)
	case commitsAhead > 0:
		return fmt.Sprintf("%d commit(s) ahead", commitsAhead)
	default:
		return fmt.Sprintf("%d dirty file(s)", dirtyCount)
	}
}
