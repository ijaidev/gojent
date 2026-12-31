package openai

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/ijaidev/gojent/core/llm"
	sdk "github.com/openai/openai-go"
)

var (
	// ErrModelNotSet is returned when Config.Model is empty.
	ErrModelNotSet = errors.New("openai: model is not set")
)

// wrapError maps SDK and transport failures onto the canonical error taxonomy.
func wrapError(err error) error {
	if err == nil {
		return nil
	}
	var apiErr *sdk.Error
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

// classifyAPIError prefers explicit API error codes, checks HTTP 400 error
// messages for context-window overflows, and otherwise falls back to status.
func classifyAPIError(apiErr *sdk.Error) llm.Kind {
	if kind := classifyCode(apiErr.Code); kind != llm.KindProvider {
		return kind
	}
	if apiErr.StatusCode == http.StatusBadRequest && isContextOverflowMessage(apiErrorMessage(apiErr)) {
		return llm.KindContextOverflow
	}
	return classifyStatus(apiErr.StatusCode)
}

func apiErrorMessage(apiErr *sdk.Error) string {
	if apiErr.Message != "" {
		return apiErr.Message
	}
	return apiErr.RawJSON()
}

// classifyStatus maps HTTP status codes onto the canonical taxonomy.
func classifyStatus(status int) llm.Kind {
	switch status {
	case 400, 404, 409, 422:
		return llm.KindInvalid
	case 401, 403:
		return llm.KindAuth
	case 413:
		return llm.KindContextOverflow
	case 429:
		return llm.KindRateLimit
	case 503:
		return llm.KindOverloaded
	case 504:
		return llm.KindTimeout
	default:
		return llm.KindProvider
	}
}

// streamError turns an SSE error event into a canonical provider error.
func streamError(code, message string) error {
	kind := classifyCode(code)
	if kind == llm.KindProvider && isContextOverflowMessage(message) {
		kind = llm.KindContextOverflow
	}
	return &llm.Error{
		Kind: kind,
		Err:  fmt.Errorf("openai: stream error %s: %s", code, message),
	}
}

// classifyCode maps Responses error codes onto the canonical taxonomy.
func classifyCode(code string) llm.Kind {
	switch code {
	case "invalid_prompt", "invalid_image", "invalid_image_format",
		"invalid_base64_image", "invalid_image_url", "image_too_large",
		"image_too_small", "image_parse_error", "invalid_image_mode",
		"image_file_too_large", "unsupported_image_media_type",
		"empty_image_file", "failed_to_download_image", "image_file_not_found":
		return llm.KindInvalid
	case "rate_limit_exceeded":
		return llm.KindRateLimit
	case "context_length_exceeded":
		return llm.KindContextOverflow
	case "content_policy_violation", "image_content_policy_violation":
		return llm.KindSafety
	default:
		return llm.KindProvider
	}
}

// isContextOverflowMessage reports whether an OpenAI or OpenAI-compatible
// error message indicates that the prompt exceeded the model's context window.
func isContextOverflowMessage(message string) bool {
	lower := strings.ToLower(message)
	for _, phrase := range []string{
		"maximum context length",
		"context length exceeded",
		"context_length_exceeded",
		"exceeds the context window",
		"context window exceeded",
		"too many tokens",
	} {
		if strings.Contains(lower, phrase) {
			return true
		}
	}
	return false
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
	const maxRetryAfterSeconds = uint64(math.MaxInt64 / time.Second)
	if secs, err := strconv.ParseUint(header, 10, 64); err == nil {
		if secs == 0 {
			return 0
		}
		if secs > maxRetryAfterSeconds {
			return math.MaxInt64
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
