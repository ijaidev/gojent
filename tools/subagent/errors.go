// Package subagent provides managed subagent lifecycle tools, workspace and
// git-worktree isolation, and capability-attenuated dynamic subagent
// definitions.
package subagent

import (
	"errors"
	"strings"
)

var (
	// ErrManagerRequired is returned when a nil Manager is passed to NewTools.
	ErrManagerRequired = errors.New("subagent: manager is required")
	// ErrClosed is returned when operations are attempted on a closed Manager.
	ErrClosed = errors.New("subagent: manager closed")
	// ErrUnknownProfile is returned when a spawn request names an unregistered profile.
	ErrUnknownProfile = errors.New("subagent: unknown profile")
	// ErrSubagentNotFound is returned when a subagent ID is not tracked by the manager.
	ErrSubagentNotFound = errors.New("subagent: subagent not found")
	// ErrConcurrencyLimit is returned when MaxConcurrent running subagents are active.
	ErrConcurrencyLimit = errors.New("subagent: concurrency limit reached")
	// ErrSpawnLimit is returned when MaxTotalSpawns has been reached.
	ErrSpawnLimit = errors.New("subagent: spawn limit reached")
	// ErrMaxDepthExceeded is returned when subagent nesting exceeds MaxDepth.
	ErrMaxDepthExceeded = errors.New("subagent: max depth exceeded")
	// ErrDynamicDisabled is returned when dynamic definition is attempted while Dynamic is nil.
	ErrDynamicDisabled = errors.New("subagent: dynamic subagents are disabled")
	// ErrCapabilityDenied is returned when a dynamic profile or spawn exceeds its allowed capabilities.
	ErrCapabilityDenied = errors.New("subagent: capability denied")
	// ErrProfileExists is returned when defining or registering a duplicate profile name.
	ErrProfileExists = errors.New("subagent: profile already exists")
	// ErrProfileLimit is returned when the dynamic profile cap has been reached.
	ErrProfileLimit = errors.New("subagent: dynamic profile limit reached")
	// ErrWorktreeUnsupported is returned when worktree isolation is requested without a WorkspaceProvider.
	ErrWorktreeUnsupported = errors.New("subagent: worktree workspace unsupported")
	// ErrInvalidProfile is returned when a profile fails validation.
	ErrInvalidProfile = errors.New("subagent: invalid profile")
	// ErrInvalidInput is returned when a lifecycle request has invalid arguments.
	ErrInvalidInput = errors.New("subagent: invalid input")
	// ErrModelRequired is returned when neither the profile, manager default, nor RunHooks provides a model.
	ErrModelRequired = errors.New("subagent: model is required")
	// ErrWorkspaceActive is returned when cleanup is requested while the subagent is still running.
	ErrWorkspaceActive = errors.New("subagent: cannot clean up workspace while subagent is running")
	// ErrSubagentCanceled is returned when a parent subagent is canceled before a child spawn starts.
	ErrSubagentCanceled = errors.New("subagent: parent subagent canceled")
	// ErrQueueLimit is returned when a running subagent's queued follow-up limit is reached.
	ErrQueueLimit = errors.New("subagent: queued follow-up limit exceeded")
)

func validateProfileName(raw string) (string, error) {
	name := strings.TrimSpace(raw)
	if name == "" {
		return "", ErrInvalidProfile
	}
	if len(name) > 128 {
		return "", ErrInvalidProfile
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		isAlpha := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
		isDigit := c >= '0' && c <= '9'
		if i == 0 {
			if !isAlpha && !isDigit {
				return "", ErrInvalidProfile
			}
			continue
		}
		if !isAlpha && !isDigit && c != '_' && c != '-' {
			return "", ErrInvalidProfile
		}
	}
	return name, nil
}
