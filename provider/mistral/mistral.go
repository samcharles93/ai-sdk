package mistral

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/samcharles93/ai-sdk/chat"
	"github.com/samcharles93/ai-sdk/embed"
	"github.com/samcharles93/ai-sdk/internal/ctxheaders"
	"github.com/samcharles93/ai-sdk/internal/httperr"
	"github.com/samcharles93/ai-sdk/internal/openaichat"
)

// DefaultBaseURL is the base URL used when Config.BaseURL is empty.
const DefaultBaseURL = "https://api.mistral.ai/v1"

// Config configures a Mistral Provider.
type Config struct {
	// APIKey is the Mistral API key. Required.
	APIKey string
	// BaseURL overrides the API base URL. Defaults to https://api.mistral.ai/v1.
	BaseURL string
	// HTTPClient overrides the client used for requests. If nil, requests are
	// bounded only by their caller contexts.
	HTTPClient *http.Client
}

// Provider is a chat.Provider and embed.Provider backed by the Mistral API.
type Provider struct {
	apiKey  string
	baseURL string
	client  *http.Client
}

// Compile-time assertions.
var (
	_ chat.Provider  = (*Provider)(nil)
	_ embed.Provider = (*Provider)(nil)
)

// New returns a new Mistral Provider. It returns an error if APIKey is empty.
func New(cfg Config) (*Provider, error) {
	if cfg.APIKey == "" {
		return nil, fmt.Errorf("mistral: APIKey is required: %w", chat.ErrInvalidRequest)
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
func (p *Provider) Name() string { return "mistral" }

// --- chat ----------------------------------------------------------------

func (p *Provider) chatConfig() openaichat.Config {
	return openaichat.Config{
		Provider:    "mistral",
		URL:         p.baseURL + "/chat/completions",
		AuthHeader:  "Authorization",
		AuthValue:   "Bearer " + p.apiKey,
		HTTPClient:  p.client,
		StreamUsage: true,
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

// --- embed wire types ----------------------------------------------------

type wireEmbedUsage struct {
	PromptTokens int `json:"prompt_tokens"`
	TotalTokens  int `json:"total_tokens"`
}

type wireEmbedDatum struct {
	Object    string    `json:"object"`
	Embedding []float32 `json:"embedding"`
	Index     int       `json:"index"`
}

type wireEmbedResponse struct {
	ID    string           `json:"id"`
	Model string           `json:"model"`
	Data  []wireEmbedDatum `json:"data"`
	Usage wireEmbedUsage   `json:"usage"`
}

func (p *Provider) newHTTPRequest(ctx context.Context, body map[string]any, path string) (*http.Request, error) {
	buf, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("mistral: marshal request: %w", err)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+path, bytes.NewReader(buf))
	if err != nil {
		return nil, fmt.Errorf("mistral: build request: %w", err)
	}
	httpReq.Header.Set("Authorization", "Bearer "+p.apiKey)
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/json")
	ctxheaders.Apply(ctx, httpReq)
	return httpReq, nil
}

var chatErrors = httperr.Config{
	Provider: "mistral",
	Sentinels: httperr.Sentinels{
		AuthFailed:          chat.ErrAuthFailed,
		RateLimited:         chat.ErrRateLimited,
		InvalidRequest:      chat.ErrInvalidRequest,
		ContextLength:       chat.ErrContextLength,
		ProviderUnavailable: chat.ErrProviderUnavailable,
	},
}

// classifyHTTPError maps an HTTP error response to a wrapped sentinel error.
func classifyHTTPError(resp *http.Response) error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	return httperr.Classify(chatErrors, resp, chat.SanitizeErrorBody(body))
}

// --- Embed ----------------------------------------------------------------

// Embed produces one embedding vector per entry in req.Inputs.
func (p *Provider) Embed(ctx context.Context, req embed.Request) (embed.Response, error) {
	if req.Model == "" {
		return embed.Response{}, fmt.Errorf("mistral: model is required: %w", chat.ErrInvalidRequest)
	}
	if len(req.Inputs) == 0 {
		return embed.Response{}, fmt.Errorf("mistral: at least one input is required: %w", chat.ErrInvalidRequest)
	}
	body := map[string]any{
		"model": req.Model,
		"input": req.Inputs,
	}
	httpReq, err := p.newHTTPRequest(ctx, body, "/embeddings")
	if err != nil {
		return embed.Response{}, err
	}
	resp, err := p.client.Do(httpReq)
	if err != nil {
		return embed.Response{}, fmt.Errorf("mistral: http do: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return embed.Response{}, classifyHTTPError(resp)
	}
	var wr wireEmbedResponse
	if err := json.UnmarshalRead(resp.Body, &wr); err != nil {
		return embed.Response{}, fmt.Errorf("mistral: decode embed response: %w", err)
	}
	embeddings := make([]embed.Embedding, len(wr.Data))
	for _, d := range wr.Data {
		if d.Index >= 0 && d.Index < len(embeddings) {
			embeddings[d.Index] = embed.Embedding{
				Index:  d.Index,
				Vector: d.Embedding,
			}
		}
	}
	return embed.Response{
		Model:      wr.Model,
		Embeddings: embeddings,
		Usage: embed.Usage{
			PromptTokens: wr.Usage.PromptTokens,
			TotalTokens:  wr.Usage.TotalTokens,
		},
	}, nil
}
