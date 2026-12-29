package proto

import (
	"encoding/json"
	"strings"
)

// HeaderErrors asks for errors as {"error": {…}}, with the value
// ErrorsStructured. Without it "error" is the message, as it always was, and
// the other fields are beside it.
const (
	HeaderErrors     = "X-Safepit-Errors"
	ErrorsStructured = "structured"
)

// HeaderIdempotencyKey names a request, so that sending it again does nothing
// new. An answer from before has HeaderReplayed.
const (
	HeaderIdempotencyKey = "Idempotency-Key"
	HeaderReplayed       = "Idempotent-Replayed"
)

// Codes of errors that share their status with others.
const (
	CodeSandboxPaused  = "sandbox_paused" // a client paused it: resume it first
	CodeQuotaExceeded  = "quota_exceeded"
	CodeKeyReused      = "idempotency_key_reused"
	CodeCallInProgress = "idempotency_in_progress"

	// Of the admin API, and of requests through it.
	CodeOwnerRequired   = "owner_required"
	CodeVersionConflict = "version_conflict"
	CodeSecretInUse     = "secret_in_use"
	CodeNodeInUse       = "node_in_use"
)

// ErrorDetail is all there is to say about an error.
type ErrorDetail struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	// Retryable: the same request may work later, and sending it again can't do
	// anything twice.
	Retryable     bool `json:"retryable"`
	RetryAfterSec int  `json:"retry_after_sec,omitempty"`
}

// ParseError reads the body of an error in either form. It reports false for
// one that is neither.
func ParseError(body []byte) (ErrorDetail, bool) {
	var e struct {
		Error         json.RawMessage `json:"error"`
		Code          string          `json:"code"`
		Retryable     bool            `json:"retryable"`
		RetryAfterSec int             `json:"retry_after_sec"`
	}
	if json.Unmarshal(body, &e) != nil {
		// A field of another type must not cost the message.
		e.Code, e.Retryable, e.RetryAfterSec = "", false, 0
		if json.Unmarshal(body, &struct {
			Error *json.RawMessage `json:"error"`
		}{&e.Error}) != nil {
			return ErrorDetail{}, false
		}
	}
	d := ErrorDetail{Code: e.Code, Retryable: e.Retryable, RetryAfterSec: e.RetryAfterSec}
	if json.Unmarshal(e.Error, &d.Message) == nil {
		return d, strings.TrimSpace(d.Message) != ""
	}
	d = ErrorDetail{}
	return d, json.Unmarshal(e.Error, &d) == nil && d.Message != ""
}
