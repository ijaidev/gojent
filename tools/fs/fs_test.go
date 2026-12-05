package fs_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ijaidev/gojent/core/tool"
	"github.com/ijaidev/gojent/tools/fs"
)

func TestFSTools_ReadWriteEditList(t *testing.T) {
	tmpDir := t.TempDir()

	writeTool, err := fs.NewWriteFileTool(fs.Config{BaseDir: tmpDir})
	if err != nil {
		t.Fatalf("failed to create write_file tool: %v", err)
	}

	readTool, err := fs.NewReadFileTool(fs.Config{BaseDir: tmpDir})
	if err != nil {
		t.Fatalf("failed to create read_file tool: %v", err)
	}

	editTool, err := fs.NewEditFileTool(fs.Config{BaseDir: tmpDir})
	if err != nil {
		t.Fatalf("failed to create edit_file tool: %v", err)
	}

	listTool, err := fs.NewListFilesTool(fs.Config{BaseDir: tmpDir})
	if err != nil {
		t.Fatalf("failed to create list_files tool: %v", err)
	}

	ctx := context.Background()

	// 1. Write file
	writeInput, _ := json.Marshal(fs.WriteFileInput{
		Path:    "docs/hello.txt",
		Content: "line 1\nline 2\nline 3\nline 4\nline 5",
	})
	resWriteAny, err := writeTool.Execute(ctx, tool.Call{Arguments: writeInput})
	if err != nil {
		t.Fatalf("write_file failed: %v", err)
	}
	resWrite := resWriteAny.Data.(fs.WriteFileOutput)
	if !resWrite.Success || resWrite.Bytes == 0 {
		t.Errorf("unexpected write result: %+v", resWrite)
	}

	// 2. Read full file
	readInput, _ := json.Marshal(fs.ReadFileInput{
		Path: "docs/hello.txt",
	})
	resReadAny, err := readTool.Execute(ctx, tool.Call{Arguments: readInput})
	if err != nil {
		t.Fatalf("read_file failed: %v", err)
	}
	resRead := resReadAny.Data.(fs.ReadFileOutput)
	if resRead.TotalLines != 5 {
		t.Errorf("expected 5 lines, got %d", resRead.TotalLines)
	}

	// 3. Read line range
	readRangeInput, _ := json.Marshal(fs.ReadFileInput{
		Path:      "docs/hello.txt",
		StartLine: 2,
		EndLine:   4,
	})
	resRangeAny, err := readTool.Execute(ctx, tool.Call{Arguments: readRangeInput})
	if err != nil {
		t.Fatalf("read_file range failed: %v", err)
	}
	resRange := resRangeAny.Data.(fs.ReadFileOutput)
	expectedRange := "line 2\nline 3\nline 4"
	if resRange.Content != expectedRange {
		t.Errorf("expected %q, got %q", expectedRange, resRange.Content)
	}

	// 4. Edit file
	editInput, _ := json.Marshal(fs.EditFileInput{
		Path:      "docs/hello.txt",
		OldString: "line 3",
		NewString: "edited line 3",
	})
	resEditAny, err := editTool.Execute(ctx, tool.Call{Arguments: editInput})
	if err != nil {
		t.Fatalf("edit_file failed: %v", err)
	}
	resEdit := resEditAny.Data.(fs.EditFileOutput)
	if resEdit.Replacements != 1 || !resEdit.Success {
		t.Errorf("unexpected edit result: %+v", resEdit)
	}

	// Verify edit
	data, err := os.ReadFile(filepath.Join(tmpDir, "docs", "hello.txt"))
	if err != nil {
		t.Fatalf("failed reading edited file: %v", err)
	}
	if string(data) != "line 1\nline 2\nedited line 3\nline 4\nline 5" {
		t.Errorf("file content after edit incorrect: %s", string(data))
	}

	// 5. List files
	listInput, _ := json.Marshal(fs.ListFilesInput{
		Recursive: true,
	})
	resListAny, err := listTool.Execute(ctx, tool.Call{Arguments: listInput})
	if err != nil {
		t.Fatalf("list_files failed: %v", err)
	}
	resList := resListAny.Data.(fs.ListFilesOutput)
	if resList.Total < 1 {
		t.Errorf("expected at least 1 entry, got %d", resList.Total)
	}
}

func TestFSTools_DirectoryEscapePrevention(t *testing.T) {
	tmpDir := t.TempDir()
	readTool, _ := fs.NewReadFileTool(fs.Config{BaseDir: tmpDir})

	ctx := context.Background()
	escapeInput, _ := json.Marshal(fs.ReadFileInput{
		Path: "../../etc/passwd",
	})
	_, err := readTool.Execute(ctx, tool.Call{Arguments: escapeInput})
	if err == nil {
		t.Error("expected error for escaping base directory, got nil")
	}
}

func TestFSTools_SymlinkEscapePrevention(t *testing.T) {
	baseDir := t.TempDir()
	outsideDir := t.TempDir()

	if err := os.WriteFile(filepath.Join(outsideDir, "secret.txt"), []byte("secret"), 0o644); err != nil {
		t.Fatalf("failed to write outside file: %v", err)
	}

	if err := os.Symlink(outsideDir, filepath.Join(baseDir, "link")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	readTool, err := fs.NewReadFileTool(fs.Config{BaseDir: baseDir})
	if err != nil {
		t.Fatalf("failed to create read_file tool: %v", err)
	}

	input, _ := json.Marshal(fs.ReadFileInput{Path: "link/secret.txt"})
	if _, err := readTool.Execute(context.Background(), tool.Call{Arguments: input}); err == nil {
		t.Error("expected error reading through a symlink outside the base directory, got nil")
	}
}

func TestFSTools_ReadFileLongLines(t *testing.T) {
	tmpDir := t.TempDir()

	longLine := strings.Repeat("x", 128*1024)
	path := filepath.Join(tmpDir, "long.txt")
	if err := os.WriteFile(path, []byte(longLine+"\nshort\n"), 0o644); err != nil {
		t.Fatalf("failed to write test file: %v", err)
	}

	readTool, err := fs.NewReadFileTool(fs.Config{BaseDir: tmpDir})
	if err != nil {
		t.Fatalf("failed to create read_file tool: %v", err)
	}

	input, _ := json.Marshal(fs.ReadFileInput{Path: "long.txt"})
	resAny, err := readTool.Execute(context.Background(), tool.Call{Arguments: input})
	if err != nil {
		t.Fatalf("read_file failed on a long line: %v", err)
	}

	res := resAny.Data.(fs.ReadFileOutput)
	if res.TotalLines != 2 {
		t.Errorf("expected 2 lines, got %d", res.TotalLines)
	}
	if res.Content != longLine+"\nshort" {
		t.Errorf("unexpected content; got %d bytes", len(res.Content))
	}
}

func TestFSTools_ExecutionModes(t *testing.T) {
	cfg := fs.Config{BaseDir: t.TempDir()}

	writeTool, err := fs.NewWriteFileTool(cfg)
	if err != nil {
		t.Fatalf("NewWriteFileTool: %v", err)
	}
	if mode := writeTool.Spec().ExecutionMode; mode != tool.ExecutionSequential {
		t.Fatalf("write_file ExecutionMode = %q, want %q", mode, tool.ExecutionSequential)
	}

	editTool, err := fs.NewEditFileTool(cfg)
	if err != nil {
		t.Fatalf("NewEditFileTool: %v", err)
	}
	if mode := editTool.Spec().ExecutionMode; mode != tool.ExecutionSequential {
		t.Fatalf("edit_file ExecutionMode = %q, want %q", mode, tool.ExecutionSequential)
	}

	readTool, err := fs.NewReadFileTool(cfg)
	if err != nil {
		t.Fatalf("NewReadFileTool: %v", err)
	}
	if mode := readTool.Spec().ExecutionMode; mode != tool.ExecutionParallel {
		t.Fatalf("read_file ExecutionMode = %q, want %q", mode, tool.ExecutionParallel)
	}

	listTool, err := fs.NewListFilesTool(cfg)
	if err != nil {
		t.Fatalf("NewListFilesTool: %v", err)
	}
	if mode := listTool.Spec().ExecutionMode; mode != tool.ExecutionParallel {
		t.Fatalf("list_files ExecutionMode = %q, want %q", mode, tool.ExecutionParallel)
	}
}
