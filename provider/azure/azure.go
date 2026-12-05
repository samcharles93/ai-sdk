// Package azure implements chat.Provider, embed.Provider, and
// image.Provider for the Azure OpenAI Service.
//
// Azure OpenAI exposes OpenAI-compatible endpoints under a
// resource-specific URL with api-key authentication. This package
// speaks the OpenAI wire format, adapted for Azure's URL structure
// and auth scheme.
//
//	Chat  : {endpoint}/openai/deployments/{deployment}/chat/completions?api-version={version}
//	Embed : {endpoint}/openai/deployments/{deployment}/embeddings?api-version={version}
//	Image : {endpoint}/openai/deployments/{deployment}/images/generations?api-version={version}
package azure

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
	"github.com/samcharles93/ai-sdk/image"
	"github.com/samcharles93/ai-sdk/internal/ctxheaders"
	"github.com/samcharles93/ai-sdk/internal/httperr"
	"github.com/samcharles93/ai-sdk/internal/openaichat"
)

const (
	defaultAPIVersion = "2024-02-01"
)

// Config configures an Azure OpenAI Provider.
type Config struct {
	// APIKey is the Azure OpenAI API key. Required.
	APIKey string
	// Endpoint is the Azure OpenAI resource endpoint, e.g.
	// "https://myresource.openai.azure.com". Required.
	Endpoint string
	// Deployment is the model deployment name. Required.
	Deployment string
	// APIVersion overrides the API version query parameter.
	// Defaults to "2024-02-01", which predates max_completion_tokens:
	// reasoning deployments need "2024-09-01-preview" or later.
	APIVersion string
	// HTTPClient overrides the client used for requests. If nil, requests are
	// bounded only by their caller contexts.
	HTTPClient *http.Client
}

// Provider implements chat.Provider, embed.Provider, and
// image.Provider for the Azure OpenAI Service.
type Provider struct {
	apiKey     string
	endpoint   string
	deployment string
	apiVersion string
	client     *http.Client
}

// Compile-time interface assertions.
var (
	_ chat.Provider  = (*Provider)(nil)
	_ embed.Provider = (*Provider)(nil)
	_ image.Provider = (*Provider)(nil)
)

// New returns a new Azure OpenAI Provider. It returns an error if APIKey,
// Endpoint, or Deployment is empty.
func New(cfg Config) (*Provider, error) {
	if cfg.APIKey == "" {
		return nil, fmt.Errorf("azure: APIKey is required: %w", chat.ErrInvalidRequest)
	}
	if cfg.Endpoint == "" {
		return nil, fmt.Errorf("azure: Endpoint is required: %w", chat.ErrInvalidRequest)
	}
	if cfg.Deployment == "" {
		return nil, fmt.Errorf("azure: Deployment is required: %w", chat.ErrInvalidRequest)
	}
	ep := strings.TrimRight(cfg.Endpoint, "/")
	av := cfg.APIVersion
	if av == "" {
		av = defaultAPIVersion
	}
	hc := cfg.HTTPClient
	if hc == nil {
		hc = &http.Client{}
	}
	return &Provider{
		apiKey:     cfg.APIKey,
		endpoint:   ep,
		deployment: cfg.Deployment,
		apiVersion: av,
		client:     hc,
	}, nil
}

// Name returns the provider identifier.
func (p *Provider) Name() string { return "azure" }

// --- URL builders ----------------------------------------------------------

func (p *Provider) chatURL() string {
	return fmt.Sprintf("%s/openai/deployments/%s/chat/completions?api-version=%s",
		p.endpoint, p.deployment, p.apiVersion)
}

func (p *Provider) embedURL() string {
	return fmt.Sprintf("%s/openai/deployments/%s/embeddings?api-version=%s",
		p.endpoint, p.deployment, p.apiVersion)
}

func (p *Provider) imageURL() string {
	return fmt.Sprintf("%s/openai/deployments/%s/images/generations?api-version=%s",
		p.endpoint, p.deployment, p.apiVersion)
}

// --- chat ----------------------------------------------------------------

func (p *Provider) chatConfig() openaichat.Config {
	return openaichat.Config{
		Provider:   "azure",
		URL:        p.chatURL(),
		AuthHeader: "api-key",
		AuthValue:  p.apiKey,
		HTTPClient: p.client,
		// Azure rejects max_tokens and temperature on the deployments the
		// runtime flags for it.
		ModelFlags:  true,
		StreamUsage: true,
	}
}

// Chat performs a non-streaming chat completion.
func (p *Provider) Chat(ctx context.Context, req chat.Request) (chat.Response, error) {
	return openaichat.Chat(ctx, p.chatConfig(), req)
}

// ChatStream performs a streaming chat completion. Callers must Close
// the returned Stream when finished.
func (p *Provider) ChatStream(ctx context.Context, req chat.Request) (chat.Stream, error) {
	return openaichat.ChatStream(ctx, p.chatConfig(), req)
}

// --- Embed -----------------------------------------------------------------

type wireEmbedRequest struct {
	Model string   `json:"model"`
	Input []string `json:"input"`
}

type wireEmbedding struct {
	Object    string    `json:"object"`
	Index     int       `json:"index"`
	Embedding []float32 `json:"embedding"`
}

type wireEmbedUsage struct {
	PromptTokens int `json:"prompt_tokens"`
	TotalTokens  int `json:"total_tokens"`
}

type wireEmbedResponse struct {
	Object string          `json:"object"`
	Data   []wireEmbedding `json:"data"`
	Model  string          `json:"model"`
	Usage  wireEmbedUsage  `json:"usage"`
}

var embedErrors = httperr.Config{
	Provider: "azure",
	Sentinels: httperr.Sentinels{
		AuthFailed:          embed.ErrAuthFailed,
		RateLimited:         embed.ErrRateLimited,
		InvalidRequest:      embed.ErrInvalidRequest,
		ProviderUnavailable: embed.ErrProviderUnavailable,
	},
}

// classifyEmbedError maps an HTTP error response to a wrapped sentinel error.
func (p *Provider) classifyEmbedError(resp *http.Response) error {
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	return httperr.Classify(embedErrors, resp, chat.SanitizeErrorBody(b))
}

// Embed produces embedding vectors for the given inputs.
func (p *Provider) Embed(ctx context.Context, req embed.Request) (embed.Response, error) {
	if req.Model == "" {
		return embed.Response{}, fmt.Errorf("azure: model is required: %w", embed.ErrInvalidRequest)
	}
	if len(req.Inputs) == 0 {
		return embed.Response{}, fmt.Errorf("azure: at least one input is required: %w", embed.ErrInvalidRequest)
	}
	body := wireEmbedRequest{
		Model: req.Model,
		Input: req.Inputs,
	}
	buf, err := json.Marshal(body)
	if err != nil {
		return embed.Response{}, fmt.Errorf("azure: marshal request: %w", err)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, p.embedURL(), bytes.NewReader(buf))
	if err != nil {
		return embed.Response{}, fmt.Errorf("azure: build request: %w", err)
	}
	httpReq.Header.Set("api-key", p.apiKey)
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/json")
	ctxheaders.Apply(ctx, httpReq)

	resp, err := p.client.Do(httpReq)
	if err != nil {
		return embed.Response{}, fmt.Errorf("azure: http do: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return embed.Response{}, p.classifyEmbedError(resp)
	}
	var wr wireEmbedResponse
	if err := json.UnmarshalRead(resp.Body, &wr); err != nil {
		return embed.Response{}, fmt.Errorf("azure: decode response: %w", err)
	}
	out := embed.Response{
		Model:      wr.Model,
		Embeddings: make([]embed.Embedding, len(wr.Data)),
		Usage: embed.Usage{
			PromptTokens: wr.Usage.PromptTokens,
			TotalTokens:  wr.Usage.TotalTokens,
		},
	}
	// Assign positionally: a response index can be sparse or out of range, and
	// the batch position is what the caller's inputs map to.
	for i, d := range wr.Data {
		out.Embeddings[i] = embed.Embedding{
			Index:  i,
			Vector: d.Embedding,
		}
	}
	return out, nil
}

// --- Image -----------------------------------------------------------------

type wireImageRequest struct {
	Model  string `json:"model"`
	Prompt string `json:"prompt"`
	N      int    `json:"n,omitzero"`
	Size   string `json:"size,omitempty"`
}

type wireImageData struct {
	URL       string `json:"url,omitempty"`
	B64JSON   string `json:"b64_json,omitempty"`
	MediaType string `json:"media_type,omitempty"`
}

type wireImageResponse struct {
	Created int64           `json:"created"`
	Data    []wireImageData `json:"data"`
}

var imageErrors = httperr.Config{
	Provider: "azure",
	Sentinels: httperr.Sentinels{
		AuthFailed:          image.ErrAuthFailed,
		RateLimited:         image.ErrRateLimited,
		InvalidRequest:      image.ErrInvalidRequest,
		ProviderUnavailable: image.ErrProviderUnavailable,
	},
}

// classifyImageError maps an HTTP error response to a wrapped sentinel error.
func (p *Provider) classifyImageError(resp *http.Response) error {
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	return httperr.Classify(imageErrors, resp, chat.SanitizeErrorBody(b))
}

// GenerateImage creates one or more images from the given prompt.
func (p *Provider) GenerateImage(ctx context.Context, req image.GenerateImageRequest) (image.GenerateImageResponse, error) {
	if req.Model == "" {
		return image.GenerateImageResponse{}, fmt.Errorf("azure: model is required: %w", image.ErrInvalidRequest)
	}
	if req.Prompt == "" {
		return image.GenerateImageResponse{}, fmt.Errorf("azure: prompt is required: %w", image.ErrInvalidRequest)
	}
	wireReq := wireImageRequest{
		Model:  req.Model,
		Prompt: req.Prompt,
		N:      req.N,
		Size:   req.Size,
	}
	if wireReq.N == 0 {
		wireReq.N = 1
	}
	if wireReq.Size == "" {
		wireReq.Size = "1024x1024"
	}
	buf, err := json.Marshal(wireReq)
	if err != nil {
		return image.GenerateImageResponse{}, fmt.Errorf("azure: marshal request: %w", err)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, p.imageURL(), bytes.NewReader(buf))
	if err != nil {
		return image.GenerateImageResponse{}, fmt.Errorf("azure: build request: %w", err)
	}
	httpReq.Header.Set("api-key", p.apiKey)
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/json")
	ctxheaders.Apply(ctx, httpReq)

	resp, err := p.client.Do(httpReq)
	if err != nil {
		return image.GenerateImageResponse{}, fmt.Errorf("azure: http do: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return image.GenerateImageResponse{}, p.classifyImageError(resp)
	}
	var wr wireImageResponse
	if err := json.UnmarshalRead(resp.Body, &wr); err != nil {
		return image.GenerateImageResponse{}, fmt.Errorf("azure: decode response: %w", err)
	}
	out := image.GenerateImageResponse{
		Images: make([]image.GeneratedImage, len(wr.Data)),
	}
	for i, d := range wr.Data {
		out.Images[i] = image.GeneratedImage{
			URL:       d.URL,
			Base64:    d.B64JSON,
			MediaType: d.MediaType,
		}
	}
	return out, nil
}
