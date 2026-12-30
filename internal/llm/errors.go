package llm

import (
	"errors"
	"unicode/utf8"
)

// maxErrorBodyChars bounds the provider response excerpt written to logs.
const maxErrorBodyChars = 2000

// transportFailure keeps the raw transport cause available to explicit
// diagnostics while Error stays redacted: the cause names the configured
// endpoint and can expose private network details.
type transportFailure struct {
	cause   error
	message string
}

func (e *transportFailure) Error() string { return e.message }

// AsHTTPError reports whether err, or anything it wraps, carries a provider
// HTTP failure together with its bounded response body.
func AsHTTPError(err error) (*HTTPError, bool) { return errors.AsType[*HTTPError](err) }

// ClipErrorBody returns the first maxErrorBodyChars runes of a provider
// response and reports whether anything was omitted.
func ClipErrorBody(body string) (string, bool) {
	if utf8.RuneCountInString(body) <= maxErrorBodyChars {
		return body, false
	}
	return string([]rune(body)[:maxErrorBodyChars]) + "\n[LLM error response truncated at 2000 characters]", true
}

// ErrorLogAttrs builds operational log attributes for a failed request: the
// HTTP status and the rejected parameter when known, plus the provider
// response body when includeBody is set. Provider responses can contain
// credentials, request contents or private endpoint URLs, so callers that
// log must opt in explicitly.
func ErrorLogAttrs(err error, includeBody bool) []any {
	failure, ok := AsHTTPError(err)
	if !ok {
		return nil
	}
	attrs := []any{"http_status", failure.StatusCode}
	if failure.Parameter != "" {
		attrs = append(attrs, "http_parameter", failure.Parameter)
	}
	if includeBody && failure.Body != "" {
		body, truncated := ClipErrorBody(failure.Body)
		attrs = append(attrs, "http_body", body, "http_body_truncated", truncated)
	}
	return attrs
}
