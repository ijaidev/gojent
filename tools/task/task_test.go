package task_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/ijaidev/gojent/core/tool"
	"github.com/ijaidev/gojent/tools/task"
)

func TestTaskTracker_Lifecycle(t *testing.T) {
	tracker := task.NewTracker()
	tools, err := tracker.AllTools()
	if err != nil {
		t.Fatalf("failed to get all tools: %v", err)
	}
	if len(tools) != 3 {
		t.Fatalf("expected 3 tools, got %d", len(tools))
	}

	createTool := tools[0]
	listTool := tools[1]
	updateTool := tools[2]

	ctx := context.Background()

	// 1. Create first task
	create1, _ := json.Marshal(task.CreateTaskInput{
		Title:       "Research API",
		Description: "Find endpoint specs",
	})
	resCreate1Any, err := createTool.Execute(ctx, tool.Call{Arguments: create1})
	if err != nil {
		t.Fatalf("create failed: %v", err)
	}
	task1 := resCreate1Any.Data.(task.Task)
	if task1.ID != "1" || task1.Status != task.StatusPending {
		t.Errorf("unexpected task1: %+v", task1)
	}

	// 2. Create second task
	create2, _ := json.Marshal(task.CreateTaskInput{
		Title: "Write Tests",
	})
	resCreate2Any, err := createTool.Execute(ctx, tool.Call{Arguments: create2})
	if err != nil {
		t.Fatalf("create failed: %v", err)
	}
	task2 := resCreate2Any.Data.(task.Task)
	if task2.ID != "2" {
		t.Errorf("unexpected task2 ID: %s", task2.ID)
	}

	// 3. Update task 1 to in_progress
	update1, _ := json.Marshal(task.UpdateTaskInput{
		ID:     "1",
		Status: task.StatusInProgress,
	})
	resUpdate1Any, err := updateTool.Execute(ctx, tool.Call{Arguments: update1})
	if err != nil {
		t.Fatalf("update failed: %v", err)
	}
	updated1 := resUpdate1Any.Data.(task.Task)
	if updated1.Status != task.StatusInProgress {
		t.Errorf("expected status in_progress, got %s", updated1.Status)
	}

	// 4. List filtered by status
	listPending, _ := json.Marshal(task.ListTasksInput{
		Status: task.StatusPending,
	})
	resListPendingAny, err := listTool.Execute(ctx, tool.Call{Arguments: listPending})
	if err != nil {
		t.Fatalf("list failed: %v", err)
	}
	listPendingRes := resListPendingAny.Data.(task.ListTasksOutput)
	if listPendingRes.Total != 1 || listPendingRes.Tasks[0].ID != "2" {
		t.Errorf("expected only task 2 in pending, got: %+v", listPendingRes)
	}

	// 5. List all
	listAll, _ := json.Marshal(task.ListTasksInput{})
	resListAllAny, err := listTool.Execute(ctx, tool.Call{Arguments: listAll})
	if err != nil {
		t.Fatalf("list failed: %v", err)
	}
	listAllRes := resListAllAny.Data.(task.ListTasksOutput)
	if listAllRes.Total != 2 {
		t.Errorf("expected 2 tasks, got %d", listAllRes.Total)
	}
}

func TestTaskTracker_ValidationSpecsAndListSnapshot(t *testing.T) {
	var nilTracker *task.Tracker
	if got := nilTracker.List(); got != nil {
		t.Fatalf("nilTracker.List() = %v, want nil", got)
	}

	for _, valid := range []task.Status{task.StatusPending, task.StatusInProgress, task.StatusCompleted, task.StatusCanceled} {
		if !valid.Valid() {
			t.Fatalf("%q.Valid() = false, want true", valid)
		}
	}
	for _, invalid := range []task.Status{"", "done", "cancelled"} { //nolint:misspell // intentionally testing rejected spelling
		if invalid.Valid() {
			t.Fatalf("%q.Valid() = true, want false", invalid)
		}
	}

	tracker := task.NewTracker()
	tools, err := tracker.AllTools()
	if err != nil {
		t.Fatalf("AllTools: %v", err)
	}
	for _, candidate := range tools {
		spec := candidate.Spec()
		if spec.ExecutionMode != tool.ExecutionSequential {
			t.Fatalf("%s ExecutionMode = %q, want %q", spec.Name, spec.ExecutionMode, tool.ExecutionSequential)
		}
		if spec.Name == "task_list" && !spec.Annotations.ReadOnly {
			t.Fatalf("task_list Annotations.ReadOnly = false, want true")
		}
	}

	createTool, listTool, updateTool := tools[0], tools[1], tools[2]
	ctx := context.Background()
	if _, err := createTool.Execute(ctx, tool.Call{Arguments: json.RawMessage(`{"title":"First"}`)}); err != nil {
		t.Fatalf("create failed: %v", err)
	}

	if _, err := updateTool.Execute(ctx, tool.Call{Arguments: json.RawMessage(`{"id":"1","status":"done"}`)}); err == nil {
		t.Fatal("expected task_update to reject invalid status")
	}
	if _, err := listTool.Execute(ctx, tool.Call{Arguments: json.RawMessage(`{"status":"done"}`)}); err == nil {
		t.Fatal("expected task_list to reject invalid status")
	}

	snapshot := tracker.List()
	if len(snapshot) != 1 || snapshot[0].ID != "1" || snapshot[0].Title != "First" || snapshot[0].Status != task.StatusPending {
		t.Fatalf("tracker.List() = %+v", snapshot)
	}
	snapshot[0].Title = "Mutated"
	if after := tracker.List(); after[0].Title != "First" {
		t.Fatalf("tracker.List() returned aliased task: %+v", after)
	}
}
