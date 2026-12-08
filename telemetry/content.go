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

type genAIMessage struct {
	Role  string      `json:"role,omitempty"`
	Parts []genAIPart `json:"parts"`
}

type genAIPart struct {
	Type      string `json:"type"`
	Content   string `json:"content,omitempty"`
	ID        string `json:"id,omitempty"`
	Name      string `json:"name,omitempty"`
	Arguments string `json:"arguments,omitempty"`
	Response  string `json:"response,omitempty"`
}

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

// boundedText returns at most budget+1 bytes of s (preserving valid UTF-8
// boundaries when slicing) so intermediate buffers never grow proportional to
// oversized payloads.
func boundedSlice(s string, budget int) string {
	if budget <= 0 || s == "" {
		return ""
	}
	capBytes := budget + len(truncationEllipsis) + utf8.UTFMax
	if len(s) <= capBytes {
		return s
	}
	// Back up to a valid UTF-8 rune start so slicing doesn't corrupt a rune.
	end := capBytes
	for end > 0 && !utf8.RuneStart(s[end]) {
		end--
	}
	return s[:end]
}

// extractMessagesJSON serializes messages as an OTel GenAI JSON message array
// bounded to at most maxBytes. FilePart payloads and ProviderData are omitted.
func extractMessagesJSON(maxBytes int, msgs ...llm.Message) string {
	if maxBytes <= 0 || len(msgs) == 0 {
		return ""
	}
	remaining := maxBytes + len(truncationEllipsis) + utf8.UTFMax
	out := make([]genAIMessage, 0, min(len(msgs), 8))
	for _, msg := range msgs {
		if remaining <= 0 {
			break
		}
		parts := extractGenAIParts(msg.Content, &remaining)
		if len(parts) == 0 {
			continue
		}
		out = append(out, genAIMessage{
			Role:  string(msg.Role),
			Parts: parts,
		})
	}
	if len(out) == 0 {
		return ""
	}
	raw, err := json.Marshal(out)
	if err != nil {
		return ""
	}
	return truncateUTF8(string(raw), maxBytes)
}

// extractGenAIParts extracts only textual/structured representations from
// message parts within the remaining byte budget. FilePart binary payloads,
// URLs, file IDs, and ProviderData are never emitted.
func extractGenAIParts(parts []llm.Part, remaining *int) []genAIPart {
	if len(parts) == 0 || *remaining <= 0 {
		return nil
	}
	var out []genAIPart
	consume := func(s string) string {
		if *remaining <= 0 || s == "" {
			return ""
		}
		s = boundedSlice(s, *remaining)
		*remaining -= len(s)
		return s
	}
	for _, part := range parts {
		if *remaining <= 0 {
			break
		}
		switch p := part.(type) {
		case *llm.TextPart:
			if text := consume(p.Text); text != "" {
				out = append(out, genAIPart{Type: "text", Content: text})
			}
		case *llm.RefusalPart:
			if text := consume(p.Text); text != "" {
				out = append(out, genAIPart{Type: "text", Content: text})
			}
		case *llm.ReasoningPart:
			if text := consume(p.Text); text != "" {
				out = append(out, genAIPart{Type: "reasoning", Content: text})
			}
			for _, summary := range p.Summary {
				if *remaining <= 0 {
					break
				}
				if text := consume(summary); text != "" {
					out = append(out, genAIPart{Type: "reasoning", Content: text})
				}
			}
		case *llm.ToolCallPart:
			args := consume(strings.TrimSpace(string(p.Input)))
			if p.Name != "" || args != "" {
				out = append(out, genAIPart{
					Type:      "tool_call",
					ID:        p.CallID,
					Name:      p.Name,
					Arguments: args,
				})
			}
		case *llm.ToolResultPart:
			if text := extractBoundedResultParts(p.Content, *remaining); text != "" {
				*remaining -= len(text)
				out = append(out, genAIPart{
					Type:     "tool_call_response",
					ID:       p.CallID,
					Name:     p.Name,
					Response: text,
				})
			}
		case *llm.FilePart:
			// Never emit binary bytes, inline media blobs, URLs, or file IDs.
		}
	}
	return out
}

func extractBoundedResultParts(parts []llm.Part, maxBytes int) string {
	if len(parts) == 0 || maxBytes <= 0 {
		return ""
	}
	capBytes := maxBytes + len(truncationEllipsis) + utf8.UTFMax
	var b strings.Builder
	for _, part := range parts {
		if b.Len() >= capBytes {
			break
		}
		var text string
		switch p := part.(type) {
		case *llm.TextPart:
			text = p.Text
		case *llm.RefusalPart:
			text = p.Text
		case *llm.FilePart:
			// Never emit FilePart media or binary payloads.
			continue
		default:
			continue
		}
		if text == "" {
			continue
		}
		if b.Len() > 0 {
			b.WriteByte('\n')
		}
		rem := capBytes - b.Len()
		if rem <= 0 {
			break
		}
		b.WriteString(boundedSlice(text, rem))
	}
	return b.String()
}

func extractRunOutputJSON(maxBytes int, resp *agent.Response) string {
	if resp == nil || maxBytes <= 0 {
		return ""
	}
	for i := len(resp.Messages) - 1; i >= 0; i-- {
		if resp.Messages[i].Role != llm.RoleAssistant {
			continue
		}
		if out := extractMessagesJSON(maxBytes, resp.Messages[i]); out != "" {
			return out
		}
	}
	var parts []genAIPart
	remaining := maxBytes + len(truncationEllipsis) + utf8.UTFMax
	if resp.Thinking != "" && remaining > 0 {
		s := boundedSlice(resp.Thinking, remaining)
		remaining -= len(s)
		parts = append(parts, genAIPart{Type: "reasoning", Content: s})
	}
	if resp.Text != "" && remaining > 0 {
		s := boundedSlice(resp.Text, remaining)
		parts = append(parts, genAIPart{Type: "text", Content: s})
	}
	if len(parts) == 0 {
		return ""
	}
	raw, err := json.Marshal([]genAIMessage{{
		Role:  string(llm.RoleAssistant),
		Parts: parts,
	}})
	if err != nil {
		return ""
	}
	return truncateUTF8(string(raw), maxBytes)
}

func extractToolResultText(maxBytes int, res *tool.Result) string {
	if res == nil || maxBytes <= 0 {
		return ""
	}
	if text := extractBoundedResultParts(res.Content, maxBytes); text != "" {
		return truncateUTF8(text, maxBytes)
	}
	if len(res.Content) == 0 && res.Data != nil {
		parts, err := res.Parts()
		if err == nil {
			if text := extractBoundedResultParts(parts, maxBytes); text != "" {
				return truncateUTF8(text, maxBytes)
			}
		}
	}
	return ""
}

func extractToolCallArgs(maxBytes int, raw json.RawMessage) string {
	if len(raw) == 0 || maxBytes <= 0 {
		return ""
	}
	trimmed := strings.TrimSpace(boundedSlice(string(raw), maxBytes))
	return truncateUTF8(trimmed, maxBytes)
}
