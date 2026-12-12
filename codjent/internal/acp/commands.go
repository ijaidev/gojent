package acp

import (
	"fmt"
	"strings"
	"unicode/utf8"

	codharness "github.com/ijaidev/gojent/codjent/internal/harness"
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

// availableCommands lists the built-in commands and the discovered skills for
// the session (workspace .agents/skills plus user-global ~/.agents/skills).
// Each skill is advertised as a "$<name>" entry so ACP clients can present it
// in their skill menu.
func (sess *session) availableCommands() []availableCommand {
	commands := builtinCommands()
	seen := make(map[string]struct{}, len(commands))
	for _, command := range commands {
		seen[strings.ToLower(command.Name)] = struct{}{}
	}
	catalog := sess.skills
	if catalog == nil {
		var additionalDirs []string
		if len(sess.roots) > 1 {
			additionalDirs = sess.roots[1:]
		}
		catalog = codharness.DiscoverSkills(codharness.SkillsConfig{
			Cwd:            sess.cwd,
			AdditionalDirs: additionalDirs,
		})
	}
	skills := catalog.Skills()
	for i := range skills {
		skill := &skills[i]
		name := "$" + skill.Name
		key := strings.ToLower(name)
		if _, duplicate := seen[key]; duplicate {
			continue
		}
		seen[key] = struct{}{}
		commands = append(commands, availableCommand{
			Type:        "command",
			Name:        name,
			Description: skill.Description,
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
