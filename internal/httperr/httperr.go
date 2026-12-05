// Package httperr classifies HTTP error responses onto a domain's sentinel
// errors, so every provider maps statuses and retry decisions the same way
// instead of carrying its own copy of the same status switch.
package httperr

import (
	"net/http"
	"strings"

	errx "github.com/samcharles93/ai-sdk/error"
)

// Sentinels is the set of domain sentinel errors a provider's HTTP failures
// map onto. ContextLength is optional: domains without a context-length
// sentinel leave it nil, and a 400 that looks like a context overflow is then
// an invalid request.
type Sentinels struct {
	AuthFailed          error
	RateLimited         error
	InvalidRequest      error
	ContextLength       error
	ProviderUnavailable error
}

// Config parameterises one provider's HTTP error classification.
type Config struct {
	// Provider is recorded on the built *errx.ProviderError.
	Provider string
	// Sentinels are the domain errors statuses map onto.
	Sentinels Sentinels
	// Reclassify, when non-nil, returns the sentinel for a response the status
	// code alone cannot settle, from the status code and the lower-cased body
	// snippet. Returning nil leaves the decision to the status code.
	Reclassify func(status int, snippet string) error
}

// Classify builds the *errx.ProviderError for a non-2xx response: the domain
// sentinel its status maps onto, whether a retry can help, and the response's
// Retry-After and request id headers. snippet is the sanitised response body.
func Classify(cfg Config, resp *http.Response, snippet string) error {
	base := cfg.sentinel(resp.StatusCode, strings.ToLower(snippet))
	return errx.NewProviderError(cfg.Provider, resp, base, snippet, retryable(resp.StatusCode))
}

// sentinel maps a status code to a domain sentinel. Client errors are terminal
// unless the provider's own body check says otherwise, because retrying a
// rejected request cannot succeed.
func (cfg Config) sentinel(status int, snippet string) error {
	if cfg.Reclassify != nil {
		if base := cfg.Reclassify(status, snippet); base != nil {
			return base
		}
	}
	switch {
	case status == http.StatusUnauthorized, status == http.StatusForbidden:
		return cfg.Sentinels.AuthFailed
	case status == http.StatusTooManyRequests:
		return cfg.Sentinels.RateLimited
	case status == http.StatusRequestTimeout, status >= 500:
		return cfg.Sentinels.ProviderUnavailable
	case status == http.StatusBadRequest && cfg.Sentinels.ContextLength != nil && isContextLength(snippet):
		return cfg.Sentinels.ContextLength
	default:
		return cfg.Sentinels.InvalidRequest
	}
}

// retryable reports whether the status is transient. 501 is a 5xx but means
// the endpoint or feature does not exist, so retrying it cannot succeed.
func retryable(status int) bool {
	switch status {
	case http.StatusRequestTimeout, http.StatusTooManyRequests:
		return true
	case http.StatusNotImplemented:
		return false
	}
	return status >= 500
}

// isContextLength reports whether a 400 body is a context window overflow
// rather than a malformed request. The phrases are the ones the providers
// behind this classifier use for it.
func isContextLength(snippet string) bool {
	for _, hint := range []string{"context length", "context_length_exceeded", "prompt is too long", "input is too long"} {
		if strings.Contains(snippet, hint) {
			return true
		}
	}
	return false
}
