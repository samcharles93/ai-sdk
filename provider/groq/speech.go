package groq

import (
	"context"
	"net/http"

	"github.com/samcharles93/ai-sdk/internal/httperr"
	"github.com/samcharles93/ai-sdk/internal/tts"
	"github.com/samcharles93/ai-sdk/speech"
)

const defaultSpeechFormat = "wav"

// groqSpeechFormats is the response_format set Groq's current Orpheus speech
// models accept. canopylabs/orpheus-v1-english and -arabic-saudi are wav-only;
// the decommissioned PlayAI models were the ones that accepted
// flac/mp3/mulaw/ogg/wav.
var groqSpeechFormats = map[string]bool{
	"wav": true,
}

// GenerateSpeech synthesises speech using Groq's OpenAI-compatible speech
// endpoint, which currently serves the canopylabs/orpheus-v1-english and
// canopylabs/orpheus-arabic-saudi models. Voices are model-scoped (the English
// and Arabic models have different voice sets) and required, so a request that
// omits Voice is rejected rather than guessed. It satisfies speech.Provider.
func (p *Provider) GenerateSpeech(ctx context.Context, req speech.GenerateSpeechRequest) (speech.GenerateSpeechResponse, error) {
	format := p.defaultFormat
	if format == "" {
		format = defaultSpeechFormat
	}
	return tts.Generate(ctx, tts.Config{
		Provider:           "groq",
		BaseURL:            p.baseURL,
		APIKey:             p.apiKey,
		HTTPClient:         p.client,
		AllowedFormats:     groqSpeechFormats,
		DefaultFormat:      format,
		MaxInputChars:      p.maxInputChars,
		SupportsSampleRate: true,
		ClassifyError:      classifySpeechHTTPError,
	}, req)
}

var speechErrors = httperr.Config{
	Provider: "groq",
	Sentinels: httperr.Sentinels{
		AuthFailed:          speech.ErrAuthFailed,
		RateLimited:         speech.ErrRateLimited,
		InvalidRequest:      speech.ErrInvalidRequest,
		ProviderUnavailable: speech.ErrProviderUnavailable,
	},
}

// classifySpeechHTTPError builds the typed ProviderError Groq returns for a
// non-2xx speech response.
func classifySpeechHTTPError(resp *http.Response, snippet string) error {
	return httperr.Classify(speechErrors, resp, snippet)
}

// Compile-time assertion that *Provider satisfies speech.Provider.
var _ speech.Provider = (*Provider)(nil)

// ListVoices reports that Groq exposes no voice-listing endpoint: its Orpheus
// voices are documented per model and are not available through the API.
func (p *Provider) ListVoices(ctx context.Context, model string) ([]speech.Voice, error) {
	return nil, speech.ErrVoiceListingNotSupported
}

// Compile-time assertion that *Provider satisfies speech.VoiceLister.
var _ speech.VoiceLister = (*Provider)(nil)
