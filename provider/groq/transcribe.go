// Package groq provides access to Groq's APIs through the ai-sdk domain
// interfaces: chat completions, Whisper transcription, and OpenAI-compatible
// speech synthesis.
package groq

import (
	"context"
	"net/http"

	"github.com/samcharles93/ai-sdk/internal/httperr"
	"github.com/samcharles93/ai-sdk/internal/whisper"
	"github.com/samcharles93/ai-sdk/transcribe"
)

// Transcribe converts audio to text using Groq's Whisper API.
// It satisfies transcribe.Provider.
func (p *Provider) Transcribe(ctx context.Context, req transcribe.TranscribeRequest) (transcribe.TranscribeResponse, error) {
	return whisper.Transcribe(ctx, whisper.Config{
		Provider:      "groq",
		BaseURL:       p.baseURL,
		APIKey:        p.apiKey,
		HTTPClient:    p.client,
		IncludeFields: false,
		ClassifyError: classifyTranscriptionHTTPError,
	}, req)
}

var transcriptionErrors = httperr.Config{
	Provider: "groq",
	Sentinels: httperr.Sentinels{
		AuthFailed:          transcribe.ErrAuthFailed,
		RateLimited:         transcribe.ErrRateLimited,
		InvalidRequest:      transcribe.ErrInvalidRequest,
		ProviderUnavailable: transcribe.ErrProviderUnavailable,
	},
}

// classifyTranscriptionHTTPError builds the typed ProviderError Groq returns
// for a non-2xx response.
func classifyTranscriptionHTTPError(resp *http.Response, snippet string) error {
	return httperr.Classify(transcriptionErrors, resp, snippet)
}

// Compile-time assertion that *Provider satisfies transcribe.Provider.
var _ transcribe.Provider = (*Provider)(nil)
