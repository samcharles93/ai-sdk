package middleware

import (
	"context"
	"errors"
	"math/rand"
	"strings"
	"time"

	errx "github.com/samcharles93/ai-sdk/error"
)

// BackoffStrategy calculates the delay before a retry attempt.
type BackoffStrategy interface {
	Backoff(attempt int) time.Duration
}

// ExponentialBackoff implements exponential backoff with full jitter.
//
//	Formula: min(base * multiplier^attempt, max) * (1 + jitter*(rand*2-1))
//
// Zero-value fields are safe: a zero Backoff uses BaseDelay=1s, MaxDelay=30s,
// Multiplier=2, Jitter=0.5.
type ExponentialBackoff struct {
	// BaseDelay is the initial delay for the first retry attempt (attempt 0).
	// Defaults to 1s.
	BaseDelay time.Duration

	// MaxDelay caps the exponential backoff. Defaults to 30s.
	MaxDelay time.Duration

	// Multiplier is the exponential growth factor. Defaults to 2.0.
	Multiplier float64

	// Jitter is the full-jitter factor (0.0–1.0). Values of zero or less mean
	// the default, 0.5.
	Jitter float64
}

func (b ExponentialBackoff) Backoff(attempt int) time.Duration {
	base := float64(b.BaseDelay)
	if base <= 0 {
		base = float64(time.Second)
	}

	max := float64(b.MaxDelay)
	if max <= 0 {
		max = float64(30 * time.Second)
	}

	multiplier := b.Multiplier
	if multiplier <= 0 {
		multiplier = 2.0
	}

	jitter := b.Jitter
	if jitter <= 0 {
		jitter = 0.5
	}

	backoff := base
	limit := max
	for i := 0; i < attempt && backoff < limit; i++ {
		backoff *= multiplier
	}
	if backoff > limit {
		backoff = limit
	}
	if jitter > 0 {
		backoff *= 1 + jitter*(rand.Float64()*2-1)
	}
	if backoff < 0 {
		return 0
	}
	return time.Duration(backoff)
}

// RetryConfig controls retry behaviour.
type RetryConfig struct {
	// MaxAttempts is the total number of attempts (1 = no retries). Values
	// less than one are normalised to one, making the zero value safe.
	MaxAttempts int

	// OnAttempt, when non-nil, is invoked on every retryable failure —
	// including the final, non-retried attempt — so callers can log or
	// telemeter retry behaviour without wrapping the provider themselves.
	OnAttempt RetryObserver
}

func (c RetryConfig) attempts() int {
	if c.MaxAttempts < 1 {
		return 1
	}
	return c.MaxAttempts
}

// RetryObserver is invoked on every retryable failure — including the
// final, non-retried attempt — so callers can log or telemeter retry
// behaviour without wrapping the provider themselves. attempt is
// zero-indexed; delay is what will actually be waited before the next
// attempt (0 on the final attempt, since no further call follows).
type RetryObserver func(attempt int, err error, delay time.Duration)

// RetryableError returns true if the error should trigger a retry.
type RetryableError func(error) bool

// DefaultRetryableError retries on provider-unavailable, rate-limiting, and
// temporary network errors. It does NOT retry auth failures or invalid
// requests (which would always fail on retry).
//
// Classification prefers a typed [errx.ProviderError], reading its
// Retryable field directly when the error is (or wraps) one — this is
// the mechanism providers use to report a retry decision made once at
// the HTTP boundary, from the actual status code, rather than inferred
// from message text. When the error is not a ProviderError (a provider
// that hasn't migrated yet, a network error, ...), classification falls
// back to matching the shared [errx] sentinels and, failing that,
// substring matching in the error message for common transient keywords.
func DefaultRetryableError(err error) bool {
	if err == nil {
		return false
	}

	var perr *errx.ProviderError
	if errors.As(err, &perr) {
		return perr.Retryable
	}

	// Sentinels that always warrant a retry.
	retryableSentinels := []error{
		errx.ErrTimeout,
		errx.ErrProviderNotAvailable,
		errx.ErrQuotaExceeded,
	}

	for _, sentinel := range retryableSentinels {
		if errors.Is(err, sentinel) {
			// ErrQuotaExceeded may include auth/quota issues — check for auth
			// exclusion *after* the sentinel match lets us short-circuit the
			// common retryable case.
			if sentinel == errx.ErrQuotaExceeded && isQuotaPermanent(err) {
				return false
			}
			return true
		}
	}

	// Explicit auth / invalid-request exclusions.
	nonRetryable := []string{
		"auth", "unauthorised", "forbidden", "401", "403",
		"invalid request", "invalid api key",
	}
	errMsg := strings.ToLower(err.Error())
	for _, keyword := range nonRetryable {
		if strings.Contains(errMsg, keyword) {
			return false
		}
	}

	// Fallback: transient keyword detection.
	retryableKeywords := []string{
		"rate limit", "too many requests", "429",
		"unavailable", "temporarily",
		"network", "connection refused", "connection reset",
		"timeout", "timed out",
		"server error", "internal server error",
		"service unavailable", "503",
		"overloaded", "try again",
	}
	for _, keyword := range retryableKeywords {
		if strings.Contains(errMsg, keyword) {
			return true
		}
	}

	return false
}

// isQuotaPermanent checks if an ErrQuotaExceeded error is a permanent auth
// failure rather than a transient rate limit.
func isQuotaPermanent(err error) bool {
	errMsg := strings.ToLower(err.Error())
	permanent := []string{"auth", "unauthorised", "forbidden", "invalid key", "payment"}
	for _, kw := range permanent {
		if strings.Contains(errMsg, kw) {
			return true
		}
	}
	return false
}

// nextAttemptDelay returns the delay reported for a retryable failure, which
// is zero on the final attempt: no call follows it, so nothing is waited.
func nextAttemptDelay(backoff BackoffStrategy, attempt, maxAttempts int, err error) time.Duration {
	if attempt >= maxAttempts-1 {
		return 0
	}
	return effectiveDelay(backoff, attempt, err)
}

// effectiveDelay returns the delay to wait before the next retry
// attempt. It prefers the server's Retry-After (via a typed
// [errx.ProviderError] on err) over the computed backoff — the server
// is authoritative about how long it wants callers to wait. Falls back
// to backoff.Backoff(attempt) when err carries no Retry-After (or isn't
// a ProviderError at all).
func effectiveDelay(backoff BackoffStrategy, attempt int, err error) time.Duration {
	var perr *errx.ProviderError
	if errors.As(err, &perr) && perr.RetryAfter > 0 {
		return perr.RetryAfter
	}
	return backoff.Backoff(attempt)
}

// sleepContext sleeps for d or until ctx is cancelled, returning any context error.
func sleepContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
