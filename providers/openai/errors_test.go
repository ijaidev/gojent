package openai

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/ijaidev/gojent/core/llm"
	sdk "github.com/openai/openai-go"
	"github.com/openai/openai-go/option"
	"github.com/openai/openai-go/responses"
)

func TestClassifyStatus(t *testing.T) {
	tests := map[int]llm.Kind{
		400: llm.KindInvalid,
		401: llm.KindAuth,
		403: llm.KindAuth,
		404: llm.KindInvalid,
		409: llm.KindInvalid,
		413: llm.KindContextOverflow,
		422: llm.KindInvalid,
		429: llm.KindRateLimit,
		500: llm.KindProvider,
		503: llm.KindOverloaded,
		504: llm.KindTimeout,
	}
	for status, want := range tests {
		if got := classifyStatus(status); got != want {
			t.Errorf("status %d = %q, want %q", status, got, want)
		}
	}
}

func TestClassifyCode(t *testing.T) {
	tests := map[string]llm.Kind{
		"invalid_prompt":                 llm.KindInvalid,
		"invalid_image":                  llm.KindInvalid,
		"image_too_large":                llm.KindInvalid,
		"rate_limit_exceeded":            llm.KindRateLimit,
		"context_length_exceeded":        llm.KindContextOverflow,
		"content_policy_violation":       llm.KindSafety,
		"image_content_policy_violation": llm.KindSafety,
		"server_error":                   llm.KindProvider,
		"":                               llm.KindProvider,
	}
	for code, want := range tests {
		if got := classifyCode(code); got != want {
			t.Errorf("code %q = %q, want %q", code, got, want)
		}
	}
}

func TestWrapError(t *testing.T) {
	apiErr := &sdk.Error{StatusCode: 429}
	wrapped := wrapError(apiErr)
	var llmErr *llm.Error
	if !errors.As(wrapped, &llmErr) {
		t.Fatalf("wrapped = %T, want *llm.Error", wrapped)
	}
	if llmErr.Kind != llm.KindRateLimit || llmErr.StatusCode != 429 {
		t.Fatalf("error = %+v", llmErr)
	}
	if !llmErr.Retryable() {
		t.Fatalf("rate limit error should be retryable")
	}
	if !errors.Is(wrapped, apiErr) {
		t.Fatalf("wrapped error does not preserve original *sdk.Error")
	}

	for _, test := range []struct {
		name string
		err  error
		kind llm.Kind
	}{
		{name: "deadline", err: context.DeadlineExceeded, kind: llm.KindTimeout},
		{name: "canceled", err: context.Canceled, kind: llm.KindCanceled},
	} {
		wrapped := wrapError(test.err)
		if !errors.As(wrapped, &llmErr) {
			t.Fatalf("%s: wrapped = %T, want *llm.Error", test.name, wrapped)
		}
		if llmErr.Kind != test.kind {
			t.Fatalf("%s: kind = %q, want %q", test.name, llmErr.Kind, test.kind)
		}
	}

	plain := errors.New("network down")
	if got := wrapError(plain); !errors.Is(got, plain) {
		t.Fatalf("plain err = %v, want unchanged", got)
	}
	if got := wrapError(nil); got != nil {
		t.Fatalf("nil err = %v", got)
	}
}

func TestWrapError_ContextOverflowAndCodes(t *testing.T) {
	rawOverflow := &sdk.Error{StatusCode: http.StatusBadRequest}
	if err := rawOverflow.UnmarshalJSON([]byte(`{"detail":"This model's maximum context length is 32768 tokens."}`)); err != nil {
		t.Fatalf("UnmarshalJSON: %v", err)
	}

	cases := []struct {
		name      string
		apiErr    *sdk.Error
		wantKind  llm.Kind
		retryable bool
	}{
		{
			name: "code_context_length_exceeded",
			apiErr: &sdk.Error{
				StatusCode: http.StatusBadRequest,
				Code:       "context_length_exceeded",
				Message:    "This model's maximum context length is 128000 tokens. However, your messages resulted in 135000 tokens.",
			},
			wantKind: llm.KindContextOverflow,
		},
		{
			name: "responses_context_window_message_without_code",
			apiErr: &sdk.Error{
				StatusCode: http.StatusBadRequest,
				Message:    "Your input exceeds the context window of this model. Please adjust your input and try again.",
			},
			wantKind: llm.KindContextOverflow,
		},
		{
			name: "compat_maximum_context_length",
			apiErr: &sdk.Error{
				StatusCode: http.StatusBadRequest,
				Code:       "invalid_request_error",
				Message:    "This model's maximum context length is 8192 tokens, however you requested 10000 tokens.",
			},
			wantKind: llm.KindContextOverflow,
		},
		{
			name: "compat_context_length_exceeded_message",
			apiErr: &sdk.Error{
				StatusCode: http.StatusBadRequest,
				Message:    "Context Length Exceeded: please shorten your conversation.",
			},
			wantKind: llm.KindContextOverflow,
		},
		{
			name: "compat_code_in_message",
			apiErr: &sdk.Error{
				StatusCode: http.StatusBadRequest,
				Message:    "upstream failed: context_length_exceeded",
			},
			wantKind: llm.KindContextOverflow,
		},
		{
			name: "compat_too_many_tokens",
			apiErr: &sdk.Error{
				StatusCode: http.StatusBadRequest,
				Message:    "Request has too many tokens for this model.",
			},
			wantKind: llm.KindContextOverflow,
		},
		{
			name:     "raw_json_fallback_overflow",
			apiErr:   rawOverflow,
			wantKind: llm.KindContextOverflow,
		},
		{
			name: "http_413_overflow",
			apiErr: &sdk.Error{
				StatusCode: http.StatusRequestEntityTooLarge,
				Message:    "request body too large",
			},
			wantKind: llm.KindContextOverflow,
		},
		{
			name: "code_content_policy_violation_on_400",
			apiErr: &sdk.Error{
				StatusCode: http.StatusBadRequest,
				Code:       "content_policy_violation",
				Message:    "Your request was rejected as a result of our safety system.",
			},
			wantKind: llm.KindSafety,
		},
		{
			name: "code_rate_limit_exceeded_on_400",
			apiErr: &sdk.Error{
				StatusCode: http.StatusBadRequest,
				Code:       "rate_limit_exceeded",
				Message:    "Rate limit reached for tokens per min.",
			},
			wantKind:  llm.KindRateLimit,
			retryable: true,
		},
		{
			name: "rate_limit_429_with_too_many_tokens_stays_rate_limit",
			apiErr: &sdk.Error{
				StatusCode: http.StatusTooManyRequests,
				Message:    "Rate limit reached: too many tokens per minute.",
			},
			wantKind:  llm.KindRateLimit,
			retryable: true,
		},
		{
			name: "non_overflow_400_invalid_model",
			apiErr: &sdk.Error{
				StatusCode: http.StatusBadRequest,
				Message:    "The model `does-not-exist` does not exist.",
			},
			wantKind: llm.KindInvalid,
		},
		{
			name: "non_overflow_400_invalid_auth_token",
			apiErr: &sdk.Error{
				StatusCode: http.StatusBadRequest,
				Message:    "invalid auth token supplied in request metadata",
			},
			wantKind: llm.KindInvalid,
		},
		{
			name: "non_overflow_400_max_tokens_must_be_positive",
			apiErr: &sdk.Error{
				StatusCode: http.StatusBadRequest,
				Message:    "max_tokens must be positive",
			},
			wantKind: llm.KindInvalid,
		},
		{
			name: "non_overflow_400_string_above_max_length",
			apiErr: &sdk.Error{
				StatusCode: http.StatusBadRequest,
				Code:       "string_above_max_length",
				Message:    "Invalid 'messages[0].name': string too long. Expected a string with maximum length 64.",
			},
			wantKind: llm.KindInvalid,
		},
		{
			name: "http_500_server_error_remains_provider",
			apiErr: &sdk.Error{
				StatusCode: http.StatusInternalServerError,
				Code:       "server_error",
				Message:    "The server had an error while processing your request.",
			},
			wantKind: llm.KindProvider,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wrapped := wrapError(fmt.Errorf("request failed: %w", tc.apiErr))
			llmErr, ok := llm.AsError(wrapped)
			if !ok {
				t.Fatalf("wrapError = %T, want *llm.Error", wrapped)
			}
			if llmErr.Kind != tc.wantKind {
				t.Errorf("kind = %q, want %q", llmErr.Kind, tc.wantKind)
			}
			if llmErr.StatusCode != tc.apiErr.StatusCode {
				t.Errorf("status = %d, want %d", llmErr.StatusCode, tc.apiErr.StatusCode)
			}
			if llmErr.Retryable() != tc.retryable {
				t.Errorf("Retryable() = %v, want %v", llmErr.Retryable(), tc.retryable)
			}
			if !errors.Is(wrapped, tc.apiErr) {
				t.Errorf("wrapped error does not unwrap to *sdk.Error")
			}
		})
	}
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
		{name: "integer_seconds", header: "12", want: 12 * time.Second},
		{name: "trimmed_integer_seconds", header: "  45  ", want: 45 * time.Second},
		{name: "zero", header: "0", want: 0},
		{name: "negative", header: "-5", want: 0},
		{name: "plus_sign_rejected", header: "+5", want: 0},
		{name: "fractional_rejected", header: "1.5", want: 0},
		{name: "invalid_string", header: "soon", want: 0},
		{name: "overflow_clamped", header: "999999999999999", want: math.MaxInt64},
		{
			name:   "http_date_future",
			header: now.Add(30 * time.Second).Format(http.TimeFormat),
			want:   30 * time.Second,
		},
		{
			name:   "http_date_rfc850_future",
			header: now.Add(90 * time.Second).Format(time.RFC850),
			want:   90 * time.Second,
		},
		{
			name:   "http_date_past",
			header: now.Add(-15 * time.Second).Format(http.TimeFormat),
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
		name string
		resp *http.Response
		want time.Duration
	}{
		{name: "nil_response", resp: nil, want: 0},
		{name: "nil_header", resp: &http.Response{StatusCode: http.StatusTooManyRequests}, want: 0},
		{name: "missing_header", resp: &http.Response{StatusCode: http.StatusTooManyRequests, Header: make(http.Header)}, want: 0},
		{name: "delta_seconds", resp: &http.Response{StatusCode: http.StatusTooManyRequests, Header: headerWith("17")}, want: 17 * time.Second},
		{name: "invalid_header", resp: &http.Response{StatusCode: http.StatusTooManyRequests, Header: headerWith("bogus")}, want: 0},
		{name: "negative_header", resp: &http.Response{StatusCode: http.StatusTooManyRequests, Header: headerWith("-3")}, want: 0},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			apiErr := &sdk.Error{
				StatusCode: http.StatusTooManyRequests,
				Response:   tc.resp,
			}
			wrapped := wrapError(apiErr)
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
	t.Run("http_400_context_length_exceeded", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"Your input exceeds the context window of this model.","type":"invalid_request_error","code":"context_length_exceeded"}}`))
		}))
		t.Cleanup(server.Close)

		client := sdk.NewClient(
			option.WithAPIKey("test-key"),
			option.WithBaseURL(server.URL),
			option.WithMaxRetries(0),
		)
		model, err := New(context.Background(), Config{Model: "gpt-test", Client: &client})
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
			w.Header().Set("Retry-After", "12")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":{"message":"Rate limit reached","type":"rate_limit_error","code":"rate_limit_exceeded"}}`))
		}))
		t.Cleanup(server.Close)

		client := sdk.NewClient(
			option.WithAPIKey("test-key"),
			option.WithBaseURL(server.URL),
			option.WithMaxRetries(0),
		)
		model, err := New(context.Background(), Config{Model: "gpt-test", Client: &client})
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
		if llmErr.Kind != llm.KindRateLimit || llmErr.RetryAfter != 12*time.Second {
			t.Fatalf("llmErr = %+v, want kind=%q retry_after=12s", llmErr, llm.KindRateLimit)
		}
	})
}

func TestStreamErrorClassifiesCode(t *testing.T) {
	cases := []struct {
		name    string
		code    string
		message string
		want    llm.Kind
	}{
		{
			name:    "explicit_context_length_exceeded",
			code:    "context_length_exceeded",
			message: "too long",
			want:    llm.KindContextOverflow,
		},
		{
			name:    "unknown_code_overflow_message",
			code:    "",
			message: "Your input exceeds the context window of this model.",
			want:    llm.KindContextOverflow,
		},
		{
			name:    "server_error_with_maximum_context_length",
			code:    "server_error",
			message: "This model's maximum context length is 128000 tokens.",
			want:    llm.KindContextOverflow,
		},
		{
			name:    "explicit_rate_limit_not_overridden_by_message",
			code:    "rate_limit_exceeded",
			message: "Too many tokens per minute.",
			want:    llm.KindRateLimit,
		},
		{
			name:    "generic_server_error_stays_provider",
			code:    "server_error",
			message: "internal error",
			want:    llm.KindProvider,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := streamError(tc.code, tc.message)
			var llmErr *llm.Error
			if !errors.As(err, &llmErr) {
				t.Fatalf("err = %T, want *llm.Error", err)
			}
			if llmErr.Kind != tc.want {
				t.Fatalf("kind = %q, want %q", llmErr.Kind, tc.want)
			}
		})
	}
}

func TestResponseFailureOverflowMessage(t *testing.T) {
	err := responseFailure(&responses.Response{
		ID: "resp_1",
		Error: responses.ResponseError{
			Code:    responses.ResponseErrorCodeServerError,
			Message: "Your input exceeds the context window of this model.",
		},
	})
	llmErr, ok := llm.AsError(err)
	if !ok {
		t.Fatalf("err = %T, want *llm.Error", err)
	}
	if llmErr.Kind != llm.KindContextOverflow {
		t.Fatalf("kind = %q, want %q", llmErr.Kind, llm.KindContextOverflow)
	}
}
