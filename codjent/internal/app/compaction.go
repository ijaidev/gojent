package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/ijaidev/gojent/core/llm"
)

const (
	// compactionPartLimit bounds one text, tool-call, or tool-result field in
	// the summarization transcript.
	compactionPartLimit = 8 << 10
	// compactionSummaryPrefix labels the stored message so later turns and
	// replay treat it as retained context rather than a new user request.
	compactionSummaryPrefix = "Summary of the conversation so far (older messages were compacted):\n\n"
	compactionInstructions  = `You compact a coding-agent conversation so it can continue in a fresh context.
Write one concise but complete summary of the conversation below.
Keep decisions, the current task state, important files and commands, unresolved issues, and user preferences. Do not invent facts. Reply with the summary only.`
)

// Compaction is one explicit, in-flight transcript compaction. StartCompaction
// reserves the thread; Run performs the model call and atomic replacement;
// Release clears the reservation after terminal updates are emitted.
type Compaction struct {
	// ID identifies this compaction in progress updates.
	ID string

	service      *Service
	threadID     string
	thread       *Thread
	history      []*Message
	instructions string
	ctx          context.Context
	cancel       context.CancelFunc
	stopService  func() bool
}

// CompactionResult is a successful compaction's outcome.
type CompactionResult struct {
	// ID matches Compaction.ID.
	ID string
	// Summary is the model-generated summary without the stored-message prefix.
	Summary string
}

// StartCompaction validates a thread and reserves it for explicit `/compact`
// work. The caller must call Run exactly once, then Release after emitting the
// terminal updates.
func (s *Service) StartCompaction(ctx context.Context, threadID, instructions string) (*Compaction, error) {
	instructions = strings.TrimSpace(instructions)
	if len(instructions) > maxMessageContentBytes {
		return nil, fmt.Errorf(
			"%w: compaction instructions exceed the %d KiB limit",
			ErrInvalidInput,
			maxMessageContentBytes>>10,
		)
	}
	id := newID("cmp")

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, ErrClosed
	}
	s.clearFinishedActiveLocked(threadID)
	if s.activeByThread[threadID] != "" {
		s.mu.Unlock()
		return nil, ErrThreadBusy
	}
	thread, err := s.store.GetThread(ctx, threadID)
	if err != nil {
		s.mu.Unlock()
		return nil, err
	}
	s.normalizeThread(thread)
	history, err := s.store.ListMessages(ctx, threadID)
	if err != nil {
		s.mu.Unlock()
		return nil, err
	}
	if len(history) == 0 {
		s.mu.Unlock()
		return nil, fmt.Errorf("%w: thread has no conversation history to compact", ErrInvalidInput)
	}

	compactionCtx, cancel := context.WithCancel(ctx)
	// A closing service must stop compaction even when the transport context
	// outlives it.
	stopService := context.AfterFunc(s.ctx, cancel)
	s.activeByThread[threadID] = "compaction:" + id
	s.wg.Add(1)
	s.mu.Unlock()

	return &Compaction{
		ID:           id,
		service:      s,
		threadID:     threadID,
		thread:       thread,
		history:      history,
		instructions: instructions,
		ctx:          compactionCtx,
		cancel:       cancel,
		stopService:  stopService,
	}, nil
}

// Cancel stops an in-flight compaction. A canceled compaction never writes
// replacement history.
func (c *Compaction) Cancel() {
	c.cancel()
}

// Run summarizes the captured transcript and, only on success, atomically
// replaces the stored history with one summary message. progress receives
// summary text deltas in order. Run must be called exactly once, and Release
// must be called after the terminal updates are emitted.
func (c *Compaction) Run(progress func(string)) (result *CompactionResult, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			result = nil
			err = fmt.Errorf("compaction panicked: %v", recovered)
		}
	}()

	model, err := c.service.models.NewModel(c.ctx, c.thread.Provider, c.thread.Model)
	if err != nil {
		if c.ctx.Err() != nil {
			return nil, ErrCompactionCanceled
		}
		return nil, fmt.Errorf("create model: %w", err)
	}

	request, err := compactionRequest(c.history, c.instructions, model.Info())
	if err != nil {
		return nil, err
	}
	if err := request.Validate(); err != nil {
		return nil, fmt.Errorf("compaction request: %w", err)
	}

	summary, err := streamCompactionSummary(c.ctx, model, request, progress)
	if err != nil {
		if c.ctx.Err() != nil {
			return nil, ErrCompactionCanceled
		}
		return nil, err
	}
	summary = strings.TrimSpace(summary)
	if summary == "" {
		return nil, errors.New("compaction: model returned an empty summary")
	}
	if c.ctx.Err() != nil {
		return nil, ErrCompactionCanceled
	}

	message := &Message{
		ID:        newID("msg"),
		ThreadID:  c.threadID,
		Payload:   llm.UserMessageWithParts(llm.NewTextPart(compactionSummaryPrefix + summary)),
		CreatedAt: nowUTC(),
	}
	if err := c.service.store.ReplaceMessages(c.ctx, c.threadID, message); err != nil {
		if c.ctx.Err() != nil {
			return nil, ErrCompactionCanceled
		}
		return nil, fmt.Errorf("replace history: %w", err)
	}
	return &CompactionResult{ID: c.ID, Summary: summary}, nil
}

// Release clears the thread reservation and unblocks service shutdown. Call
// it exactly once after emitting the terminal compaction and idle updates.
func (c *Compaction) Release() {
	c.stopService()
	c.cancel()
	c.service.mu.Lock()
	if c.service.activeByThread[c.threadID] == "compaction:"+c.ID {
		delete(c.service.activeByThread, c.threadID)
	}
	c.service.mu.Unlock()
	c.service.wg.Done()
}

// streamCompactionSummary consumes a model stream and returns its text.
func streamCompactionSummary(ctx context.Context, model llm.Model, request *llm.Request, progress func(string)) (summary string, err error) {
	streamer, ok := model.(llm.Streamer)
	if !ok {
		response, err := model.Generate(ctx, request)
		if err != nil {
			return "", err
		}
		if err := validateCompactionResponse(response); err != nil {
			return "", err
		}
		summary := response.Message.Text()
		if summary != "" && progress != nil {
			progress(summary)
		}
		return summary, nil
	}

	stream, err := streamer.Stream(ctx, request)
	if err != nil {
		return "", err
	}
	defer func() {
		if closeErr := stream.Close(); closeErr != nil && err == nil {
			err = fmt.Errorf("close compaction stream: %w", closeErr)
		}
	}()

	assembler := llm.NewAssembler(llm.RoleAssistant)
	var emitted streamedText
	for {
		event, recvErr := stream.Recv()
		if errors.Is(recvErr, io.EOF) {
			break
		}
		if recvErr != nil {
			return "", recvErr
		}
		if applyErr := assembler.Apply(event); applyErr != nil {
			return "", fmt.Errorf("compaction stream: %w", applyErr)
		}
		switch ev := event.(type) {
		case llm.PartStart:
			textPart, ok := ev.Part.(*llm.TextPart)
			if !ok || textPart.Text == "" {
				continue
			}
			if chunk := emitted.delta(0, ev.Index, textPart.Text, true); chunk != "" && progress != nil {
				progress(chunk)
			}
		case llm.PartDelta:
			if ev.Kind != llm.PartTypeText {
				continue
			}
			if chunk := emitted.delta(0, ev.Index, ev.Text, ev.Replace); chunk != "" && progress != nil {
				progress(chunk)
			}
		}
	}

	response, err := assembler.Finish()
	if err != nil {
		return "", fmt.Errorf("compaction stream: %w", err)
	}
	if err := validateCompactionResponse(response); err != nil {
		return "", err
	}
	return response.Message.Text(), nil
}

func validateCompactionResponse(response *llm.Response) error {
	if response == nil {
		return errors.New("compaction: model returned no response")
	}
	switch response.Message.Status {
	case "", llm.MessageStatusCompleted:
	default:
		return fmt.Errorf("compaction: incomplete model response (%s)", response.Message.Status)
	}
	switch response.FinishReason {
	case "", llm.FinishReasonStop:
	default:
		return fmt.Errorf("compaction: model stopped before finishing (%s)", response.FinishReason)
	}
	return nil
}

// compactionRequest builds a single-user-message summarization request. The
// transcript is flattened text so provider replay never sees stale tool calls
// or results.
func compactionRequest(history []*Message, instructions string, info llm.Info) (*llm.Request, error) {
	limit := compactionTranscriptLimit(info, len(instructions))
	if limit <= 0 {
		return nil, fmt.Errorf("%w: compaction instructions leave no room for conversation transcript", ErrInvalidInput)
	}
	var prompt strings.Builder
	prompt.WriteString(compactionInstructions)
	if instructions != "" {
		prompt.WriteString("\n\nPreserve these details from the user's instructions:\n")
		prompt.WriteString(instructions)
	}
	prompt.WriteString("\n\nConversation transcript:\n\n")
	prompt.WriteString(compactionTranscript(history, limit))
	return &llm.Request{Messages: []llm.Message{llm.UserMessage(prompt.String())}}, nil
}

// compactionTranscriptLimit estimates how many transcript characters fit in
// one model request. It reserves a quarter of the context window for the
// summary, subtracts the instructions and prompt overhead, and shrinks with
// small context windows instead of clamping the transcript up.
func compactionTranscriptLimit(info llm.Info, instructionBytes int) int {
	overhead := len(compactionInstructions) + instructionBytes + 256
	if info.Limits.ContextWindow <= 0 {
		limit := 256_000 - overhead
		if limit < 0 {
			return 0
		}
		return limit
	}
	contextTokens := info.Limits.ContextWindow
	outputTokens := info.Limits.MaxOutput
	if outputTokens <= 0 {
		outputTokens = contextTokens / 4
	}
	if outputTokens < contextTokens/4 {
		outputTokens = contextTokens / 4
	}
	if outputTokens > contextTokens/2 {
		outputTokens = contextTokens / 2
	}
	inputChars := (contextTokens - outputTokens) * 3

	limit := inputChars - overhead
	if limit < 0 {
		limit = 0
	}
	if limit > 600_000 {
		limit = 600_000
	}
	return limit
}

func compactionTranscript(history []*Message, limit int) string {
	var builder strings.Builder
	for _, message := range history {
		if message == nil {
			continue
		}
		text := compactionMessageText(message)
		if text == "" {
			continue
		}
		switch message.Payload.Role {
		case llm.RoleUser:
			builder.WriteString("User:\n")
		case llm.RoleAssistant:
			builder.WriteString("Assistant:\n")
		case llm.RoleSystem, llm.RoleDeveloper:
			builder.WriteString("System:\n")
		default:
			builder.WriteString("Message:\n")
		}
		builder.WriteString(text)
		builder.WriteString("\n\n")
	}
	transcript := strings.TrimSpace(builder.String())
	if transcript == "" {
		return "[The conversation contains no textual content.]"
	}
	return truncateCompactionTail(transcript, limit)
}

func compactionMessageText(message *Message) string {
	parts := make([]string, 0, len(message.Payload.Content))
	for _, part := range message.Payload.Content {
		switch typed := part.(type) {
		case *llm.TextPart:
			if text := strings.TrimSpace(typed.Text); text != "" {
				parts = append(parts, truncateCompactionPart(text))
			}
		case *llm.RefusalPart:
			if text := strings.TrimSpace(typed.Text); text != "" {
				parts = append(parts, "[refusal] "+truncateCompactionPart(text))
			}
		case *llm.FilePart:
			switch {
			case strings.HasPrefix(typed.MIMEType, "image/"):
				parts = append(parts, "[image "+typed.MIMEType+"]")
			case typed.URL != "":
				parts = append(parts, "[file "+typed.Filename+" "+typed.URL+"]")
			case typed.Filename != "":
				parts = append(parts, "[file "+typed.Filename+"]")
			default:
				parts = append(parts, "[file]")
			}
		case *llm.ToolCallPart:
			parts = append(parts, fmt.Sprintf(
				"[tool call %s %s]", typed.Name, truncateCompactionPart(string(typed.Input))))
		case *llm.ToolResultPart:
			parts = append(parts, fmt.Sprintf(
				"[tool result %s (%s): %s]",
				typed.Name, typed.Status, truncateCompactionPart(typed.Text())))
		}
	}
	return strings.Join(parts, "\n")
}

func truncateCompactionPart(text string) string {
	runes := []rune(text)
	if len(runes) <= compactionPartLimit {
		return text
	}
	return string(runes[:compactionPartLimit]) + "…[truncated]"
}

// truncateCompactionTail keeps the most recent transcript, which matters most
// for continuing work, when the full history would exceed the request budget.
func truncateCompactionTail(text string, limit int) string {
	if limit < 0 {
		limit = 0
	}
	runes := []rune(text)
	if len(runes) <= limit {
		return text
	}
	const marker = "[Earlier transcript omitted during compaction.]"
	if limit == 0 {
		return marker
	}
	return marker + "\n" + string(runes[len(runes)-limit:])
}
