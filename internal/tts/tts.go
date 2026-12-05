// Package tts provides a provider-agnostic implementation of the
// OpenAI-compatible /audio/speech endpoint (JSON request, binary audio
// response, non-2xx classification) shared by the provider packages that
// target it (currently openai and groq).
//
// It lives outside the domain layers so those packages stay stdlib-only, and
// is parameterised by the provider-specific bits (allowed output formats,
// default voice/format, supported optional fields, error classification) so
// each provider becomes a thin wrapper rather than a near-copy of the same
// request/response logic.
package tts

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"unicode/utf8"

	"github.com/samcharles93/ai-sdk/chat"
	"github.com/samcharles93/ai-sdk/internal/ctxheaders"
	"github.com/samcharles93/ai-sdk/internal/httperr"
	"github.com/samcharles93/ai-sdk/speech"
)

const endpoint = "/audio/speech"

// Config parameterises the shared OpenAI-compatible speech helper for a
// specific provider backend.
type Config struct {
	// Provider is the provider name. It is used in every error message that
	// would otherwise be provider-specific (for example "openai" or "groq"),
	// and as the ProviderOptions bucket key.
	Provider string
	// BaseURL is the API root; /audio/speech is appended.
	BaseURL string
	// APIKey is the bearer token used in the Authorization header.
	APIKey string
	// HTTPClient is the client used to perform the request.
	HTTPClient *http.Client
	// AllowedFormats is the client-side validation set for the output audio
	// format. A request whose resolved format is absent is rejected with
	// speech.ErrInvalidRequest before any network call.
	AllowedFormats map[string]bool
	// DefaultVoice is used when neither the request nor the provider options
	// name a voice. When it is empty and no voice is resolved, the request is
	// rejected: providers whose voices are model-scoped have no safe default.
	DefaultVoice string
	// DefaultFormat is used when neither the request nor the provider options
	// name a format. It must be a member of AllowedFormats.
	DefaultFormat string
	// MaxInputChars, when greater than zero, is the largest input length the
	// backend accepts, counted in Unicode code points. Longer requests are
	// rejected with speech.ErrInvalidRequest before any network call. Zero
	// disables the client-side check (a valid choice for servers whose limit
	// is deployment-configurable, such as Kokoro).
	MaxInputChars int
	// SupportsInstructions reports whether the backend accepts the
	// OpenAI-compatible instructions field. When false, a request that
	// resolves a non-empty instructions value is rejected with
	// speech.ErrInvalidRequest instead of silently dropping it.
	SupportsInstructions bool
	// SupportsSampleRate reports whether the backend accepts the
	// OpenAI-compatible sample_rate field, with the same rejection contract
	// as SupportsInstructions.
	SupportsSampleRate bool
	// ClassifyError, when non-nil, builds the error returned for a non-2xx
	// response. It receives the HTTP response (for headers such as
	// Retry-After / X-Request-Id) and the sanitised body snippet. When nil the
	// speech sentinels are applied through [httperr.Classify].
	ClassifyError func(resp *http.Response, snippet string) error
}

// Generate performs an OpenAI-compatible speech synthesis call. It resolves
// the voice, format, speed, instructions and sample rate from the request and
// its provider options, builds the JSON body, executes it against
// cfg.BaseURL + /audio/speech, classifies non-2xx responses, and returns the
// raw audio.
func Generate(ctx context.Context, cfg Config, req speech.GenerateSpeechRequest) (speech.GenerateSpeechResponse, error) {
	body, format, err := prepare(cfg, req)
	if err != nil {
		return speech.GenerateSpeechResponse{}, err
	}

	buf, err := json.Marshal(body)
	if err != nil {
		return speech.GenerateSpeechResponse{}, fmt.Errorf("%s: marshal speech request: %w", cfg.Provider, err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, cfg.BaseURL+endpoint, bytes.NewReader(buf))
	if err != nil {
		return speech.GenerateSpeechResponse{}, fmt.Errorf("%s: build speech request: %w", cfg.Provider, err)
	}
	httpReq.Header.Set("Authorization", "Bearer "+cfg.APIKey)
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "audio/*")
	ctxheaders.Apply(ctx, httpReq)

	resp, err := cfg.HTTPClient.Do(httpReq)
	if err != nil {
		return speech.GenerateSpeechResponse{}, fmt.Errorf("%s: http do: %w", cfg.Provider, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		snippet := chat.SanitizeErrorBody(respBody)
		if cfg.ClassifyError != nil {
			return speech.GenerateSpeechResponse{}, cfg.ClassifyError(resp, snippet)
		}
		return speech.GenerateSpeechResponse{}, defaultError(cfg.Provider, resp, snippet)
	}

	audio, err := io.ReadAll(resp.Body)
	if err != nil {
		return speech.GenerateSpeechResponse{}, fmt.Errorf("%s: read audio response: %w", cfg.Provider, err)
	}

	return speech.GenerateSpeechResponse{
		Audio:  audio,
		Format: format,
	}, nil
}

// prepare validates a speech request and builds the JSON body plus the
// resolved output format. It is shared by the buffered and streaming paths so
// both enforce identical validation and provider-option precedence.
func prepare(cfg Config, req speech.GenerateSpeechRequest) (map[string]any, string, error) {
	if req.Model == "" {
		return nil, "", fmt.Errorf("%s: model is required: %w", cfg.Provider, speech.ErrInvalidRequest)
	}
	if req.Text == "" {
		return nil, "", fmt.Errorf("%s: text is required: %w", cfg.Provider, speech.ErrInvalidRequest)
	}
	if cfg.MaxInputChars > 0 {
		if n := utf8.RuneCountInString(req.Text); n > cfg.MaxInputChars {
			return nil, "", fmt.Errorf("%s: input is %d characters, the limit is %d: %w", cfg.Provider, n, cfg.MaxInputChars, speech.ErrInvalidRequest)
		}
	}

	opts, err := speech.ProviderOptionsFor[speech.Options](req.ProviderOptions, cfg.Provider)
	if err != nil {
		return nil, "", fmt.Errorf("%s: read provider options: %w", cfg.Provider, err)
	}

	voice := req.Voice
	if voice == "" {
		voice = opts.Voice
	}
	if voice == "" {
		voice = cfg.DefaultVoice
	}
	if voice == "" {
		return nil, "", fmt.Errorf("%s: voice is required: %w", cfg.Provider, speech.ErrInvalidRequest)
	}

	format := req.Format
	if format == "" {
		format = opts.Format
	}
	if format == "" {
		format = cfg.DefaultFormat
	}
	if !cfg.AllowedFormats[format] {
		return nil, "", fmt.Errorf("%s: invalid output format %q: %w", cfg.Provider, format, speech.ErrInvalidRequest)
	}

	body := map[string]any{
		"model":           req.Model,
		"input":           req.Text,
		"voice":           voice,
		"response_format": format,
	}
	if speed := resolveSpeed(req, opts); speed != 0 {
		body["speed"] = speed
	}
	if err := applyInstructions(cfg, body, req, opts); err != nil {
		return nil, "", err
	}
	if err := applySampleRate(cfg, body, req, opts); err != nil {
		return nil, "", err
	}
	return body, format, nil
}

// resolveSpeed returns the speaking rate, preferring the request field over
// the provider option.
func resolveSpeed(req speech.GenerateSpeechRequest, opts speech.Options) float64 {
	if req.Speed != 0 {
		return req.Speed
	}
	return opts.Speed
}

// applyInstructions writes the resolved instructions into body, rejecting the
// request when the backend does not support the field.
func applyInstructions(cfg Config, body map[string]any, req speech.GenerateSpeechRequest, opts speech.Options) error {
	instructions := req.Instructions
	if instructions == "" {
		instructions = opts.Instructions
	}
	if instructions == "" {
		return nil
	}
	if !cfg.SupportsInstructions {
		return fmt.Errorf("%s: instructions are not supported: %w", cfg.Provider, speech.ErrInvalidRequest)
	}
	body["instructions"] = instructions
	return nil
}

// applySampleRate writes the resolved sample rate into body, rejecting the
// request when the backend does not support the field.
func applySampleRate(cfg Config, body map[string]any, req speech.GenerateSpeechRequest, opts speech.Options) error {
	sampleRate := req.SampleRate
	if sampleRate == 0 {
		sampleRate = opts.SampleRate
	}
	if sampleRate <= 0 {
		return nil
	}
	if !cfg.SupportsSampleRate {
		return fmt.Errorf("%s: sample_rate is not supported: %w", cfg.Provider, speech.ErrInvalidRequest)
	}
	body["sample_rate"] = sampleRate
	return nil
}

// speechSentinels is the sentinel set an OpenAI-compatible speech
// classification maps onto.
var speechSentinels = httperr.Sentinels{
	AuthFailed:          speech.ErrAuthFailed,
	RateLimited:         speech.ErrRateLimited,
	InvalidRequest:      speech.ErrInvalidRequest,
	ProviderUnavailable: speech.ErrProviderUnavailable,
}

// defaultError classifies a non-2xx response when Config.ClassifyError is nil.
func defaultError(provider string, resp *http.Response, snippet string) error {
	return httperr.Classify(httperr.Config{Provider: provider, Sentinels: speechSentinels}, resp, snippet)
}
