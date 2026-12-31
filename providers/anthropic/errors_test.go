package anthropic

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"
	"github.com/ijaidev/gojent/core/llm"
)

func newAnthropicError(t *testing.T, status int, errType string) *anthropic.Error {
	t.Helper()
	return newAnthropicErrorWithMessage(t, status, errType, "test error", nil)
}

func newAnthropicErrorWithMessage(t *testing.T, status int, errType, message string, header http.Header) *anthropic.Error {
	t.Helper()
	apiErr := &anthropic.Error{
		StatusCode: status,
		Request:    httptest.NewRequest(http.MethodPost, "https://api.anthropic.com/v1/messages", http.NoBody),
		Response:   &http.Response{StatusCode: status, Header: header},
	}
	if errType != "" {
		raw, err := json.Marshal(map[string]any{
			"type": "error",
			"error": map[string]string{
				"type":    errType,
				"message": message,
			},
		})
		if err != nil {
			t.Fatalf("marshal error payload: %v", err)
		}
		if err := apiErr.UnmarshalJSON(raw); err != nil {
			t.Fatalf("unmarshal anthropic error: %v", err)
		}
	}
	return apiErr
}

func TestClassifyStatus(t *testing.T) {
	tests := map[int]llm.Kind{
		400: llm.KindInvalid,
		401: llm.KindAuth,
		403: llm.KindAuth,
		404: llm.KindInvalid,
		408: llm.KindTimeout,
		413: llm.KindContextOverflow,
		418: llm.KindProvider,
		422: llm.KindInvalid,
		429: llm.KindRateLimit,
		500: llm.KindOverloaded,
		502: llm.KindOverloaded,
		503: llm.KindOverloaded,
		504: llm.KindOverloaded,
		529: llm.KindOverloaded,
		0:   llm.KindProvider,
	}
	for status, want := range tests {
		if got := classifyStatus(status); got != want {
			t.Errorf("classifyStatus(%d) = %q, want %q", status, got, want)
		}
	}
}

func TestClassifyAPIError(t *testing.T) {
	cases := []struct {
		name    string
		status  int
		errType string
		want    llm.Kind
	}{
		{name: "invalid_request_error", status: 200, errType: "invalid_request_error", want: llm.KindInvalid},
		{name: "not_found_error", status: 200, errType: "not_found_error", want: llm.KindInvalid},
		{name: "authentication_error", status: 200, errType: "authentication_error", want: llm.KindAuth},
		{name: "permission_error", status: 200, errType: "permission_error", want: llm.KindAuth},
		{name: "billing_error", status: 200, errType: "billing_error", want: llm.KindAuth},
		{name: "rate_limit_error", status: 200, errType: "rate_limit_error", want: llm.KindRateLimit},
		{name: "timeout_error", status: 200, errType: "timeout_error", want: llm.KindTimeout},
		{name: "overloaded_error", status: 200, errType: "overloaded_error", want: llm.KindOverloaded},
		{name: "unknown_type_falls_back_to_status_413", status: 413, errType: "unknown_error", want: llm.KindContextOverflow},
		{name: "unknown_type_falls_back_to_status_429", status: 429, errType: "api_error", want: llm.KindRateLimit},
		{name: "unknown_type_and_unknown_status_default", status: 418, errType: "api_error", want: llm.KindProvider},
		{name: "empty_body_uses_status", status: 529, errType: "", want: llm.KindOverloaded},
		{name: "empty_body_unknown_status_default", status: 418, errType: "", want: llm.KindProvider},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			apiErr := newAnthropicError(t, tc.status, tc.errType)
			if got := classifyAPIError(apiErr); got != tc.want {
				t.Errorf("classifyAPIError(status=%d, type=%q) = %q, want %q", tc.status, tc.errType, got, tc.want)
			}
		})
	}
}

func TestClassifyAPIError_ContextOverflow(t *testing.T) {
	cases := []struct {
		name      string
		status    int
		errType   string
		message   string
		want      llm.Kind
		retryable bool
	}{
		{
			name:    "prompt_is_too_long",
			status:  http.StatusBadRequest,
			errType: "invalid_request_error",
			message: "prompt is too long: 213462 tokens > 200000 maximum",
			want:    llm.KindContextOverflow,
		},
		{
			name:    "input_and_max_tokens_exceed_context_limit",
			status:  http.StatusBadRequest,
			errType: "invalid_request_error",
			message: "input length and max_tokens exceed context limit: 195000 + 8192 > 200000, decrease input length or max_tokens and try again",
			want:    llm.KindContextOverflow,
		},
		{
			name:    "exceeds_context_window",
			status:  http.StatusBadRequest,
			errType: "invalid_request_error",
			message: "Request exceeds the context window of this model.",
			want:    llm.KindContextOverflow,
		},
		{
			name:    "exceeds_the_context_limit",
			status:  http.StatusBadRequest,
			errType: "invalid_request_error",
			message: "Input exceeds the context limit for this model.",
			want:    llm.KindContextOverflow,
		},
		{
			name:    "sse_200_request_too_large_type",
			status:  http.StatusOK,
			errType: "request_too_large",
			message: "Request exceeds the maximum size.",
			want:    llm.KindContextOverflow,
		},
		{
			name:    "context_length_exceeded_mixed_case",
			status:  http.StatusBadRequest,
			errType: "invalid_request_error",
			message: "Context Length Exceeded for model.",
			want:    llm.KindContextOverflow,
		},
		{
			name:    "too_many_tokens",
			status:  http.StatusBadRequest,
			errType: "invalid_request_error",
			message: "Input contains too many tokens.",
			want:    llm.KindContextOverflow,
		},
		{
			name:    "sse_200_invalid_request_prompt_too_long",
			status:  http.StatusOK,
			errType: "invalid_request_error",
			message: "prompt is too long: 210000 tokens > 200000 maximum",
			want:    llm.KindContextOverflow,
		},
		{
			name:    "http_413_invalid_request",
			status:  http.StatusRequestEntityTooLarge,
			errType: "invalid_request_error",
			message: "request body too large",
			want:    llm.KindContextOverflow,
		},
		{
			name:      "rate_limit_with_too_many_tokens_stays_rate_limit",
			status:    http.StatusTooManyRequests,
			errType:   "rate_limit_error",
			message:   "Rate limit exceeded: too many tokens per minute",
			want:      llm.KindRateLimit,
			retryable: true,
		},
		{
			name:    "non_overflow_invalid_model",
			status:  http.StatusBadRequest,
			errType: "invalid_request_error",
			message: "model: invalid model",
			want:    llm.KindInvalid,
		},
		{
			name:    "non_overflow_messages_required",
			status:  http.StatusBadRequest,
			errType: "invalid_request_error",
			message: "messages: field required",
			want:    llm.KindInvalid,
		},
		{
			name:    "non_overflow_max_tokens_minimum",
			status:  http.StatusBadRequest,
			errType: "invalid_request_error",
			message: "max_tokens: must be >= 1",
			want:    llm.KindInvalid,
		},
		{
			name:    "non_overflow_max_output_tokens",
			status:  http.StatusBadRequest,
			errType: "invalid_request_error",
			message: "max_tokens: 100000 > 64000, which is the maximum allowed number of output tokens for this model",
			want:    llm.KindInvalid,
		},
		{
			name:    "non_overflow_invalid_auth_token",
			status:  http.StatusBadRequest,
			errType: "invalid_request_error",
			message: "invalid auth token",
			want:    llm.KindInvalid,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			apiErr := newAnthropicErrorWithMessage(t, tc.status, tc.errType, tc.message, nil)
			wrapped := wrapError(apiErr)
			llmErr, ok := llm.AsError(wrapped)
			if !ok {
				t.Fatalf("wrapError = %T, want *llm.Error", wrapped)
			}
			if llmErr.Kind != tc.want {
				t.Errorf("kind = %q, want %q", llmErr.Kind, tc.want)
			}
			if llmErr.Retryable() != tc.retryable {
				t.Errorf("Retryable() = %v, want %v", llmErr.Retryable(), tc.retryable)
			}
			if !errors.Is(wrapped, apiErr) {
				t.Errorf("wrapped error does not unwrap to *anthropic.Error")
			}
		})
	}

	t.Run("plain_text_400_body_overflow", func(t *testing.T) {
		apiErr := &anthropic.Error{StatusCode: http.StatusBadRequest}
		if err := apiErr.UnmarshalJSON([]byte("prompt is too long: 210000 tokens")); err != nil {
			t.Fatalf("UnmarshalJSON: %v", err)
		}
		if got := classifyAPIError(apiErr); got != llm.KindContextOverflow {
			t.Fatalf("kind = %q, want %q", got, llm.KindContextOverflow)
		}
	})

	t.Run("flat_json_400_body_overflow", func(t *testing.T) {
		apiErr := &anthropic.Error{StatusCode: http.StatusBadRequest}
		if err := apiErr.UnmarshalJSON([]byte(`{"message":"prompt is too long: 210000 tokens > 200000 maximum"}`)); err != nil {
			t.Fatalf("UnmarshalJSON: %v", err)
		}
		if got := classifyAPIError(apiErr); got != llm.KindContextOverflow {
			t.Fatalf("kind = %q, want %q", got, llm.KindContextOverflow)
		}
	})

	t.Run("nil_request_and_response_no_panic", func(t *testing.T) {
		apiErr := &anthropic.Error{StatusCode: http.StatusBadRequest}
		if got := classifyAPIError(apiErr); got != llm.KindInvalid {
			t.Fatalf("kind = %q, want %q", got, llm.KindInvalid)
		}
	})

	t.Run("truncated_json_400_body_no_panic", func(t *testing.T) {
		apiErr := &anthropic.Error{StatusCode: http.StatusBadRequest}
		if err := apiErr.UnmarshalJSON([]byte(`{"type":"error","error":{"type":"invalid_request_error","message":"prompt is too long: 210000`)); err != nil {
			t.Fatalf("UnmarshalJSON: %v", err)
		}
		if got := classifyAPIError(apiErr); got != llm.KindContextOverflow {
			t.Fatalf("kind = %q, want %q", got, llm.KindContextOverflow)
		}
	})

	t.Run("empty_body_ignores_url_and_metadata", func(t *testing.T) {
		apiErr := &anthropic.Error{
			StatusCode:  http.StatusBadRequest,
			Request:     httptest.NewRequest(http.MethodPost, "https://proxy.example.com/v1/messages?note=prompt+is+too+long", http.NoBody),
			Response:    &http.Response{StatusCode: http.StatusBadRequest},
			RequestID:   "req-too-many-tokens",
			WorkspaceID: "ws-too many tokens",
		}
		if got := classifyAPIError(apiErr); got != llm.KindInvalid {
			t.Fatalf("kind = %q, want %q", got, llm.KindInvalid)
		}
	})
}

func TestParseRetryAfterAt(t *testing.T) {
	now := time.Date(2026, time.June, 15, 12, 0, 0, 0, time.UTC)

	cases := []struct {
		name   string
		header string
		want   time.Duration
	}{
		{name: "empty", header: "", want: 0},
		{name: "whitespace_only", header: "   ", want: 0},
		{name: "integer_seconds", header: "15", want: 15 * time.Second},
		{name: "trimmed_integer_seconds", header: "  30  ", want: 30 * time.Second},
		{name: "zero", header: "0", want: 0},
		{name: "negative", header: "-10", want: 0},
		{name: "plus_sign_rejected", header: "+5", want: 0},
		{name: "fractional_rejected", header: "2.5", want: 0},
		{name: "invalid_string", header: "later", want: 0},
		{name: "max_exact_seconds", header: "9223372036", want: 9223372036 * time.Second},
		{name: "max_plus_one_clamped", header: "9223372037", want: math.MaxInt64},
		{name: "overflow_clamped", header: "999999999999999", want: math.MaxInt64},
		{name: "uint64_overflow_clamped", header: "99999999999999999999999", want: math.MaxInt64},
		{name: "negative_uint64_overflow_rejected", header: "-99999999999999999999999", want: 0},
		{name: "huge_digits_with_suffix_rejected", header: "99999999999999999999999abc", want: 0},
		{
			name:   "http_date_future",
			header: now.Add(45 * time.Second).Format(http.TimeFormat),
			want:   45 * time.Second,
		},
		{
			name:   "http_date_rfc850_future",
			header: now.Add(60 * time.Second).Format(time.RFC850),
			want:   60 * time.Second,
		},
		{
			name:   "http_date_past",
			header: now.Add(-5 * time.Second).Format(http.TimeFormat),
			want:   0,
		},
		{
			name:   "http_date_equal",
			header: now.Format(http.TimeFormat),
			want:   0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := parseRetryAfterAt(tc.header, now); got != tc.want {
				t.Errorf("parseRetryAfterAt(%q) = %v, want %v", tc.header, got, tc.want)
			}
		})
	}
}

func TestWrapError_RetryAfter(t *testing.T) {
	headerWith := func(val string) http.Header {
		h := make(http.Header)
		h.Set("Retry-After", val)
		return h
	}

	cases := []struct {
		name   string
		apiErr *anthropic.Error
		want   time.Duration
	}{
		{
			name:   "nil_response",
			apiErr: &anthropic.Error{StatusCode: http.StatusTooManyRequests},
			want:   0,
		},
		{
			name:   "nil_header",
			apiErr: newAnthropicErrorWithMessage(t, http.StatusTooManyRequests, "rate_limit_error", "slow down", nil),
			want:   0,
		},
		{
			name:   "delta_seconds",
			apiErr: newAnthropicErrorWithMessage(t, http.StatusTooManyRequests, "rate_limit_error", "slow down", headerWith("9")),
			want:   9 * time.Second,
		},
		{
			name:   "invalid_header",
			apiErr: newAnthropicErrorWithMessage(t, http.StatusTooManyRequests, "rate_limit_error", "slow down", headerWith("invalid")),
			want:   0,
		},
		{
			name:   "negative_header",
			apiErr: newAnthropicErrorWithMessage(t, http.StatusTooManyRequests, "rate_limit_error", "slow down", headerWith("-4")),
			want:   0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wrapped := wrapError(tc.apiErr)
			llmErr, ok := llm.AsError(wrapped)
			if !ok {
				t.Fatalf("wrapError = %T, want *llm.Error", wrapped)
			}
			if llmErr.Kind != llm.KindRateLimit {
				t.Errorf("kind = %q, want %q", llmErr.Kind, llm.KindRateLimit)
			}
			if llmErr.RetryAfter != tc.want {
				t.Errorf("RetryAfter = %v, want %v", llmErr.RetryAfter, tc.want)
			}
		})
	}
}

func TestWrapError_HTTPIntegration(t *testing.T) {
	t.Run("http_400_prompt_too_long", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"type":"error","error":{"type":"invalid_request_error","message":"prompt is too long: 213462 tokens > 200000 maximum"}}`))
		}))
		t.Cleanup(server.Close)

		client := anthropic.NewClient(
			option.WithAPIKey("test-key"),
			option.WithBaseURL(server.URL),
			option.WithMaxRetries(0),
		)
		model, err := New(context.Background(), Config{Model: "claude-test", Client: &client})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		_, err = model.Generate(context.Background(), &llm.Request{
			Messages: []llm.Message{llm.UserMessage("hi")},
		})
		llmErr, ok := llm.AsError(err)
		if !ok {
			t.Fatalf("Generate err = %T, want *llm.Error", err)
		}
		if llmErr.Kind != llm.KindContextOverflow || llmErr.StatusCode != http.StatusBadRequest {
			t.Fatalf("llmErr = %+v, want kind=%q status=400", llmErr, llm.KindContextOverflow)
		}
	})

	t.Run("http_429_retry_after", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Retry-After", "11")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"type":"error","error":{"type":"rate_limit_error","message":"rate limited"}}`))
		}))
		t.Cleanup(server.Close)

		client := anthropic.NewClient(
			option.WithAPIKey("test-key"),
			option.WithBaseURL(server.URL),
			option.WithMaxRetries(0),
		)
		model, err := New(context.Background(), Config{Model: "claude-test", Client: &client})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		_, err = model.Generate(context.Background(), &llm.Request{
			Messages: []llm.Message{llm.UserMessage("hi")},
		})
		llmErr, ok := llm.AsError(err)
		if !ok {
			t.Fatalf("Generate err = %T, want *llm.Error", err)
		}
		if llmErr.Kind != llm.KindRateLimit || llmErr.RetryAfter != 11*time.Second {
			t.Fatalf("llmErr = %+v, want kind=%q retry_after=11s", llmErr, llm.KindRateLimit)
		}
	})

	t.Run("sse_200_error_event_prompt_too_long", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"invalid_request_error\",\"message\":\"prompt is too long: 213462 tokens > 200000 maximum\"}}\n\n"))
		}))
		t.Cleanup(server.Close)

		client := anthropic.NewClient(
			option.WithAPIKey("test-key"),
			option.WithBaseURL(server.URL),
			option.WithMaxRetries(0),
		)
		model, err := New(context.Background(), Config{Model: "claude-test", Client: &client})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		stream, err := model.Stream(context.Background(), &llm.Request{
			Messages: []llm.Message{llm.UserMessage("hi")},
		})
		if err != nil {
			t.Fatalf("Stream: %v", err)
		}
		defer func() { _ = stream.Close() }()

		_, err = stream.Recv()
		llmErr, ok := llm.AsError(err)
		if !ok {
			t.Fatalf("Stream Recv err = %T (%v), want *llm.Error", err, err)
		}
		if llmErr.Kind != llm.KindContextOverflow || llmErr.StatusCode != http.StatusOK {
			t.Fatalf("llmErr = %+v, want kind=%q status=200", llmErr, llm.KindContextOverflow)
		}
	})
}

func TestWrapError(t *testing.T) {
	if got := wrapError(nil); got != nil {
		t.Fatalf("wrapError(nil) = %v, want nil", got)
	}

	apiErr := newAnthropicError(t, 429, "rate_limit_error")
	wrapped := wrapError(apiErr)
	var llmErr *llm.Error
	if !errors.As(wrapped, &llmErr) {
		t.Fatalf("wrapped = %T, want *llm.Error", wrapped)
	}
	if llmErr.Kind != llm.KindRateLimit || llmErr.StatusCode != 429 {
		t.Fatalf("llmErr = %+v, want Kind=%q StatusCode=429", llmErr, llm.KindRateLimit)
	}
	if !llmErr.Retryable() {
		t.Fatalf("rate limit error should be retryable")
	}
	if !errors.Is(wrapped, apiErr) {
		t.Fatalf("wrapped error does not wrap original *anthropic.Error")
	}

	nested := fmt.Errorf("request failed: %w", newAnthropicError(t, 529, "overloaded_error"))
	wrappedNested := wrapError(nested)
	var nestedErr *llm.Error
	if !errors.As(wrappedNested, &nestedErr) || nestedErr.Kind != llm.KindOverloaded || nestedErr.StatusCode != 529 {
		t.Fatalf("nested wrapError = %+v, want Kind=%q StatusCode=529", nestedErr, llm.KindOverloaded)
	}
	if !errors.Is(wrappedNested, nested) {
		t.Fatalf("wrapped nested error does not preserve outer wrapper %v", nested)
	}

	for _, tc := range []struct {
		name string
		err  error
		kind llm.Kind
	}{
		{name: "deadline", err: context.DeadlineExceeded, kind: llm.KindTimeout},
		{name: "canceled", err: context.Canceled, kind: llm.KindCanceled},
		{name: "wrapped_deadline", err: fmt.Errorf("stream: %w", context.DeadlineExceeded), kind: llm.KindTimeout},
		{name: "wrapped_canceled", err: fmt.Errorf("stream: %w", context.Canceled), kind: llm.KindCanceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := wrapError(tc.err)
			var target *llm.Error
			if !errors.As(got, &target) {
				t.Fatalf("wrapError(%v) = %T, want *llm.Error", tc.err, got)
			}
			if target.Kind != tc.kind {
				t.Fatalf("kind = %q, want %q", target.Kind, tc.kind)
			}
			if !errors.Is(got, tc.err) {
				t.Fatalf("wrapped error does not preserve cause %v", tc.err)
			}
		})
	}

	plain := errors.New("network down")
	if got := wrapError(plain); !errors.Is(got, plain) {
		t.Fatalf("plain err = %v, want %v", got, plain)
	}
	var notLLM *llm.Error
	if errors.As(wrapError(plain), &notLLM) {
		t.Fatalf("plain err was unexpectedly wrapped as *llm.Error: %+v", notLLM)
	}
}
