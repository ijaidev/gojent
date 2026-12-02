package acp

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ijaidev/gojent/core/llm"
	"github.com/ijaidev/gojent/providers/mockllm"
)

func writeWorkspaceSkill(t *testing.T, root, name, description string) string {
	t.Helper()
	dir := filepath.Join(root, ".agents", "skills", name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("create skill dir: %v", err)
	}
	content := fmt.Sprintf("---\nname: %s\ndescription: %q\n---\n\n# %s\n", name, description, name)
	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(content), 0o600); err != nil {
		t.Fatalf("write SKILL.md: %v", err)
	}
	return dir
}

func findUpdate(notifications []map[string]any, kind string) map[string]any {
	var found map[string]any
	for _, message := range notifications {
		if message["method"] != "session/update" {
			continue
		}
		params, _ := message["params"].(map[string]any)
		update, _ := params["update"].(map[string]any)
		if update["sessionUpdate"] == kind {
			found = update
		}
	}
	return found
}

func commandNames(t *testing.T, commands any) map[string]map[string]any {
	t.Helper()
	list, ok := commands.([]any)
	if !ok {
		t.Fatalf("availableCommands = %T", commands)
	}
	byName := make(map[string]map[string]any, len(list))
	for _, item := range list {
		command, _ := item.(map[string]any)
		name, _ := command["name"].(string)
		if name == "" {
			t.Fatalf("command has no name: %v", command)
		}
		byName[name] = command
	}
	return byName
}

func requireCommand(t *testing.T, commands any, name string) map[string]any {
	t.Helper()
	byName := commandNames(t, commands)
	command := byName[name]
	if command == nil {
		t.Fatalf("availableCommands missing %q: %v", name, byName)
	}
	if command["type"] != "command" {
		t.Fatalf("command %q type = %v", name, command["type"])
	}
	if description, _ := command["description"].(string); strings.TrimSpace(description) == "" {
		t.Fatalf("command %q has no description: %v", name, command)
	}
	return command
}

func TestSessionNewAdvertisesCommandsAndWorkspaceSkills(t *testing.T) {
	h := newHarness(t, func() llm.Model { return mockllm.New("unused") })
	initializeHarness(t, h)

	cwd := t.TempDir()
	extra := t.TempDir()
	writeWorkspaceSkill(t, cwd, "review", "Review a pull request for correctness.")
	writeWorkspaceSkill(t, extra, "docs", "Write user documentation.")

	malformed := filepath.Join(cwd, ".agents", "skills", "broken")
	if err := os.MkdirAll(malformed, 0o755); err != nil {
		t.Fatalf("create malformed skill dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(malformed, "SKILL.md"), []byte("---\nname: broken\n"), 0o600); err != nil {
		t.Fatalf("write malformed SKILL.md: %v", err)
	}

	outside := t.TempDir()
	writeWorkspaceSkill(t, outside, "escape", "This skill escapes the workspace.")
	if err := os.Symlink(
		filepath.Join(outside, ".agents", "skills", "escape"),
		filepath.Join(cwd, ".agents", "skills", "escape"),
	); err != nil {
		t.Fatalf("create escaping symlink: %v", err)
	}

	response, notifications := h.call(2, "session/new", map[string]any{
		"cwd":                   cwd,
		"additionalDirectories": []string{extra},
	})
	result := resultOf(t, response)
	commands := result["availableCommands"]
	for _, name := range []string{"compact", "$review", "$docs"} {
		requireCommand(t, commands, name)
	}
	for _, name := range []string{"$escape", "$broken"} {
		if _, ok := commandNames(t, commands)[name]; ok {
			t.Fatalf("availableCommands includes %q: %v", name, commands)
		}
	}
	for _, kind := range []string{"available_commands_update", "notice"} {
		if update := findUpdate(notifications, kind); update != nil {
			t.Fatalf("session/new emitted %s before its response: %v", kind, notifications)
		}
	}

	update := h.nextUpdate("available_commands_update")
	for _, name := range []string{"compact", "$review", "$docs"} {
		requireCommand(t, update["availableCommands"], name)
	}
}

func TestSessionResumeAdvertisesCommandsAndWorkspaceSkills(t *testing.T) {
	h := newHarness(t, func() llm.Model { return mockllm.New("unused") })
	initializeHarness(t, h)

	cwd := t.TempDir()
	writeWorkspaceSkill(t, cwd, "review", "Review a change.")
	sessionID := createSession(t, h, 2, cwd, nil)

	response, _ := h.call(3, "session/close", map[string]any{"sessionId": sessionID})
	resultOf(t, response)

	writeWorkspaceSkill(t, cwd, "docs", "Write docs.")
	response, notifications := h.call(4, "session/resume", map[string]any{
		"sessionId": sessionID,
		"cwd":       cwd,
	})
	result := resultOf(t, response)
	for _, name := range []string{"compact", "$review", "$docs"} {
		requireCommand(t, result["availableCommands"], name)
	}
	update := findUpdate(notifications, "available_commands_update")
	if update == nil {
		t.Fatalf("session/resume emitted no available_commands_update: %v", notifications)
	}
	for _, name := range []string{"compact", "$review", "$docs"} {
		requireCommand(t, update["availableCommands"], name)
	}
}

func TestFirstPromptEmitsSessionInfoUpdate(t *testing.T) {
	h := newHarness(t, func() llm.Model { return mockllm.New("done") })
	initializeHarness(t, h)
	sessionID := createSession(t, h, 2, t.TempDir(), nil)

	response, notifications := h.call(3, "session/prompt", map[string]any{
		"sessionId": sessionID,
		"prompt":    []any{map[string]any{"type": "text", "text": "first message"}},
	})
	resultOf(t, response)
	update := findUpdate(notifications, "session_info_update")
	if update == nil {
		t.Fatalf("first prompt emitted no session_info_update: %v", notifications)
	}
	if update["title"] != "first message" {
		t.Fatalf("session_info_update title = %v", update["title"])
	}
	updatedAt, _ := update["updatedAt"].(string)
	if _, err := time.Parse(time.RFC3339Nano, updatedAt); err != nil {
		t.Fatalf("session_info_update updatedAt = %q: %v", updatedAt, err)
	}

	for {
		update := h.nextUpdate("")
		if update["sessionUpdate"] == "state_update" && update["state"] == "idle" {
			break
		}
	}

	response, notifications = h.call(4, "session/prompt", map[string]any{
		"sessionId": sessionID,
		"prompt":    []any{map[string]any{"type": "text", "text": "second message"}},
	})
	resultOf(t, response)
	if update := findUpdate(notifications, "session_info_update"); update != nil {
		t.Fatalf("second prompt re-emitted session_info_update: %v", update)
	}
	for {
		update := h.nextUpdate("")
		if update["sessionUpdate"] == "state_update" && update["state"] == "idle" {
			break
		}
	}
}

func TestSessionNewEmitsMCPNoticeForFailedServer(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "unavailable", http.StatusInternalServerError)
	}))
	defer server.Close()

	const secret = "Bearer notice-test-secret"
	h := newHarness(t, func() llm.Model { return mockllm.New("unused") })
	initializeHarnessWith(t, h, map[string]any{
		"session": map[string]any{"notices": map[string]any{}},
	})

	response, notifications := h.call(2, "session/new", map[string]any{
		"cwd": t.TempDir(),
		"mcpServers": []any{
			map[string]any{
				"type": "http",
				"name": "remote",
				"url":  server.URL + "/mcp?token=url-secret",
				"headers": []any{
					map[string]any{"name": "Authorization", "value": secret},
				},
			},
		},
	})
	resultOf(t, response)
	update := findUpdate(notifications, "notice")
	if update != nil {
		t.Fatalf("session/new emitted notice before its response: %v", notifications)
	}
	if update := findUpdate(notifications, "available_commands_update"); update != nil {
		t.Fatalf("session/new emitted commands before its response: %v", notifications)
	}
	h.nextUpdate("available_commands_update")
	update = h.nextUpdate("notice")
	if update["severity"] != "warning" {
		t.Fatalf("notice severity = %v", update["severity"])
	}
	title, _ := update["title"].(string)
	if !strings.Contains(title, "remote") {
		t.Fatalf("notice title = %q", title)
	}
	if description, _ := update["description"].(string); strings.TrimSpace(description) == "" {
		t.Fatalf("notice description = %v", update["description"])
	}

	encoded, err := json.Marshal(update)
	if err != nil {
		t.Fatalf("marshal notice: %v", err)
	}
	for _, value := range []string{secret, "url-secret"} {
		if strings.Contains(string(encoded), value) {
			t.Fatalf("notice leaked %q: %s", value, encoded)
		}
		if strings.Contains(h.logs.String(), value) {
			t.Fatalf("logs leaked %q: %s", value, h.logs.String())
		}
	}
}

func TestSessionNewNoticeRequiresClientCapability(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "unavailable", http.StatusInternalServerError)
	}))
	defer server.Close()

	h := newHarness(t, func() llm.Model { return mockllm.New("unused") })
	initializeHarness(t, h)
	response, notifications := h.call(2, "session/new", map[string]any{
		"cwd": t.TempDir(),
		"mcpServers": []any{
			map[string]any{"type": "http", "name": "remote", "url": server.URL},
		},
	})
	result := resultOf(t, response)
	sessionID, _ := result["sessionId"].(string)
	if sessionID == "" {
		t.Fatalf("session/new returned no sessionId: %v", result)
	}
	if update := findUpdate(notifications, "notice"); update != nil {
		t.Fatalf("notice emitted without client capability: %v", update)
	}
	h.nextUpdate("available_commands_update")
	response, notifications = h.call(3, "session/close", map[string]any{"sessionId": sessionID})
	resultOf(t, response)
	if update := findUpdate(notifications, "notice"); update != nil {
		t.Fatalf("notice emitted without client capability: %v", update)
	}
}

func TestParseSkillMetadata(t *testing.T) {
	tests := []struct {
		name            string
		content         string
		wantOK          bool
		wantName        string
		wantDescription string
	}{
		{
			name:            "plain",
			content:         "---\nname: review\ndescription: Review a change.\n---\n\nBody.\n",
			wantOK:          true,
			wantName:        "review",
			wantDescription: "Review a change.",
		},
		{
			name:            "quoted",
			content:         "---\nname: review\ndescription: \"Review: `this` change.\"\n---\n",
			wantOK:          true,
			wantName:        "review",
			wantDescription: "Review: `this` change.",
		},
		{
			name:            "block",
			content:         "---\nname: review\ndescription: |\n  Review a change.\n  Check tests.\n---\n",
			wantOK:          true,
			wantName:        "review",
			wantDescription: "Review a change.\nCheck tests.",
		},
		{
			name:            "crlf",
			content:         "---\r\nname: review\r\ndescription: Review a change.\r\n---\r\n",
			wantOK:          true,
			wantName:        "review",
			wantDescription: "Review a change.",
		},
		{
			name:            "nested metadata",
			content:         "---\nname: review\ndescription: Review a change.\nlicense: MIT\nmetadata:\n  author: test\n---\n",
			wantOK:          true,
			wantName:        "review",
			wantDescription: "Review a change.",
		},
		{
			name:    "missing closing",
			content: "---\nname: review\ndescription: Review.\n",
		},
		{
			name:    "missing name",
			content: "---\ndescription: Review.\n---\n",
		},
		{
			name:    "missing description",
			content: "---\nname: review\n---\n",
		},
		{
			name:    "invalid name",
			content: "---\nname: review this\ndescription: Review.\n---\n",
		},
		{
			name:    "duplicate name",
			content: "---\nname: review\nname: review\ndescription: Review.\n---\n",
		},
		{
			name:    "invalid utf8",
			content: "---\nname: review\ndescription: \xff\n---\n",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			name, description, ok := parseSkillMetadata([]byte(test.content))
			if ok != test.wantOK {
				t.Fatalf("ok = %v, want %v", ok, test.wantOK)
			}
			if !ok {
				return
			}
			if name != test.wantName || description != test.wantDescription {
				t.Fatalf("metadata = (%q, %q), want (%q, %q)",
					name, description, test.wantName, test.wantDescription)
			}
		})
	}
}

func TestWorkspaceSkillScanSkipsOversizedFile(t *testing.T) {
	root := t.TempDir()
	writeWorkspaceSkill(t, root, "review", "Review a change.")
	big := filepath.Join(root, ".agents", "skills", "big")
	if err := os.MkdirAll(big, 0o755); err != nil {
		t.Fatalf("create big skill dir: %v", err)
	}
	content := "---\nname: big\ndescription: Too big.\n---\n" + strings.Repeat("x", maxSkillFileBytes)
	if err := os.WriteFile(filepath.Join(big, "SKILL.md"), []byte(content), 0o600); err != nil {
		t.Fatalf("write big SKILL.md: %v", err)
	}

	skills := discoverWorkspaceSkills(resolveSessionRoots([]string{root}))
	if len(skills) != 1 || skills[0].name != "review" {
		t.Fatalf("skills = %+v, want only review", skills)
	}
}

func TestContainedPathRejectsEscapingSymlink(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("resolve root: %v", err)
	}
	outside := t.TempDir()
	target := filepath.Join(outside, "skill.md")
	if err := os.WriteFile(target, []byte("outside"), 0o600); err != nil {
		t.Fatalf("write outside file: %v", err)
	}
	link := filepath.Join(root, "skill.md")
	if err := os.Symlink(target, link); err != nil {
		t.Fatalf("create symlink: %v", err)
	}
	if _, ok := containedPath([]string{root}, link); ok {
		t.Fatal("containedPath accepted a symlink escaping the root")
	}

	inside := filepath.Join(root, "inside.md")
	if err := os.WriteFile(inside, []byte("inside"), 0o600); err != nil {
		t.Fatalf("write inside file: %v", err)
	}
	resolved, ok := containedPath([]string{root}, inside)
	if !ok || resolved != inside {
		t.Fatalf("containedPath = (%q, %v), want (%q, true)", resolved, ok, inside)
	}
}
