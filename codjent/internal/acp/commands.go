package acp

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	// workspaceSkillsDir is the conventional location for workspace skills.
	// Only metadata is read; skill scripts are never executed.
	workspaceSkillsDir = ".agents/skills"
	// maxSkillScanEntries bounds directory entries and skill files visited per
	// session setup.
	maxSkillScanEntries = 512
	// maxSkillScanBytes bounds the total skill metadata read per session setup.
	maxSkillScanBytes = 1 << 20
	// maxSkillFileBytes bounds one SKILL.md read.
	maxSkillFileBytes = 64 << 10
	// maxSkillDescriptionBytes bounds one advertised description.
	maxSkillDescriptionBytes = 1024
	// maxSkillNameBytes bounds one advertised skill name.
	maxSkillNameBytes = 128
)

// availableCommand is one ACP available command entry. ACP v2 requires the
// command type discriminator.
type availableCommand struct {
	Type        string        `json:"type"`
	Name        string        `json:"name"`
	Description string        `json:"description"`
	Input       *commandInput `json:"input,omitempty"`
}

// commandInput advertises that all text after the command name is its input.
type commandInput struct {
	Type string `json:"type"`
	Hint string `json:"hint"`
}

// builtinCommands are the commands every ACP session offers.
func builtinCommands() []availableCommand {
	return []availableCommand{{
		Type:        "command",
		Name:        "compact",
		Description: "Summarize the conversation to free context. Add instructions to control what is preserved.",
		Input: &commandInput{
			Type: "text",
			Hint: "Optional instructions describing what to preserve",
		},
	}}
}

// availableCommands lists the built-in commands and the workspace skills under
// the session's root set. A skill is advertised as a "$<name>" entry so ACP
// clients can present it in their skill menu.
func (sess *session) availableCommands() []availableCommand {
	commands := builtinCommands()
	seen := make(map[string]struct{}, len(commands))
	for _, command := range commands {
		seen[strings.ToLower(command.Name)] = struct{}{}
	}
	for _, skill := range discoverWorkspaceSkills(sess.resolvedRoots) {
		name := "$" + skill.name
		key := strings.ToLower(name)
		if _, duplicate := seen[key]; duplicate {
			continue
		}
		seen[key] = struct{}{}
		commands = append(commands, availableCommand{
			Type:        "command",
			Name:        name,
			Description: skill.description,
		})
	}
	return commands
}

// announceAvailableCommands emits the session's complete command list and
// returns it for the setup response.
func (s *Server) announceAvailableCommands(sess *session) []availableCommand {
	commands := sess.availableCommands()
	s.notifySessionUpdate(sess.id, map[string]any{
		"sessionUpdate":     "available_commands_update",
		"availableCommands": commands,
	})
	return commands
}

type workspaceSkill struct {
	name        string
	description string
}

// skillScanBudget bounds one session's workspace skill scan.
type skillScanBudget struct {
	entries int
	bytes   int64
}

func (b *skillScanBudget) takeEntry() bool {
	if b.entries <= 0 {
		return false
	}
	b.entries--
	return true
}

func (b *skillScanBudget) takeBytes(count int64) bool {
	if count > b.bytes {
		return false
	}
	b.bytes -= count
	return true
}

// discoverWorkspaceSkills reads skill metadata from each root's
// .agents/skills directory. Malformed skills, oversized files, and symlink
// targets escaping the root set are skipped rather than failing session setup.
func discoverWorkspaceSkills(roots []string) []workspaceSkill {
	budget := &skillScanBudget{entries: maxSkillScanEntries, bytes: maxSkillScanBytes}
	seen := make(map[string]struct{})
	seenDirs := make(map[string]struct{})
	var skills []workspaceSkill
	for _, root := range roots {
		if root == "" {
			continue
		}
		skillsDir, ok := containedPath(roots, filepath.Join(root, workspaceSkillsDir))
		if !ok {
			continue
		}
		info, err := os.Stat(skillsDir)
		if err != nil || !info.IsDir() {
			continue
		}
		entries, err := readSkillEntries(skillsDir, budget.entries)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if !budget.takeEntry() {
				return skills
			}
			if !entry.IsDir() && entry.Type()&fs.ModeSymlink == 0 {
				continue
			}
			dir, ok := containedPath(roots, filepath.Join(skillsDir, entry.Name()))
			if !ok {
				continue
			}
			info, err := os.Stat(dir)
			if err != nil || !info.IsDir() {
				continue
			}
			if _, duplicate := seenDirs[dir]; duplicate {
				continue
			}
			seenDirs[dir] = struct{}{}
			skill, ok := readWorkspaceSkill(roots, dir, budget)
			if !ok {
				continue
			}
			if _, duplicate := seen[skill.name]; duplicate {
				continue
			}
			seen[skill.name] = struct{}{}
			skills = append(skills, skill)
		}
	}
	return skills
}

// readSkillEntries reads at most limit directory entries so a large workspace
// directory cannot force an unbounded allocation.
func readSkillEntries(dir string, limit int) ([]fs.DirEntry, error) {
	if limit <= 0 {
		return nil, nil
	}
	file, err := os.Open(dir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	return file.ReadDir(limit)
}

// readWorkspaceSkill reads one bounded SKILL.md and parses its frontmatter.
func readWorkspaceSkill(roots []string, dir string, budget *skillScanBudget) (workspaceSkill, bool) {
	path, ok := containedPath(roots, filepath.Join(dir, "SKILL.md"))
	if !ok {
		return workspaceSkill{}, false
	}
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxSkillFileBytes {
		return workspaceSkill{}, false
	}
	if !budget.takeEntry() || !budget.takeBytes(info.Size()) {
		return workspaceSkill{}, false
	}
	data, err := readBoundedFile(path, maxSkillFileBytes)
	if err != nil {
		return workspaceSkill{}, false
	}
	name, description, ok := parseSkillMetadata(data)
	if !ok {
		return workspaceSkill{}, false
	}
	return workspaceSkill{name: name, description: description}, true
}

func readBoundedFile(path string, limit int64) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, errors.New("file exceeds the skill metadata limit")
	}
	return data, nil
}

// containedPath resolves path and reports whether its target stays within one
// of the already resolved roots.
func containedPath(roots []string, path string) (string, bool) {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", false
	}
	resolved = filepath.Clean(resolved)
	for _, root := range roots {
		if pathWithin(root, resolved) {
			return resolved, true
		}
	}
	return "", false
}

// pathWithin reports whether path is root itself or lies beneath it. Both
// values must already be cleaned and resolved to the same form.
func pathWithin(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

var skillNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9:_-]*$`)

// parseSkillMetadata reads the name and description from a SKILL.md
// frontmatter block. It accepts only simple scalar values and block
// descriptions; anything else is treated as a malformed skill.
func parseSkillMetadata(data []byte) (skillName, skillDescription string, ok bool) {
	if !utf8.Valid(data) {
		return "", "", false
	}
	lines := strings.Split(string(data), "\n")
	if len(lines) == 0 || strings.TrimRight(lines[0], "\r") != "---" {
		return "", "", false
	}
	closing := -1
	for index := 1; index < len(lines); index++ {
		if strings.TrimRight(lines[index], "\r") == "---" {
			closing = index
			break
		}
	}
	if closing == -1 {
		return "", "", false
	}

	var sawName, sawDescription bool
	header := lines[1:closing]
	for index := 0; index < len(header); index++ {
		line := strings.TrimRight(header[index], "\r")
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t") {
			// Nested metadata and continuations of unknown keys are ignored;
			// only name and description are read.
			continue
		}
		key, raw, ok := strings.Cut(trimmed, ":")
		if !ok {
			continue
		}
		key = strings.TrimSpace(key)
		switch key {
		case "name":
			if sawName {
				return "", "", false
			}
			sawName = true
			value, valid := yamlScalar(raw)
			if !valid || value == "" || len(value) > maxSkillNameBytes ||
				!skillNamePattern.MatchString(value) {
				return "", "", false
			}
			skillName = value
		case "description":
			if sawDescription {
				return "", "", false
			}
			sawDescription = true
			value, consumed, valid := yamlDescription(header, index, raw)
			if !valid {
				return "", "", false
			}
			skillDescription = truncateText(value, maxSkillDescriptionBytes)
			if skillDescription == "" {
				return "", "", false
			}
			index += consumed
		}
	}
	if skillName == "" || skillDescription == "" {
		return "", "", false
	}
	return skillName, skillDescription, true
}

// yamlDescription parses a scalar or block description starting at index. It
// returns the description and how many following lines it consumed.
func yamlDescription(lines []string, index int, raw string) (description string, consumed int, ok bool) {
	value := strings.TrimSpace(raw)
	switch value {
	case "|", "|-", "|+", ">", ">-", ">+":
		style := value[0]
		var block []string
		baseIndent := -1
		next := index + 1
		for ; next < len(lines); next++ {
			line := strings.TrimRight(lines[next], "\r")
			if strings.TrimSpace(line) == "" {
				block = append(block, "")
				continue
			}
			indent := len(line) - len(strings.TrimLeft(line, " "))
			if indent == 0 || strings.HasPrefix(line, "\t") {
				break
			}
			if baseIndent == -1 {
				baseIndent = indent
			}
			if indent < baseIndent {
				break
			}
			block = append(block, line[baseIndent:])
		}
		for len(block) > 0 && strings.TrimSpace(block[len(block)-1]) == "" {
			block = block[:len(block)-1]
		}
		var text string
		if style == '|' {
			text = strings.Join(block, "\n")
		} else {
			text = strings.Join(nonEmptyLines(block), " ")
		}
		text = strings.TrimSpace(text)
		if text == "" {
			return "", 0, false
		}
		return text, next - index - 1, true
	default:
		if strings.HasPrefix(value, "|") || strings.HasPrefix(value, ">") {
			return "", 0, false
		}
		scalar, ok := yamlScalar(raw)
		if !ok || scalar == "" {
			return "", 0, false
		}
		return scalar, 0, true
	}
}

func nonEmptyLines(lines []string) []string {
	result := make([]string, 0, len(lines))
	for _, line := range lines {
		if strings.TrimSpace(line) != "" {
			result = append(result, line)
		}
	}
	return result
}

// yamlScalar reads one quoted or plain scalar. Multi-line scalars are not
// supported.
func yamlScalar(raw string) (string, bool) {
	value := strings.TrimSpace(raw)
	if value == "" {
		return "", false
	}
	if len(value) >= 2 {
		switch {
		case value[0] == '"' && value[len(value)-1] == '"':
			if unquoted, err := strconv.Unquote(value); err == nil {
				return unquoted, true
			}
			return strings.ReplaceAll(value[1:len(value)-1], `\"`, `"`), true
		case value[0] == '\'' && value[len(value)-1] == '\'':
			return strings.ReplaceAll(value[1:len(value)-1], "''", "'"), true
		}
	}
	return value, true
}

// truncateText cuts text at or below limit bytes without splitting a rune.
func truncateText(text string, limit int) string {
	text = strings.TrimSpace(text)
	if len(text) <= limit {
		return text
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(text[cut]) {
		cut--
	}
	return strings.TrimSpace(text[:cut])
}

// noticeText makes a client-supplied name safe for one plain-text line.
func noticeText(value string, limit int) string {
	value = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return ' '
		}
		return r
	}, value)
	return truncateText(value, limit)
}

func mcpUnavailableTitle(name string) string {
	name = noticeText(name, 120)
	if name == "" {
		name = "unnamed"
	}
	return fmt.Sprintf("MCP server %q unavailable", name)
}
