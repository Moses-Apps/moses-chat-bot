// Package mosesclient is the typed Go wrapper for the subset of the
// moses-backend HTTP surface that moses-chat-bot consumes.
//
// All callers should use these typed errors with errors.Is so they can
// distinguish "user revoked the API key" (ErrUnauthorized → mark the
// chat_relay_link inactive and prompt the user to re-link) from
// transient server faults (ErrServerError → retry with backoff) and from the
// platform's explicit restart signal (ErrServerRestarting).
package mosesclient

import "errors"

// Sentinel errors. Use errors.Is to check; the client wraps the raw
// HTTP status / parsed body inside an *APIError that exposes the
// upstream code + message.
var (
	// ErrUnauthorized — moses-backend returned HTTP 401. The API key was
	// revoked, expired, or never valid. Callers MUST treat this as
	// "stop using the key" — flip the link inactive with
	// deactivation_reason = "platform_401" and tell the user to re-link.
	ErrUnauthorized = errors.New("mosesclient: unauthorized (401)")

	// ErrForbidden — HTTP 403. The key authenticates fine but lacks the
	// required RBAC permission (e.g. trying to start autopilot without
	// CREATE AUTONOMOUS_SESSIONS).
	ErrForbidden = errors.New("mosesclient: forbidden (403)")

	// ErrNotFound — HTTP 404. Returned for missing conversations,
	// missing autonomous sessions (esp. on GET /autonomous/active when
	// no session is active), or unknown API key IDs on DELETE.
	ErrNotFound = errors.New("mosesclient: not found (404)")

	// ErrRateLimited — HTTP 429. The APIError carries a RetryAfter
	// duration parsed from the Retry-After header if present.
	ErrRateLimited = errors.New("mosesclient: rate limited (429)")

	// ErrServerError — HTTP 5xx. Transient by convention; callers may
	// retry with backoff.
	ErrServerError = errors.New("mosesclient: server error (5xx)")

	// ErrServerRestarting — the platform said, explicitly, that it is
	// restarting for an update (503 code "server_restarting", usually with
	// X-Moses-Phase: draining). It also satisfies ErrServerError. IsRetrySafe
	// tells a refusal (nothing ran) from an interruption (OutcomeUnknown).
	ErrServerRestarting = errors.New("mosesclient: platform is restarting")
)

// maxRetryAfterSeconds bounds a Retry-After the platform (or anything in the
// path) sends, so one header cannot park the relay for hours.
const maxRetryAfterSeconds = 120

// APIError is the rich error returned by HTTP methods. The sentinel
// returned by Unwrap is one of the Err* values above so callers can
// errors.Is(err, ErrUnauthorized) etc.; the full struct exposes the
// upstream status, parsed code, and message for logs.
type APIError struct {
	Status     int    // HTTP status code (401, 404, 500, ...)
	Code       string // upstream error code, e.g. "invalid_app_context"
	Message    string // upstream human-readable message
	RetryAfter int    // seconds, parsed from Retry-After (429 and 503), bounded
	sentinel   error  // one of the Err* sentinels above

	// restarting is set only from the platform's explicit server_restarting
	// body. retrySafe / outcomeUnknown mirror its retry_safe / outcome fields.
	restarting     bool
	retrySafe      bool
	outcomeUnknown bool
}

// Is lets a restart refusal match both ErrServerRestarting and ErrServerError.
func (e *APIError) Is(target error) bool {
	return target == ErrServerRestarting && e.restarting
}

// NewServerRestartingError builds the error the platform's restart answer
// parses into (used by tests and by callers that synthesise it).
func NewServerRestartingError(retrySafe bool, retryAfterSeconds int) error {
	return &APIError{
		Status:         503,
		Code:           "server_restarting",
		sentinel:       ErrServerError,
		restarting:     true,
		retrySafe:      retrySafe,
		outcomeUnknown: !retrySafe,
		RetryAfter:     clampRetryAfter(retryAfterSeconds),
	}
}

func clampRetryAfter(secs int) int {
	if secs < 0 {
		return 0
	}
	if secs > maxRetryAfterSeconds {
		return maxRetryAfterSeconds
	}
	return secs
}

// IsRetrySafe reports whether the platform said the call did not start, so
// repeating it cannot do the thing twice.
func IsRetrySafe(err error) bool {
	var ae *APIError
	return errors.As(err, &ae) && ae.restarting && ae.retrySafe
}

// OutcomeUnknown reports whether a restart cut the call: it may or may not
// have happened. A non-idempotent call must not be repeated blindly.
func OutcomeUnknown(err error) bool {
	var ae *APIError
	return errors.As(err, &ae) && ae.restarting && ae.outcomeUnknown
}

// RetryAfterSeconds returns the bounded Retry-After of an API error, else 0.
func RetryAfterSeconds(err error) int {
	var ae *APIError
	if errors.As(err, &ae) {
		return ae.RetryAfter
	}
	return 0
}

// Error implements the error interface.
func (e *APIError) Error() string {
	if e.Message != "" {
		return e.sentinel.Error() + ": " + e.Message
	}
	return e.sentinel.Error()
}

// Unwrap exposes the sentinel for errors.Is.
func (e *APIError) Unwrap() error { return e.sentinel }

// classifyHTTPStatus maps an HTTP status code to the corresponding
// sentinel. Returns nil when status is 2xx.
func classifyHTTPStatus(status int) error {
	switch {
	case status >= 200 && status < 300:
		return nil
	case status == 401:
		return ErrUnauthorized
	case status == 403:
		return ErrForbidden
	case status == 404:
		return ErrNotFound
	case status == 429:
		return ErrRateLimited
	case status >= 500:
		return ErrServerError
	default:
		// 400-class non-auth — surface as a generic server-side error so
		// callers see a typed *APIError without us having to invent a
		// new sentinel for every 4xx. The Status field carries the
		// detail.
		return ErrServerError
	}
}
