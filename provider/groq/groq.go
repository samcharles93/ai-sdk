package groq

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	"github.com/samcharles93/ai-sdk/chat"
	"github.com/samcharles93/ai-sdk/internal/openaichat"
)

// DefaultBaseURL is the base URL used when Config.BaseURL is empty.
const DefaultBaseURL = "https://api.groq.com/openai/v1"

// Config configures a Groq Provider.
type Config struct {
	// APIKey is the Groq API key. Required.
	APIKey string
	// BaseURL overrides the API base URL. Defaults to https://api.groq.com/openai/v1.
	BaseURL string
	// HTTPClient overrides the client used for requests. If nil, requests are
	// bounded only by their caller contexts.
	HTTPClient *http.Client
	// DefaultFormat overrides the response_format used when a request does
	// not resolve one. Empty keeps the built-in "wav" (the current Orpheus
	// models are wav-only).
	DefaultFormat string
	// MaxInputChars, when greater than zero, rejects requests whose text is
	// longer than the limit with speech.ErrInvalidRequest before any call.
	// Zero disables the client-side check.
	MaxInputChars int
}

// Provider is a chat.Provider backed by the Groq chat completions API.
type Provider struct {
	apiKey        string
	baseURL       string
	client        *http.Client
	defaultFormat string
	maxInputChars int
}

// Compile-time assertion that *Provider implements chat.Provider.
var _ chat.Provider = (*Provider)(nil)

// New returns a new Groq Provider. It returns an error if APIKey is empty.
func New(cfg Config) (*Provider, error) {
	if cfg.APIKey == "" {
		return nil, fmt.Errorf("groq: APIKey is required: %w", chat.ErrInvalidRequest)
	}
	base := cfg.BaseURL
	if base == "" {
		base = DefaultBaseURL
	}
	base = strings.TrimRight(base, "/")
	hc := cfg.HTTPClient
	if hc == nil {
		hc = &http.Client{}
	}
	return &Provider{apiKey: cfg.APIKey, baseURL: base, client: hc, defaultFormat: cfg.DefaultFormat, maxInputChars: cfg.MaxInputChars}, nil
}

// Name returns the provider identifier.
func (p *Provider) Name() string { return "groq" }

// --- chat ----------------------------------------------------------------

func (p *Provider) chatConfig() openaichat.Config {
	return openaichat.Config{
		Provider:    "groq",
		URL:         p.baseURL + "/chat/completions",
		AuthHeader:  "Authorization",
		AuthValue:   "Bearer " + p.apiKey,
		HTTPClient:  p.client,
		StreamUsage: true,
		Adjust: func(req chat.Request, body map[string]any) error {
			// Groq defaults parallel_tool_calls to true.
			if len(req.Tools) > 0 {
				body["parallel_tool_calls"] = true
			}
			return nil
		},
	}
}

// Chat performs a non-streaming chat completion.
func (p *Provider) Chat(ctx context.Context, req chat.Request) (chat.Response, error) {
	return openaichat.Chat(ctx, p.chatConfig(), req)
}

// ChatStream performs a streaming chat completion. Callers must Close the
// returned Stream when finished.
func (p *Provider) ChatStream(ctx context.Context, req chat.Request) (chat.Stream, error) {
	return openaichat.ChatStream(ctx, p.chatConfig(), req)
}
