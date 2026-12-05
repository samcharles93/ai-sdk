// Package deepseek implements the chat.Provider interface for the DeepSeek
// chat completion API.
//
// DeepSeek exposes an OpenAI-compatible Chat Completions endpoint at
// https://api.deepseek.com/chat/completions. This package speaks that wire
// format through internal/openaichat.
package deepseek

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	"github.com/samcharles93/ai-sdk/chat"
	"github.com/samcharles93/ai-sdk/internal/openaichat"
)

// DefaultBaseURL is the base URL used when Config.BaseURL is empty.
const DefaultBaseURL = "https://api.deepseek.com"

// Config configures a DeepSeek Provider.
type Config struct {
	// APIKey is the DeepSeek API key. Required.
	APIKey string
	// BaseURL overrides the API base URL. Defaults to https://api.deepseek.com.
	BaseURL string
	// HTTPClient overrides the client used for requests. If nil, requests are
	// bounded only by their caller contexts.
	HTTPClient *http.Client
}

// Provider is a chat.Provider backed by the DeepSeek chat completions API.
type Provider struct {
	apiKey  string
	baseURL string
	client  *http.Client
}

// Compile-time assertion that *Provider implements chat.Provider.
var _ chat.Provider = (*Provider)(nil)

// New returns a new DeepSeek Provider. It returns an error if APIKey is empty.
func New(cfg Config) (*Provider, error) {
	if cfg.APIKey == "" {
		return nil, fmt.Errorf("deepseek: APIKey is required: %w", chat.ErrInvalidRequest)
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
func (p *Provider) Name() string { return "deepseek" }

// --- chat ----------------------------------------------------------------

func (p *Provider) chatConfig() openaichat.Config {
	return openaichat.Config{
		Provider:         "deepseek",
		URL:              p.baseURL + "/chat/completions",
		AuthHeader:       "Authorization",
		AuthValue:        "Bearer " + p.apiKey,
		HTTPClient:       p.client,
		StreamUsage:      true,
		ReasoningContent: true,
		Adjust: func(req chat.Request, body map[string]any) error {
			// DeepSeek answers 400 to a required or named tool_choice in
			// thinking mode, its default, so those requests turn it off.
			if choice := req.ToolChoice; choice != nil &&
				(choice.Type == chat.ToolChoiceRequired || choice.Type == chat.ToolChoiceTool) {
				body["thinking"] = map[string]any{"type": "disabled"}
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
