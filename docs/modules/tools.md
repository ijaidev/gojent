---
title: Ready-Made Tools
description: Equip agents with sandboxed filesystem tools, managed foreground/background command execution, web fetch and search, and in-memory task tracking.
section: modules
order: 1
pkg: tools
---

The root `tools` package and its subpackages (`tools/fs`, `tools/exec`, `tools/web`, `tools/task`) ship ready-made, standard-library-only `tool.Tool` implementations for local workspaces, web retrieval, and planning. Filesystem and command tools support symlink-resolved root containment, and command tools can promote long-running processes to the background with live event observation.

## Wire up the standard tool sets

Construct tool sets with explicit root directories and close managed command runners when finished:

```go
package main

import (
	"context"
	"fmt"
	"log"

	"github.com/ijaidev/gojent/tools"
	"github.com/ijaidev/gojent/tools/exec"
	"github.com/ijaidev/gojent/tools/fs"
	"github.com/ijaidev/gojent/tools/web"
)

func main() {
	fsTools, err := tools.StandardFilesystemTools(fs.Config{BaseDir: "/workspace"})
	if err != nil {
		log.Fatal(err)
	}
	webTools, err := tools.StandardWebTools(web.FetchConfig{})
	if err != nil {
		log.Fatal(err)
	}
	managedExec, err := tools.NewExecTools(exec.ManagerConfig{BaseDir: "/workspace"})
	if err != nil {
		log.Fatal(err)
	}
	defer func() { _ = managedExec.Close(context.Background()) }()

	execTools := managedExec.All()
	tracker, taskTools, err := tools.StandardTaskTools()
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(len(fsTools), len(webTools), len(execTools), len(taskTools), tracker != nil)
}
```

## Filesystem sandboxing and search (`tools/fs`)

`tools.StandardFilesystemTools` returns four core tools: `read_file`, `write_file`, `edit_file`, and `list_files`. For bounded, standard-library-only file-name and content search, also register `fs.NewGlobFilesTool` and `fs.NewGrepFilesTool`:

- **Root containment:** When `BaseDir` or `AdditionalDirs` is configured, relative paths resolve against `BaseDir`, and every read, write, edit, list, glob, and grep access is verified **after symlink resolution** against all configured roots so a symlinked entry cannot escape the sandbox.
- **Annotations:** Inspection tools (`read_file`, `list_files`, `glob_files`, `grep_files`) are annotated `ReadOnly: true, Idempotent: true`, whereas `write_file` and `edit_file` are annotated `Destructive: true`.

## Managed command execution (`tools/exec`)

`tools.NewExecTools(exec.ManagerConfig{...})` creates a process `Manager` and exposes five tools (`execute_command`, `process_status`, `read_process_output`, `wait_process`, and `kill_process`):

- **Foreground-to-background promotion:** `execute_command` waits up to the foreground timeout (default 30 seconds), then promotes a still-running command to the background instead of killing it. Pass `background: true` in the tool call to start in the background immediately.
- **Opaque process handles:** Background processes are referenced by opaque handles rather than raw OS PIDs. Always call `managedExec.Close(ctx)` to terminate remaining processes on shutdown.
- **Working directory containment and host permissions:** `ManagerConfig.BaseDir` and `ManagerConfig.AdditionalDirs` constrain working directories after symlink resolution (even when `BaseDir` is empty). However, commands execute with the host user's OS permissions—always gate command tools with an [agent.Policy and Approver](/docs/core/policies) before exposing them to a model.
- **Live observer without polling:** Set `ManagerConfig.Observer` (`exec.ProcessObserver`) to receive synchronous `start`, copied stdout/stderr `output`, and `exit` `ProcessEvent` values. Observer panics are recovered so they never disrupt buffered reads or manager shutdown.
- **Foreground-only alternative:** `tools.StandardExecTools(exec.Config{...})` remains available when you only want a single synchronous `execute_command` tool without background process management.

## Web and task tools (`tools/web`, `tools/task`)

- **`tools.StandardWebTools` / `web.NewWebSearchTool`:** Provides `web_fetch` (bounded HTTP fetch with optional HTML-to-text extraction) and `web_search` backed by your `web.SearchProvider` implementation.
- **`tools.StandardTaskTools`:** Returns an in-memory, thread-safe `*task.Tracker` and `task_create`, `task_list`, and `task_update` tools for multi-step agent planning.

Browse the full `tools` API on [pkg.go.dev](https://pkg.go.dev/github.com/ijaidev/gojent/tools).
