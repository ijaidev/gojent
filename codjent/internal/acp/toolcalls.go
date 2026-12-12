package acp

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/ijaidev/gojent/codjent/internal/app"
)

// fileSnapshot is the content of a file before a write or edit runs.
type fileSnapshot struct {
	path    string
	oldText *string
}

// toolCallRecord remembers what a pending call affects so its completion update
// can repeat accurate metadata without re-parsing forgotten arguments.
type toolCallRecord struct {
	title     string
	kind      string
	locations []map[string]any
	file      *fileSnapshot
	newText   *string
	mcp       *mcpIdentity
	arguments map[string]any
}

// toolArguments decodes raw tool arguments. Invalid JSON yields nil; the tool
// itself reports validation errors to the model.
func toolArguments(raw string) map[string]any {
	if raw == "" {
		return nil
	}
	var arguments map[string]any
	if err := json.Unmarshal([]byte(raw), &arguments); err != nil {
		return nil
	}
	return arguments
}

func argumentString(arguments map[string]any, key string) string {
	value, _ := arguments[key].(string)
	return value
}

func argumentNumber(arguments map[string]any, key string) int {
	value, _ := arguments[key].(float64)
	return int(value)
}

// toolKind maps a tool name to the ACP tool kind.
func toolKind(name string) string {
	switch name {
	case "read_file", "list_files", "load_skill":
		return "read"
	case "glob_files", "grep_files", mcpToolSearchName:
		return "search"
	case "write_file", "edit_file":
		return "edit"
	case "execute_command", "kill_process", "process_status", "read_process_output", "wait_process":
		return "execute"
	case "subagent_spawn", "subagent_send", "subagent_wait", "subagent_status", "subagent_cancel", "subagent_cleanup", "subagent_define":
		return "other"
	default:
		return "other"
	}
}

// toolNeedsPermission reports whether a call mutates the workspace or process
// state. Unknown and external tools default to gated; read/search tools do not.
func toolNeedsPermission(name string) bool {
	switch name {
	case "write_file", "edit_file", "execute_command", "kill_process", "subagent_cleanup", "subagent_cancel":
		return true
	case "read_file", "list_files", "glob_files", "grep_files", "load_skill",
		mcpToolSearchName,
		"process_status", "read_process_output", "wait_process",
		"task_create", "task_list", "task_update", "ask_user",
		"subagent_spawn", "subagent_send", "subagent_wait",
		"subagent_status", "subagent_define":
		return false
	}
	switch toolKind(name) {
	case "read", "search":
		return false
	default:
		return true
	}
}

func toolCallNeedsPermission(subagents *app.SessionSubagents, name, rawArguments string) bool {
	if name == "subagent_spawn" || name == "subagent_send" {
		return app.SubagentToolMutates(subagents, name, rawArguments)
	}
	return toolNeedsPermission(name)
}

// toolTitle is a short human description of a call for ACP clients.
func toolTitle(name, rawArguments string) string {
	arguments := toolArguments(rawArguments)
	path := argumentString(arguments, "path")
	switch name {
	case "read_file":
		return titleWithPath("Read file", path)
	case "load_skill":
		if skillName := argumentString(arguments, "name"); skillName != "" {
			if resource := argumentString(arguments, "resource"); resource != "" {
				return "Load skill " + skillName + " (" + resource + ")"
			}
			return "Load skill " + skillName
		}
		return "Load skill"
	case "write_file":
		return titleWithPath("Write file", path)
	case "edit_file":
		return titleWithPath("Edit file", path)
	case "list_files":
		if path == "" {
			return "List files"
		}
		return "List " + path
	case "glob_files":
		if pattern := argumentString(arguments, "pattern"); pattern != "" {
			return "Find files matching " + pattern
		}
		return "Find files"
	case "grep_files":
		if query := argumentString(arguments, "query"); query != "" {
			return "Search files for " + truncateTitle(query)
		}
		return "Search files"
	case mcpToolSearchName:
		if query := argumentString(arguments, "query"); query != "" {
			return "Search MCP tools for " + truncateTitle(query)
		}
		return "Search MCP tools"
	case "execute_command":
		if command := strings.TrimSpace(argumentString(arguments, "command")); command != "" {
			return "Run " + truncateTitle(command)
		}
		return "Run command"
	case "kill_process":
		if id := argumentString(arguments, "process_id"); id != "" {
			return "Stop process " + id
		}
		return "Stop process"
	case "process_status":
		if id := argumentString(arguments, "process_id"); id != "" {
			return "Inspect process " + id
		}
		return "Inspect processes"
	case "read_process_output":
		if id := argumentString(arguments, "process_id"); id != "" {
			return "Read output of process " + id
		}
		return "Read process output"
	case "wait_process":
		if id := argumentString(arguments, "process_id"); id != "" {
			return "Wait for process " + id
		}
		return "Wait for process"
	case "task_create":
		if title := argumentString(arguments, "title"); title != "" {
			return "Create task " + truncateTitle(title)
		}
		return "Create task"
	case "task_list":
		return "List tasks"
	case "task_update":
		if id := argumentString(arguments, "id"); id != "" {
			return "Update task " + id
		}
		return "Update task"
	case "ask_user":
		return "Ask the user"
	case "subagent_spawn":
		if title := argumentString(arguments, "title"); title != "" {
			return "Spawn " + truncateTitle(title)
		}
		if profile := argumentString(arguments, "profile"); profile != "" {
			return "Spawn " + profile + " subagent"
		}
		return "Spawn subagent"
	case "subagent_send":
		if id := argumentString(arguments, "subagent_id"); id != "" {
			return "Message subagent " + id
		}
		return "Message subagent"
	case "subagent_wait":
		return "Wait for subagents"
	case "subagent_status":
		if id := argumentString(arguments, "subagent_id"); id != "" {
			return "Inspect subagent " + id
		}
		return "List subagents"
	case "subagent_cancel":
		if id := argumentString(arguments, "subagent_id"); id != "" {
			return "Cancel subagent " + id
		}
		return "Cancel subagent"
	case "subagent_cleanup":
		if id := argumentString(arguments, "subagent_id"); id != "" {
			return "Clean up subagent " + id
		}
		return "Clean up subagent"
	case "subagent_define":
		if defined := argumentString(arguments, "name"); defined != "" {
			return "Define subagent " + defined
		}
		return "Define subagent"
	default:
		if name == "" {
			return "Tool call"
		}
		return "Run " + name
	}
}

func titleWithPath(base, path string) string {
	if path == "" {
		return base
	}
	return base + " " + path
}

const maxTitleTargetRunes = 80

func truncateTitle(value string) string {
	value = strings.Join(strings.Fields(value), " ")
	if utf8.RuneCountInString(value) <= maxTitleTargetRunes {
		return value
	}
	runes := []rune(value)
	return string(runes[:maxTitleTargetRunes]) + "..."
}

// toolLocations lists the workspace paths a call affects. A nil snapshot is
// allowed; it only adds line numbers to edit calls.
func (sess *session) toolLocations(name, rawArguments string, snapshot *fileSnapshot) []map[string]any {
	arguments := toolArguments(rawArguments)
	switch name {
	case "read_file":
		path, ok := sess.locationPath(argumentString(arguments, "path"))
		if !ok {
			return nil
		}
		location := map[string]any{"path": path}
		if line := argumentNumber(arguments, "start_line"); line > 0 {
			location["line"] = line
		}
		return []map[string]any{location}
	case "write_file":
		path, ok := sess.locationPath(argumentString(arguments, "path"))
		if !ok {
			return nil
		}
		return []map[string]any{{"path": path}}
	case "edit_file":
		path := ""
		if snapshot != nil {
			path = snapshot.path
		} else if resolved, ok := sess.locationPath(argumentString(arguments, "path")); ok {
			path = resolved
		}
		if path == "" {
			return nil
		}
		location := map[string]any{"path": path}
		if snapshot != nil {
			if line := snapshot.firstLine(argumentString(arguments, "old_string")); line > 0 {
				location["line"] = line
			}
		}
		return []map[string]any{location}
	case "list_files", "glob_files", "grep_files":
		path := argumentString(arguments, "path")
		if path == "" {
			return nil
		}
		resolved, ok := sess.locationPath(path)
		if !ok {
			return nil
		}
		return []map[string]any{{"path": resolved}}
	default:
		return nil
	}
}

// toolCallFields builds the fields shared by tool_call, tool_call_update, and
// permission requests.
func (sess *session) toolCallFields(callID, name, rawArguments, status string, snapshot *fileSnapshot) map[string]any {
	return sess.toolCallFieldsWithSnapshot(callID, name, rawArguments, status, snapshot, nil)
}

func (sess *session) toolCallFieldsWithSnapshot(callID, name, rawArguments, status string, snapshot *fileSnapshot, mcpSnap *mcpRunSnapshot) map[string]any {
	fields := map[string]any{
		"toolCallId": callID,
		"title":      toolTitle(name, rawArguments),
		"kind":       toolKind(name),
		"status":     status,
	}
	if name != "" {
		fields["name"] = name
	}
	arguments := toolArguments(rawArguments)
	if identity, mcpArgs, _, _, _ := sess.resolveMCPCall(name, rawArguments, mcpSnap); identity != nil {
		// External tools carry their original identity so clients can render
		// them natively and never mistake them for a built-in tool.
		fields["title"] = "Run MCP " + identity.server + "." + identity.tool
		fields["kind"] = "other"
		fields["_meta"] = mcpToolMeta(identity)
		fields["rawInput"] = mcpToolRawInput(identity, mcpArgs)
	} else if arguments != nil {
		fields["rawInput"] = arguments
	}
	if locations := sess.toolLocations(name, rawArguments, snapshot); len(locations) > 0 {
		fields["locations"] = locations
	}
	if content := sess.pendingDiff(name, rawArguments, snapshot); len(content) > 0 {
		fields["content"] = content
	}
	return fields
}

// pendingDiff previews a write or edit before it runs. It returns nil when the
// change cannot be described without guessing.
func (sess *session) pendingDiff(name, rawArguments string, snapshot *fileSnapshot) []map[string]any {
	return diffContent(snapshot, snapshottedText(snapshot, name, toolArguments(rawArguments)))
}

// completedDiff reports the change a finished write or edit made. The new text
// was computed before execution so a later edit cannot rewrite this update.
func (sess *session) completedDiff(record *toolCallRecord) []map[string]any {
	if record == nil {
		return nil
	}
	return diffContent(record.file, record.newText)
}

// diffContent renders one ACP v2 diff block for a captured file change.
func diffContent(snapshot *fileSnapshot, newText *string) []map[string]any {
	if snapshot == nil || snapshot.path == "" || newText == nil {
		return nil
	}
	operation := "add"
	if snapshot.oldText != nil {
		operation = "modify"
	}
	block := map[string]any{
		"type": "diff",
		"changes": []map[string]any{{
			"operation": operation,
			"path":      snapshot.path,
			"fileType":  "text",
		}},
	}
	if patch := formatGitPatch(snapshot.path, snapshot.oldText, *newText); patch != "" {
		block["patch"] = map[string]any{
			"format": "git_patch",
			"text":   patch,
		}
	}
	return []map[string]any{block}
}

const (
	diffContextLines = 3
	maxLCSCells      = 250_000
)

type diffOp uint8

const (
	diffEqual diffOp = iota
	diffDelete
	diffInsert
)

type diffLine struct {
	op       diffOp
	text     string
	oldIndex int
	newIndex int
}

// formatGitPatch builds an ACP v2 git_patch section using native absolute paths
// without Git's a/ or b/ prefixes.
func formatGitPatch(path string, oldText *string, newText string) string {
	quotedPath := quoteGitPatchPath(path)
	if oldText == nil {
		newLines, newTrailing := splitDiffLines(newText)
		var out strings.Builder
		fmt.Fprintf(&out, "diff --git %s %s\n", quotedPath, quotedPath)
		out.WriteString("new file mode 100644\n")
		out.WriteString("--- /dev/null\n")
		fmt.Fprintf(&out, "+++ %s\n", quotedPath)
		if len(newLines) > 0 {
			fmt.Fprintf(&out, "@@ -0,0 +%s @@\n", formatHunkRange(1, len(newLines)))
			for _, line := range newLines {
				out.WriteByte('+')
				out.WriteString(line)
				out.WriteByte('\n')
			}
			if !newTrailing {
				out.WriteString("\\ No newline at end of file\n")
			}
		}
		return out.String()
	}
	if *oldText == newText {
		return ""
	}

	oldLines, oldTrailing := splitDiffLines(*oldText)
	newLines, newTrailing := splitDiffLines(newText)
	edits := computeDiffEdits(oldLines, newLines)

	var out strings.Builder
	fmt.Fprintf(&out, "diff --git %s %s\n", quotedPath, quotedPath)
	fmt.Fprintf(&out, "--- %s\n", quotedPath)
	fmt.Fprintf(&out, "+++ %s\n", quotedPath)
	writeUnifiedHunks(&out, edits, len(oldLines), oldTrailing, len(newLines), newTrailing)
	return out.String()
}

func splitDiffLines(text string) (lines []string, trailingNewline bool) {
	if text == "" {
		return nil, false
	}
	trailingNewline = strings.HasSuffix(text, "\n")
	if trailingNewline {
		text = text[:len(text)-1]
	}
	return strings.Split(text, "\n"), trailingNewline
}

func computeDiffEdits(oldLines, newLines []string) []diffLine {
	prefix := 0
	for prefix < len(oldLines) && prefix < len(newLines) && oldLines[prefix] == newLines[prefix] {
		prefix++
	}
	oldEnd := len(oldLines)
	newEnd := len(newLines)
	for oldEnd > prefix && newEnd > prefix && oldLines[oldEnd-1] == newLines[newEnd-1] {
		oldEnd--
		newEnd--
	}

	edits := make([]diffLine, 0, len(oldLines)+len(newLines))
	for i := 0; i < prefix; i++ {
		edits = append(edits, diffLine{op: diffEqual, text: oldLines[i], oldIndex: i, newIndex: i})
	}

	midOld := oldLines[prefix:oldEnd]
	midNew := newLines[prefix:newEnd]
	if len(midOld)*len(midNew) <= maxLCSCells {
		edits = append(edits, lcsDiffEdits(midOld, midNew, prefix, prefix)...)
	} else {
		for i, line := range midOld {
			edits = append(edits, diffLine{op: diffDelete, text: line, oldIndex: prefix + i, newIndex: -1})
		}
		for i, line := range midNew {
			edits = append(edits, diffLine{op: diffInsert, text: line, oldIndex: -1, newIndex: prefix + i})
		}
	}

	for i := 0; i < len(oldLines)-oldEnd; i++ {
		edits = append(edits, diffLine{
			op:       diffEqual,
			text:     oldLines[oldEnd+i],
			oldIndex: oldEnd + i,
			newIndex: newEnd + i,
		})
	}
	return edits
}

func lcsDiffEdits(oldLines, newLines []string, oldOffset, newOffset int) []diffLine {
	m, n := len(oldLines), len(newLines)
	if m == 0 && n == 0 {
		return nil
	}
	dp := make([]int, (m+1)*(n+1))
	stride := n + 1
	for i := m - 1; i >= 0; i-- {
		for j := n - 1; j >= 0; j-- {
			switch {
			case oldLines[i] == newLines[j]:
				dp[i*stride+j] = dp[(i+1)*stride+(j+1)] + 1
			case dp[(i+1)*stride+j] >= dp[i*stride+(j+1)]:
				dp[i*stride+j] = dp[(i+1)*stride+j]
			default:
				dp[i*stride+j] = dp[i*stride+(j+1)]
			}
		}
	}

	edits := make([]diffLine, 0, m+n)
	i, j := 0, 0
	for i < m || j < n {
		switch {
		case i < m && j < n && oldLines[i] == newLines[j]:
			edits = append(edits, diffLine{op: diffEqual, text: oldLines[i], oldIndex: oldOffset + i, newIndex: newOffset + j})
			i++
			j++
		case i < m && (j == n || dp[(i+1)*stride+j] >= dp[i*stride+(j+1)]):
			edits = append(edits, diffLine{op: diffDelete, text: oldLines[i], oldIndex: oldOffset + i, newIndex: -1})
			i++
		default:
			edits = append(edits, diffLine{op: diffInsert, text: newLines[j], oldIndex: -1, newIndex: newOffset + j})
			j++
		}
	}
	return edits
}

func writeUnifiedHunks(out *strings.Builder, edits []diffLine, oldTotal int, oldTrailing bool, newTotal int, newTrailing bool) {
	equalEOFChanged := func(item diffLine) (oldHasNewline, newHasNewline, changed bool) {
		oldHasNewline = item.oldIndex != oldTotal-1 || oldTrailing
		newHasNewline = item.newIndex != newTotal-1 || newTrailing
		return oldHasNewline, newHasNewline, oldHasNewline != newHasNewline
	}

	type span struct{ start, end int }
	var hunks []span
	for idx, edit := range edits {
		changed := edit.op != diffEqual
		if !changed {
			_, _, changed = equalEOFChanged(edit)
		}
		if !changed {
			continue
		}
		start := max(0, idx-diffContextLines)
		end := min(len(edits), idx+diffContextLines+1)
		if len(hunks) > 0 && start <= hunks[len(hunks)-1].end {
			hunks[len(hunks)-1].end = max(hunks[len(hunks)-1].end, end)
		} else {
			hunks = append(hunks, span{start: start, end: end})
		}
	}

	for _, hunk := range hunks {
		slice := edits[hunk.start:hunk.end]
		oldStart, oldCount := 0, 0
		newStart, newCount := 0, 0
		for _, item := range slice {
			if item.op != diffInsert {
				if oldCount == 0 {
					oldStart = item.oldIndex + 1
				}
				oldCount++
			}
			if item.op != diffDelete {
				if newCount == 0 {
					newStart = item.newIndex + 1
				}
				newCount++
			}
		}
		fmt.Fprintf(out, "@@ -%s +%s @@\n", formatHunkRange(oldStart, oldCount), formatHunkRange(newStart, newCount))
		for _, item := range slice {
			switch item.op {
			case diffEqual:
				oldHasNewline, newHasNewline, eofChanged := equalEOFChanged(item)
				if eofChanged {
					out.WriteByte('-')
					out.WriteString(item.text)
					out.WriteByte('\n')
					if !oldHasNewline {
						out.WriteString("\\ No newline at end of file\n")
					}
					out.WriteByte('+')
					out.WriteString(item.text)
					out.WriteByte('\n')
					if !newHasNewline {
						out.WriteString("\\ No newline at end of file\n")
					}
					continue
				}
				out.WriteByte(' ')
				out.WriteString(item.text)
				out.WriteByte('\n')
				if !oldHasNewline {
					out.WriteString("\\ No newline at end of file\n")
				}
			case diffDelete:
				out.WriteByte('-')
				out.WriteString(item.text)
				out.WriteByte('\n')
				if item.oldIndex == oldTotal-1 && !oldTrailing {
					out.WriteString("\\ No newline at end of file\n")
				}
			case diffInsert:
				out.WriteByte('+')
				out.WriteString(item.text)
				out.WriteByte('\n')
				if item.newIndex == newTotal-1 && !newTrailing {
					out.WriteString("\\ No newline at end of file\n")
				}
			}
		}
	}
}

func formatHunkRange(start, count int) string {
	if count == 1 {
		return strconv.Itoa(start)
	}
	return fmt.Sprintf("%d,%d", start, count)
}

func quoteGitPatchPath(path string) string {
	needsQuote := false
	for i := 0; i < len(path); i++ {
		c := path[i]
		if c <= 0x20 || c == 0x7f || c == '"' || c == '\\' {
			needsQuote = true
			break
		}
	}
	if !needsQuote {
		return path
	}
	var out strings.Builder
	out.WriteByte('"')
	for i := 0; i < len(path); i++ {
		c := path[i]
		switch c {
		case '\\':
			out.WriteString(`\\`)
		case '"':
			out.WriteString(`\"`)
		case '\n':
			out.WriteString(`\n`)
		case '\r':
			out.WriteString(`\r`)
		case '\t':
			out.WriteString(`\t`)
		default:
			if c < 0x20 || c == 0x7f {
				fmt.Fprintf(&out, "\\%03o", c)
			} else {
				out.WriteByte(c)
			}
		}
	}
	out.WriteByte('"')
	return out.String()
}

func snapshottedText(snapshot *fileSnapshot, name string, arguments map[string]any) *string {
	if snapshot == nil {
		return nil
	}
	switch name {
	case "write_file":
		if content, ok := arguments["content"].(string); ok {
			return &content
		}
	case "edit_file":
		if snapshot.oldText == nil {
			return nil
		}
		oldString := argumentString(arguments, "old_string")
		if oldString == "" || !strings.Contains(*snapshot.oldText, oldString) {
			return nil
		}
		newString, _ := arguments["new_string"].(string)
		updated := strings.ReplaceAll(*snapshot.oldText, oldString, newString)
		return &updated
	}
	return nil
}

// firstLine returns the 1-based line where oldString first occurs, or zero.
func (snapshot *fileSnapshot) firstLine(oldString string) int {
	if snapshot == nil || snapshot.oldText == nil || oldString == "" {
		return 0
	}
	index := strings.Index(*snapshot.oldText, oldString)
	if index < 0 {
		return 0
	}
	return strings.Count((*snapshot.oldText)[:index], "\n") + 1
}

// snapshotFile captures a write or edit target before the tool runs.
func (sess *session) snapshotFile(name, rawArguments string) *fileSnapshot {
	switch name {
	case "write_file", "edit_file":
	default:
		return nil
	}
	path, ok := sess.locationPath(argumentString(toolArguments(rawArguments), "path"))
	if !ok {
		return nil
	}
	snapshot := &fileSnapshot{path: path}
	if text, ok := sess.readContainedText(path); ok {
		snapshot.oldText = &text
	}
	return snapshot
}

// readContainedText reads a file only when it stays inside the session roots
// after symlink resolution.
func (sess *session) readContainedText(path string) (string, bool) {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", false
	}
	contained := false
	for _, root := range sess.resolvedRoots {
		if withinPath(root, resolved) {
			contained = true
			break
		}
	}
	if !contained {
		return "", false
	}
	data, err := os.ReadFile(resolved)
	if err != nil || !utf8.Valid(data) {
		return "", false
	}
	return string(data), true
}

// locationPath turns a tool path argument into an absolute path inside the
// session roots, or reports that it escapes them.
func (sess *session) locationPath(path string) (string, bool) {
	if path == "" || strings.TrimSpace(path) == "" {
		return "", false
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(sess.cwd, path)
	}
	path = filepath.Clean(path)
	if !sess.containsPath(path) {
		return "", false
	}
	return path, true
}

func (sess *session) containsPath(path string) bool {
	for _, root := range sess.roots {
		if withinPath(root, path) {
			return true
		}
	}
	return false
}

// withinPath reports whether path is root itself or lies beneath it.
func withinPath(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}
