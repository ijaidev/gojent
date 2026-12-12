package acp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"

	"github.com/ijaidev/gojent/codjent/internal/app"
	"github.com/ijaidev/gojent/core/llm"
	"github.com/ijaidev/gojent/core/tool"
	"github.com/ijaidev/gojent/tools/task"
)

const (
	// taskPlanID identifies the single item plan an ACP session publishes for
	// its task tracker.
	taskPlanID = "codjent-tasks"
	// defaultPlanPriority is used because the task tracker has no priority.
	defaultPlanPriority = "medium"
)

// planModeInstructions is appended to a run's system context while the session
// collaboration mode is plan.
const planModeInstructions = `Plan mode is active. Investigate the workspace with read-only tools, but do not modify files, run commands, or call mutating MCP tools. Build and refine a checklist with task_create, task_list, and task_update. Present the plan and wait for the user to switch to Default mode before implementing. Mutating tool calls are blocked and will fail while Plan mode is active.`

// planNotifyingTool wraps a task tool, optionally validates its arguments, and
// publishes the tracker after a successful mutation. The tracker itself stays
// unchanged.
type planNotifyingTool struct {
	tool.Tool
	validate func(tool.Call) error
	notify   func()
}

func (t *planNotifyingTool) Spec() tool.Spec {
	spec := t.Tool.Spec()
	spec.ExecutionMode = tool.ExecutionSequential
	return spec
}

func (t *planNotifyingTool) Execute(ctx context.Context, call tool.Call) (tool.Result, error) {
	if t.validate != nil {
		if err := t.validate(call); err != nil {
			return tool.Result{}, err
		}
	}
	result, err := t.Tool.Execute(ctx, call)
	if err == nil && t.notify != nil {
		t.notify()
	}
	return result, err
}

// validateTaskUpdateStatus rejects statuses the task tracker does not define so
// the tracker and published plan never diverge.
func validateTaskUpdateStatus(call tool.Call) error {
	arguments := bytes.TrimSpace(call.Arguments)
	if len(arguments) == 0 || bytes.Equal(arguments, []byte("null")) {
		return nil
	}
	var input struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal(arguments, &input); err != nil {
		return fmt.Errorf("task_update: invalid arguments: %w", err)
	}
	switch task.Status(input.Status) {
	case "", task.StatusPending, task.StatusInProgress, task.StatusCompleted, task.StatusCanceled:
		return nil
	default:
		return fmt.Errorf("task_update: invalid status %q", input.Status)
	}
}

// sessionTasks owns one session's Gojent task tracker and its tools.
type sessionTasks struct {
	tools  []tool.Tool
	create tool.Tool
	list   tool.Tool
	update tool.Tool
}

// newSessionTasks builds the task tools and wraps mutations so every create or
// update publishes a fresh plan_update for the session.
func newSessionTasks(s *Server, sess *session) (*sessionTasks, error) {
	tracker := task.NewTracker()
	tools, err := tracker.AllTools()
	if err != nil {
		return nil, fmt.Errorf("acp: create task tools: %w", err)
	}
	tasks := &sessionTasks{}
	for index, candidate := range tools {
		switch candidate.Spec().Name {
		case "task_list":
			tasks.list = candidate
			tools[index] = &planNotifyingTool{Tool: candidate}
		case "task_create":
			tasks.create = candidate
			tools[index] = &planNotifyingTool{
				Tool: candidate,
				notify: func() {
					s.notifyPlanUpdate(sess)
				},
			}
		case "task_update":
			tasks.update = candidate
			tools[index] = &planNotifyingTool{
				Tool:     candidate,
				validate: validateTaskUpdateStatus,
				notify: func() {
					s.notifyPlanUpdate(sess)
				},
			}
		}
	}
	tasks.tools = tools
	return tasks, nil
}

// rehydrate replays previously completed task_create and task_update tool calls
// from a persisted thread transcript so resumed and forked sessions keep the
// exact task IDs and statuses recorded in history without emitting live
// plan_update notifications during reconstruction.
func (t *sessionTasks) rehydrate(messages []*app.Message) {
	if t == nil || len(messages) == 0 {
		return
	}
	results := toolResultsByCall(messages)
	ctx := context.Background()
	for _, message := range messages {
		if message == nil || message.Payload.Role != llm.RoleAssistant {
			continue
		}
		for _, part := range message.Payload.Content {
			call, ok := part.(*llm.ToolCallPart)
			if !ok || call.EffectiveKind() == llm.ToolKindServer {
				continue
			}
			result, hasResult := results[call.CallID]
			if !hasResult || result.CallID == "" ||
				(result.Status != "" && result.Status != llm.ToolStatusCompleted) {
				continue
			}
			toolCall := tool.Call{
				ID:        call.CallID,
				Name:      call.Name,
				Arguments: call.Input,
			}
			switch call.Name {
			case "task_create":
				if t.create != nil {
					_, _ = t.create.Execute(ctx, toolCall)
				}
			case "task_update":
				if t.update != nil && validateTaskUpdateStatus(toolCall) == nil {
					_, _ = t.update.Execute(ctx, toolCall)
				}
			}
		}
	}
}

// hasTasks reports whether the tracker currently holds at least one task.
func (t *sessionTasks) hasTasks() bool {
	if t == nil || t.list == nil {
		return false
	}
	result, err := t.list.Execute(context.Background(), tool.Call{Name: "task_list"})
	if err != nil {
		return false
	}
	var listed task.ListTasksOutput
	if err := json.Unmarshal([]byte(result.Text()), &listed); err != nil {
		return false
	}
	return len(listed.Tasks) > 0
}

// notifyPlanUpdate publishes the tracker's complete current checklist. ACP
// replaces the whole plan on every update, so each notification carries every
// entry and its status.
func (s *Server) notifyPlanUpdate(sess *session) {
	if sess == nil || sess.tasks == nil || sess.tasks.list == nil {
		return
	}
	result, err := sess.tasks.list.Execute(context.Background(), tool.Call{Name: "task_list"})
	if err != nil {
		s.logger.Printf("session %s: list tasks for plan update: %v", sess.id, err)
		return
	}
	var listed task.ListTasksOutput
	if err := json.Unmarshal([]byte(result.Text()), &listed); err != nil {
		s.logger.Printf("session %s: decode tasks for plan update: %v", sess.id, err)
		return
	}
	entries := make([]map[string]any, 0, len(listed.Tasks))
	for _, entry := range listed.Tasks {
		entries = append(entries, map[string]any{
			"content":  entry.Title,
			"priority": defaultPlanPriority,
			"status":   planEntryStatus(entry.Status),
		})
	}
	s.notify("session/update", map[string]any{
		"sessionId": sess.id,
		"update": map[string]any{
			"sessionUpdate": "plan_update",
			"plan": map[string]any{
				"type":    "items",
				"planId":  taskPlanID,
				"entries": entries,
			},
		},
	})
}

// planEntryStatus maps the task tracker's vocabulary onto ACP plan statuses.
func planEntryStatus(status task.Status) string {
	switch status {
	case task.StatusInProgress:
		return "in_progress"
	case task.StatusCompleted:
		return "completed"
	case task.StatusCanceled:
		// ACP uses the British spelling.
		return "cancelled" //nolint:misspell // ACP defines the British spelling.
	default:
		return "pending"
	}
}

// toolMutates reports whether a tool changes the workspace, process state, or
// external systems. Unlike toolNeedsPermission, unknown built-in tools are not
// treated as mutating, so planning helpers stay available in plan mode.
func (sess *session) toolMutates(name, rawArguments string) bool {
	if _, ok := sess.mcpIdentity(name); ok {
		return !sess.mcpToolReadOnly(name)
	}
	if name == "subagent_spawn" || name == "subagent_send" {
		return app.SubagentToolMutates(sess.subagents, name, rawArguments)
	}
	switch name {
	case "write_file", "edit_file", "execute_command", "kill_process", "subagent_cleanup", "subagent_cancel":
		return true
	default:
		return false
	}
}
