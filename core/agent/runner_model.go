package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/ijaidev/gojent/core/llm"
)

// modelStep runs one policy-wrapped model call. The caller owns StepStart and
// StepEnd because a successful step continues into tool execution and
// transcript persistence. The returned bool reports whether a model-originated
// context-overflow error is eligible for reactive compaction (no visible output
// produced and not aborted by a policy hook).
func (r *runner) modelStep(ctx context.Context, request *llm.Request, step int) (*llm.Response, bool, error) {
	if r.opts.Policy != nil {
		modelRequest := &ModelRequest{Step: step, Request: request}
		if err := callPolicy(func() error {
			return r.opts.Policy.BeforeModel(ctx, modelRequest)
		}); err != nil {
			return nil, false, err
		}
		if modelRequest.Request != nil {
			request = modelRequest.Request
		}
	}

	response, producedVisible, callErr := r.callModel(ctx, request, step)
	modelOverflowEligible := callErr != nil && !producedVisible && isContextOverflow(callErr)
	if r.opts.Policy != nil {
		modelResult := &ModelResult{
			Step:     step,
			Request:  request,
			Response: response,
			Err:      callErr,
		}
		if err := callPolicy(func() error {
			return r.opts.Policy.AfterModel(ctx, modelResult)
		}); err != nil {
			return nil, false, err
		}
		response, callErr = modelResult.Response, modelResult.Err
	}
	if callErr == nil && response == nil {
		callErr = ErrResponseRequired
	}
	if callErr != nil {
		if ctx.Err() != nil {
			return nil, false, r.contextError(ctx)
		}
		return nil, modelOverflowEligible && isContextOverflow(callErr), callErr
	}
	return response, false, nil
}

func (r *runner) callModel(ctx context.Context, request *llm.Request, step int) (*llm.Response, bool, error) {
	attempts := r.opts.Retry.MaxAttempts
	if attempts <= 0 {
		attempts = 1
	}
	var lastErr error
	producedAny := false
	for attempt := 1; attempt <= attempts; attempt++ {
		response, emittedVisible, producedVisible, err := r.callModelOnce(ctx, request, step, attempt)
		producedAny = producedAny || producedVisible
		if err == nil {
			return response, producedAny, nil
		}
		lastErr = err
		if attempt == attempts || emittedVisible || !retryable(err) {
			return nil, producedAny, err
		}
		delay := r.opts.Retry.delay(attempt)
		if providerErr, ok := llm.AsError(err); ok && providerErr.RetryAfter > 0 {
			delay = providerErr.RetryAfter
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, producedAny, r.contextError(ctx)
		case <-timer.C:
		}
	}
	return nil, producedAny, lastErr
}

func (r *runner) startModelTrace(ctx context.Context, step, attempt int, streaming bool, request *llm.Request) (traceCtx context.Context, end func(ModelTraceEnd)) {
	if r.opts.Tracer == nil {
		return ctx, nil
	}
	return safeStartModel(ctx, r.opts.Tracer, ModelTraceStart{
		Step:      step,
		Attempt:   attempt,
		Streaming: streaming,
		Model:     r.opts.Model.ModelID(),
		Info:      r.opts.Model.Info(),
		Request:   request.Clone(),
		StartedAt: time.Now(),
	})
}

func (r *runner) callModelOnce(ctx context.Context, request *llm.Request, step, attempt int) (response *llm.Response, emittedVisible, producedVisible bool, err error) {
	streamer, streaming := r.opts.Model.(llm.Streamer)
	var firstTokenAt time.Time

	modelCtx, endModel := r.startModelTrace(ctx, step, attempt, streaming, request)
	defer func() {
		if endModel != nil {
			endModel(ModelTraceEnd{
				Response:     cloneLLMResponse(response),
				Err:          err,
				FirstTokenAt: firstTokenAt,
			})
		}
	}()

	if featErr := checkRequestFeatures(r.opts.Model.ModelID(), r.opts.Model.Info().Features, request); featErr != nil {
		return nil, false, false, featErr
	}

	emit := func(event Event) {
		switch event.(type) {
		case TextDelta, ThinkingDelta, ToolCallDelta:
			producedVisible = true
			if r.opts.Tracer != nil && streaming && firstTokenAt.IsZero() {
				firstTokenAt = time.Now()
			}
			if r.opts.Sink != nil {
				emittedVisible = true
			}
		}
		r.emit(event)
	}

	if !streaming {
		generated, genErr := callGenerate(modelCtx, r.opts.Model, request)
		if genErr != nil {
			return nil, false, false, genErr
		}
		if generated == nil {
			return nil, false, false, ErrResponseRequired
		}
		message, finErr := r.finalizeAssistant(generated.Message, step)
		if finErr != nil {
			return nil, false, false, finErr
		}
		generated.Message = message
		emitMessageDeltasFromMessage(emit, step, message)
		emit(MessageEnd{Step: step, Message: &message})
		return generated, emittedVisible, producedVisible, nil
	}

	stream, streamErr := callStream(modelCtx, streamer, request)
	if streamErr != nil {
		return nil, false, false, streamErr
	}
	defer func() {
		_ = stream.Close()
	}()

	emit(MessageStart{Step: step})
	assembler := llm.NewAssembler(llm.RoleAssistant)
	for {
		event, recvErr := recvStream(stream)
		if errors.Is(recvErr, io.EOF) {
			break
		}
		if recvErr != nil {
			return nil, emittedVisible, producedVisible, recvErr
		}
		if event == nil {
			continue
		}
		if applyErr := assembler.Apply(event); applyErr != nil {
			return nil, emittedVisible, producedVisible, applyErr
		}
		emitStreamEvent(emit, step, event)
	}

	assembled, finishErr := assembler.Finish()
	if finishErr != nil {
		return nil, emittedVisible, producedVisible, finishErr
	}
	message, finErr := r.finalizeAssistant(assembled.Message, step)
	if finErr != nil {
		return nil, emittedVisible, producedVisible, finErr
	}
	assembled.Message = message
	if assembled.FinishReason == "" {
		if len(message.ToolCalls()) > 0 {
			assembled.FinishReason = llm.FinishReasonTool
		} else {
			assembled.FinishReason = llm.FinishReasonStop
		}
	}
	emit(MessageEnd{Step: step, Message: &message})
	return assembled, emittedVisible, producedVisible, nil
}

// finalizeAssistant assigns stable call IDs and canonical input defaults.
func (r *runner) finalizeAssistant(message llm.Message, step int) (llm.Message, error) {
	message.Role = llm.RoleAssistant
	for i, part := range message.Content {
		call, ok := part.(*llm.ToolCallPart)
		if !ok {
			continue
		}
		if len(call.Input) == 0 {
			call.Input = json.RawMessage("{}")
		}
		if call.CallID == "" || r.usedCallID[call.CallID] {
			base := fmt.Sprintf("call_%d_%d", step, i)
			candidate := base
			for suffix := 1; r.usedCallID[candidate]; suffix++ {
				candidate = fmt.Sprintf("%s_%d", base, suffix)
			}
			call.CallID = candidate
		}
		r.usedCallID[call.CallID] = true
	}
	if err := message.Validate(); err != nil {
		return llm.Message{}, fmt.Errorf("agent: invalid assistant message: %w", err)
	}
	return message, nil
}

func emitStreamEvent(emit func(Event), step int, event llm.StreamEvent) {
	switch e := event.(type) {
	case llm.PartStart:
		emitPartSnapshot(emit, step, e.Index, e.Part)
	case llm.PartDelta:
		switch e.Kind {
		case llm.PartTypeText, llm.PartTypeRefusal:
			if e.Text != "" {
				emit(TextDelta{Step: step, Index: e.Index, Text: e.Text, Replace: e.Replace})
			}
		case llm.PartTypeReasoning:
			if e.Text != "" {
				emit(ThinkingDelta{Step: step, Index: e.Index, Text: e.Text, Replace: e.Replace})
			}
		case llm.PartTypeToolCall:
			if e.Call != nil {
				arguments := e.Call.InputFragment
				if e.Call.InputSnapshot != nil {
					arguments = string(e.Call.InputSnapshot)
				}
				emit(ToolCallDelta{
					Step:      step,
					Index:     e.Index,
					ID:        e.Call.CallID,
					Name:      e.Call.Name,
					Arguments: arguments,
				})
			}
		}
	case llm.PartEnd, llm.MessageEnd, llm.ProviderEvent:
		// Terminal metadata is emitted from the assembled response.
	}
}

func emitPartSnapshot(emit func(Event), step, index int, part llm.Part) {
	switch p := part.(type) {
	case *llm.TextPart:
		if p.Text != "" {
			emit(TextDelta{Step: step, Index: index, Text: p.Text})
		}
	case *llm.RefusalPart:
		if p.Text != "" {
			emit(TextDelta{Step: step, Index: index, Text: p.Text})
		}
	case *llm.ReasoningPart:
		var segments []string
		if p.Text != "" {
			segments = append(segments, p.Text)
		}
		for _, s := range p.Summary {
			if s != "" {
				segments = append(segments, s)
			}
		}
		if len(segments) > 0 {
			emit(ThinkingDelta{
				Step:    step,
				Index:   index,
				Text:    strings.Join(segments, "\n"),
				Replace: p.Text == "",
			})
		}
	case *llm.ToolCallPart:
		emit(ToolCallDelta{
			Step:      step,
			Index:     index,
			ID:        p.CallID,
			Name:      p.Name,
			Arguments: string(p.Input),
		})
	}
}

func emitMessageDeltasFromMessage(emit func(Event), step int, message llm.Message) {
	emit(MessageStart{Step: step})
	for i, part := range message.Content {
		emitPartSnapshot(emit, step, i, part)
	}
}
