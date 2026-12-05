package perplexity

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	"github.com/samcharles93/ai-sdk/chat"
	"github.com/samcharles93/ai-sdk/internal/openaichat"
)

// DefaultBaseURL is the base URL used when Config.BaseURL is empty.
const DefaultBaseURL = "https://api.perplexity.ai"

// Config configures a Perplexity Provider.
type Config struct {
	// APIKey is the Perplexity API key. Required.
	APIKey string
	// BaseURL overrides the API base URL. Defaults to https://api.perplexity.ai.
	BaseURL string
	// HTTPClient overrides the client used for requests. If nil, requests are
	// bounded only by their caller contexts.
	HTTPClient *http.Client
}

// Provider is a chat.Provider backed by the Perplexity chat completions API.
type Provider struct {
	apiKey  string
	baseURL string
	client  *http.Client
}

// Compile-time assertion that *Provider implements chat.Provider.
var _ chat.Provider = (*Provider)(nil)

// New returns a new Perplexity Provider. It returns an error if APIKey is empty.
func New(cfg Config) (*Provider, error) {
	if cfg.APIKey == "" {
		return nil, fmt.Errorf("perplexity: APIKey is required: %w", chat.ErrInvalidRequest)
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
func (p *Provider) Name() string { return "perplexity" }

// --- chat ----------------------------------------------------------------

func (p *Provider) chatConfig() openaichat.Config {
	return openaichat.Config{
		Provider:   "perplexity",
		URL:        p.baseURL + "/chat/completions",
		AuthHeader: "Authorization",
		AuthValue:  "Bearer " + p.apiKey,
		HTTPClient: p.client,
		Citations:  "perplexity:citations",
		Adjust: func(req chat.Request, body map[string]any) error {
			if v, ok := req.Metadata["search_recency_filter"]; ok && v != "" {
				body["search_recency_filter"] = v
			}
			if v, ok := req.Metadata["return_images"]; ok {
				body["return_images"] = v == "true"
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
