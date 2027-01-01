package auth

import sdk "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"

// UpstreamResponse contains the exact HTTP response returned by a provider.
type UpstreamResponse struct {
	Status int    `json:"status"`
	Body   []byte `json:"body"`
}

// ErrorCodeStreamTruncated marks locally synthesized failures for accepted
// upstream streams that ended without a terminal frame. The public status
// stays 502, but the credential must not cool because of it.
const ErrorCodeStreamTruncated = sdk.ErrorCodeStreamTruncated

// ErrorCodeRequestScoped marks failures belonging to one downstream request.
// They must not change credential or model availability.
const ErrorCodeRequestScoped = sdk.ErrorCodeRequestScoped

// ErrorCodeForceCooldown marks failures that must enforce credential cooldown
// even when cooling is disabled or the HTTP status is not normally cooled.
const ErrorCodeForceCooldown = sdk.ErrorCodeForceCooldown

// ErrorCodeRefreshOutcomeUnknown marks a rotation that must be reconciled before dispatch.
const ErrorCodeRefreshOutcomeUnknown = "refresh_outcome_unknown"

// SchedulerRejectError marks a terminal scheduler response, distinct from an exhausted candidate pool.
type SchedulerRejectError struct {
	cause    Error
	sdkError error
}

func (e *SchedulerRejectError) Error() string { return e.cause.Error() }
func (e *SchedulerRejectError) Unwrap() []error {
	if e.sdkError == nil {
		return []error{&e.cause}
	}
	return []error{&e.cause, e.sdkError}
}

// Error describes an authentication related failure in a provider agnostic format.
type Error struct {
	sdk.CredentialBlockingSummary `json:"-"`
	// Code is a short machine readable identifier.
	Code string `json:"code,omitempty"`
	// Message is a human readable description of the failure.
	Message string `json:"message"`
	// Diagnostic is a redacted internal summary for trusted transports and logs.
	Diagnostic string `json:"diagnostic,omitempty"`
	// Retryable indicates whether a retry might fix the issue automatically.
	Retryable bool `json:"retryable"`
	// HTTPStatus optionally records an HTTP-like status code for the error.
	HTTPStatus int `json:"http_status,omitempty"`
	// Upstream preserves the provider response independently from internal
	// scheduling classification.
	Upstream          *UpstreamResponse `json:"upstream,omitempty"`
	boundCredentialID string
	refreshCause      error
}

// BoundCredentialID identifies the credential fenced by a session affinity error.
func (e *Error) BoundCredentialID() string { return e.boundCredentialID }

// Error returns the error message.
func (e *Error) Error() string {
	if e == nil {
		return ""
	}
	if e.Upstream != nil {
		return string(e.Upstream.Body)
	}
	if e.Code == "" {
		return e.Message
	}
	return e.Code + ": " + e.Describe(e.Message)
}

// Is preserves sentinel matching for structured unsupported-refresh errors.
func (e *Error) Is(target error) bool {
	return e != nil && target == ErrRefreshUnsupported && e.Code == refreshUnsupportedCode
}

// StatusCode returns the HTTP status code.
func (e *Error) StatusCode() int {
	if e == nil {
		return 0
	}
	return e.HTTPStatus
}
