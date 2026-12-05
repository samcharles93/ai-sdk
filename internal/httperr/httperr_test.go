package httperr

import (
	"errors"
	"net/http"
	"testing"

	errx "github.com/samcharles93/ai-sdk/error"
)

var (
	errAuthFailed          = errors.New("auth failed")
	errRateLimited         = errors.New("rate limited")
	errInvalidRequest      = errors.New("invalid request")
	errContextLength       = errors.New("context length exceeded")
	errProviderUnavailable = errors.New("provider unavailable")
)

func testSentinels() Sentinels {
	return Sentinels{
		AuthFailed:          errAuthFailed,
		RateLimited:         errRateLimited,
		InvalidRequest:      errInvalidRequest,
		ContextLength:       errContextLength,
		ProviderUnavailable: errProviderUnavailable,
	}
}

func classify(t *testing.T, cfg Config, status int, snippet string) error {
	t.Helper()
	return Classify(cfg, &http.Response{StatusCode: status, Header: http.Header{}}, snippet)
}

func TestClassify(t *testing.T) {
	tests := []struct {
		name      string
		status    int
		snippet   string
		reclass   func(status int, snippet string) error
		noContext bool
		wantBase  error
		wantRetry bool
	}{
		{name: "400", status: http.StatusBadRequest, wantBase: errInvalidRequest},
		{name: "400 context length", status: http.StatusBadRequest, snippet: `{"error":"context length exceeded"}`, wantBase: errContextLength},
		{name: "400 prompt too long", status: http.StatusBadRequest, snippet: `{"error":"prompt is too long"}`, wantBase: errContextLength},
		{name: "400 input too long", status: http.StatusBadRequest, snippet: `{"error":"input is too long"}`, wantBase: errContextLength},
		{name: "400 context length without sentinel", status: http.StatusBadRequest, snippet: `{"error":"context length exceeded"}`, noContext: true, wantBase: errInvalidRequest},
		{name: "401", status: http.StatusUnauthorized, wantBase: errAuthFailed},
		{name: "403", status: http.StatusForbidden, wantBase: errAuthFailed},
		{name: "404", status: http.StatusNotFound, wantBase: errInvalidRequest},
		{name: "405", status: http.StatusMethodNotAllowed, wantBase: errInvalidRequest},
		{name: "408", status: http.StatusRequestTimeout, wantBase: errProviderUnavailable, wantRetry: true},
		{name: "413", status: http.StatusRequestEntityTooLarge, wantBase: errInvalidRequest},
		{name: "422", status: http.StatusUnprocessableEntity, wantBase: errInvalidRequest},
		{name: "429", status: http.StatusTooManyRequests, wantBase: errRateLimited, wantRetry: true},
		{name: "500", status: http.StatusInternalServerError, wantBase: errProviderUnavailable, wantRetry: true},
		{name: "501", status: http.StatusNotImplemented, wantBase: errProviderUnavailable},
		{name: "503", status: http.StatusServiceUnavailable, wantBase: errProviderUnavailable, wantRetry: true},
		{
			name:   "400 reclassified by body",
			status: http.StatusBadRequest,
			// Gemini answers a bad API key with 400, not 401.
			snippet: `{"error":"API key not valid"}`,
			reclass: func(status int, snippet string) error {
				if status == http.StatusBadRequest && snippet == `{"error":"api key not valid"}` {
					return errAuthFailed
				}
				return nil
			},
			wantBase: errAuthFailed,
		},
		{
			name:   "402 reclassified by status",
			status: http.StatusPaymentRequired,
			reclass: func(status int, _ string) error {
				if status == http.StatusPaymentRequired {
					return errRateLimited
				}
				return nil
			},
			wantBase: errRateLimited,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sentinels := testSentinels()
			if tt.noContext {
				sentinels.ContextLength = nil
			}
			cfg := Config{Provider: "test", Sentinels: sentinels, Reclassify: tt.reclass}

			err := classify(t, cfg, tt.status, tt.snippet)

			if !errors.Is(err, tt.wantBase) {
				t.Fatalf("errors.Is(%v) = false, want %v", err, tt.wantBase)
			}
			var perr *errx.ProviderError
			if !errors.As(err, &perr) {
				t.Fatalf("error %T is not a *errx.ProviderError", err)
			}
			if perr.Base != tt.wantBase {
				t.Errorf("base = %v, want %v", perr.Base, tt.wantBase)
			}
			if perr.Retryable != tt.wantRetry {
				t.Errorf("Retryable = %t, want %t for status %d", perr.Retryable, tt.wantRetry, tt.status)
			}
		})
	}
}
