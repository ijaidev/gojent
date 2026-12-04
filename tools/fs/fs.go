// Package fs provides readymade filesystem tools for reading, writing, editing, and listing files.
package fs

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/ijaidev/gojent/core/tool"
)

// Config configures filesystem tools, optionally sandboxing operations to
// BaseDir and any AdditionalDirs.
type Config struct {
	// BaseDir is the primary root. Relative input paths resolve against it.
	BaseDir string
	// AdditionalDirs are extra roots allowed alongside BaseDir. Relative
	// allowed paths resolve against the process working directory.
	AdditionalDirs []string
}

// maxScanLineBytes caps a single line read by read_file. bufio.Scanner's 64KB
// default rejects legitimate files with long lines (minified JSON, logs), so
// raise the limit while keeping a bound on memory use.
const maxScanLineBytes = 10 * 1024 * 1024

// maxSymlinkDepth matches the kernel limit for symlink traversal.
const maxSymlinkDepth = 40

// validateConfig rejects containment roots that cannot be trusted. An empty
// BaseDir means "no primary root", but blank entries inside AdditionalDirs
// would otherwise be dropped and could silently disable containment.
func validateConfig(cfg Config) error {
	if cfg.BaseDir != "" && strings.TrimSpace(cfg.BaseDir) == "" {
		return errors.New("fs: base directory cannot be blank")
	}
	for i, dir := range cfg.AdditionalDirs {
		if strings.TrimSpace(dir) == "" {
			return fmt.Errorf("fs: additional directory %d cannot be blank", i)
		}
	}
	return nil
}

// captureConfig validates and copies the caller's configuration. AdditionalDirs
// is cloned so later caller mutations cannot widen the sandbox.
func captureConfig(cfg ...Config) (Config, error) {
	var config Config
	if len(cfg) > 0 {
		config = cfg[0]
	}
	if err := validateConfig(config); err != nil {
		return Config{}, err
	}
	config.AdditionalDirs = slices.Clone(config.AdditionalDirs)
	return config, nil
}

// configuredRoots returns the cleaned absolute roots in containment order.
// Duplicate entries are dropped.
func configuredRoots(cfg Config) ([]string, error) {
	if err := validateConfig(cfg); err != nil {
		return nil, err
	}

	dirs := make([]string, 0, 1+len(cfg.AdditionalDirs))
	if cfg.BaseDir != "" {
		dirs = append(dirs, cfg.BaseDir)
	}
	dirs = append(dirs, cfg.AdditionalDirs...)

	roots := make([]string, 0, len(dirs))
	seen := make(map[string]struct{}, len(dirs))
	for _, dir := range dirs {
		abs, err := filepath.Abs(filepath.Clean(dir))
		if err != nil {
			return nil, fmt.Errorf("fs: cannot resolve directory %q: %w", dir, err)
		}
		if _, ok := seen[abs]; ok {
			continue
		}
		seen[abs] = struct{}{}
		roots = append(roots, abs)
	}
	return roots, nil
}

// baseRoot returns the cleaned absolute BaseDir, or "" when none is set.
func baseRoot(cfg Config) (string, error) {
	if cfg.BaseDir == "" {
		return "", nil
	}
	abs, err := filepath.Abs(filepath.Clean(cfg.BaseDir))
	if err != nil {
		return "", fmt.Errorf("fs: cannot resolve base directory %q: %w", cfg.BaseDir, err)
	}
	return abs, nil
}

// resolvePath resolves path against BaseDir and enforces containment within
// BaseDir or AdditionalDirs when either is configured. With no roots
// configured it preserves the historical unsandboxed behavior.
func resolvePath(cfg Config, path string) (string, error) {
	cleanPath := filepath.Clean(path)
	roots, err := configuredRoots(cfg)
	if err != nil {
		return "", err
	}
	if len(roots) == 0 {
		return cleanPath, nil
	}

	if !filepath.IsAbs(cleanPath) {
		if cfg.BaseDir != "" {
			base, err := baseRoot(cfg)
			if err != nil {
				return "", err
			}
			cleanPath = filepath.Join(base, cleanPath)
		} else {
			abs, err := filepath.Abs(cleanPath)
			if err != nil {
				return "", fmt.Errorf("fs: cannot resolve path %q: %w", path, err)
			}
			cleanPath = abs
		}
	}

	// Compare fully resolved paths so a symlink inside an allowed root cannot
	// smuggle reads and writes outside it. Components that do not exist yet are
	// allowed because write_file creates them.
	resolvedPath, err := evalSymlinksAllowMissing(cleanPath)
	if err != nil {
		return "", fmt.Errorf("fs: cannot resolve path %q: %w", path, err)
	}
	var rootErrs []error
	for _, root := range roots {
		resolvedRoot, err := evalSymlinksAllowMissing(root)
		if err != nil {
			// An unreadable root must not hide a later accessible root, but it
			// is still reported if no root contains the path.
			rootErrs = append(rootErrs, fmt.Errorf("fs: cannot resolve directory %q: %w", root, err))
			continue
		}
		if isWithin(resolvedRoot, resolvedPath) {
			return cleanPath, nil
		}
	}
	if len(rootErrs) > 0 {
		return "", errors.Join(rootErrs...)
	}
	return "", fmt.Errorf("fs: path %q escapes the allowed directories", path)
}

// isWithin reports whether path is root itself or lies beneath it. Both paths
// must already be cleaned and resolved to the same form.
func isWithin(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

// evalSymlinksAllowMissing resolves every existing component of path, follows
// symlinks whose targets do not exist yet, and re-attaches missing components.
// Resolving dangling symlinks matters for writes: the kernel follows them when
// creating the target, so containment must check where the write will land.
func evalSymlinksAllowMissing(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}

	volume := filepath.VolumeName(abs)
	resolved := volume + string(filepath.Separator)
	remaining := strings.Split(abs[len(volume):], string(filepath.Separator))
	links := 0
	for len(remaining) > 0 {
		component := remaining[0]
		remaining = remaining[1:]
		switch component {
		case "", ".":
			continue
		case "..":
			resolved = filepath.Dir(resolved)
			continue
		}

		next := filepath.Join(resolved, component)
		info, err := os.Lstat(next)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				// Nothing below a missing component can exist. A subsequent ".."
				// cannot traverse back out of a nonexistent directory on POSIX
				// and must not collapse the missing component via filepath.Join.
				for _, part := range remaining {
					if part == ".." {
						return "", fmt.Errorf("%w: %q", fs.ErrNotExist, path)
					}
				}
				return filepath.Join(append([]string{next}, remaining...)...), nil
			}
			return "", err
		}
		if info.Mode()&fs.ModeSymlink == 0 {
			resolved = next
			continue
		}

		links++
		if links > maxSymlinkDepth {
			return "", fmt.Errorf("too many levels of symbolic links resolving %q", path)
		}
		target, err := os.Readlink(next)
		if err != nil {
			return "", err
		}
		if filepath.IsAbs(target) {
			targetVolume := filepath.VolumeName(target)
			resolved = targetVolume + string(filepath.Separator)
			target = target[len(targetVolume):]
		}
		remaining = append(strings.Split(target, string(filepath.Separator)), remaining...)
	}
	return resolved, nil
}

// ReadFileInput defines the parameters for reading a file.
type ReadFileInput struct {
	Path      string `json:"path" description:"Relative or absolute path of the file to read"`
	StartLine int    `json:"start_line,omitempty" description:"Optional 1-based start line number"`
	EndLine   int    `json:"end_line,omitempty" description:"Optional 1-based end line number"`
}

// ReadFileOutput represents the content returned from reading a file.
type ReadFileOutput struct {
	Path       string `json:"path"`
	Content    string `json:"content"`
	TotalLines int    `json:"total_lines"`
}

// NewReadFileTool creates a Tool for reading file contents with optional line range filtering.
func NewReadFileTool(cfg ...Config) (tool.Tool, error) {
	config, err := captureConfig(cfg...)
	if err != nil {
		return nil, err
	}

	return tool.New(tool.Config[ReadFileInput, ReadFileOutput]{
		ID:          "read_file",
		Description: "Read content from a file, optionally specifying start and end line numbers.",
		Annotations: tool.Annotations{
			ReadOnly:   true,
			Idempotent: true,
		},
		Execute: func(_ context.Context, in ReadFileInput) (ReadFileOutput, error) {
			target, err := resolvePath(config, in.Path)
			if err != nil {
				return ReadFileOutput{}, err
			}

			file, err := os.Open(target)
			if err != nil {
				return ReadFileOutput{}, fmt.Errorf("read_file: %w", err)
			}
			defer func() {
				_ = file.Close()
			}()

			scanner := bufio.NewScanner(file)
			scanner.Buffer(make([]byte, 64*1024), maxScanLineBytes)
			var lines []string
			currentLine := 0

			for scanner.Scan() {
				currentLine++
				if in.StartLine > 0 && currentLine < in.StartLine {
					continue
				}
				if in.EndLine > 0 && currentLine > in.EndLine {
					continue
				}
				lines = append(lines, scanner.Text())
			}

			if err := scanner.Err(); err != nil {
				return ReadFileOutput{}, fmt.Errorf("read_file: error reading file: %w", err)
			}

			return ReadFileOutput{
				Path:       in.Path,
				Content:    strings.Join(lines, "\n"),
				TotalLines: currentLine,
			}, nil
		},
	})
}

// WriteFileInput defines the parameters for writing a file.
type WriteFileInput struct {
	Path    string `json:"path" description:"Path of the file to write"`
	Content string `json:"content" description:"Content to write to the file"`
}

// WriteFileOutput represents the outcome of a file write.
type WriteFileOutput struct {
	Path    string `json:"path"`
	Bytes   int    `json:"bytes"`
	Success bool   `json:"success"`
}

// NewWriteFileTool creates a Tool for creating or overwriting a file.
func NewWriteFileTool(cfg ...Config) (tool.Tool, error) {
	config, err := captureConfig(cfg...)
	if err != nil {
		return nil, err
	}

	return tool.New(tool.Config[WriteFileInput, WriteFileOutput]{
		ID:            "write_file",
		Description:   "Create or overwrite a file with the specified content, automatically creating parent directories.",
		ExecutionMode: tool.ExecutionSequential,
		Annotations: tool.Annotations{
			Destructive: true,
		},
		Execute: func(_ context.Context, in WriteFileInput) (WriteFileOutput, error) {
			target, err := resolvePath(config, in.Path)
			if err != nil {
				return WriteFileOutput{}, err
			}

			dir := filepath.Dir(target)
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return WriteFileOutput{}, fmt.Errorf("write_file: cannot create directory: %w", err)
			}

			data := []byte(in.Content)
			if err := os.WriteFile(target, data, 0o644); err != nil {
				return WriteFileOutput{}, fmt.Errorf("write_file: %w", err)
			}

			return WriteFileOutput{
				Path:    in.Path,
				Bytes:   len(data),
				Success: true,
			}, nil
		},
	})
}

// EditFileInput defines parameters for replacing text in an existing file.
type EditFileInput struct {
	Path      string `json:"path" description:"Path of the file to edit"`
	OldString string `json:"old_string" description:"Exact text substring to replace"`
	NewString string `json:"new_string" description:"Replacement text"`
}

// EditFileOutput represents the result of editing a file.
type EditFileOutput struct {
	Path         string `json:"path"`
	Replacements int    `json:"replacements"`
	Success      bool   `json:"success"`
}

// NewEditFileTool creates a Tool for finding and replacing strings within a file.
func NewEditFileTool(cfg ...Config) (tool.Tool, error) {
	config, err := captureConfig(cfg...)
	if err != nil {
		return nil, err
	}

	return tool.New(tool.Config[EditFileInput, EditFileOutput]{
		ID:            "edit_file",
		Description:   "Edit an existing file by replacing occurrences of old_string with new_string.",
		ExecutionMode: tool.ExecutionSequential,
		Annotations: tool.Annotations{
			Destructive: true,
		},
		Execute: func(_ context.Context, in EditFileInput) (EditFileOutput, error) {
			target, err := resolvePath(config, in.Path)
			if err != nil {
				return EditFileOutput{}, err
			}

			data, err := os.ReadFile(target)
			if err != nil {
				return EditFileOutput{}, fmt.Errorf("edit_file: %w", err)
			}

			content := string(data)
			if !strings.Contains(content, in.OldString) {
				return EditFileOutput{}, fmt.Errorf("edit_file: old_string not found in file %q", in.Path)
			}

			count := strings.Count(content, in.OldString)
			newContent := strings.ReplaceAll(content, in.OldString, in.NewString)

			if err := os.WriteFile(target, []byte(newContent), 0o644); err != nil {
				return EditFileOutput{}, fmt.Errorf("edit_file: write failed: %w", err)
			}

			return EditFileOutput{
				Path:         in.Path,
				Replacements: count,
				Success:      true,
			}, nil
		},
	})
}

// FileEntry describes an entry in a directory.
type FileEntry struct {
	Path  string `json:"path"`
	IsDir bool   `json:"is_dir"`
	Size  int64  `json:"size"`
}

// ListFilesInput defines parameters for directory listing.
type ListFilesInput struct {
	Path      string `json:"path,omitempty" description:"Directory path to list (defaults to current directory or base dir)"`
	Recursive bool   `json:"recursive,omitempty" description:"Whether to recursively list all files and subdirectories"`
	MaxFiles  int    `json:"max_files,omitempty" description:"Maximum number of files to return (defaults to 100)"`
}

// ListFilesOutput represents directory entries.
type ListFilesOutput struct {
	Files []FileEntry `json:"files"`
	Total int         `json:"total"`
}

// NewListFilesTool creates a Tool for inspecting files and folders.
func NewListFilesTool(cfg ...Config) (tool.Tool, error) {
	config, err := captureConfig(cfg...)
	if err != nil {
		return nil, err
	}

	return tool.New(tool.Config[ListFilesInput, ListFilesOutput]{
		ID:          "list_files",
		Description: "List files and directories at a path, optionally with recursion.",
		Annotations: tool.Annotations{
			ReadOnly:   true,
			Idempotent: true,
		},
		Execute: func(_ context.Context, in ListFilesInput) (ListFilesOutput, error) {
			path := in.Path
			if path == "" {
				path = "."
			}
			target, err := resolvePath(config, path)
			if err != nil {
				return ListFilesOutput{}, err
			}

			maxFiles := in.MaxFiles
			if maxFiles <= 0 {
				maxFiles = 100
			}

			var entries []FileEntry
			if in.Recursive {
				walkTarget := target
				if resolved, resolveErr := filepath.EvalSymlinks(target); resolveErr == nil {
					walkTarget = resolved
				}
				err = filepath.WalkDir(walkTarget, func(p string, d fs.DirEntry, walkErr error) error {
					if walkErr != nil {
						return walkErr
					}
					if p == walkTarget {
						return nil
					}
					if len(entries) >= maxFiles {
						return fs.SkipAll
					}
					rel, relErr := filepath.Rel(walkTarget, p)
					if relErr != nil {
						rel = p
					}
					info, _ := d.Info()
					size := int64(0)
					if info != nil {
						size = info.Size()
					}
					entries = append(entries, FileEntry{
						Path:  rel,
						IsDir: d.IsDir(),
						Size:  size,
					})
					return nil
				})
			} else {
				dirEntries, readErr := os.ReadDir(target)
				if readErr != nil {
					return ListFilesOutput{}, fmt.Errorf("list_files: %w", readErr)
				}
				for _, d := range dirEntries {
					if len(entries) >= maxFiles {
						break
					}
					info, _ := d.Info()
					size := int64(0)
					if info != nil {
						size = info.Size()
					}
					entries = append(entries, FileEntry{
						Path:  d.Name(),
						IsDir: d.IsDir(),
						Size:  size,
					})
				}
			}

			if err != nil && !errors.Is(err, fs.SkipAll) {
				return ListFilesOutput{}, fmt.Errorf("list_files: %w", err)
			}

			return ListFilesOutput{
				Files: entries,
				Total: len(entries),
			}, nil
		},
	})
}
