package acp

import (
	"context"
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

// planNotifyingTool wraps a mutating task tool and publishes the tracker after
// a successful mutation.
type planNotifyingTool struct {
	tool.Tool
	notify func()
}

func (t *planNotifyingTool) Execute(ctx context.Context, call tool.Call) (tool.Result, error) {
	result, err := t.Tool.Execute(ctx, call)
	if err == nil && t.notify != nil {
		t.notify()
	}
	return result, err
}

// sessionTasks owns one session's Gojent task tracker and its tools.
type sessionTasks struct {
	tracker *task.Tracker
	tools   []tool.Tool
	create  tool.Tool
	update  tool.Tool
}

// newSessionTasks builds the task tools and wraps mutations so every create or
// update publishes a fresh plan_update for the session.
func newSessionTasks(s *Server, sess *session) (*sessionTasks, error) {
	tracker := task.NewTracker()
	tools, err := tracker.AllTools()
	if err != nil {
		return nil, fmt.Errorf("acp: create task tools: %w", err)
	}
	tasks := &sessionTasks{tracker: tracker}
	for index, candidate := range tools {
		switch candidate.Spec().Name {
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
				Tool: candidate,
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
	ctx := context.Background()
	for index, message := range messages {
		if message == nil || message.Payload.Role != llm.RoleAssistant {
			continue
		}
		results := resultsForAssistantMessage(messages, index)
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
				if t.update != nil {
					_, _ = t.update.Execute(ctx, toolCall)
				}
			}
		}
	}
}

// hasTasks reports whether the tracker currently holds at least one task.
func (t *sessionTasks) hasTasks() bool {
	return t != nil && len(t.tracker.List()) > 0
}

// notifyPlanUpdate publishes the tracker's complete current checklist. ACP
// replaces the whole plan on every update, so each notification carries every
// entry and its status.
func (s *Server) notifyPlanUpdate(sess *session) {
	if sess == nil || sess.tasks == nil || sess.tasks.tracker == nil {
		return
	}
	listed := sess.tasks.tracker.List()
	entries := make([]map[string]any, 0, len(listed))
	for _, entry := range listed {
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
	return sess.toolMutatesWithSnapshot(name, rawArguments, nil)
}

func (sess *session) toolMutatesWithSnapshot(name, rawArguments string, snap *mcpRunSnapshot) bool {
	if name == mcpToolSearchName {
		return false
	}
	if _, _, readOnly, known, isDeferred := sess.resolveMCPCall(name, rawArguments, snap); isDeferred {
		return !known || !readOnly
	} else if known {
		return !readOnly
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
