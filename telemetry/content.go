package telemetry

import (
	"bytes"
	"encoding/json"
	"math"
	"strings"
	"unicode/utf8"

	"github.com/ijaidev/gojent/core/agent"
	"github.com/ijaidev/gojent/core/llm"
	"github.com/ijaidev/gojent/core/tool"
)

const (
	truncationEllipsis  = "..."
	capturePadBytes     = len(truncationEllipsis) + utf8.UTFMax
	partStructuralBytes = 24
)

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

// paddedBudget adds small truncation/UTF-8 slack to budget without overflowing
// when callers pass math.MaxInt or near-MaxInt values.
func paddedBudget(budget int) int {
	if budget <= 0 {
		return 0
	}
	if budget > math.MaxInt-capturePadBytes {
		return math.MaxInt
	}
	return budget + capturePadBytes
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

// boundedSlice returns at most paddedBudget(budget) bytes of s on a valid UTF-8
// boundary so intermediate allocations never grow proportional to oversized
// payloads.
func boundedSlice(s string, budget int) string {
	capBytes := paddedBudget(budget)
	if capBytes <= 0 || s == "" {
		return ""
	}
	if len(s) <= capBytes {
		return s
	}
	end := capBytes
	for end > 0 && !utf8.RuneStart(s[end]) {
		end--
	}
	return s[:end]
}

// utf8Prefix returns the longest valid UTF-8 prefix of s whose byte length is
// at most maxBytes. Because it never appends an ellipsis, the encoded JSON size
// of utf8Prefix(s, k) (and of utf8Prefix(s, k) + "...") is monotone in k.
func utf8Prefix(s string, maxBytes int) string {
	if maxBytes <= 0 || s == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(min(len(s), maxBytes))
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			runeSize := utf8.RuneLen(utf8.RuneError)
			if b.Len()+runeSize > maxBytes {
				break
			}
			b.WriteRune(utf8.RuneError)
			i++
			continue
		}
		if b.Len()+size > maxBytes {
			break
		}
		b.WriteString(s[i : i+size])
		i += size
	}
	return b.String()
}

// searchTruncatedJSON binary-searches for the longest valid UTF-8 prefix of s
// whose JSON encoding fits within maxBytes. It prefers ellipsis-marked values
// (monotone in prefix length) and falls back to bare prefixes only when even a
// 1-rune prefix plus "..." exceeds maxBytes.
func searchTruncatedJSON(s string, maxBytes int, encode func(candidate string) ([]byte, error)) (bestCandidate, bestJSON string, ok bool) {
	search := func(suffix string) (cand, enc string, found bool) {
		lo, hi := 1, min(len(s), maxBytes)
		for lo <= hi {
			mid := lo + (hi-lo)/2
			prefix := utf8Prefix(s, mid)
			if prefix == "" {
				lo = mid + 1
				continue
			}
			c := prefix + suffix
			raw, err := encode(c)
			if err != nil {
				break
			}
			if len(raw) <= maxBytes {
				cand = c
				enc = string(raw)
				found = true
				lo = mid + 1
			} else {
				hi = mid - 1
			}
		}
		return cand, enc, found
	}

	if cand, enc, found := search(truncationEllipsis); found {
		return cand, enc, true
	}
	return search("")
}

// extractSystemInstructionsJSON encodes system instructions as a GenAI-schema
// JSON array of text parts ([{"type":"text","content":"..."}]) guaranteed to be
// valid JSON of at most maxBytes, or "" if the minimum representation does not fit.
func extractSystemInstructionsJSON(maxBytes int, instructions string) string {
	if maxBytes <= 0 || instructions == "" {
		return ""
	}
	s := boundedSlice(instructions, maxBytes)
	raw, err := json.Marshal([]genAIPart{{Type: "text", Content: s}})
	if err != nil {
		return ""
	}
	if len(raw) <= maxBytes {
		return string(raw)
	}

	_, best, _ := searchTruncatedJSON(s, maxBytes, func(candidate string) ([]byte, error) {
		return json.Marshal([]genAIPart{{Type: "text", Content: candidate}})
	})
	return best
}

// extractMessagesJSON serializes messages as a valid OTel GenAI JSON message
// array bounded to at most maxBytes. FilePart payloads and ProviderData are
// omitted. Returns "" if no valid representation fits within maxBytes.
func extractMessagesJSON(maxBytes int, msgs ...llm.Message) string {
	if maxBytes <= 0 || len(msgs) == 0 {
		return ""
	}
	remaining := paddedBudget(maxBytes)
	out := make([]genAIMessage, 0, min(len(msgs), 8))
	for _, msg := range msgs {
		if remaining <= 0 {
			break
		}
		prevRemaining := remaining
		role := boundedSlice(string(msg.Role), remaining)
		remaining -= len(role) + partStructuralBytes
		if remaining <= 0 {
			remaining = prevRemaining
			break
		}
		parts := extractGenAIParts(msg.Content, &remaining)
		if len(parts) == 0 {
			remaining = prevRemaining
			continue
		}
		out = append(out, genAIMessage{
			Role:  role,
			Parts: parts,
		})
	}
	if len(out) == 0 {
		return ""
	}
	return marshalBoundedMessagesJSON(maxBytes, out)
}

func marshalBoundedMessagesJSON(maxBytes int, msgs []genAIMessage) string {
	if maxBytes <= 0 || len(msgs) == 0 {
		return ""
	}
	if raw, err := json.Marshal(msgs); err == nil && len(raw) <= maxBytes {
		return string(raw)
	}

	var fitted []genAIMessage
	best := ""
	for _, msg := range msgs {
		curMsg := genAIMessage{Role: msg.Role}
		full := false
		for _, part := range msg.Parts {
			trialMsg := genAIMessage{
				Role:  curMsg.Role,
				Parts: append(append([]genAIPart(nil), curMsg.Parts...), part),
			}
			trial := append(append([]genAIMessage(nil), fitted...), trialMsg)
			if raw, err := json.Marshal(trial); err == nil && len(raw) <= maxBytes {
				curMsg = trialMsg
				best = string(raw)
				continue
			}

			// Shrink this part's primary text payload to fit inside maxBytes.
			if shrunk, encoded, ok := shrinkPartToFit(fitted, curMsg, part, maxBytes); ok {
				curMsg.Parts = append(curMsg.Parts, shrunk)
				best = encoded
			}
			full = true
			break
		}
		if len(curMsg.Parts) > 0 {
			fitted = append(fitted, curMsg)
		}
		if full {
			break
		}
	}
	return best
}

func shrinkPartToFit(prefix []genAIMessage, curMsg genAIMessage, part genAIPart, maxBytes int) (fittedPart genAIPart, encodedJSON string, ok bool) {
	var orig string
	var setField func(p *genAIPart, v string)
	switch {
	case part.Content != "":
		orig = part.Content
		setField = func(p *genAIPart, v string) { p.Content = v }
	case part.Arguments != "":
		orig = part.Arguments
		setField = func(p *genAIPart, v string) { p.Arguments = v }
	case part.Response != "":
		orig = part.Response
		setField = func(p *genAIPart, v string) { p.Response = v }
	default:
		return genAIPart{}, "", false
	}

	cand, encoded, found := searchTruncatedJSON(orig, maxBytes, func(candidate string) ([]byte, error) {
		p := part
		setField(&p, candidate)
		trialMsg := genAIMessage{
			Role:  curMsg.Role,
			Parts: append(append([]genAIPart(nil), curMsg.Parts...), p),
		}
		trial := append(append([]genAIMessage(nil), prefix...), trialMsg)
		return json.Marshal(trial)
	})
	if !found {
		return genAIPart{}, "", false
	}
	fittedPart = part
	setField(&fittedPart, cand)
	return fittedPart, encoded, true
}

// extractGenAIParts extracts only textual/structured representations from
// message parts within the remaining byte budget. Tool metadata (CallID, Name)
// and per-part structural overhead are charged against remaining. FilePart
// binary payloads, URLs, file IDs, and ProviderData are never emitted.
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
	chargeOverhead := func() bool {
		if *remaining <= 0 {
			return false
		}
		*remaining -= partStructuralBytes
		return *remaining > 0
	}
	for _, part := range parts {
		if *remaining <= 0 {
			break
		}
		switch p := part.(type) {
		case *llm.TextPart:
			if p.Text == "" || !chargeOverhead() {
				continue
			}
			if text := consume(p.Text); text != "" {
				out = append(out, genAIPart{Type: "text", Content: text})
			}
		case *llm.RefusalPart:
			if p.Text == "" || !chargeOverhead() {
				continue
			}
			if text := consume(p.Text); text != "" {
				out = append(out, genAIPart{Type: "text", Content: text})
			}
		case *llm.ReasoningPart:
			if p.Text != "" && chargeOverhead() {
				if text := consume(p.Text); text != "" {
					out = append(out, genAIPart{Type: "reasoning", Content: text})
				}
			}
			for _, summary := range p.Summary {
				if *remaining <= 0 {
					break
				}
				if summary != "" && chargeOverhead() {
					if text := consume(summary); text != "" {
						out = append(out, genAIPart{Type: "reasoning", Content: text})
					}
				}
			}
		case *llm.ToolCallPart:
			if !chargeOverhead() {
				break
			}
			callID := consume(p.CallID)
			name := consume(p.Name)
			args := consume(boundedTrimmedBytes(p.Input, *remaining))
			if name != "" || args != "" {
				out = append(out, genAIPart{
					Type:      "tool_call",
					ID:        callID,
					Name:      name,
					Arguments: args,
				})
			}
		case *llm.ToolResultPart:
			if !chargeOverhead() {
				break
			}
			callID := consume(p.CallID)
			name := consume(p.Name)
			if text := extractBoundedResultParts(p.Content, *remaining); text != "" {
				*remaining -= len(text)
				out = append(out, genAIPart{
					Type:     "tool_call_response",
					ID:       callID,
					Name:     name,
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
	capBytes := paddedBudget(maxBytes)
	if len(parts) == 0 || capBytes <= 0 {
		return ""
	}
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
	remaining := paddedBudget(maxBytes)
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
	return marshalBoundedMessagesJSON(maxBytes, []genAIMessage{{
		Role:  string(llm.RoleAssistant),
		Parts: parts,
	}})
}

// extractToolResultText extracts bounded textual content from explicit
// res.Content parts without re-marshaling res.Data in the end hook.
func extractToolResultText(maxBytes int, res *tool.Result) string {
	if res == nil || maxBytes <= 0 || len(res.Content) == 0 {
		return ""
	}
	if text := extractBoundedResultParts(res.Content, maxBytes); text != "" {
		return truncateUTF8(text, maxBytes)
	}
	return ""
}

// boundedTrimmedBytes skips leading ASCII whitespace on raw before taking a
// bounded UTF-8-safe prefix, avoiding full-buffer conversion on large or
// whitespace-padded JSON arguments.
func boundedTrimmedBytes(raw []byte, budget int) string {
	capBytes := paddedBudget(budget)
	if capBytes <= 0 || len(raw) == 0 {
		return ""
	}
	trimmed := bytes.TrimLeft(raw, " \t\r\n")
	if len(trimmed) == 0 {
		return ""
	}
	if len(trimmed) > capBytes {
		end := capBytes
		for end > 0 && !utf8.RuneStart(trimmed[end]) {
			end--
		}
		trimmed = trimmed[:end]
	}
	return strings.TrimRight(string(trimmed), " \t\r\n")
}

func extractToolCallArgs(maxBytes int, raw json.RawMessage) string {
	if len(raw) == 0 || maxBytes <= 0 {
		return ""
	}
	return truncateUTF8(boundedTrimmedBytes(raw, maxBytes), maxBytes)
}
