package tools_test

import (
	"context"
	"testing"
	"time"

	"github.com/ijaidev/gojent/tools"
	"github.com/ijaidev/gojent/tools/exec"
	"github.com/ijaidev/gojent/tools/subagent"
)

func TestStandardToolsBundles(t *testing.T) {
	fsTools, err := tools.StandardFilesystemTools()
	if err != nil {
		t.Fatalf("failed to create fs tools: %v", err)
	}
	if len(fsTools) != 4 {
		t.Errorf("expected 4 fs tools, got %d", len(fsTools))
	}

	webTools, err := tools.StandardWebTools()
	if err != nil {
		t.Fatalf("failed to create web tools: %v", err)
	}
	if len(webTools) != 1 {
		t.Errorf("expected 1 web tool, got %d", len(webTools))
	}

	execTools, err := tools.StandardExecTools()
	if err != nil {
		t.Fatalf("failed to create exec tools: %v", err)
	}
	if len(execTools) != 1 {
		t.Errorf("expected 1 exec tool, got %d", len(execTools))
	}

	tracker, taskTools, err := tools.StandardTaskTools()
	if err != nil {
		t.Fatalf("failed to create task tools: %v", err)
	}
	if tracker == nil || len(taskTools) != 3 {
		t.Errorf("expected 3 task tools, got %d", len(taskTools))
	}
}

func TestNewExecTools(t *testing.T) {
	execTools, err := tools.NewExecTools(exec.ManagerConfig{})
	if err != nil {
		t.Fatalf("failed to create managed exec tools: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	defer func() {
		if err := execTools.Close(ctx); err != nil {
			t.Errorf("close exec tools: %v", err)
		}
	}()
	if len(execTools.All()) != 5 {
		t.Errorf("expected 5 managed exec tools, got %d", len(execTools.All()))
	}
	if execTools.Manager() == nil {
		t.Error("expected a non-nil manager")
	}
}

func TestNewSubagentTools(t *testing.T) {
	subTools, err := tools.NewSubagentTools(subagent.ManagerConfig{})
	if err != nil {
		t.Fatalf("failed to create managed subagent tools: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	defer func() {
		if err := subTools.Close(ctx); err != nil {
			t.Errorf("close subagent tools: %v", err)
		}
	}()
	if len(subTools.All()) != 6 {
		t.Errorf("expected 6 managed subagent tools without dynamic config, got %d", len(subTools.All()))
	}
	if subTools.Manager() == nil {
		t.Error("expected a non-nil subagent manager")
	}

	dynTools, err := tools.NewSubagentTools(subagent.ManagerConfig{
		Dynamic: &subagent.DynamicConfig{},
	})
	if err != nil {
		t.Fatalf("failed to create dynamic subagent tools: %v", err)
	}
	defer func() {
		if err := dynTools.Close(ctx); err != nil {
			t.Errorf("close dynamic subagent tools: %v", err)
		}
	}()
	if len(dynTools.All()) != 7 {
		t.Errorf("expected 7 managed subagent tools with dynamic config, got %d", len(dynTools.All()))
	}
}
