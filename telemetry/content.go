package telemetry

import (
	"encoding/json"
	"strings"
	"unicode/utf8"

	"github.com/ijaidev/gojent/core/agent"
	"github.com/ijaidev/gojent/core/llm"
	"github.com/ijaidev/gojent/core/tool"
)

const truncationEllipsis = "..."

// truncateUTF8 truncates s to at most maxBytes without splitting a multi-byte
// UTF-8 rune, appending "..." when truncated if space permits.
func truncateUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 || s == "" {
		return ""
	}
	if len(s) <= maxBytes && utf8.ValidString(s) {
		return s
	}

	limit := maxBytes
	appendEllipsis := false
	if len(s) > maxBytes && maxBytes > len(truncationEllipsis) {
		limit = maxBytes - len(truncationEllipsis)
		appendEllipsis = true
	}

	var b strings.Builder
	b.Grow(min(len(s), maxBytes))
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			runeSize := utf8.RuneLen(utf8.RuneError)
			if b.Len()+runeSize > limit {
				break
			}
			b.WriteRune(utf8.RuneError)
			i++
			continue
		}
		if b.Len()+size > limit {
			break
		}
		b.WriteString(s[i : i+size])
		i += size
	}
	if appendEllipsis {
		b.WriteString(truncationEllipsis)
	}
	return b.String()
}

func extractMessagesText(msgs ...llm.Message) string {
	if len(msgs) == 0 {
		return ""
	}
	var lines []string
	for _, msg := range msgs {
		if text := extractMessageText(msg); text != "" {
			lines = append(lines, text)
		}
	}
	return strings.Join(lines, "\n")
}

func extractMessageText(msg llm.Message) string {
	body := extractPartsText(msg.Content)
	if body == "" {
		return ""
	}
	if msg.Role == "" {
		return body
	}
	return string(msg.Role) + ": " + body
}

// extractPartsText extracts only textual representations from message parts.
// FilePart binary payloads, URLs, file IDs, and ProviderData are never emitted.
func extractPartsText(parts []llm.Part) string {
	if len(parts) == 0 {
		return ""
	}
	var segments []string
	for _, part := range parts {
		switch p := part.(type) {
		case *llm.TextPart:
			if p.Text != "" {
				segments = append(segments, p.Text)
			}
		case *llm.RefusalPart:
			if p.Text != "" {
				segments = append(segments, p.Text)
			}
		case *llm.ReasoningPart:
			if p.Text != "" {
				segments = append(segments, p.Text)
			}
			for _, summary := range p.Summary {
				if summary != "" {
					segments = append(segments, summary)
				}
			}
		case *llm.ToolCallPart:
			if callText := formatToolCallText(p.Name, p.Input); callText != "" {
				segments = append(segments, callText)
			}
		case *llm.ToolResultPart:
			if resText := extractResultContentText(p.Content); resText != "" {
				segments = append(segments, resText)
			}
		case *llm.FilePart:
			// Never emit binary bytes, inline media blobs, URLs, or file IDs.
		}
	}
	return strings.Join(segments, "\n")
}

func extractResultContentText(parts []llm.Part) string {
	if len(parts) == 0 {
		return ""
	}
	var segments []string
	for _, part := range parts {
		switch p := part.(type) {
		case *llm.TextPart:
			if p.Text != "" {
				segments = append(segments, p.Text)
			}
		case *llm.RefusalPart:
			if p.Text != "" {
				segments = append(segments, p.Text)
			}
		case *llm.FilePart:
			// Never emit FilePart media or binary payloads.
		}
	}
	return strings.Join(segments, "\n")
}

func formatToolCallText(name string, input json.RawMessage) string {
	args := strings.TrimSpace(string(input))
	switch {
	case name != "" && args != "":
		return name + "(" + args + ")"
	case name != "":
		return name
	default:
		return args
	}
}

func extractRunOutputText(resp *agent.Response) string {
	if resp == nil {
		return ""
	}
	for i := len(resp.Messages) - 1; i >= 0; i-- {
		if resp.Messages[i].Role != llm.RoleAssistant {
			continue
		}
		if text := extractMessageText(resp.Messages[i]); text != "" {
			return text
		}
	}
	var segments []string
	if resp.Thinking != "" {
		segments = append(segments, resp.Thinking)
	}
	if resp.Text != "" {
		segments = append(segments, resp.Text)
	}
	return strings.Join(segments, "\n")
}

func extractToolResultText(res *tool.Result) string {
	if res == nil {
		return ""
	}
	if text := extractResultContentText(res.Content); text != "" {
		return text
	}
	if len(res.Content) == 0 && res.Data != nil {
		parts, err := res.Parts()
		if err == nil {
			return extractResultContentText(parts)
		}
	}
	return ""
}

func extractToolCallArgs(raw json.RawMessage) string {
	return strings.TrimSpace(string(raw))
}
