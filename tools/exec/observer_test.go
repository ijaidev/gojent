package exec_test

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ijaidev/gojent/tools/exec"
)

type eventRecorder struct {
	mu     sync.Mutex
	events []exec.ProcessEvent
}

func (r *eventRecorder) observe(event exec.ProcessEvent) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, event)
}

func (r *eventRecorder) snapshot() []exec.ProcessEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]exec.ProcessEvent(nil), r.events...)
}

func TestManager_ObserverLifecycleAndOutput(t *testing.T) {
	requirePOSIXShell(t)
	recorder := &eventRecorder{}
	m := newTestManager(t, exec.ManagerConfig{Observer: recorder.observe})
	ctx := context.Background()

	started, err := m.Start(ctx, exec.Spec{
		Command: "printf hello; printf oops >&2; exit 3",
		Kind:    exec.ProcessBackground,
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	finished, still, err := m.Wait(ctx, started.ProcessID, 5*time.Second)
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if still {
		t.Fatal("process is still running")
	}
	if finished.Status != exec.ProcessFailed {
		t.Fatalf("status = %q, want failed", finished.Status)
	}
	if finished.ExitCode == nil || *finished.ExitCode != 3 {
		t.Fatalf("exit code = %v, want 3", finished.ExitCode)
	}

	events := recorder.snapshot()
	if len(events) < 3 {
		t.Fatalf("events = %d, want at least start, output, exit", len(events))
	}
	first := events[0]
	if first.Kind != exec.ProcessEventStart {
		t.Fatalf("first event = %q, want start", first.Kind)
	}
	if first.ProcessID != started.ProcessID {
		t.Fatalf("start process id = %q, want %q", first.ProcessID, started.ProcessID)
	}
	if first.Snapshot == nil || first.Snapshot.Status != exec.ProcessRunning {
		t.Fatalf("start snapshot = %+v, want running", first.Snapshot)
	}
	if first.Snapshot.PID == 0 {
		t.Fatal("start snapshot has no pid")
	}
	last := events[len(events)-1]
	if last.Kind != exec.ProcessEventExit {
		t.Fatalf("last event = %q, want exit", last.Kind)
	}
	if last.ProcessID != started.ProcessID {
		t.Fatalf("exit process id = %q, want %q", last.ProcessID, started.ProcessID)
	}
	if last.Snapshot == nil || last.Snapshot.Status != exec.ProcessFailed {
		t.Fatalf("exit snapshot = %+v, want failed", last.Snapshot)
	}
	if last.Snapshot.ExitCode == nil || *last.Snapshot.ExitCode != 3 {
		t.Fatalf("exit snapshot code = %v, want 3", last.Snapshot.ExitCode)
	}

	var stdout, stderr strings.Builder
	for _, event := range events[1 : len(events)-1] {
		if event.Kind != exec.ProcessEventOutput {
			t.Fatalf("middle event = %q, want output", event.Kind)
		}
		if event.ProcessID != started.ProcessID {
			t.Fatalf("output process id = %q, want %q", event.ProcessID, started.ProcessID)
		}
		switch event.Stream {
		case exec.ProcessStdout:
			stdout.Write(event.Data)
		case exec.ProcessStderr:
			stderr.Write(event.Data)
		default:
			t.Fatalf("output stream = %q", event.Stream)
		}
	}
	if stdout.String() != "hello" {
		t.Fatalf("observed stdout = %q, want hello", stdout.String())
	}
	if stderr.String() != "oops" {
		t.Fatalf("observed stderr = %q, want oops", stderr.String())
	}

	streams, err := m.Streams(started.ProcessID, 1024)
	if err != nil {
		t.Fatalf("Streams: %v", err)
	}
	if !strings.Contains(streams.Stdout, "hello") || !strings.Contains(streams.Stderr, "oops") {
		t.Fatalf("buffered streams = %+v, want hello and oops", streams)
	}
}

func TestManager_ObserverOutputDoesNotAliasBuffers(t *testing.T) {
	requirePOSIXShell(t)
	var mu sync.Mutex
	var observed []byte
	var chunks int
	m := newTestManager(t, exec.ManagerConfig{
		Observer: func(event exec.ProcessEvent) {
			if event.Kind != exec.ProcessEventOutput || event.Stream != exec.ProcessStdout {
				return
			}
			mu.Lock()
			defer mu.Unlock()
			chunks++
			observed = append(observed, event.Data...)
			for i := range event.Data {
				event.Data[i] = 'X'
			}
		},
	})
	ctx := context.Background()

	started, err := m.Start(ctx, exec.Spec{Command: "printf immutable", Kind: exec.ProcessBackground})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if _, still, err := m.Wait(ctx, started.ProcessID, 5*time.Second); err != nil || still {
		t.Fatalf("Wait: still = %v, err = %v", still, err)
	}

	mu.Lock()
	gotChunks := chunks
	gotData := string(observed)
	mu.Unlock()
	if gotChunks == 0 || gotData != "immutable" {
		t.Fatalf("observed %d stdout chunks %q, want immutable", gotChunks, gotData)
	}

	streams, err := m.Streams(started.ProcessID, 1024)
	if err != nil {
		t.Fatalf("Streams: %v", err)
	}
	if strings.Contains(streams.Stdout, "X") || !strings.Contains(streams.Stdout, "immutable") {
		t.Fatalf("stdout = %q, want the original buffer contents", streams.Stdout)
	}
}

func TestManager_SlowStartObserverDoesNotDelayLifetime(t *testing.T) {
	requirePOSIXShell(t)
	m := newTestManager(t, exec.ManagerConfig{
		Observer: func(event exec.ProcessEvent) {
			if event.Kind == exec.ProcessEventStart {
				time.Sleep(150 * time.Millisecond)
			}
		},
	})
	ctx := context.Background()

	started, err := m.Start(ctx, exec.Spec{
		Command:    "sleep 10",
		Kind:       exec.ProcessBackground,
		MaxRuntime: 50 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	finished, still, err := m.Wait(ctx, started.ProcessID, 2*time.Second)
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if still {
		t.Fatal("process survived its lifetime while the start observer was slow")
	}
	if finished.Status != exec.ProcessKilled || finished.StoppedBy != "timeout" {
		t.Fatalf("status = %q, stopped_by = %q, want killed by timeout", finished.Status, finished.StoppedBy)
	}
}

func TestManager_ObserverPanicIsRecovered(t *testing.T) {
	requirePOSIXShell(t)
	m := newTestManager(t, exec.ManagerConfig{
		Observer: func(exec.ProcessEvent) {
			panic("observer panic")
		},
	})
	ctx := context.Background()

	started, err := m.Start(ctx, exec.Spec{
		Command: "printf out; printf err >&2; exit 7",
		Kind:    exec.ProcessBackground,
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	finished, still, err := m.Wait(ctx, started.ProcessID, 5*time.Second)
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if still {
		t.Fatal("process is still running")
	}
	if finished.Status != exec.ProcessFailed || finished.ExitCode == nil || *finished.ExitCode != 7 {
		t.Fatalf("status = %q, exit = %v, want failed 7", finished.Status, finished.ExitCode)
	}
	streams, err := m.Streams(started.ProcessID, 1024)
	if err != nil {
		t.Fatalf("Streams: %v", err)
	}
	if !strings.Contains(streams.Stdout, "out") || !strings.Contains(streams.Stderr, "err") {
		t.Fatalf("streams = %+v, want complete output after observer panic", streams)
	}

	closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := m.Close(closeCtx); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestManager_ObserverPanicCloseWhileRunning(t *testing.T) {
	requirePOSIXShell(t)
	m := newTestManager(t, exec.ManagerConfig{
		Observer: func(exec.ProcessEvent) {
			panic("observer panic")
		},
	})
	started, err := m.Start(context.Background(), exec.Spec{
		Command: "printf tick; sleep 10",
		Kind:    exec.ProcessBackground,
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := m.Close(closeCtx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	finished, err := m.Status(started.ProcessID)
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if finished.Status != exec.ProcessKilled {
		t.Fatalf("status = %q, want killed", finished.Status)
	}
}
