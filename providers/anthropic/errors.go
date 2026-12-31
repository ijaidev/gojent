package anthropic

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/shared"
	"github.com/ijaidev/gojent/core/llm"
)

// wrapError maps SDK and transport failures onto the canonical error taxonomy.
func wrapError(err error) error {
	if err == nil {
		return nil
	}
	var apiErr *anthropic.Error
	if errors.As(err, &apiErr) && apiErr != nil {
		return &llm.Error{
			Kind:       classifyAPIError(apiErr),
			RetryAfter: parseRetryAfter(apiErr.Response),
			StatusCode: apiErr.StatusCode,
			Err:        err,
		}
	}
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return &llm.Error{Kind: llm.KindTimeout, Err: err}
	case errors.Is(err, context.Canceled):
		return &llm.Error{Kind: llm.KindCanceled, Err: err}
	default:
		return err
	}
}

// classifyAPIError prefers the API error type, which also classifies SSE
// error events that arrive on an otherwise successful HTTP response.
func classifyAPIError(err *anthropic.Error) llm.Kind {
	switch err.Type() {
	case shared.ErrorTypeInvalidRequestError:
		if err.StatusCode == http.StatusRequestEntityTooLarge || isContextOverflowMessage(apiErrorMessage(err)) {
			return llm.KindContextOverflow
		}
		return llm.KindInvalid
	case shared.ErrorType("request_too_large"):
		return llm.KindContextOverflow
	case shared.ErrorTypeNotFoundError:
		return llm.KindInvalid
	case shared.ErrorTypeAuthenticationError, shared.ErrorTypePermissionError, shared.ErrorTypeBillingError:
		return llm.KindAuth
	case shared.ErrorTypeRateLimitError:
		return llm.KindRateLimit
	case shared.ErrorTypeTimeoutError:
		return llm.KindTimeout
	case shared.ErrorTypeOverloadedError:
		return llm.KindOverloaded
	}
	if err.StatusCode == http.StatusBadRequest && isContextOverflowMessage(apiErrorMessage(err)) {
		return llm.KindContextOverflow
	}
	return classifyStatus(err.StatusCode)
}

func apiErrorMessage(apiErr *anthropic.Error) string {
	if apiErr == nil {
		return ""
	}
	raw := strings.TrimSpace(apiErr.RawJSON())
	if raw == "" {
		return ""
	}
	var envelope struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
		Message string `json:"message"`
	}
	if json.Unmarshal([]byte(raw), &envelope) == nil {
		if envelope.Error.Message != "" {
			return envelope.Error.Message
		}
		if envelope.Message != "" {
			return envelope.Message
		}
	}
	return raw
}

// isContextOverflowMessage reports whether an Anthropic invalid_request_error
// message indicates that the request exceeded the model's context window.
func isContextOverflowMessage(message string) bool {
	lower := strings.ToLower(message)
	for _, phrase := range []string{
		"prompt is too long",
		"exceed context limit",
		"exceeds context limit",
		"exceed the context limit",
		"exceeds the context limit",
		"exceeds the context window",
		"exceeds context window",
		"context window exceeded",
		"context length exceeded",
		"maximum context length",
		"too many tokens",
	} {
		if strings.Contains(lower, phrase) {
			return true
		}
	}
	return false
}

func classifyStatus(code int) llm.Kind {
	switch code {
	case 400, 404, 422:
		return llm.KindInvalid
	case 401, 403:
		return llm.KindAuth
	case 408:
		return llm.KindTimeout
	case 413:
		return llm.KindContextOverflow
	case 429:
		return llm.KindRateLimit
	case 500, 502, 503, 504, 529:
		return llm.KindOverloaded
	default:
		return llm.KindProvider
	}
}

// parseRetryAfter extracts the RFC 9110 Retry-After delay from resp, if present.
func parseRetryAfter(resp *http.Response) time.Duration {
	if resp == nil || resp.Header == nil {
		return 0
	}
	return parseRetryAfterAt(resp.Header.Get("Retry-After"), time.Now())
}

// parseRetryAfterAt parses an RFC 9110 Retry-After header value (delta-seconds
// or HTTP-date) relative to now. Invalid, zero, negative, or past values
// return 0.
func parseRetryAfterAt(header string, now time.Time) time.Duration {
	header = strings.TrimSpace(header)
	if header == "" {
		return 0
	}
	if isASCIIDigits(header) {
		const maxRetryAfterSeconds = uint64(math.MaxInt64 / time.Second)
		secs, err := strconv.ParseUint(header, 10, 64)
		if err != nil || secs > maxRetryAfterSeconds {
			return math.MaxInt64
		}
		if secs == 0 {
			return 0
		}
		return time.Duration(secs) * time.Second
	}
	if retryAt, err := http.ParseTime(header); err == nil {
		delay := retryAt.Sub(now)
		if delay <= 0 {
			return 0
		}
		return delay
	}
	return 0
}

func isASCIIDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}
