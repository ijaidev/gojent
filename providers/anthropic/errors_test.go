package anthropic

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/anthropics/anthropic-sdk-go"
	"github.com/ijaidev/gojent/core/llm"
)

func newAnthropicError(t *testing.T, status int, errType string) *anthropic.Error {
	t.Helper()
	apiErr := &anthropic.Error{
		StatusCode: status,
		Request:    httptest.NewRequest(http.MethodPost, "https://api.anthropic.com/v1/messages", http.NoBody),
		Response:   &http.Response{StatusCode: status},
	}
	if errType != "" {
		raw, err := json.Marshal(map[string]any{
			"type": "error",
			"error": map[string]string{
				"type":    errType,
				"message": "test error",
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
