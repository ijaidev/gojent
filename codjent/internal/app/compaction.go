package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"

	"github.com/ijaidev/gojent/compaction"
	"github.com/ijaidev/gojent/core/agent"
	"github.com/ijaidev/gojent/core/llm"
	"github.com/ijaidev/gojent/core/session"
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
// reserves the thread; Run performs the model call and atomic checkpoint write;
// Release clears the reservation after terminal updates are emitted.
type Compaction struct {
	// ID identifies this compaction in progress updates.
	ID string

	service        *Service
	threadID       string
	thread         *Thread
	activeMessages []llm.Message
	rawOffset      int
	prefixHash     string
	instructions   string
	ctx            context.Context
	cancel         context.CancelFunc
	stopService    func() bool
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
	rawLLM := messagesToLLM(history)
	activeMessages, err := s.materializeMessages(ctx, threadID, rawLLM)
	if err != nil {
		s.mu.Unlock()
		return nil, err
	}
	prefixHash, err := hashCompactionMessages(rawLLM)
	if err != nil {
		s.mu.Unlock()
		return nil, fmt.Errorf("compaction: hash raw transcript: %w", err)
	}

	compactionCtx, cancel := context.WithCancel(ctx)
	// A closing service must stop compaction even when the transport context
	// outlives it.
	stopService := context.AfterFunc(s.ctx, cancel)
	s.activeByThread[threadID] = "compaction:" + id
	s.wg.Add(1)
	s.mu.Unlock()

	return &Compaction{
		ID:             id,
		service:        s,
		threadID:       threadID,
		thread:         thread,
		activeMessages: activeMessages,
		rawOffset:      len(rawLLM),
		prefixHash:     prefixHash,
		instructions:   instructions,
		ctx:            compactionCtx,
		cancel:         cancel,
		stopService:    stopService,
	}, nil
}

// Cancel stops an in-flight compaction. A canceled compaction never writes
// replacement history.
func (c *Compaction) Cancel() {
	c.cancel()
}

// Run summarizes the captured materialized transcript and, only on success,
// atomically records a non-destructive checkpoint covering the raw thread
// history without deleting stored messages. progress receives summary text
// deltas in order. Run must be called exactly once, and Release must be called
// after the terminal updates are emitted.
func (c *Compaction) Run(progress func(string)) (result *CompactionResult, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			result = nil
			err = fmt.Errorf("compaction panicked: %v", recovered)
		}
	}()

	runCtx := session.NewContext(c.ctx, session.Session{ID: c.threadID})
	model, err := c.service.models.NewModel(runCtx, c.thread.Provider, c.thread.Model)
	if err != nil {
		if c.ctx.Err() != nil {
			return nil, ErrCompactionCanceled
		}
		return nil, fmt.Errorf("create model: %w", err)
	}

	request, err := compactionRequest(c.activeMessages, c.instructions, model.Info())
	if err != nil {
		return nil, err
	}
	if err := request.Validate(); err != nil {
		return nil, fmt.Errorf("compaction request: %w", err)
	}

	summary, err := streamCompactionSummary(runCtx, model, request, progress)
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

	cp := compaction.Checkpoint{
		Offset:     c.rawOffset,
		PrefixHash: c.prefixHash,
		Messages: []llm.Message{
			llm.UserMessageWithParts(llm.NewTextPart(compactionSummaryPrefix + summary)),
		},
	}
	if err := c.service.checkpoints.SaveCheckpoint(c.ctx, session.Session{ID: c.threadID}, cp); err != nil {
		if c.ctx.Err() != nil {
			return nil, ErrCompactionCanceled
		}
		return nil, fmt.Errorf("save compaction checkpoint: %w", err)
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
func compactionRequest(history []llm.Message, instructions string, info llm.Info) (*llm.Request, error) {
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

func compactionTranscript(history []llm.Message, limit int) string {
	var builder strings.Builder
	for i := range history {
		message := &history[i]
		text := compactionMessageText(message)
		if text == "" {
			continue
		}
		switch message.Role {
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

func compactionMessageText(message *llm.Message) string {
	parts := make([]string, 0, len(message.Content))
	for _, part := range message.Content {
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

type staticSessionStore struct {
	messages []llm.Message
}

func (s staticSessionStore) Load(_ context.Context, _ session.Session) ([]llm.Message, error) {
	return llm.CloneMessages(s.messages), nil
}

func (s staticSessionStore) Append(_ context.Context, _ session.Session, _ ...llm.Message) error {
	return nil
}

func messagesToLLM(messages []*Message) []llm.Message {
	out := make([]llm.Message, 0, len(messages))
	for _, msg := range messages {
		if msg == nil {
			continue
		}
		out = append(out, msg.ToLLM())
	}
	return out
}

// materializeMessages applies the latest valid compaction checkpoint (if any)
// over raw using compaction.WrapStore, falling back cleanly to raw when a
// checkpoint is absent, out of bounds, prefix-mismatched, or invalid.
func (s *Service) materializeMessages(ctx context.Context, threadID string, raw []llm.Message) ([]llm.Message, error) {
	if len(raw) == 0 || s.checkpoints == nil {
		return llm.CloneMessages(raw), nil
	}
	wrapped, err := compaction.WrapStore(staticSessionStore{messages: raw}, s.checkpoints)
	if err != nil {
		return nil, err
	}
	loaded, err := wrapped.Load(ctx, session.Session{ID: threadID})
	if err != nil {
		if errors.Is(err, compaction.ErrInvalidCheckpoint) {
			return llm.CloneMessages(raw), nil
		}
		return nil, err
	}
	return loaded, nil
}

// hashCompactionMessages computes the canonical SHA-256 digest matching
// compaction.Checkpoint.PrefixHash.
func hashCompactionMessages(messages []llm.Message) (string, error) {
	h := sha256.New()
	for i := range messages {
		encoded, err := llm.MarshalMessage(messages[i])
		if err != nil {
			return "", err
		}
		_, _ = fmt.Fprintf(h, "%d:", len(encoded))
		_, _ = h.Write(encoded)
		_, _ = h.Write([]byte{'\n'})
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

type pendingCheckpoint struct {
	coveredOffset int
	messages      []llm.Message
}

type runCompactor struct {
	chain           *compaction.Chain
	rawCountAtStart int
	transcript      *transcriptSink
	emit            func(CompactionEvent)

	mu             sync.Mutex
	activeID       string
	activeStep     int
	activeTrigger  string
	activeNotified bool
	pending        *pendingCheckpoint
}

type compactionProgressModel struct {
	base    llm.Model
	onStart func()
}

func (m *compactionProgressModel) ModelID() string {
	return m.base.ModelID()
}

func (m *compactionProgressModel) Info() llm.Info {
	return m.base.Info()
}

func (m *compactionProgressModel) Generate(ctx context.Context, req *llm.Request) (*llm.Response, error) {
	if m.onStart != nil {
		m.onStart()
	}
	return m.base.Generate(ctx, req)
}

func newRunCompactor(model llm.Model, rawCountAtStart int, transcript *transcriptSink, emit func(CompactionEvent)) (*runCompactor, error) {
	rc := &runCompactor{
		rawCountAtStart: rawCountAtStart,
		transcript:      transcript,
		emit:            emit,
	}

	pruner, err := compaction.NewToolPruner(compaction.ToolPrunerConfig{
		HighWatermarkFraction: 0.80,
		LowWatermarkFraction:  0.60,
		ProtectRecentTurns:    1,
	})
	if err != nil {
		return nil, fmt.Errorf("create tool pruner: %w", err)
	}

	summarizer, err := compaction.NewSummarizer(compaction.SummarizerConfig{
		Model:              &compactionProgressModel{base: model, onStart: rc.emitInProgress},
		Instructions:       compactionInstructions,
		SummaryPrefix:      compactionSummaryPrefix,
		TriggerFraction:    0.80,
		ProtectRecentTurns: 1,
	})
	if err != nil {
		return nil, fmt.Errorf("create summarizer: %w", err)
	}

	window, err := compaction.NewSlidingWindow(compaction.SlidingWindowConfig{
		MaxTokensFraction: 0.80,
	})
	if err != nil {
		return nil, fmt.Errorf("create sliding window: %w", err)
	}

	chain, err := compaction.NewChain(compaction.ChainConfig{
		Stages:         []agent.Compactor{pruner, summarizer, window},
		TargetFraction: 0.60,
	})
	if err != nil {
		return nil, fmt.Errorf("create compaction chain: %w", err)
	}

	rc.chain = chain
	return rc, nil
}

func (rc *runCompactor) emitInProgress() {
	rc.mu.Lock()
	if rc.activeID == "" || rc.activeNotified {
		rc.mu.Unlock()
		return
	}
	rc.activeNotified = true
	ev := CompactionEvent{
		ID:      rc.activeID,
		Step:    rc.activeStep,
		Trigger: rc.activeTrigger,
		Status:  "in_progress",
	}
	rc.mu.Unlock()
	if rc.emit != nil {
		rc.emit(ev)
	}
}

func (rc *runCompactor) Compact(ctx context.Context, req agent.CompactionRequest) (agent.CompactionResult, error) {
	id := newID("cmp")
	trigger := string(req.Trigger)
	producedBefore := 0
	if rc.transcript != nil {
		producedBefore = rc.transcript.producedCount()
	}

	rc.mu.Lock()
	rc.activeID = id
	rc.activeStep = req.Step
	rc.activeTrigger = trigger
	rc.activeNotified = false
	rc.mu.Unlock()

	defer func() {
		rc.mu.Lock()
		rc.activeID = ""
		rc.activeNotified = false
		rc.mu.Unlock()
	}()

	if req.Session != nil {
		if _, ok := session.FromContext(ctx); !ok {
			ctx = session.NewContext(ctx, *req.Session)
		}
	}

	if req.Trigger == agent.CompactionReactive {
		rc.emitInProgress()
	}

	res, err := rc.chain.Compact(ctx, req)
	if err != nil {
		if ctx.Err() == nil {
			rc.emitInProgress()
			if rc.emit != nil {
				rc.emit(CompactionEvent{
					ID:      id,
					Step:    req.Step,
					Trigger: trigger,
					Status:  "failed",
					Error:   err.Error(),
				})
			}
		} else if rc.wasNotified() && rc.emit != nil {
			rc.emit(CompactionEvent{
				ID:      id,
				Step:    req.Step,
				Trigger: trigger,
				Status:  "cancelled", //nolint:misspell // ACP defines the British spelling.
				Error:   "compaction interrupted",
			})
		}
		return res, err
	}

	if !res.Compacted {
		if rc.wasNotified() && rc.emit != nil {
			rc.emit(CompactionEvent{
				ID:      id,
				Step:    req.Step,
				Trigger: trigger,
				Status:  "completed",
			})
		}
		return res, nil
	}

	rc.emitInProgress()
	if rc.emit != nil {
		rc.emit(CompactionEvent{
			ID:      id,
			Step:    req.Step,
			Trigger: trigger,
			Status:  "completed",
			Summary: extractCompactionSummary(res.Messages),
		})
	}
	if ctx.Err() == nil && rc.rawCountAtStart+producedBefore > 0 && len(res.Messages) > 0 {
		rc.mu.Lock()
		rc.pending = &pendingCheckpoint{
			coveredOffset: rc.rawCountAtStart + producedBefore,
			messages:      llm.CloneMessages(res.Messages),
		}
		rc.mu.Unlock()
	}
	return res, nil
}

func (rc *runCompactor) wasNotified() bool {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	return rc.activeNotified
}

func (rc *runCompactor) pendingCheckpoint() *pendingCheckpoint {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	if rc.pending == nil {
		return nil
	}
	return &pendingCheckpoint{
		coveredOffset: rc.pending.coveredOffset,
		messages:      llm.CloneMessages(rc.pending.messages),
	}
}

func extractCompactionSummary(messages []llm.Message) string {
	for i := range messages {
		if messages[i].Role != llm.RoleUser {
			continue
		}
		text := messages[i].Text()
		if strings.HasPrefix(text, compactionSummaryPrefix) {
			return strings.TrimSpace(strings.TrimPrefix(text, compactionSummaryPrefix))
		}
	}
	return ""
}
