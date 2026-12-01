package exec_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/ijaidev/gojent/tools/exec"
)

func newTestManager(t *testing.T, cfg exec.ManagerConfig) *exec.Manager {
	t.Helper()
	if cfg.BaseDir == "" {
		cfg.BaseDir = t.TempDir()
	}
	m, err := exec.NewManager(cfg)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = m.Close(ctx)
	})
	return m
}

func requirePOSIXShell(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("test uses POSIX shell commands")
	}
}

func TestManager_ForegroundExit(t *testing.T) {
	requirePOSIXShell(t)
	m := newTestManager(t, exec.ManagerConfig{})
	ctx := context.Background()

	snap, err := m.Start(ctx, exec.Spec{Command: "printf hello"})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	finished, still, err := m.Wait(ctx, snap.ProcessID, 5*time.Second)
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if still {
		t.Fatal("process is still running")
	}
	if finished.Status != exec.ProcessExited {
		t.Fatalf("status = %q, want exited", finished.Status)
	}
	if finished.ExitCode == nil || *finished.ExitCode != 0 {
		t.Fatalf("exit code = %v, want 0", finished.ExitCode)
	}
	streams, err := m.Streams(snap.ProcessID, 1024)
	if err != nil {
		t.Fatalf("Streams: %v", err)
	}
	if !strings.Contains(streams.Stdout, "hello") {
		t.Fatalf("stdout = %q, want hello", streams.Stdout)
	}
}

func TestManager_BackgroundReadAndKill(t *testing.T) {
	requirePOSIXShell(t)
	m := newTestManager(t, exec.ManagerConfig{})
	ctx := context.Background()

	snap, err := m.Start(ctx, exec.Spec{Command: "printf ready; sleep 10", Kind: exec.ProcessBackground})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	chunk, err := m.Tail(ctx, snap.ProcessID, 10, 1024, 2*time.Second)
	if err != nil {
		t.Fatalf("Tail: %v", err)
	}
	if !strings.Contains(chunk.Output, "ready") {
		t.Fatalf("output = %q, want ready", chunk.Output)
	}

	killed, confirmed, err := m.Kill(ctx, snap.ProcessID, exec.SignalTerm, 2*time.Second)
	if err != nil {
		t.Fatalf("Kill: %v", err)
	}
	if !confirmed {
		t.Fatal("kill was not confirmed")
	}
	if killed.Status != exec.ProcessKilled {
		t.Fatalf("status = %q, want killed", killed.Status)
	}
	if killed.StoppedBy != "agent" {
		t.Fatalf("stopped_by = %q, want agent", killed.StoppedBy)
	}
}

func TestManager_Promotion(t *testing.T) {
	requirePOSIXShell(t)
	m := newTestManager(t, exec.ManagerConfig{})
	ctx := context.Background()

	snap, err := m.Start(ctx, exec.Spec{Command: "printf start; sleep 10"})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	_, still, err := m.Wait(ctx, snap.ProcessID, 100*time.Millisecond)
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if !still {
		t.Fatal("expected process to still be running")
	}
	promoted, err := m.Promote(snap.ProcessID)
	if err != nil {
		t.Fatalf("Promote: %v", err)
	}
	if promoted.Kind != exec.ProcessPromoted {
		t.Fatalf("kind = %q, want promoted", promoted.Kind)
	}
	_, _, _ = m.Kill(ctx, snap.ProcessID, exec.SignalKill, 0)
}

func TestManager_ReadCursorWaitsForNewOutput(t *testing.T) {
	requirePOSIXShell(t)
	m := newTestManager(t, exec.ManagerConfig{})
	ctx := context.Background()

	snap, err := m.Start(ctx, exec.Spec{
		Command: "printf one; sleep 1; printf two; sleep 10",
		Kind:    exec.ProcessBackground,
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	first, err := m.Tail(ctx, snap.ProcessID, 10, 1024, 2*time.Second)
	if err != nil {
		t.Fatalf("Tail: %v", err)
	}
	if !strings.Contains(first.Output, "one") {
		t.Fatalf("first output = %q, want one", first.Output)
	}
	next, err := m.Read(ctx, snap.ProcessID, first.NextCursor, 1024, 2*time.Second)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if !strings.Contains(next.Output, "two") {
		t.Fatalf("next output = %q, want two", next.Output)
	}
	_, _, _ = m.Kill(ctx, snap.ProcessID, exec.SignalKill, 0)
}

func TestManager_OutputTruncation(t *testing.T) {
	requirePOSIXShell(t)
	m := newTestManager(t, exec.ManagerConfig{
		BufferBytes:  4096,
		StreamBytes:  1024,
		ExecuteBytes: 1024,
		MaxReadBytes: 1024,
	})
	ctx := context.Background()

	snap, err := m.Start(ctx, exec.Spec{Command: "yes x | head -c 500000"})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	finished, still, err := m.Wait(ctx, snap.ProcessID, 5*time.Second)
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if still {
		t.Fatal("process is still running")
	}
	if finished.Status != exec.ProcessExited {
		t.Fatalf("status = %q, want exited", finished.Status)
	}
	streams, err := m.Streams(snap.ProcessID, 1024)
	if err != nil {
		t.Fatalf("Streams: %v", err)
	}
	if !streams.StdoutTruncated {
		t.Fatal("expected truncated stdout")
	}
	if streams.StdoutOmitted == 0 {
		t.Fatal("expected omitted stdout bytes")
	}
}

func TestManager_ProcessLimit(t *testing.T) {
	requirePOSIXShell(t)
	m := newTestManager(t, exec.ManagerConfig{MaxProcesses: 1})
	ctx := context.Background()

	first, err := m.Start(ctx, exec.Spec{Command: "sleep 10", Kind: exec.ProcessBackground})
	if err != nil {
		t.Fatalf("Start first: %v", err)
	}
	if _, err := m.Start(ctx, exec.Spec{Command: "sleep 10", Kind: exec.ProcessBackground}); !errors.Is(err, exec.ErrProcessLimit) {
		t.Fatalf("second start error = %v, want ErrProcessLimit", err)
	}
	_, _, _ = m.Kill(ctx, first.ProcessID, exec.SignalKill, 0)
}

func TestManager_WorkingDirContainment(t *testing.T) {
	requirePOSIXShell(t)
	base := t.TempDir()
	outside := t.TempDir()
	if err := os.Mkdir(filepath.Join(base, "sub"), 0o755); err != nil {
		t.Fatalf("mkdir sub: %v", err)
	}
	m := newTestManager(t, exec.ManagerConfig{BaseDir: base})
	ctx := context.Background()

	if _, err := m.Start(ctx, exec.Spec{Command: "pwd", WorkingDir: outside}); !errors.Is(err, exec.ErrWorkingDirOutsideBase) {
		t.Fatalf("absolute outside error = %v, want ErrWorkingDirOutsideBase", err)
	}
	if _, err := m.Start(ctx, exec.Spec{Command: "pwd", WorkingDir: ".."}); !errors.Is(err, exec.ErrWorkingDirOutsideBase) {
		t.Fatalf("relative outside error = %v, want ErrWorkingDirOutsideBase", err)
	}
	inside, err := m.Start(ctx, exec.Spec{Command: "pwd", WorkingDir: "sub"})
	if err != nil {
		t.Fatalf("inside start: %v", err)
	}
	_, still, err := m.Wait(ctx, inside.ProcessID, 2*time.Second)
	if err != nil {
		t.Fatalf("inside wait: %v", err)
	}
	if still {
		t.Fatal("inside process is still running")
	}
}

func TestManager_AdditionalWorkingDirs(t *testing.T) {
	requirePOSIXShell(t)
	base := t.TempDir()
	extra := t.TempDir()
	outside := t.TempDir()
	if err := os.Mkdir(filepath.Join(base, "sub"), 0o755); err != nil {
		t.Fatalf("mkdir sub: %v", err)
	}
	if err := os.Symlink(outside, filepath.Join(base, "escape")); err != nil {
		t.Fatalf("symlink escape: %v", err)
	}
	if err := os.Symlink(outside, filepath.Join(extra, "escape")); err != nil {
		t.Fatalf("symlink escape: %v", err)
	}
	if err := os.Symlink(extra, filepath.Join(base, "extra-link")); err != nil {
		t.Fatalf("symlink extra: %v", err)
	}

	m := newTestManager(t, exec.ManagerConfig{
		BaseDir:        base,
		AdditionalDirs: []string{extra},
	})
	ctx := context.Background()

	translated := m.Config()
	translated.AdditionalDirs[0] = outside
	if got := m.Config().AdditionalDirs[0]; got != extra {
		t.Fatalf("Config leaked AdditionalDirs mutation: %q", got)
	}

	for name, workingDir := range map[string]string{
		"base":       base,
		"base sub":   filepath.Join(base, "sub"),
		"additional": extra,
		"base link":  filepath.Join(base, "extra-link"),
	} {
		assertWorkingDir(t, m, workingDir, resolvedPath(t, workingDir), name)
	}

	for name, workingDir := range map[string]string{
		"outside":         outside,
		"relative escape": "..",
		"base symlink":    filepath.Join(base, "escape"),
		"additional link": filepath.Join(extra, "escape"),
	} {
		if _, err := m.Start(ctx, exec.Spec{Command: "pwd", WorkingDir: workingDir}); !errors.Is(err, exec.ErrWorkingDirOutsideBase) {
			t.Fatalf("%s error = %v, want ErrWorkingDirOutsideBase", name, err)
		}
	}
}

func TestManager_AdditionalDirsContainOmittedWorkingDir(t *testing.T) {
	requirePOSIXShell(t)
	extra := t.TempDir()
	outside := t.TempDir()
	m, err := exec.NewManager(exec.ManagerConfig{AdditionalDirs: []string{extra}})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = m.Close(ctx)
	})
	ctx := context.Background()

	t.Chdir(outside)
	if _, err := m.Start(ctx, exec.Spec{Command: "pwd"}); !errors.Is(err, exec.ErrWorkingDirOutsideBase) {
		t.Fatalf("omitted working dir outside roots error = %v, want ErrWorkingDirOutsideBase", err)
	}

	t.Chdir(extra)
	assertWorkingDir(t, m, "", resolvedPath(t, extra), "omitted working dir in root")
}

func TestManager_RejectsBlankAdditionalDirs(t *testing.T) {
	for name, dirs := range map[string][]string{
		"empty":      {""},
		"whitespace": {"   "},
		"mixed":      {t.TempDir(), ""},
	} {
		if _, err := exec.NewManager(exec.ManagerConfig{AdditionalDirs: dirs}); err == nil {
			t.Fatalf("%s: NewManager accepted blank additional dirs", name)
		}
	}
}

func TestManager_UnreadableAdditionalRootDoesNotBlockLaterRoots(t *testing.T) {
	requirePOSIXShell(t)
	parent := t.TempDir()
	unreadable := filepath.Join(parent, "noperm")
	if err := os.MkdirAll(filepath.Join(unreadable, "root"), 0o755); err != nil {
		t.Fatalf("mkdir unreadable root: %v", err)
	}
	if err := os.Chmod(unreadable, 0o000); err != nil {
		t.Fatalf("chmod unreadable root: %v", err)
	}
	t.Cleanup(func() {
		_ = os.Chmod(unreadable, 0o755)
	})
	good := t.TempDir()
	m, err := exec.NewManager(exec.ManagerConfig{
		AdditionalDirs: []string{filepath.Join(unreadable, "root"), good},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = m.Close(ctx)
	})
	assertWorkingDir(t, m, good, resolvedPath(t, good), "later root")
}

func TestManager_AdditionalDirsWithoutBase(t *testing.T) {
	requirePOSIXShell(t)
	extra := t.TempDir()
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(extra, "escape")); err != nil {
		t.Fatalf("symlink escape: %v", err)
	}
	m, err := exec.NewManager(exec.ManagerConfig{AdditionalDirs: []string{extra}})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = m.Close(ctx)
	})
	ctx := context.Background()

	assertWorkingDir(t, m, extra, resolvedPath(t, extra), "additional")

	for name, workingDir := range map[string]string{
		"outside": outside,
		"link":    filepath.Join(extra, "escape"),
	} {
		if _, err := m.Start(ctx, exec.Spec{Command: "pwd", WorkingDir: workingDir}); !errors.Is(err, exec.ErrWorkingDirOutsideBase) {
			t.Fatalf("%s error = %v, want ErrWorkingDirOutsideBase", name, err)
		}
	}
}

func TestManager_NoRootsAllowWorkingDirs(t *testing.T) {
	requirePOSIXShell(t)
	m, err := exec.NewManager(exec.ManagerConfig{})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = m.Close(ctx)
	})
	workingDir := t.TempDir()
	assertWorkingDir(t, m, workingDir, resolvedPath(t, workingDir), "no roots")
}

func resolvedPath(t *testing.T, path string) string {
	t.Helper()
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		t.Fatalf("resolve %q: %v", path, err)
	}
	return resolved
}

func assertWorkingDir(t *testing.T, m *exec.Manager, workingDir, want, name string) {
	t.Helper()
	ctx := context.Background()
	started, err := m.Start(ctx, exec.Spec{Command: "pwd", WorkingDir: workingDir})
	if err != nil {
		t.Fatalf("%s start: %v", name, err)
	}
	finished, still, err := m.Wait(ctx, started.ProcessID, 2*time.Second)
	if err != nil {
		t.Fatalf("%s wait: %v", name, err)
	}
	if still || finished.Status != exec.ProcessExited {
		t.Fatalf("%s status = %q, still = %v, want exited", name, finished.Status, still)
	}
	if finished.WorkingDir != want {
		t.Fatalf("%s working dir = %q, want %q", name, finished.WorkingDir, want)
	}
	streams, err := m.Streams(started.ProcessID, 1024)
	if err != nil {
		t.Fatalf("%s streams: %v", name, err)
	}
	if got := strings.TrimSpace(streams.Stdout); got != want {
		t.Fatalf("%s pwd = %q, want %q", name, got, want)
	}
}

func TestManager_Lifetime(t *testing.T) {
	requirePOSIXShell(t)
	m := newTestManager(t, exec.ManagerConfig{})
	ctx := context.Background()

	snap, err := m.Start(ctx, exec.Spec{
		Command:    "sleep 10",
		Kind:       exec.ProcessBackground,
		MaxRuntime: 100 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	finished, still, err := m.Wait(ctx, snap.ProcessID, 3*time.Second)
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if still {
		t.Fatal("process survived its lifetime cap")
	}
	if finished.Status != exec.ProcessKilled {
		t.Fatalf("status = %q, want killed", finished.Status)
	}
	if finished.StoppedBy != "timeout" {
		t.Fatalf("stopped_by = %q, want timeout", finished.StoppedBy)
	}
}

func TestManager_CloseStopsProcesses(t *testing.T) {
	requirePOSIXShell(t)
	m := newTestManager(t, exec.ManagerConfig{})
	ctx := context.Background()

	snap, err := m.Start(ctx, exec.Spec{Command: "sleep 10", Kind: exec.ProcessBackground})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := m.Close(closeCtx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	finished, err := m.Status(snap.ProcessID)
	if err != nil {
		t.Fatalf("Status after Close: %v", err)
	}
	if finished.Status != exec.ProcessKilled {
		t.Fatalf("status = %q, want killed", finished.Status)
	}
	if finished.StoppedBy != "shutdown" {
		t.Fatalf("stopped_by = %q, want shutdown", finished.StoppedBy)
	}
	if _, err := m.Start(ctx, exec.Spec{Command: "printf nope"}); !errors.Is(err, exec.ErrManagerClosed) {
		t.Fatalf("start after close error = %v, want ErrManagerClosed", err)
	}
}

func TestManager_UnknownProcess(t *testing.T) {
	m := newTestManager(t, exec.ManagerConfig{})
	if _, err := m.Status("proc_missing"); !errors.Is(err, exec.ErrProcessNotFound) {
		t.Fatalf("Status error = %v, want ErrProcessNotFound", err)
	}
}
