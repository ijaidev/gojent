package subagent

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ijaidev/gojent/core/llm"
)

type internalFuncModel struct {
	fn func(ctx context.Context, req *llm.Request) (*llm.Response, error)
}

func (m *internalFuncModel) ModelID() string { return "internal-func" }
func (m *internalFuncModel) Info() llm.Info {
	return llm.Info{Provider: "test", Model: "internal-func"}
}
func (m *internalFuncModel) Generate(ctx context.Context, req *llm.Request) (*llm.Response, error) {
	return m.fn(ctx, req)
}
func (m *internalFuncModel) Stream(ctx context.Context, req *llm.Request) (llm.Stream, error) {
	resp, err := m.fn(ctx, req)
	if err != nil {
		return nil, err
	}
	return llm.NewSliceStream(ctx, []llm.StreamEvent{
		llm.MessageStart{ID: "msg-1", Model: m.ModelID()},
		llm.PartStart{Index: 0, Part: llm.NewTextPart(resp.Message.Text())},
		llm.MessageEnd{FinishReason: resp.FinishReason, Usage: resp.Usage},
	}), nil
}

func TestHandleForegroundCancel_BoundToTurnAndRun(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	turn2Started := make(chan struct{})
	turn2Release := make(chan struct{})
	var callNum atomic.Int32

	m, err := NewManager(ManagerConfig{
		Profiles: []Profile{{
			Name: "worker",
			Model: &internalFuncModel{
				fn: func(ctx context.Context, _ *llm.Request) (*llm.Response, error) {
					n := callNum.Add(1)
					if n == 1 {
						return &llm.Response{
							Message:      llm.AssistantMessage("turn-1"),
							FinishReason: llm.FinishReasonStop,
						}, nil
					}
					close(turn2Started)
					select {
					case <-turn2Release:
						return &llm.Response{
							Message:      llm.AssistantMessage("turn-2"),
							FinishReason: llm.FinishReasonStop,
						}, nil
					case <-ctx.Done():
						return nil, ctx.Err()
					}
				},
			},
		}},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer func() { _ = m.Close(ctx) }()

	snap1, err := m.Spawn(ctx, SpawnInput{Profile: "worker", Prompt: "p1"})
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}

	m.mu.Lock()
	s := m.subagents[snap1.SubagentID]
	staleRunDone := s.runDone
	m.mu.Unlock()
	staleTurn := &queuedTurn{
		done:    make(chan struct{}),
		runDone: staleRunDone,
	}
	close(staleTurn.done)

	// Start turn 2 in the background.
	turn2Ch := make(chan Snapshot, 1)
	turn2ErrCh := make(chan error, 1)
	go func() {
		snap2, sendErr := m.Send(ctx, SendInput{SubagentID: snap1.SubagentID, Prompt: "p2"})
		turn2ErrCh <- sendErr
		turn2Ch <- snap2
	}()

	select {
	case <-turn2Started:
	case <-ctx.Done():
		t.Fatalf("timed out waiting for turn 2: %v", ctx.Err())
	}

	// Simulate a late foreground cancel from turn 1 arriving while turn 2 is running;
	// it must NOT cancel turn 2.
	m.handleForegroundCancel(s, staleTurn)

	// Also simulate an unclosed stale turn pointing to the old runDone;
	// because s.runDone != staleRunDone and s.activeTurn != unclosedStale, it must NOT cancel turn 2.
	unclosedStale := &queuedTurn{
		done:    make(chan struct{}),
		runDone: staleRunDone,
	}
	m.handleForegroundCancel(s, unclosedStale)

	close(turn2Release)
	if sendErr := <-turn2ErrCh; sendErr != nil {
		t.Fatalf("turn 2 Send err = %v, want nil (must not be canceled by stale handleForegroundCancel)", sendErr)
	}
	snap2 := <-turn2Ch
	if snap2.Status != StatusCompleted || snap2.Output != "turn-2" {
		t.Fatalf("turn 2 snapshot = %+v, want completed turn-2", snap2)
	}
}

func TestWaitAny_RetainsCompletedRunAWhenRunBStartsBeforeRescan(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	runA1Started := make(chan struct{})
	runA1Release := make(chan struct{})
	runA2Started := make(chan struct{})
	runA2Release := make(chan struct{})
	runBStarted := make(chan struct{})
	runBRelease := make(chan struct{})
	var callA atomic.Int32
	var a1Once, a2Once, bOnce sync.Once

	m, err := NewManager(ManagerConfig{
		Profiles: []Profile{
			{
				Name: "a",
				Model: &internalFuncModel{
					fn: func(runCtx context.Context, _ *llm.Request) (*llm.Response, error) {
						if callA.Add(1) == 1 {
							close(runA1Started)
							select {
							case <-runA1Release:
								return &llm.Response{Message: llm.AssistantMessage("run-1"), FinishReason: llm.FinishReasonStop}, nil
							case <-runCtx.Done():
								return nil, runCtx.Err()
							}
						}
						close(runA2Started)
						select {
						case <-runA2Release:
							return &llm.Response{Message: llm.AssistantMessage("run-2"), FinishReason: llm.FinishReasonStop}, nil
						case <-runCtx.Done():
							return nil, runCtx.Err()
						}
					},
				},
			},
			{
				Name: "b",
				Model: &internalFuncModel{
					fn: func(runCtx context.Context, _ *llm.Request) (*llm.Response, error) {
						close(runBStarted)
						select {
						case <-runBRelease:
							return &llm.Response{Message: llm.AssistantMessage("b-done"), FinishReason: llm.FinishReasonStop}, nil
						case <-runCtx.Done():
							return nil, runCtx.Err()
						}
					},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer func() {
		a1Once.Do(func() { close(runA1Release) })
		a2Once.Do(func() { close(runA2Release) })
		bOnce.Do(func() { close(runBRelease) })
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer closeCancel()
		if closeErr := m.Close(closeCtx); closeErr != nil {
			t.Errorf("Manager.Close: %v", closeErr)
		}
	}()

	snapA, err := m.Spawn(ctx, SpawnInput{Profile: "a", Prompt: "a1", Background: true})
	if err != nil {
		t.Fatalf("Spawn a: %v", err)
	}
	snapB, err := m.Spawn(ctx, SpawnInput{Profile: "b", Prompt: "b1", Background: true})
	if err != nil {
		t.Fatalf("Spawn b: %v", err)
	}
	select {
	case <-runA1Started:
	case <-ctx.Done():
		t.Fatalf("timed out waiting for run A1 to start: %v", ctx.Err())
	}
	select {
	case <-runBStarted:
	case <-ctx.Done():
		t.Fatalf("timed out waiting for run B to start: %v", ctx.Err())
	}

	ids := []string{snapA.SubagentID, snapB.SubagentID}
	scan, err := m.scanWaitTargets(ids, nil)
	if err != nil {
		t.Fatalf("scanWaitTargets: %v", err)
	}
	if scan.anyDone || scan.targets[0].runDone == nil {
		t.Fatalf("unexpected initial scan: %+v", scan)
	}

	// Finish run A1, then immediately start run A2 before rescanning.
	a1Once.Do(func() { close(runA1Release) })
	select {
	case <-scan.targets[0].runDone.done:
	case <-ctx.Done():
		t.Fatalf("timed out waiting for run A1 completion: %v", ctx.Err())
	}

	if _, err := m.Send(ctx, SendInput{SubagentID: snapA.SubagentID, Prompt: "a2", Background: true}); err != nil {
		t.Fatalf("Send a2: %v", err)
	}
	select {
	case <-runA2Started:
	case <-ctx.Done():
		t.Fatalf("timed out waiting for run A2 to start: %v", ctx.Err())
	}

	rescan, err := m.scanWaitTargets(ids, scan.targets)
	if err != nil {
		t.Fatalf("rescan scanWaitTargets: %v", err)
	}
	if !rescan.anyDone {
		t.Fatal("rescan.anyDone = false, want true because run A1 completed before run A2 started")
	}

	res := m.buildWaitResult(rescan.targets, "any", true)
	if res.TimedOut {
		t.Fatalf("buildWaitResult TimedOut = true, want false when mode=any condition is satisfied: %+v", res)
	}
	if len(res.CompletedIDs) != 1 || res.CompletedIDs[0] != snapA.SubagentID {
		t.Fatalf("CompletedIDs = %v, want [%s]", res.CompletedIDs, snapA.SubagentID)
	}
	if res.Snapshots[0].Status != StatusCompleted || res.Snapshots[0].Output != "run-1" {
		t.Fatalf("Snapshot[0] = %+v, want completed run-1", res.Snapshots[0])
	}
}

type internalStubWorkspace struct {
	prepareFn func(ctx context.Context, req WorkspaceRequest) (WorkspaceHandle, error)
	inspectFn func(ctx context.Context, handle WorkspaceHandle) (WorkspaceSummary, error)
	cleanupFn func(ctx context.Context, handle WorkspaceHandle) error
}

func (s *internalStubWorkspace) Prepare(ctx context.Context, req WorkspaceRequest) (WorkspaceHandle, error) {
	if s.prepareFn != nil {
		return s.prepareFn(ctx, req)
	}
	return WorkspaceHandle{Mode: req.Mode}, nil
}

func (s *internalStubWorkspace) Inspect(ctx context.Context, handle WorkspaceHandle) (WorkspaceSummary, error) {
	if s.inspectFn != nil {
		return s.inspectFn(ctx, handle)
	}
	return WorkspaceSummary{}, nil
}

func (s *internalStubWorkspace) Cleanup(ctx context.Context, handle WorkspaceHandle) error {
	if s.cleanupFn != nil {
		return s.cleanupFn(ctx, handle)
	}
	return nil
}

func TestWait_CanceledAfterExplicitCleanupReturnsCleanedSnapshot(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	wtPath := t.TempDir()
	cleanupEntered := make(chan struct{})
	cleanupRelease := make(chan struct{})
	var releaseCleanupOnce sync.Once

	ws := &internalStubWorkspace{
		prepareFn: func(_ context.Context, _ WorkspaceRequest) (WorkspaceHandle, error) {
			return WorkspaceHandle{
				Mode:         WorkspaceWorktree,
				Path:         wtPath,
				ResolvedPath: wtPath,
				WorktreeRoot: wtPath,
				Isolated:     true,
			}, nil
		},
		inspectFn: func(_ context.Context, handle WorkspaceHandle) (WorkspaceSummary, error) {
			return WorkspaceSummary{
				Path:    handle.Path,
				Dirty:   true,
				Summary: "1 dirty file(s)",
			}, nil
		},
		cleanupFn: func(cleanCtx context.Context, _ WorkspaceHandle) error {
			close(cleanupEntered)
			select {
			case <-cleanupRelease:
				return nil
			case <-cleanCtx.Done():
				return cleanCtx.Err()
			}
		},
	}

	t2Entered := make(chan struct{})
	t2Release := make(chan struct{})
	var releaseT2Once sync.Once

	m, err := NewManager(ManagerConfig{
		Workspace: ws,
		Profiles: []Profile{
			{
				Name:      "wt",
				Workspace: WorkspaceWorktree,
				Model: &internalFuncModel{fn: func(_ context.Context, _ *llm.Request) (*llm.Response, error) {
					return &llm.Response{Message: llm.AssistantMessage("wt done"), FinishReason: llm.FinishReasonStop}, nil
				}},
			},
			{
				Name:      "blocker",
				Workspace: WorkspaceInherit,
				Model: &internalFuncModel{fn: func(runCtx context.Context, _ *llm.Request) (*llm.Response, error) {
					close(t2Entered)
					select {
					case <-t2Release:
						return &llm.Response{Message: llm.AssistantMessage("blocker done"), FinishReason: llm.FinishReasonStop}, nil
					case <-runCtx.Done():
						return nil, runCtx.Err()
					}
				}},
			},
		},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer func() {
		releaseCleanupOnce.Do(func() { close(cleanupRelease) })
		releaseT2Once.Do(func() { close(t2Release) })
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer closeCancel()
		if closeErr := m.Close(closeCtx); closeErr != nil {
			t.Errorf("Manager.Close: %v", closeErr)
		}
	}()

	wtSnap, err := m.Spawn(ctx, SpawnInput{Profile: "wt", Prompt: "go"})
	if err != nil {
		t.Fatalf("Spawn wt: %v", err)
	}
	t2Snap, err := m.Spawn(ctx, SpawnInput{Profile: "blocker", Prompt: "block", Background: true})
	if err != nil {
		t.Fatalf("Spawn blocker: %v", err)
	}
	select {
	case <-t2Entered:
	case <-ctx.Done():
		t.Fatalf("timed out waiting for blocker to start: %v", ctx.Err())
	}

	cleanErrCh := make(chan error, 1)
	go func() {
		_, cleanErr := m.CleanupWorkspace(ctx, wtSnap.SubagentID)
		cleanErrCh <- cleanErr
	}()
	select {
	case <-cleanupEntered:
	case <-ctx.Done():
		t.Fatalf("timed out waiting for cleanup to start: %v", ctx.Err())
	}

	waitScanned := make(chan struct{})
	var scanOnce sync.Once
	m.waitScanHook = func() {
		scanOnce.Do(func() { close(waitScanned) })
	}

	waitCtx, cancelWait := context.WithCancel(ctx)
	waitResCh := make(chan WaitResult, 1)
	waitErrCh := make(chan error, 1)
	go func() {
		res, waitErr := m.Wait(waitCtx, WaitInput{
			SubagentIDs: []string{wtSnap.SubagentID, t2Snap.SubagentID},
			Mode:        "all",
			Timeout:     5 * time.Second,
		})
		waitErrCh <- waitErr
		waitResCh <- res
	}()

	select {
	case <-waitScanned:
	case <-ctx.Done():
		t.Fatalf("timed out waiting for initial wait scan: %v", ctx.Err())
	}
	releaseCleanupOnce.Do(func() { close(cleanupRelease) })
	if cleanErr := <-cleanErrCh; cleanErr != nil {
		t.Fatalf("CleanupWorkspace: %v", cleanErr)
	}

	cancelWait()
	if waitErr := <-waitErrCh; !errors.Is(waitErr, context.Canceled) {
		t.Fatalf("Wait err = %v, want context.Canceled", waitErr)
	}
	waitRes := <-waitResCh
	if len(waitRes.Snapshots) != 2 {
		t.Fatalf("Wait snapshots len = %d, want 2", len(waitRes.Snapshots))
	}
	if waitRes.Snapshots[0].WorkspaceSummary != "cleaned" {
		t.Fatalf("wt snapshot WorkspaceSummary = %q, want cleaned (not stale retained snapshot)", waitRes.Snapshots[0].WorkspaceSummary)
	}
}

func TestWaitAll_ReportsPrunedTargetCompletion(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	t1Entered := make(chan struct{})
	t1Release := make(chan struct{})
	t2Entered := make(chan struct{})
	t2Release := make(chan struct{})
	var r1Once, r2Once sync.Once

	m, err := NewManager(ManagerConfig{
		MaxFinished: 1,
		Profiles: []Profile{
			{
				Name: "p1",
				Model: &internalFuncModel{fn: func(runCtx context.Context, _ *llm.Request) (*llm.Response, error) {
					close(t1Entered)
					select {
					case <-t1Release:
						return &llm.Response{Message: llm.AssistantMessage("p1 done"), FinishReason: llm.FinishReasonStop}, nil
					case <-runCtx.Done():
						return nil, runCtx.Err()
					}
				}},
			},
			{
				Name: "p2",
				Model: &internalFuncModel{fn: func(runCtx context.Context, _ *llm.Request) (*llm.Response, error) {
					close(t2Entered)
					select {
					case <-t2Release:
						return &llm.Response{Message: llm.AssistantMessage("p2 done"), FinishReason: llm.FinishReasonStop}, nil
					case <-runCtx.Done():
						return nil, runCtx.Err()
					}
				}},
			},
		},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer func() {
		r1Once.Do(func() { close(t1Release) })
		r2Once.Do(func() { close(t2Release) })
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer closeCancel()
		if closeErr := m.Close(closeCtx); closeErr != nil {
			t.Errorf("Manager.Close: %v", closeErr)
		}
	}()

	s1, err := m.Spawn(ctx, SpawnInput{Profile: "p1", Prompt: "1", Background: true})
	if err != nil {
		t.Fatalf("Spawn p1: %v", err)
	}
	s2, err := m.Spawn(ctx, SpawnInput{Profile: "p2", Prompt: "2", Background: true})
	if err != nil {
		t.Fatalf("Spawn p2: %v", err)
	}
	select {
	case <-t1Entered:
	case <-ctx.Done():
		t.Fatalf("timed out waiting for p1 to start: %v", ctx.Err())
	}
	select {
	case <-t2Entered:
	case <-ctx.Done():
		t.Fatalf("timed out waiting for p2 to start: %v", ctx.Err())
	}

	waitScanned := make(chan struct{})
	var scanOnce sync.Once
	m.waitScanHook = func() {
		scanOnce.Do(func() { close(waitScanned) })
	}

	waitResCh := make(chan WaitResult, 1)
	waitErrCh := make(chan error, 1)
	go func() {
		res, waitErr := m.Wait(ctx, WaitInput{
			SubagentIDs: []string{s1.SubagentID, s2.SubagentID},
			Mode:        "all",
			Timeout:     5 * time.Second,
		})
		waitErrCh <- waitErr
		waitResCh <- res
	}()

	// Wait until Wait(all) has performed its initial scan before releasing s1 and s2.
	select {
	case <-waitScanned:
	case <-ctx.Done():
		t.Fatalf("timed out waiting for initial wait scan: %v", ctx.Err())
	}

	r1Once.Do(func() { close(t1Release) })
	s1WaitRes, err := m.Wait(ctx, WaitInput{SubagentIDs: []string{s1.SubagentID}, Timeout: 2 * time.Second})
	if err != nil {
		t.Fatalf("Wait s1: %v", err)
	}
	if s1WaitRes.TimedOut || len(s1WaitRes.CompletedIDs) != 1 || s1WaitRes.CompletedIDs[0] != s1.SubagentID || s1WaitRes.Snapshots[0].Status != StatusCompleted {
		t.Fatalf("Wait s1 result = %+v, want s1 completed before releasing s2", s1WaitRes)
	}
	r2Once.Do(func() { close(t2Release) })

	if waitErr := <-waitErrCh; waitErr != nil {
		t.Fatalf("Wait all: %v", waitErr)
	}
	waitRes := <-waitResCh
	if _, err := m.Status(s1.SubagentID); !errors.Is(err, ErrSubagentNotFound) {
		t.Fatalf("Status(s1) err = %v, want ErrSubagentNotFound (evicted under MaxFinished=1)", err)
	}
	if waitRes.TimedOut {
		t.Fatalf("Wait all TimedOut = true, want false: %+v", waitRes)
	}
	if len(waitRes.CompletedIDs) != 2 {
		t.Fatalf("CompletedIDs = %v, want both %s and %s", waitRes.CompletedIDs, s1.SubagentID, s2.SubagentID)
	}
	if waitRes.Snapshots[0].Status != StatusCompleted || waitRes.Snapshots[0].Output != "p1 done" {
		t.Fatalf("pruned s1 snapshot = %+v, want completed p1 done", waitRes.Snapshots[0])
	}
	if waitRes.Snapshots[1].Status != StatusCompleted || waitRes.Snapshots[1].Output != "p2 done" {
		t.Fatalf("s2 snapshot = %+v, want completed p2 done", waitRes.Snapshots[1])
	}
}

func TestWaitAll_PreservesAlreadyCleanedEntrySnapshotWhenPeerFinishes(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	wtPath := t.TempDir()
	ws := &internalStubWorkspace{
		prepareFn: func(_ context.Context, _ WorkspaceRequest) (WorkspaceHandle, error) {
			return WorkspaceHandle{
				Mode:         WorkspaceWorktree,
				Path:         wtPath,
				ResolvedPath: wtPath,
				WorktreeRoot: wtPath,
				Isolated:     true,
			}, nil
		},
		inspectFn: func(_ context.Context, handle WorkspaceHandle) (WorkspaceSummary, error) {
			return WorkspaceSummary{
				Path:    handle.Path,
				Dirty:   true,
				Summary: "1 dirty file(s)",
			}, nil
		},
	}

	bEntered := make(chan struct{})
	bRelease := make(chan struct{})
	var releaseBOnce sync.Once

	m, err := NewManager(ManagerConfig{
		Workspace: ws,
		Profiles: []Profile{
			{
				Name:      "wt",
				Workspace: WorkspaceWorktree,
				Model: &internalFuncModel{fn: func(_ context.Context, _ *llm.Request) (*llm.Response, error) {
					return &llm.Response{Message: llm.AssistantMessage("wt done"), FinishReason: llm.FinishReasonStop}, nil
				}},
			},
			{
				Name:      "blocker",
				Workspace: WorkspaceInherit,
				Model: &internalFuncModel{fn: func(runCtx context.Context, _ *llm.Request) (*llm.Response, error) {
					close(bEntered)
					select {
					case <-bRelease:
						return &llm.Response{Message: llm.AssistantMessage("b done"), FinishReason: llm.FinishReasonStop}, nil
					case <-runCtx.Done():
						return nil, runCtx.Err()
					}
				}},
			},
		},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer func() {
		releaseBOnce.Do(func() { close(bRelease) })
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer closeCancel()
		if closeErr := m.Close(closeCtx); closeErr != nil {
			t.Errorf("Manager.Close: %v", closeErr)
		}
	}()

	aSnap, err := m.Spawn(ctx, SpawnInput{Profile: "wt", Prompt: "go"})
	if err != nil {
		t.Fatalf("Spawn wt: %v", err)
	}
	bSnap, err := m.Spawn(ctx, SpawnInput{Profile: "blocker", Prompt: "block", Background: true})
	if err != nil {
		t.Fatalf("Spawn blocker: %v", err)
	}
	select {
	case <-bEntered:
	case <-ctx.Done():
		t.Fatalf("timed out waiting for blocker to start: %v", ctx.Err())
	}

	cleanedSnap, err := m.CleanupWorkspace(ctx, aSnap.SubagentID)
	if err != nil {
		t.Fatalf("CleanupWorkspace: %v", err)
	}
	if cleanedSnap.WorkspaceSummary != "cleaned" {
		t.Fatalf("cleaned WorkspaceSummary = %q, want cleaned", cleanedSnap.WorkspaceSummary)
	}

	waitScanned := make(chan struct{})
	var scanOnce sync.Once
	m.waitScanHook = func() {
		scanOnce.Do(func() { close(waitScanned) })
	}

	waitResCh := make(chan WaitResult, 1)
	waitErrCh := make(chan error, 1)
	go func() {
		res, waitErr := m.Wait(ctx, WaitInput{
			SubagentIDs: []string{aSnap.SubagentID, bSnap.SubagentID},
			Mode:        "all",
			Timeout:     5 * time.Second,
		})
		waitErrCh <- waitErr
		waitResCh <- res
	}()

	select {
	case <-waitScanned:
	case <-ctx.Done():
		t.Fatalf("timed out waiting for initial wait scan: %v", ctx.Err())
	}
	releaseBOnce.Do(func() { close(bRelease) })

	if waitErr := <-waitErrCh; waitErr != nil {
		t.Fatalf("Wait all: %v", waitErr)
	}
	waitRes := <-waitResCh
	if waitRes.TimedOut || len(waitRes.CompletedIDs) != 2 {
		t.Fatalf("Wait all result = %+v, want both completed without timeout", waitRes)
	}
	if waitRes.Snapshots[0].WorkspaceSummary != "cleaned" {
		t.Fatalf("Snapshots[0].WorkspaceSummary = %q, want cleaned (must not revert to pre-cleanup runDone snapshot)", waitRes.Snapshots[0].WorkspaceSummary)
	}
}

func TestWaitAny_CleanupFailureFollowedBySendReturnsCapturedCleanupSnapshot(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	wtPath := t.TempDir()
	cleanupEntered := make(chan struct{})
	cleanupRelease := make(chan struct{})
	var releaseCleanupOnce sync.Once

	ws := &internalStubWorkspace{
		prepareFn: func(_ context.Context, _ WorkspaceRequest) (WorkspaceHandle, error) {
			return WorkspaceHandle{
				Mode:         WorkspaceWorktree,
				Path:         wtPath,
				ResolvedPath: wtPath,
				WorktreeRoot: wtPath,
				Isolated:     true,
			}, nil
		},
		inspectFn: func(_ context.Context, handle WorkspaceHandle) (WorkspaceSummary, error) {
			return WorkspaceSummary{
				Path:    handle.Path,
				Dirty:   true,
				Summary: "1 dirty file(s)",
			}, nil
		},
		cleanupFn: func(cleanCtx context.Context, _ WorkspaceHandle) error {
			close(cleanupEntered)
			select {
			case <-cleanupRelease:
				return errors.New("worktree locked")
			case <-cleanCtx.Done():
				return cleanCtx.Err()
			}
		},
	}

	var callA atomic.Int32
	runA2Started := make(chan struct{})
	runA2Release := make(chan struct{})
	bEntered := make(chan struct{})
	bRelease := make(chan struct{})
	var releaseA2Once, releaseBOnce sync.Once

	m, err := NewManager(ManagerConfig{
		Workspace: ws,
		Profiles: []Profile{
			{
				Name:      "wt",
				Workspace: WorkspaceWorktree,
				Model: &internalFuncModel{fn: func(runCtx context.Context, _ *llm.Request) (*llm.Response, error) {
					if callA.Add(1) == 1 {
						return &llm.Response{Message: llm.AssistantMessage("wt-run-1"), FinishReason: llm.FinishReasonStop}, nil
					}
					close(runA2Started)
					select {
					case <-runA2Release:
						return &llm.Response{Message: llm.AssistantMessage("wt-run-2"), FinishReason: llm.FinishReasonStop}, nil
					case <-runCtx.Done():
						return nil, runCtx.Err()
					}
				}},
			},
			{
				Name:      "blocker",
				Workspace: WorkspaceInherit,
				Model: &internalFuncModel{fn: func(runCtx context.Context, _ *llm.Request) (*llm.Response, error) {
					close(bEntered)
					select {
					case <-bRelease:
						return &llm.Response{Message: llm.AssistantMessage("b-done"), FinishReason: llm.FinishReasonStop}, nil
					case <-runCtx.Done():
						return nil, runCtx.Err()
					}
				}},
			},
		},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer func() {
		releaseCleanupOnce.Do(func() { close(cleanupRelease) })
		releaseA2Once.Do(func() { close(runA2Release) })
		releaseBOnce.Do(func() { close(bRelease) })
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer closeCancel()
		if closeErr := m.Close(closeCtx); closeErr != nil {
			t.Errorf("Manager.Close: %v", closeErr)
		}
	}()

	aSnap, err := m.Spawn(ctx, SpawnInput{Profile: "wt", Prompt: "run-1"})
	if err != nil {
		t.Fatalf("Spawn wt: %v", err)
	}
	bSnap, err := m.Spawn(ctx, SpawnInput{Profile: "blocker", Prompt: "block", Background: true})
	if err != nil {
		t.Fatalf("Spawn blocker: %v", err)
	}
	select {
	case <-bEntered:
	case <-ctx.Done():
		t.Fatalf("timed out waiting for blocker to start: %v", ctx.Err())
	}

	cleanErrCh := make(chan error, 1)
	go func() {
		_, cleanErr := m.CleanupWorkspace(ctx, aSnap.SubagentID)
		cleanErrCh <- cleanErr
	}()
	select {
	case <-cleanupEntered:
	case <-ctx.Done():
		t.Fatalf("timed out waiting for cleanup to start: %v", ctx.Err())
	}

	ids := []string{aSnap.SubagentID, bSnap.SubagentID}
	scan, err := m.scanWaitTargets(ids, nil)
	if err != nil {
		t.Fatalf("scanWaitTargets: %v", err)
	}
	if !scan.targets[0].waitingCleanup || scan.targets[0].cleanResult == nil {
		t.Fatalf("expected target 0 waiting on cleanup, got %+v", scan.targets[0])
	}

	releaseCleanupOnce.Do(func() { close(cleanupRelease) })
	if cleanErr := <-cleanErrCh; cleanErr == nil {
		t.Fatal("expected CleanupWorkspace to fail with locked worktree error")
	}
	select {
	case <-scan.targets[0].cleanResult.done:
	case <-ctx.Done():
		t.Fatalf("timed out waiting for cleanResult.done: %v", ctx.Err())
	}

	// Immediately start a new run on A before Wait(any) rescans.
	if _, err := m.Send(ctx, SendInput{SubagentID: aSnap.SubagentID, Prompt: "run-2", Background: true}); err != nil {
		t.Fatalf("Send run-2: %v", err)
	}
	select {
	case <-runA2Started:
	case <-ctx.Done():
		t.Fatalf("timed out waiting for run-2 to start: %v", ctx.Err())
	}

	rescan, err := m.scanWaitTargets(ids, scan.targets)
	if err != nil {
		t.Fatalf("rescan scanWaitTargets: %v", err)
	}
	if !rescan.anyDone {
		t.Fatal("rescan.anyDone = false, want true when cleanup finished before Send")
	}
	res := m.buildWaitResult(rescan.targets, "any", true)
	if res.TimedOut || len(res.CompletedIDs) != 1 || res.CompletedIDs[0] != aSnap.SubagentID {
		t.Fatalf("buildWaitResult(rescan) = %+v, want [%s] completed without timeout", res, aSnap.SubagentID)
	}
	if res.Snapshots[0].Status != StatusCompleted || res.Snapshots[0].Output != "wt-run-1" {
		t.Fatalf("rescan Snapshot[0] = %+v, want captured cleanup snapshot wt-run-1", res.Snapshots[0])
	}

	direct := m.buildWaitResult(scan.targets, "any", true)
	if direct.TimedOut || len(direct.CompletedIDs) != 1 || direct.CompletedIDs[0] != aSnap.SubagentID {
		t.Fatalf("buildWaitResult(pre-rescan) = %+v, want [%s] completed without timeout", direct, aSnap.SubagentID)
	}
	if direct.Snapshots[0].Status != StatusCompleted || direct.Snapshots[0].Output != "wt-run-1" {
		t.Fatalf("pre-rescan Snapshot[0] = %+v, want captured cleanup snapshot wt-run-1", direct.Snapshots[0])
	}
}

func TestManagedSubagentAccumulatesCacheWriteTokens(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var calls atomic.Int32
	m, err := NewManager(ManagerConfig{
		Profiles: []Profile{{
			Name: "worker",
			Model: &internalFuncModel{
				fn: func(_ context.Context, _ *llm.Request) (*llm.Response, error) {
					n := calls.Add(1)
					if n == 1 {
						return &llm.Response{
							Message:      llm.AssistantMessage("turn-1"),
							FinishReason: llm.FinishReasonStop,
							Usage: llm.Usage{
								PromptTokens:     100,
								CompletionTokens: 10,
								TotalTokens:      110,
								CachedTokens:     20,
								CacheWriteTokens: 50,
							},
						}, nil
					}
					return &llm.Response{
						Message:      llm.AssistantMessage("turn-2"),
						FinishReason: llm.FinishReasonStop,
						Usage: llm.Usage{
							PromptTokens:     120,
							CompletionTokens: 15,
							TotalTokens:      135,
							CachedTokens:     80,
							CacheWriteTokens: 25,
						},
					}, nil
				},
			},
		}},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer func() { _ = m.Close(ctx) }()

	snap1, err := m.Spawn(ctx, SpawnInput{Profile: "worker", Prompt: "first"})
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	if snap1.Usage.CacheWriteTokens != 50 || snap1.Usage.CachedTokens != 20 {
		t.Fatalf("turn 1 usage = %+v, want cached=20 write=50", snap1.Usage)
	}

	snap2, err := m.Send(ctx, SendInput{SubagentID: snap1.SubagentID, Prompt: "second"})
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	want := llm.Usage{
		PromptTokens:     220,
		CompletionTokens: 25,
		TotalTokens:      245,
		CachedTokens:     100,
		CacheWriteTokens: 75,
	}
	if snap2.Usage != want {
		t.Fatalf("cumulative usage = %+v, want %+v", snap2.Usage, want)
	}
}
