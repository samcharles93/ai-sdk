package xai

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	"github.com/samcharles93/ai-sdk/chat"
	"github.com/samcharles93/ai-sdk/internal/openaichat"
)

// DefaultBaseURL is the base URL used when Config.BaseURL is empty.
const DefaultBaseURL = "https://api.x.ai"

// Config configures an xAI Provider.
type Config struct {
	APIKey  string
	BaseURL string
	// HTTPClient overrides the client used for requests. If nil, requests are
	// bounded only by their caller contexts.
	HTTPClient *http.Client
}

// Provider is a chat.Provider backed by the xAI chat completions API.
type Provider struct {
	apiKey  string
	baseURL string
	client  *http.Client
}

var _ chat.Provider = (*Provider)(nil)

// New returns a new xAI Provider. It returns an error if APIKey is empty.
func New(cfg Config) (*Provider, error) {
	if cfg.APIKey == "" {
		return nil, fmt.Errorf("xai: APIKey is required: %w", chat.ErrInvalidRequest)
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
	return &Provider{apiKey: cfg.APIKey, baseURL: base, client: hc}, nil
}

// Name returns the provider identifier.
func (p *Provider) Name() string { return "xai" }

// Options carries xAI-specific request options wired via ProviderOptions.
type Options struct {
	ReasoningEffort string `json:"reasoning_effort,omitempty"`
}

// --- chat ----------------------------------------------------------------

func (p *Provider) chatConfig() openaichat.Config {
	return openaichat.Config{
		Provider:    "xai",
		URL:         p.baseURL + "/v1/chat/completions",
		AuthHeader:  "Authorization",
		AuthValue:   "Bearer " + p.apiKey,
		HTTPClient:  p.client,
		StreamUsage: true,
		Adjust: func(req chat.Request, body map[string]any) error {
			opts, err := chat.ProviderOptionsFor[Options](req.ProviderOptions, "xai")
			if err != nil {
				return fmt.Errorf("xai: extract provider options: %w", err)
			}
			if opts.ReasoningEffort != "" {
				body["reasoning_effort"] = opts.ReasoningEffort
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
