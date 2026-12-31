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
	// CodeRunFailed: the command of a new sandbox can't be started, so there is
	// no sandbox.
	CodeRunFailed = "run_failed"
	// CodeWrongRegion: the API key or join token is of another region, which
	// ErrorDetail.Region names.
	CodeWrongRegion = "wrong_region"
	// CodeAccountAmbiguous: agent_auth names an agent with several accounts.
	CodeAccountAmbiguous = "account_ambiguous"

	// Of the admin API, and of requests through it.
	CodeOwnerRequired   = "owner_required"
	CodeOwnerSuspended  = "owner_suspended"
	CodeLimitExceeded   = "limit_exceeded"
	CodeDefaultMissing  = "default_missing"
	CodeDefaultSnapshot = "snapshot_is_default"
	// CodeSandboxQueued: it waits for a free place, and has not started yet.
	CodeSandboxQueued   = "sandbox_queued"
	CodeNodeTooOld      = "node_too_old"
	CodeVersionConflict = "version_conflict"
	CodeSecretInUse     = "secret_in_use"
	CodeNodeInUse       = "node_in_use"
	CodeAccountInUse    = "account_in_use"
	CodeCursorExpired   = "cursor_expired"
)

// Codes are those above and the others that come with a status of their own.
var Codes = []string{
	CodeSandboxPaused, CodeQuotaExceeded, CodeKeyReused, CodeCallInProgress, CodeRunFailed, CodeAccountAmbiguous,
	CodeWrongRegion, CodeOwnerRequired, CodeOwnerSuspended, CodeLimitExceeded, CodeDefaultMissing, CodeDefaultSnapshot, CodeSandboxQueued,
	CodeNodeTooOld, CodeVersionConflict, CodeSecretInUse, CodeNodeInUse, CodeAccountInUse, CodeCursorExpired, CodeNodeFull,
	"already_allowed", "too_many_access_requests", "method_not_allowed",
}

// ErrorDetail is all there is to say about an error.
type ErrorDetail struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	// Retryable: the same request may work later, and sending it again can't do
	// anything twice.
	Retryable     bool `json:"retryable"`
	RetryAfterSec int  `json:"retry_after_sec,omitempty"`
	// Limit is there with CodeLimitExceeded and CodeQuotaExceeded.
	Limit *ErrorLimit `json:"limit,omitempty"`
	// URL is where to do something about it, of StartsBlocked.
	URL string `json:"url,omitempty"`
	// Region is that of the key, with CodeWrongRegion.
	Region string `json:"region,omitempty"`
}

// ErrorLimit is the limit that a request would exceed.
type ErrorLimit struct {
	Name  string `json:"name"`
	Max   int64  `json:"max"`
	Asked int64  `json:"asked,omitempty"`
	Used  int64  `json:"used,omitempty"`
}

// ParseError reads the body of an error in either form. It reports false for
// one that is neither.
func ParseError(body []byte) (ErrorDetail, bool) {
	var e struct {
		Error         json.RawMessage `json:"error"`
		Code          string          `json:"code"`
		Retryable     bool            `json:"retryable"`
		RetryAfterSec int             `json:"retry_after_sec"`
		Limit         *ErrorLimit     `json:"limit"`
		URL           string          `json:"url"`
		Region        string          `json:"region"`
	}
	if json.Unmarshal(body, &e) != nil {
		// A field of another type must not cost the message.
		e.Code, e.Retryable, e.RetryAfterSec, e.Limit, e.URL, e.Region = "", false, 0, nil, "", ""
		if json.Unmarshal(body, &struct {
			Error *json.RawMessage `json:"error"`
		}{&e.Error}) != nil {
			return ErrorDetail{}, false
		}
	}
	d := ErrorDetail{Code: e.Code, Retryable: e.Retryable, RetryAfterSec: e.RetryAfterSec, Limit: e.Limit, URL: e.URL, Region: e.Region}
	if json.Unmarshal(e.Error, &d.Message) == nil {
		return d, strings.TrimSpace(d.Message) != ""
	}
	d = ErrorDetail{}
	return d, json.Unmarshal(e.Error, &d) == nil && d.Message != ""
}
