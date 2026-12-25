package exec_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/ijaidev/gojent/core/tool"
	"github.com/ijaidev/gojent/tools/exec"
)

func TestExecuteCommand_Success(t *testing.T) {
	cmdTool, err := exec.NewExecuteCommandTool()
	if err != nil {
		t.Fatalf("failed to create execute tool: %v", err)
	}

	inputBytes, _ := json.Marshal(exec.CommandInput{
		Command: "echo 'hello from gojent'",
	})

	resAny, err := cmdTool.Execute(context.Background(), tool.Call{Arguments: inputBytes})
	if err != nil {
		t.Fatalf("command failed: %v", err)
	}

	res := resAny.Data.(exec.CommandOutput)
	if res.ExitCode != 0 {
		t.Errorf("expected exit code 0, got %d", res.ExitCode)
	}
	if !strings.Contains(res.Stdout, "hello from gojent") {
		t.Errorf("unexpected stdout: %q", res.Stdout)
	}
}

func TestExecuteCommand_Failure(t *testing.T) {
	cmdTool, err := exec.NewExecuteCommandTool()
	if err != nil {
		t.Fatalf("failed to create execute tool: %v", err)
	}

	inputBytes, _ := json.Marshal(exec.CommandInput{
		Command: "nonexistent_command_12345",
	})

	resAny, err := cmdTool.Execute(context.Background(), tool.Call{Arguments: inputBytes})
	if err != nil {
		t.Fatalf("expected non-nil result even on exit failure, got error: %v", err)
	}

	res := resAny.Data.(exec.CommandOutput)
	if res.ExitCode == 0 {
		t.Errorf("expected non-zero exit code for invalid command, got %d", res.ExitCode)
	}
}

func TestExecuteCommand_Timeout(t *testing.T) {
	cmdTool, err := exec.NewExecuteCommandTool(exec.Config{
		DefaultTimeout: 200 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("failed to create execute tool: %v", err)
	}

	inputBytes, _ := json.Marshal(exec.CommandInput{
		Command:        "sleep 2",
		TimeoutSeconds: 1, // Will timeout with 1s sleep vs 2s
	})

	start := time.Now()
	resAny, err := cmdTool.Execute(context.Background(), tool.Call{Arguments: inputBytes})
	duration := time.Since(start)

	if err != nil {
		t.Fatalf("expected timed out CommandOutput, got error: %v", err)
	}

	res := resAny.Data.(exec.CommandOutput)
	if !res.TimedOut {
		t.Errorf("expected TimedOut to be true, got false (duration: %v)", duration)
	}
}

func TestExecuteCommand_TimeoutKillsChildProcesses(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test relies on POSIX shell background jobs")
	}

	cmdTool, err := exec.NewExecuteCommandTool()
	if err != nil {
		t.Fatalf("failed to create execute tool: %v", err)
	}

	// The background sleep inherits the output pipes. Killing only the shell
	// leaves it running and blocks Wait until WaitDelay expires.
	inputBytes, _ := json.Marshal(exec.CommandInput{
		Command:        "sleep 10 & sleep 10",
		TimeoutSeconds: 1,
	})

	start := time.Now()
	resAny, err := cmdTool.Execute(context.Background(), tool.Call{Arguments: inputBytes})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("expected timed out CommandOutput, got error: %v", err)
	}

	res := resAny.Data.(exec.CommandOutput)
	if !res.TimedOut {
		t.Errorf("expected TimedOut to be true after %v", elapsed)
	}
	if elapsed > 4*time.Second {
		t.Errorf("timeout took %v; child processes kept the output pipes open", elapsed)
	}
}

func TestExecuteCommand_AnnotationsAndExecutionMode(t *testing.T) {
	cmdTool, err := exec.NewExecuteCommandTool()
	if err != nil {
		t.Fatalf("NewExecuteCommandTool: %v", err)
	}

	spec := cmdTool.Spec()
	wantAnnotations := tool.Annotations{Destructive: true, OpenWorld: true}
	if spec.Annotations != wantAnnotations {
		t.Errorf("Annotations = %+v, want %+v", spec.Annotations, wantAnnotations)
	}
	if spec.ExecutionMode != tool.ExecutionSequential {
		t.Errorf("ExecutionMode = %q, want %q", spec.ExecutionMode, tool.ExecutionSequential)
	}
}

func pwdCommand() string {
	if runtime.GOOS == "windows" {
		return "cd"
	}
	return "pwd"
}

func runExecuteCommand(t *testing.T, cmdTool tool.Tool, in exec.CommandInput) (exec.CommandOutput, error) {
	t.Helper()
	inputBytes, err := json.Marshal(in)
	if err != nil {
		t.Fatalf("marshal input: %v", err)
	}
	resAny, err := cmdTool.Execute(context.Background(), tool.Call{Arguments: inputBytes})
	if err != nil {
		return exec.CommandOutput{}, err
	}
	res, ok := resAny.Data.(exec.CommandOutput)
	if !ok {
		t.Fatalf("unexpected result data type %T", resAny.Data)
	}
	return res, nil
}

func assertCommandWorkingDir(t *testing.T, cmdTool tool.Tool, workingDir, wantDir string) {
	t.Helper()
	res, err := runExecuteCommand(t, cmdTool, exec.CommandInput{
		Command:    pwdCommand(),
		WorkingDir: workingDir,
	})
	if err != nil {
		t.Fatalf("working_dir=%q failed: %v", workingDir, err)
	}
	if res.ExitCode != 0 {
		t.Fatalf("working_dir=%q exit_code = %d, want 0 (stderr: %q)", workingDir, res.ExitCode, res.Stderr)
	}
	got := resolvedPath(t, strings.TrimSpace(res.Stdout))
	want := resolvedPath(t, wantDir)
	if got != want {
		t.Errorf("working_dir=%q resolved cwd = %q, want %q", workingDir, got, want)
	}
}

func TestExecuteCommand_WorkingDirContainment(t *testing.T) {
	base := t.TempDir()
	outside := t.TempDir()
	sub := filepath.Join(base, "sub")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatalf("mkdir sub: %v", err)
	}

	cmdTool, err := exec.NewExecuteCommandTool(exec.Config{BaseDir: base})
	if err != nil {
		t.Fatalf("NewExecuteCommandTool: %v", err)
	}

	t.Run("default execution inside BaseDir", func(t *testing.T) {
		assertCommandWorkingDir(t, cmdTool, "", base)
	})

	t.Run("allowed relative subdirectory", func(t *testing.T) {
		assertCommandWorkingDir(t, cmdTool, "sub", sub)
	})

	t.Run("allowed absolute subdirectory", func(t *testing.T) {
		assertCommandWorkingDir(t, cmdTool, sub, sub)
	})

	t.Run("rejects absolute path outside BaseDir", func(t *testing.T) {
		_, err := runExecuteCommand(t, cmdTool, exec.CommandInput{
			Command:    pwdCommand(),
			WorkingDir: outside,
		})
		if !errors.Is(err, exec.ErrWorkingDirOutsideBase) {
			t.Fatalf("error = %v, want ErrWorkingDirOutsideBase", err)
		}
	})

	t.Run("rejects relative parent traversal", func(t *testing.T) {
		sep := string(filepath.Separator)
		for _, traversal := range []string{"..", filepath.Join("..", filepath.Base(outside)), "sub" + sep + ".." + sep + ".."} {
			_, err := runExecuteCommand(t, cmdTool, exec.CommandInput{
				Command:    pwdCommand(),
				WorkingDir: traversal,
			})
			if !errors.Is(err, exec.ErrWorkingDirOutsideBase) {
				t.Errorf("working_dir=%q error = %v, want ErrWorkingDirOutsideBase", traversal, err)
			}
		}
	})

	t.Run("rejects escaping symlink inside BaseDir", func(t *testing.T) {
		escapeLink := filepath.Join(base, "escape")
		if err := os.Symlink(outside, escapeLink); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		for _, target := range []string{"escape", escapeLink, filepath.Join("escape", "nested")} {
			_, err := runExecuteCommand(t, cmdTool, exec.CommandInput{
				Command:    pwdCommand(),
				WorkingDir: target,
			})
			if !errors.Is(err, exec.ErrWorkingDirOutsideBase) {
				t.Errorf("working_dir=%q error = %v, want ErrWorkingDirOutsideBase", target, err)
			}
		}
	})

	t.Run("normalizes relative BaseDir at construction", func(t *testing.T) {
		parent := t.TempDir()
		relBase := filepath.Join(parent, "workspace")
		relSub := filepath.Join(relBase, "nested")
		other := t.TempDir()
		if err := os.MkdirAll(relSub, 0o755); err != nil {
			t.Fatalf("mkdir nested: %v", err)
		}

		t.Chdir(parent)
		relTool, err := exec.NewExecuteCommandTool(exec.Config{BaseDir: filepath.Join(".", "workspace")})
		if err != nil {
			t.Fatalf("NewExecuteCommandTool relative BaseDir: %v", err)
		}

		// Move process cwd elsewhere to confirm BaseDir was anchored via filepath.Abs.
		t.Chdir(other)
		assertCommandWorkingDir(t, relTool, "", relBase)
		assertCommandWorkingDir(t, relTool, "nested", relSub)
		if _, err := runExecuteCommand(t, relTool, exec.CommandInput{
			Command:    pwdCommand(),
			WorkingDir: other,
		}); !errors.Is(err, exec.ErrWorkingDirOutsideBase) {
			t.Fatalf("outside dir with relative BaseDir error = %v, want ErrWorkingDirOutsideBase", err)
		}
	})
}

func TestExecuteCommand_UnsandboxedWithoutBaseDir(t *testing.T) {
	cmdTool, err := exec.NewExecuteCommandTool()
	if err != nil {
		t.Fatalf("NewExecuteCommandTool: %v", err)
	}

	target := t.TempDir()
	sub := filepath.Join(target, "child")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatalf("mkdir child: %v", err)
	}

	t.Run("inherits process cwd when working_dir is empty", func(t *testing.T) {
		t.Chdir(target)
		assertCommandWorkingDir(t, cmdTool, "", target)
	})

	t.Run("allows arbitrary absolute working_dir", func(t *testing.T) {
		assertCommandWorkingDir(t, cmdTool, target, target)
	})

	t.Run("allows relative working_dir", func(t *testing.T) {
		t.Chdir(target)
		assertCommandWorkingDir(t, cmdTool, "child", sub)
	})
}
