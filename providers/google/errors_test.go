package google

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/ijaidev/gojent/core/llm"
	"google.golang.org/genai"
)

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
		0:   llm.KindProvider,
	}
	for status, want := range tests {
		if got := classifyStatus(status); got != want {
			t.Errorf("classifyStatus(%d) = %q, want %q", status, got, want)
		}
	}
}

func TestWrapError_ContextOverflow(t *testing.T) {
	cases := []struct {
		name      string
		err       error
		wantKind  llm.Kind
		wantCode  int
		retryable bool
	}{
		{
			name:     "http_413_pointer",
			err:      &genai.APIError{Code: http.StatusRequestEntityTooLarge, Message: "request entity too large"},
			wantKind: llm.KindContextOverflow,
			wantCode: http.StatusRequestEntityTooLarge,
		},
		{
			name:     "http_413_value",
			err:      genai.APIError{Code: http.StatusRequestEntityTooLarge, Message: "payload too large"},
			wantKind: llm.KindContextOverflow,
			wantCode: http.StatusRequestEntityTooLarge,
		},
		{
			name: "gemini_input_token_count_exceeds_max",
			err: &genai.APIError{
				Code:    http.StatusBadRequest,
				Status:  "INVALID_ARGUMENT",
				Message: "The input token count (1200000) exceeds the maximum number of tokens allowed (1048576).",
			},
			wantKind: llm.KindContextOverflow,
			wantCode: http.StatusBadRequest,
		},
		{
			name: "gemini_input_token_count_value_form",
			err: genai.APIError{
				Code:    http.StatusBadRequest,
				Status:  "INVALID_ARGUMENT",
				Message: "The input token count is 1200000, which exceeds the limit of 1048576.",
			},
			wantKind: llm.KindContextOverflow,
			wantCode: http.StatusBadRequest,
		},
		{
			name: "invalid_argument_status_without_http_code",
			err: &genai.APIError{
				Status:  "INVALID_ARGUMENT",
				Message: "Request exceeds the maximum number of tokens allowed.",
			},
			wantKind: llm.KindContextOverflow,
			wantCode: 0,
		},
		{
			name: "maximum_context_length_mixed_case",
			err: &genai.APIError{
				Code:    http.StatusBadRequest,
				Message: "Maximum Context Length reached for model.",
			},
			wantKind: llm.KindContextOverflow,
			wantCode: http.StatusBadRequest,
		},
		{
			name: "context_length_exceeded",
			err: &genai.APIError{
				Code:    http.StatusBadRequest,
				Message: "context length exceeded",
			},
			wantKind: llm.KindContextOverflow,
			wantCode: http.StatusBadRequest,
		},
		{
			name: "exceeds_context_window",
			err: &genai.APIError{
				Code:    http.StatusBadRequest,
				Message: "Prompt exceeds the context window.",
			},
			wantKind: llm.KindContextOverflow,
			wantCode: http.StatusBadRequest,
		},
		{
			name: "too_many_tokens",
			err: &genai.APIError{
				Code:    http.StatusBadRequest,
				Message: "Request contains too many tokens.",
			},
			wantKind: llm.KindContextOverflow,
			wantCode: http.StatusBadRequest,
		},
		{
			name: "rate_limit_429_with_token_message_stays_rate_limit",
			err: &genai.APIError{
				Code:    http.StatusTooManyRequests,
				Status:  "RESOURCE_EXHAUSTED",
				Message: "Quota exceeded for input token count per minute.",
			},
			wantKind:  llm.KindRateLimit,
			wantCode:  http.StatusTooManyRequests,
			retryable: true,
		},
		{
			name: "non_overflow_invalid_auth_token",
			err: &genai.APIError{
				Code:    http.StatusBadRequest,
				Status:  "INVALID_ARGUMENT",
				Message: "invalid auth token",
			},
			wantKind: llm.KindInvalid,
			wantCode: http.StatusBadRequest,
		},
		{
			name: "non_overflow_max_output_tokens",
			err: &genai.APIError{
				Code:    http.StatusBadRequest,
				Status:  "INVALID_ARGUMENT",
				Message: "Invalid value at 'generation_config.max_output_tokens': must be positive",
			},
			wantKind: llm.KindInvalid,
			wantCode: http.StatusBadRequest,
		},
		{
			name: "non_overflow_invalid_argument_without_code",
			err: &genai.APIError{
				Status:  "INVALID_ARGUMENT",
				Message: "contents field is required",
			},
			wantKind: llm.KindInvalid,
			wantCode: 0,
		},
		{
			name: "non_overflow_api_key_invalid",
			err: &genai.APIError{
				Code:    http.StatusBadRequest,
				Status:  "INVALID_ARGUMENT",
				Message: "API key not valid. Please pass a valid API key.",
			},
			wantKind: llm.KindInvalid,
			wantCode: http.StatusBadRequest,
		},
		{
			name: "non_overflow_input_token_count_too_small",
			err: &genai.APIError{
				Code:    http.StatusBadRequest,
				Status:  "INVALID_ARGUMENT",
				Message: "Cached content is too small. Total input token count must be at least 32768.",
			},
			wantKind: llm.KindInvalid,
			wantCode: http.StatusBadRequest,
		},
		{
			name: "non_overflow_input_token_count_uncomputable",
			err: &genai.APIError{
				Code:    http.StatusBadRequest,
				Status:  "INVALID_ARGUMENT",
				Message: "Unable to compute input token count for unsupported MIME type.",
			},
			wantKind: llm.KindInvalid,
			wantCode: http.StatusBadRequest,
		},
		{
			name: "http_429_not_overridden_by_invalid_argument_status",
			err: &genai.APIError{
				Code:    http.StatusTooManyRequests,
				Status:  "INVALID_ARGUMENT",
				Message: "Request contains too many tokens per minute.",
			},
			wantKind:  llm.KindRateLimit,
			wantCode:  http.StatusTooManyRequests,
			retryable: true,
		},
		{
			name: "nested_wrapped_value_error",
			err: fmt.Errorf("inner: %w", genai.APIError{
				Code:    http.StatusBadRequest,
				Status:  "INVALID_ARGUMENT",
				Message: "The input token count (1200000) exceeds the maximum number of tokens allowed (1048576).",
			}),
			wantKind: llm.KindContextOverflow,
			wantCode: http.StatusBadRequest,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wrapped := wrapError(fmt.Errorf("gemini call: %w", tc.err))
			llmErr, ok := llm.AsError(wrapped)
			if !ok {
				t.Fatalf("wrapError = %T, want *llm.Error", wrapped)
			}
			if llmErr.Kind != tc.wantKind {
				t.Errorf("kind = %q, want %q", llmErr.Kind, tc.wantKind)
			}
			if llmErr.StatusCode != tc.wantCode {
				t.Errorf("status = %d, want %d", llmErr.StatusCode, tc.wantCode)
			}
			if llmErr.Retryable() != tc.retryable {
				t.Errorf("Retryable() = %v, want %v", llmErr.Retryable(), tc.retryable)
			}
			var (
				ptrErr *genai.APIError
				valErr genai.APIError
			)
			if !errors.As(wrapped, &ptrErr) && !errors.As(wrapped, &valErr) {
				t.Errorf("wrapped error does not unwrap to genai.APIError")
			}
		})
	}

	t.Run("typed_nil_api_error_pointer_no_panic", func(t *testing.T) {
		var nilAPI *genai.APIError
		err := fmt.Errorf("wrapped: %w", nilAPI)
		got := wrapError(err)
		if _, ok := llm.AsError(got); ok {
			t.Fatalf("typed nil *genai.APIError should not wrap as *llm.Error: %+v", got)
		}
	})
}

func TestParseRetryInfo(t *testing.T) {
	cases := []struct {
		name    string
		details []map[string]any
		want    time.Duration
	}{
		{
			name:    "nil_details",
			details: nil,
			want:    0,
		},
		{
			name:    "empty_details",
			details: []map[string]any{},
			want:    0,
		},
		{
			name: "retry_info_seconds",
			details: []map[string]any{
				{
					"@type":      "type.googleapis.com/google.rpc.RetryInfo",
					"retryDelay": "12s",
				},
			},
			want: 12 * time.Second,
		},
		{
			name: "retry_info_fractional_seconds",
			details: []map[string]any{
				{
					"@type":      "type.googleapis.com/google.rpc.RetryInfo",
					"retryDelay": "1.5s",
				},
			},
			want: 1500 * time.Millisecond,
		},
		{
			name: "retry_info_nanosecond_precision",
			details: []map[string]any{
				{
					"@type":      "type.googleapis.com/google.rpc.RetryInfo",
					"retryDelay": "33.491082112s",
				},
			},
			want: 33*time.Second + 491082112*time.Nanosecond,
		},
		{
			name: "retry_info_milliseconds_and_whitespace",
			details: []map[string]any{
				{
					"@type":      "type.googleapis.com/google.rpc.RetryInfo",
					"retryDelay": " 500ms ",
				},
			},
			want: 500 * time.Millisecond,
		},
		{
			name: "retry_delay_without_type",
			details: []map[string]any{
				{"retryDelay": "7s"},
			},
			want: 7 * time.Second,
		},
		{
			name: "retry_info_snake_case",
			details: []map[string]any{
				{
					"@type":       "type.googleapis.com/google.rpc.RetryInfo",
					"retry_delay": "4s",
				},
			},
			want: 4 * time.Second,
		},
		{
			name: "retry_info_after_other_details",
			details: []map[string]any{
				nil,
				{
					"@type": "type.googleapis.com/google.rpc.QuotaFailure",
					"violations": []any{
						map[string]any{"subject": "requests"},
					},
				},
				{
					"@type":      "type.googleapis.com/google.rpc.RetryInfo",
					"retryDelay": "23s",
				},
			},
			want: 23 * time.Second,
		},
		{
			name: "negative_ignored",
			details: []map[string]any{
				{
					"@type":      "type.googleapis.com/google.rpc.RetryInfo",
					"retryDelay": "-5s",
				},
			},
			want: 0,
		},
		{
			name: "zero_ignored",
			details: []map[string]any{
				{
					"@type":      "type.googleapis.com/google.rpc.RetryInfo",
					"retryDelay": "0s",
				},
			},
			want: 0,
		},
		{
			name: "malformed_ignored",
			details: []map[string]any{
				{
					"@type":      "type.googleapis.com/google.rpc.RetryInfo",
					"retryDelay": "not-a-duration",
				},
			},
			want: 0,
		},
		{
			name: "non_string_retry_delay_ignored",
			details: []map[string]any{
				{
					"@type":      "type.googleapis.com/google.rpc.RetryInfo",
					"retryDelay": 12,
				},
			},
			want: 0,
		},
		{
			name: "non_retry_info_type_ignored",
			details: []map[string]any{
				{
					"@type":      "type.googleapis.com/google.rpc.BadRequest",
					"retryDelay": "10s",
				},
			},
			want: 0,
		},
		{
			name: "lookalike_retry_info_type_ignored",
			details: []map[string]any{
				{
					"@type":      "type.googleapis.com/example.CustomRetryInfo",
					"retryDelay": "10s",
				},
			},
			want: 0,
		},
		{
			name: "non_string_type_ignored",
			details: []map[string]any{
				{
					"@type":      123,
					"retryDelay": "10s",
				},
			},
			want: 0,
		},
		{
			name: "overflowing_duration_ignored",
			details: []map[string]any{
				{
					"@type":      "type.googleapis.com/google.rpc.RetryInfo",
					"retryDelay": "999999999999999s",
				},
			},
			want: 0,
		},
		{
			name: "skips_invalid_and_uses_valid_entry",
			details: []map[string]any{
				{
					"@type":      "type.googleapis.com/google.rpc.RetryInfo",
					"retryDelay": "-1s",
				},
				{
					"@type":      "type.googleapis.com/google.rpc.RetryInfo",
					"retryDelay": "3s",
				},
			},
			want: 3 * time.Second,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := parseRetryInfo(tc.details); got != tc.want {
				t.Errorf("parseRetryInfo() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestWrapError_RetryInfoAndHTTPIntegration(t *testing.T) {
	t.Run("wrapError_populates_retry_after_from_details", func(t *testing.T) {
		apiErr := &genai.APIError{
			Code:    http.StatusTooManyRequests,
			Status:  "RESOURCE_EXHAUSTED",
			Message: "Quota exceeded",
			Details: []map[string]any{
				{
					"@type":      "type.googleapis.com/google.rpc.RetryInfo",
					"retryDelay": "14.5s",
				},
			},
		}
		wrapped := wrapError(apiErr)
		llmErr, ok := llm.AsError(wrapped)
		if !ok {
			t.Fatalf("wrapError = %T, want *llm.Error", wrapped)
		}
		if llmErr.Kind != llm.KindRateLimit || llmErr.RetryAfter != 14500*time.Millisecond || !llmErr.Retryable() {
			t.Fatalf("llmErr = %+v, want rate_limit retryable with 14.5s delay", llmErr)
		}
		if !errors.Is(wrapped, apiErr) {
			t.Fatalf("wrapped error does not preserve original *genai.APIError")
		}
	})

	t.Run("http_400_token_overflow", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"code":400,"message":"The input token count (1200000) exceeds the maximum number of tokens allowed (1048576).","status":"INVALID_ARGUMENT"}}`))
		}))
		t.Cleanup(server.Close)

		model, err := New(context.Background(), Config{
			Model:  "gemini-test",
			APIKey: "test-key",
			ClientConfig: &genai.ClientConfig{
				HTTPOptions: genai.HTTPOptions{BaseURL: server.URL},
			},
		})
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

	t.Run("http_429_retry_info", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":{"code":429,"message":"Resource has been exhausted.","status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"8s"}]}}`))
		}))
		t.Cleanup(server.Close)

		model, err := New(context.Background(), Config{
			Model:  "gemini-test",
			APIKey: "test-key",
			ClientConfig: &genai.ClientConfig{
				HTTPOptions: genai.HTTPOptions{BaseURL: server.URL},
			},
		})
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
		if llmErr.Kind != llm.KindRateLimit || llmErr.RetryAfter != 8*time.Second {
			t.Fatalf("llmErr = %+v, want kind=%q retry_after=8s", llmErr, llm.KindRateLimit)
		}
	})

	t.Run("stream_http_400_token_overflow", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"code":400,"message":"The input token count (1200000) exceeds the maximum number of tokens allowed (1048576).","status":"INVALID_ARGUMENT"}}`))
		}))
		t.Cleanup(server.Close)

		model, err := New(context.Background(), Config{
			Model:  "gemini-test",
			APIKey: "test-key",
			ClientConfig: &genai.ClientConfig{
				HTTPOptions: genai.HTTPOptions{BaseURL: server.URL},
			},
		})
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
		if llmErr.Kind != llm.KindContextOverflow || llmErr.StatusCode != http.StatusBadRequest {
			t.Fatalf("llmErr = %+v, want kind=%q status=400", llmErr, llm.KindContextOverflow)
		}
	})
}
