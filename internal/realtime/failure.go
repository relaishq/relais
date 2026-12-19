package realtime

import (
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
)

// Failure classes (ADR 0021 "Failure classes").
const (
	ReasonConnectionLost   = "connection_lost"
	ReasonExpired          = "expired"
	ReasonContent          = "content"
	ReasonRemoteHangup     = "remote_hangup"
	ReasonRejected         = "rejected"
	ReasonAuth             = "auth"
	ReasonRateLimited      = "rate_limited"
	ReasonProviderError    = "provider_error"
	ReasonNetwork          = "network"
	ReasonBillingUncertain = "billing_uncertain"
	ReasonCodecUnsupported = "codec_unsupported"
)

var retryable = map[string]bool{
	ReasonConnectionLost:   true,
	ReasonExpired:          true,
	ReasonRemoteHangup:     true,
	ReasonProviderError:    true,
	ReasonNetwork:          true,
	ReasonBillingUncertain: true,
	ReasonRateLimited:      true,
	ReasonContent:          false,
	ReasonRejected:         false,
	ReasonAuth:             false,
	ReasonCodecUnsupported: false,
}

// Reasons lists every failure class.
func Reasons() []string {
	return slices.Sorted(maps.Keys(retryable))
}

// CodeUnknown replaces every vendor value that is not in an adapter's table.
const CodeUnknown = "unknown"

// Failure is a typed model failure. Reason is a failure class and Code is an
// internal code chosen by the adapter from a fixed table: vendor text is never
// copied into either field.
type Failure struct {
	Reason    string
	Retryable bool
	Code      string
}

// NewFailure sets Retryable from the class table. An unknown class panics:
// classes are compile-time constants.
func NewFailure(reason, code string) *Failure {
	r, ok := retryable[reason]
	if !ok {
		panic("realtime: unknown failure class " + strconv.Quote(reason))
	}
	if code == "" {
		code = CodeUnknown
	}
	return &Failure{Reason: reason, Retryable: r, Code: code}
}

func (f *Failure) Error() string {
	return fmt.Sprintf("realtime: model failure %s (%s)", f.Reason, f.Code)
}

// CodeTable maps known vendor values to internal codes. Values not in the
// table become CodeUnknown, so no vendor string can reach logs or status.
type CodeTable map[string]string

func (t CodeTable) Map(vendor string) string {
	if code, ok := t[vendor]; ok {
		return code
	}
	return CodeUnknown
}

// HTTPFailure classifies a non-success HTTP status. The internal code names
// the status number only; bodies are classified separately through a table.
func HTTPFailure(status int, code string) *Failure {
	if code == "" || code == CodeUnknown {
		code = "http_" + strconv.Itoa(status)
	}
	switch {
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return NewFailure(ReasonAuth, code)
	case status == http.StatusTooManyRequests:
		return NewFailure(ReasonRateLimited, code)
	case status >= 500 && status <= 599:
		return NewFailure(ReasonProviderError, code)
	case status >= 300 && status <= 399:
		return NewFailure(ReasonRejected, "redirect_refused")
	default:
		return NewFailure(ReasonRejected, code)
	}
}
