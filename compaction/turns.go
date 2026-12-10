package compaction

import "github.com/ijaidev/gojent/core/llm"

// Turn represents an atomic conversational unit grouping a user turn (or
// leading non-user segment) together with its dependent assistant messages,
// tool calls, and corresponding tool-result messages.
//
// Any slice reconstructed from whole Turns passes llm.ValidateTranscript when the
// original transcript did, and preserves Message.Provider and PartMeta.Provider
// metadata on retained messages.
type Turn struct {
	// Messages holds deep copies of the messages belonging to this turn.
	Messages []llm.Message
	// Start is the zero-based inclusive start index of this turn in the slice
	// passed to SplitTurns.
	Start int
	// End is the zero-based exclusive end index of this turn in the slice
	// passed to SplitTurns.
	End int
}

// SplitSystemPrefix separates any leading RoleSystem or RoleDeveloper
// messages from the remaining conversational messages. Both returned slices
// are deep-copied (nil when empty).
func SplitSystemPrefix(messages []llm.Message) (prefix, rest []llm.Message) {
	n := leadingInstructionCount(messages)
	return llm.CloneMessages(messages[:n]), llm.CloneMessages(messages[n:])
}

// SplitTurns segments conversational messages (skipping any leading RoleSystem
// or RoleDeveloper prefix) into atomic Turns so tool calls and their matching
// tool-result messages are never split apart.
//
// Each Turn.Messages slice is deep-copied, and Start/End record the [Start:End)
// span within messages.
func SplitTurns(messages []llm.Message) []Turn {
	start := leadingInstructionCount(messages)
	if start >= len(messages) {
		return nil
	}

	var turns []Turn
	turnStart := -1
	pendingLocalCalls := 0

	for i := start; i < len(messages); i++ {
		msg := messages[i]
		switch {
		case turnStart < 0:
			turnStart = i
		case msg.Role == llm.RoleUser:
			if pendingLocalCalls > 0 || len(msg.ToolResults()) > 0 {
				// Tool results in Gojent are RoleUser messages paired with the
				// immediately preceding assistant tool-call message.
				pendingLocalCalls = 0
				continue
			}
			turns = append(turns, Turn{
				Messages: llm.CloneMessages(messages[turnStart:i]),
				Start:    turnStart,
				End:      i,
			})
			turnStart = i
		}

		if msg.Role == llm.RoleAssistant {
			pendingLocalCalls += countLocalToolCalls(msg)
		}
	}

	if turnStart >= 0 && turnStart < len(messages) {
		turns = append(turns, Turn{
			Messages: llm.CloneMessages(messages[turnStart:]),
			Start:    turnStart,
			End:      len(messages),
		})
	}
	return turns
}

// JoinTurns flattens turns into a single deep-copied message slice.
func JoinTurns(turns []Turn) []llm.Message {
	total := 0
	for i := range turns {
		total += len(turns[i].Messages)
	}
	if total == 0 {
		return nil
	}
	out := make([]llm.Message, 0, total)
	for i := range turns {
		out = append(out, llm.CloneMessages(turns[i].Messages)...)
	}
	return out
}

func leadingInstructionCount(messages []llm.Message) int {
	i := 0
	for i < len(messages) && isInstructionRole(messages[i].Role) {
		i++
	}
	return i
}

func isInstructionRole(role llm.Role) bool {
	return role == llm.RoleSystem || role == llm.RoleDeveloper
}

func countLocalToolCalls(msg llm.Message) int {
	count := 0
	for _, call := range msg.ToolCalls() {
		switch call.EffectiveKind() {
		case llm.ToolKindFunction, llm.ToolKindCustom, llm.ToolKindMCP:
			count++
		}
	}
	return count
}
