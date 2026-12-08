// Package openaichat provides a provider-agnostic implementation of the
// OpenAI-compatible chat completions API (JSON request, JSON or SSE response,
// non-2xx classification) shared by the provider packages that target it
// (currently azure, deepseek, groq, mistral, perplexity and xai).
//
// It lives outside the domain layers so those packages stay stdlib-only, and is
// parameterised by the provider-specific bits (endpoint, auth header, resolved
// model flags, reasoning replay, citations, streaming usage, extra body
// fields) so each provider becomes a thin wrapper rather than a near-copy.
package openaichat

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/samcharles93/ai-sdk/chat"
	"github.com/samcharles93/ai-sdk/internal/ctxheaders"
	"github.com/samcharles93/ai-sdk/internal/httperr"
)

// Config parameterises the shared chat completions helper for one provider
// backend.
type Config struct {
	// Provider is the provider name. It prefixes every error message and
	// warning the helper builds.
	Provider string
	// URL is the full chat completions endpoint. Azure embeds its deployment
	// and api-version in it; the others append a fixed path to their base URL.
	URL string
	// AuthHeader and AuthValue are set on every request: Authorization with
	// "Bearer <key>" for most providers, api-key for Azure.
	AuthHeader string
	AuthValue  string
	// HTTPClient performs the requests. Nil bounds them only by the caller's
	// context.
	HTTPClient *http.Client
	// StreamUsage asks for stream_options.include_usage, which reports usage on
	// a trailing chunk. Servers that reject the field leave it false.
	StreamUsage bool
	// ModelFlags shapes temperature and max_tokens from the request's resolved
	// ModelInfo: a temperature-unsupported model drops temperature, and a
	// reasoning model sends max_completion_tokens in place of max_tokens.
	// Compatible servers that keep the classic names leave it false.
	ModelFlags bool
	// ReasoningContent replays assistant reasoning parts as reasoning_content
	// and reads the field back from responses and stream deltas, DeepSeek's
	// protocol.
	ReasoningContent bool
	// Citations publishes a non-empty response citations array under that
	// ProviderMetadata key.
	Citations string
	// Adjust adds provider-specific body fields after the standard ones.
	Adjust func(req chat.Request, body map[string]any) error
}

// --- wire types ----------------------------------------------------------

// wireFunctionCall mirrors the OpenAI function call wire shape. Arguments
// is a JSON-encoded STRING on the wire (not a structured object).
type wireFunctionCall struct {
	Name      string `json:"name,omitempty"`
	Arguments string `json:"arguments,omitempty"`
}

type wireToolCall struct {
	ID       string           `json:"id,omitempty"`
	Type     string           `json:"type,omitempty"`
	Function wireFunctionCall `json:"function"`
}

type wireMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
	// ReasoningContent is DeepSeek's reasoning_content: chain-of-thought text
	// echoed back on assistant turns so the model resumes its prior thinking.
	ReasoningContent string         `json:"reasoning_content,omitempty"`
	Name             string         `json:"name,omitempty"`
	ToolCalls        []wireToolCall `json:"tool_calls,omitempty"`
	ToolCallID       string         `json:"tool_call_id,omitempty"`
}

type wireUsage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
	// PromptCacheHitTokens is DeepSeek's cache-use field: prompt tokens served
	// from its context cache.
	PromptCacheHitTokens int `json:"prompt_cache_hit_tokens"`
}

type wireResponseMessage struct {
	Role             string         `json:"role"`
	Content          any            `json:"content"`
	ReasoningContent string         `json:"reasoning_content,omitempty"`
	Name             string         `json:"name,omitempty"`
	ToolCalls        []wireToolCall `json:"tool_calls,omitempty"`
	ToolCallID       string         `json:"tool_call_id,omitempty"`
}

type wireChoice struct {
	Index        int                 `json:"index"`
	Message      wireResponseMessage `json:"message"`
	FinishReason string              `json:"finish_reason"`
}

type wireResponse struct {
	ID        string       `json:"id"`
	Model     string       `json:"model"`
	Choices   []wireChoice `json:"choices"`
	Usage     wireUsage    `json:"usage"`
	Citations []string     `json:"citations,omitempty"`
}

// wireDeltaToolCall is a per-chunk tool-call delta. Function is a pointer
// so its absence in a chunk can be distinguished from a zero-valued
// payload (some deltas only carry an arguments fragment).
type wireDeltaToolCall struct {
	Index    int               `json:"index"`
	ID       string            `json:"id,omitempty"`
	Type     string            `json:"type,omitempty"`
	Function *wireFunctionCall `json:"function,omitzero"`
}

type wireDelta struct {
	Role             string              `json:"role,omitempty"`
	Content          any                 `json:"content,omitempty"`
	ReasoningContent string              `json:"reasoning_content,omitempty"`
	ToolCalls        []wireDeltaToolCall `json:"tool_calls,omitempty"`
}

type wireStreamChoice struct {
	Index        int       `json:"index"`
	Delta        wireDelta `json:"delta"`
	FinishReason string    `json:"finish_reason,omitempty"`
}

type wireStreamChunk struct {
	ID      string             `json:"id"`
	Model   string             `json:"model"`
	Choices []wireStreamChoice `json:"choices"`
	Usage   *wireUsage         `json:"usage,omitzero"`
}

// --- request building ----------------------------------------------------

func buildBody(cfg Config, req chat.Request, stream bool) (map[string]any, []chat.Warning, error) {
	if req.Model == "" {
		return nil, nil, fmt.Errorf("%s: model is required: %w", cfg.Provider, chat.ErrInvalidRequest)
	}
	if len(req.Messages) == 0 {
		return nil, nil, fmt.Errorf("%s: at least one message is required: %w", cfg.Provider, chat.ErrInvalidRequest)
	}
	messages, warnings, err := buildMessages(cfg, req.Messages)
	if err != nil {
		return nil, nil, err
	}
	body := map[string]any{
		"model":    req.Model,
		"messages": messages,
		"stream":   stream,
	}
	if len(req.Tools) > 0 {
		tools := make([]map[string]any, len(req.Tools))
		for i, t := range req.Tools {
			fn := map[string]any{"name": t.Name}
			if t.Description != "" {
				fn["description"] = t.Description
			}
			if len(t.Parameters) > 0 {
				fn["parameters"] = t.Parameters
			}
			tools[i] = map[string]any{
				"type":     "function",
				"function": fn,
			}
		}
		body["tools"] = tools
	}
	if err := applyToolChoice(cfg, body, req.ToolChoice); err != nil {
		return nil, nil, err
	}
	if req.Temperature != 0 && (!cfg.ModelFlags || req.ModelInfo.TemperatureSupported()) {
		body["temperature"] = req.Temperature
	}
	if req.MaxTokens != 0 {
		if cfg.ModelFlags && req.ModelInfo.Reasoning {
			body["max_completion_tokens"] = req.MaxTokens
		} else {
			body["max_tokens"] = req.MaxTokens
		}
	}
	if req.TopP != 0 {
		body["top_p"] = req.TopP
	}
	if len(req.Stop) > 0 {
		body["stop"] = req.Stop
	}
	if stream && cfg.StreamUsage {
		body["stream_options"] = map[string]any{"include_usage": true}
	}
	if cfg.Adjust != nil {
		if err := cfg.Adjust(req, body); err != nil {
			return nil, nil, err
		}
	}
	return body, warnings, nil
}

func buildMessages(cfg Config, messages []chat.Message) ([]wireMessage, []chat.Warning, error) {
	wireMessages := make([]wireMessage, len(messages))
	var warnings []chat.Warning
	for i, m := range messages {
		wm := wireMessage{Role: string(m.Role), Name: m.Name}
		// Joined text parts become content; parts the endpoint cannot accept as
		// input are warned about and dropped.
		var textChunks []string
		for _, part := range m.GetParts() {
			switch part := part.(type) {
			case chat.TextPart:
				if part.Text != "" {
					textChunks = append(textChunks, part.Text)
				}
			case chat.ImagePart:
				warnings = append(warnings, chat.Warning{
					Type:    "unsupported-content",
					Message: cfg.Provider + ": ImagePart not supported by current models",
				})
			case chat.FilePart:
				warnings = append(warnings, chat.Warning{
					Type:    "unsupported-content",
					Message: cfg.Provider + ": FilePart not supported by current models",
				})
			case chat.ReasoningPart:
				if cfg.ReasoningContent {
					// DeepSeek replays reasoning only on assistant turns.
					if m.Role == chat.RoleAssistant {
						wm.ReasoningContent += part.Text
					}
					continue
				}
				if m.Role == chat.RoleAssistant {
					warnings = append(warnings, chat.Warning{
						Type:    "unsupported-content",
						Message: cfg.Provider + ": ReasoningPart on assistant input dropped; no reasoning replay mechanism",
					})
				} else if part.Text != "" {
					textChunks = append(textChunks, part.Text)
				}
			}
		}
		if len(textChunks) > 0 {
			wm.Content = strings.Join(textChunks, "")
		}
		switch m.Role {
		case chat.RoleAssistant:
			if len(m.ToolCalls) > 0 {
				tcs := make([]wireToolCall, len(m.ToolCalls))
				for j, tc := range m.ToolCalls {
					id := tc.ID
					if id == "" {
						id = fmt.Sprintf("call_%d", j)
					}
					tcs[j] = wireToolCall{
						ID:   id,
						Type: "function",
						Function: wireFunctionCall{
							Name:      tc.Name,
							Arguments: tc.Arguments,
						},
					}
				}
				wm.ToolCalls = tcs
			}
		case chat.RoleTool:
			if m.ToolCallID == "" {
				return nil, nil, fmt.Errorf("%s: tool message at index %d missing ToolCallID: %w", cfg.Provider, i, chat.ErrInvalidRequest)
			}
			wm.ToolCallID = m.ToolCallID
		}
		wireMessages[i] = wm
	}
	return wireMessages, warnings, nil
}

func applyToolChoice(cfg Config, body map[string]any, choice *chat.ToolChoice) error {
	if choice == nil {
		return nil
	}
	switch choice.Type {
	case chat.ToolChoiceAuto:
		body["tool_choice"] = "auto"
	case chat.ToolChoiceNone:
		body["tool_choice"] = "none"
	case chat.ToolChoiceRequired:
		body["tool_choice"] = "required"
	case chat.ToolChoiceTool:
		if choice.Name == "" {
			return fmt.Errorf("%s: tool_choice type=tool requires Name: %w", cfg.Provider, chat.ErrInvalidRequest)
		}
		body["tool_choice"] = map[string]any{
			"type":     "function",
			"function": map[string]any{"name": choice.Name},
		}
	default:
		return fmt.Errorf("%s: unknown tool_choice type %q: %w", cfg.Provider, choice.Type, chat.ErrInvalidRequest)
	}
	return nil
}

func newRequest(ctx context.Context, cfg Config, body map[string]any) (*http.Request, error) {
	buf, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("%s: marshal request: %w", cfg.Provider, err)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, cfg.URL, bytes.NewReader(buf))
	if err != nil {
		return nil, fmt.Errorf("%s: build request: %w", cfg.Provider, err)
	}
	httpReq.Header.Set(cfg.AuthHeader, cfg.AuthValue)
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/json")
	ctxheaders.Apply(ctx, httpReq)
	return httpReq, nil
}

// chatErrors holds the chat sentinels; classifyHTTPError stamps the provider
// name on a copy per call.
var chatErrors = httperr.Config{
	Sentinels: httperr.Sentinels{
		AuthFailed:          chat.ErrAuthFailed,
		RateLimited:         chat.ErrRateLimited,
		InvalidRequest:      chat.ErrInvalidRequest,
		ContextLength:       chat.ErrContextLength,
		ProviderUnavailable: chat.ErrProviderUnavailable,
	},
}

// classifyHTTPError maps an HTTP error response to a wrapped sentinel error.
func classifyHTTPError(cfg Config, resp *http.Response) error {
	cfgErrors := chatErrors
	cfgErrors.Provider = cfg.Provider
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	return httperr.Classify(cfgErrors, resp, chat.SanitizeErrorBody(b))
}

// --- Chat (non-streaming) ------------------------------------------------

// Chat performs a non-streaming chat completion.
func Chat(ctx context.Context, cfg Config, req chat.Request) (chat.Response, error) {
	body, warnings, err := buildBody(cfg, req, false)
	if err != nil {
		return chat.Response{}, err
	}
	httpReq, err := newRequest(ctx, cfg, body)
	if err != nil {
		return chat.Response{}, err
	}
	resp, err := cfg.httpClient().Do(httpReq)
	if err != nil {
		return chat.Response{}, fmt.Errorf("%s: http do: %w", cfg.Provider, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return chat.Response{}, classifyHTTPError(cfg, resp)
	}
	return decodeResponse(cfg, resp.Body, warnings)
}

func decodeResponse(cfg Config, reader io.Reader, warnings []chat.Warning) (chat.Response, error) {
	var wr wireResponse
	if err := json.UnmarshalRead(reader, &wr); err != nil {
		return chat.Response{}, fmt.Errorf("%s: decode response: %w", cfg.Provider, err)
	}
	out := chat.Response{
		ID:       wr.ID,
		Model:    wr.Model,
		Role:     chat.RoleAssistant,
		Warnings: warnings,
		Usage: chat.Usage{
			PromptTokens:     wr.Usage.PromptTokens,
			CompletionTokens: wr.Usage.CompletionTokens,
			TotalTokens:      wr.Usage.TotalTokens,
			CachedTokens:     wr.Usage.PromptCacheHitTokens,
		},
	}
	if cfg.Citations != "" && len(wr.Citations) > 0 {
		out.ProviderMetadata = map[string]any{cfg.Citations: wr.Citations}
	}
	if len(wr.Choices) == 0 {
		return out, nil
	}
	c := wr.Choices[0]
	contentText, contentReasoning := ExtractContent(c.Message.Content)
	out.Content = contentText
	out.FinishReason = c.FinishReason
	if c.Message.Role != "" {
		out.Role = chat.Role(c.Message.Role)
	}
	var reasoning string
	if cfg.ReasoningContent {
		reasoning = c.Message.ReasoningContent
	}
	if contentReasoning != "" {
		reasoning += contentReasoning
	}
	if reasoning != "" {
		out.Parts = append(out.Parts, chat.ReasoningPart{Text: reasoning})
	}
	// Populate canonical Parts: TextPart from content.
	if contentText != "" {
		out.Parts = append(out.Parts, chat.TextPart{Text: contentText})
	}
	if len(c.Message.ToolCalls) > 0 {
		tcs := make([]chat.ToolCall, len(c.Message.ToolCalls))
		for i, tc := range c.Message.ToolCalls {
			tcs[i] = chat.ToolCall{
				ID:        tc.ID,
				Name:      tc.Function.Name,
				Arguments: tc.Function.Arguments,
			}
		}
		out.ToolCalls = tcs
		if out.FinishReason == "" {
			out.FinishReason = "tool_calls"
		}
	}
	return out, nil
}

func (cfg Config) httpClient() *http.Client {
	if cfg.HTTPClient == nil {
		return &http.Client{}
	}
	return cfg.HTTPClient
}
