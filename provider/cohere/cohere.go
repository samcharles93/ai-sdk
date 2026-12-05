// Package cohere implements chat.Provider, embed.Provider and rerank.Provider
// for the Cohere API (https://api.cohere.com/v1). Cohere uses its own API
// format and is not OpenAI-compatible.
package cohere

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/samcharles93/ai-sdk/chat"
	"github.com/samcharles93/ai-sdk/embed"
	"github.com/samcharles93/ai-sdk/internal/ctxheaders"
	"github.com/samcharles93/ai-sdk/internal/httperr"
	"github.com/samcharles93/ai-sdk/rerank"
)

// DefaultBaseURL is the base URL used when Config.BaseURL is empty.
const DefaultBaseURL = "https://api.cohere.com/v1"

// Config configures a Cohere Provider.
type Config struct {
	// APIKey is the Cohere API key. Required.
	APIKey string
	// BaseURL overrides the API base URL. Defaults to https://api.cohere.com/v1.
	BaseURL string
	// HTTPClient overrides the client used for requests. If nil, requests are
	// bounded only by their caller contexts.
	HTTPClient *http.Client
}

// Provider implements chat.Provider, embed.Provider and rerank.Provider
// backed by the Cohere API.
type Provider struct {
	apiKey  string
	baseURL string
	client  *http.Client
}

// Compile-time assertions.
var (
	_ chat.Provider   = (*Provider)(nil)
	_ embed.Provider  = (*Provider)(nil)
	_ rerank.Provider = (*Provider)(nil)
)

// New returns a new Cohere Provider. It returns an error if APIKey is empty.
func New(cfg Config) (*Provider, error) {
	if cfg.APIKey == "" {
		return nil, fmt.Errorf("cohere: APIKey is required: %w", chat.ErrInvalidRequest)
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
func (p *Provider) Name() string { return "cohere" }

// ---------------------------------------------------------------------------
// wire types — chat
// ---------------------------------------------------------------------------

// cohereRole maps domain roles to Cohere wire roles.
func cohereRole(r chat.Role) string {
	switch r {
	case chat.RoleSystem:
		return "SYSTEM"
	case chat.RoleUser:
		return "USER"
	case chat.RoleAssistant:
		return "CHATBOT"
	case chat.RoleTool:
		return "TOOL"
	default:
		return "USER"
	}
}

type cohereChatMessage struct {
	Role        string             `json:"role"`
	Message     string             `json:"message,omitempty"`
	ToolCalls   []cohereToolCall   `json:"tool_calls,omitempty"`
	ToolResults []cohereToolResult `json:"tool_results,omitempty"`
}

type cohereToolDef struct {
	Name                 string         `json:"name"`
	Description          string         `json:"description"`
	ParameterDefinitions jsontext.Value `json:"parameter_definitions,omitzero"`
}

type cohereChatRequest struct {
	Message     string              `json:"message"`
	ChatHistory []cohereChatMessage `json:"chat_history,omitempty"`
	ToolResults []cohereToolResult  `json:"tool_results,omitempty"`
	Model       string              `json:"model"`
	Stream      bool                `json:"stream"`
	Tools       []cohereToolDef     `json:"tools,omitempty"`
	MaxTokens   int                 `json:"max_tokens,omitzero"`
	Temperature float32             `json:"temperature,omitzero"`
	P           float32             `json:"p,omitzero"`
	K           int                 `json:"k,omitzero"`
}

type cohereToolCall struct {
	Name       string         `json:"name"`
	Parameters jsontext.Value `json:"parameters"`
}

// cohereToolResult pairs a call with the outputs it produced. Cohere requires
// every output to be a JSON object.
type cohereToolResult struct {
	Call    cohereToolCall `json:"call"`
	Outputs []any          `json:"outputs"`
}

type cohereChatResponse struct {
	Text         string           `json:"text"`
	GenerationID string           `json:"generation_id"`
	ChatHistory  []jsontext.Value `json:"chat_history,omitempty"`
	FinishReason string           `json:"finish_reason,omitempty"`
	ToolCalls    []cohereToolCall `json:"tool_calls,omitempty"`
	Meta         *cohereMeta      `json:"meta,omitzero"`
	IsFinished   bool             `json:"is_finished,omitzero"`
}

type cohereMeta struct {
	Tokens      *cohereTokens      `json:"tokens,omitzero"`
	BilledUnits *cohereBilledUnits `json:"billed_units,omitzero"`
}

type cohereTokens struct {
	InputTokens  int `json:"input_tokens"`
	OutputTokens int `json:"output_tokens"`
}

type cohereBilledUnits struct {
	InputTokens  int `json:"input_tokens"`
	OutputTokens int `json:"output_tokens"`
}

func finishReason(r string) string {
	switch r {
	case "COMPLETE":
		return "stop"
	case "MAX_TOKENS":
		return "length"
	case "ERROR", "ERROR_TOXIC", "ERROR_LIMIT":
		return ""
	default:
		return strings.ToLower(r)
	}
}

// --- stream types ----------------------------------------------------------

type cohereStreamEvent struct {
	IsFinished   bool                `json:"is_finished"`
	EventType    string              `json:"event_type"`
	Text         string              `json:"text,omitempty"`
	ToolCalls    []cohereToolCall    `json:"tool_calls,omitempty"`
	FinishReason string              `json:"finish_reason,omitempty"`
	Response     *cohereChatResponse `json:"response,omitzero"`
}

// ---------------------------------------------------------------------------
// chat — request building
// ---------------------------------------------------------------------------

func (p *Provider) buildChatBody(req chat.Request) (cohereChatRequest, []chat.Warning, error) {
	if req.Model == "" {
		return cohereChatRequest{}, nil, fmt.Errorf("cohere: model is required: %w", chat.ErrInvalidRequest)
	}
	if len(req.Messages) == 0 {
		return cohereChatRequest{}, nil, fmt.Errorf("cohere: at least one message is required: %w", chat.ErrInvalidRequest)
	}

	// Trailing tool messages answer the model's most recent calls: Cohere takes
	// them in tool_results and expects an empty message for that turn.
	turnEnd := len(req.Messages)
	for turnEnd > 0 && req.Messages[turnEnd-1].Role == chat.RoleTool {
		turnEnd--
	}
	messages := req.Messages[:turnEnd]

	body := cohereChatRequest{
		Model:       req.Model,
		Temperature: req.Temperature,
		MaxTokens:   req.MaxTokens,
		P:           req.TopP,
	}

	// The last user message becomes the "message" field; every other message
	// goes into chat_history.
	currentIdx := -1
	if turnEnd == len(req.Messages) {
		for i, m := range messages {
			if m.Role == chat.RoleUser {
				currentIdx = i
			}
		}
		if currentIdx < 0 {
			return cohereChatRequest{}, nil, fmt.Errorf("cohere: at least one user message is required: %w", chat.ErrInvalidRequest)
		}
		body.Message = messages[currentIdx].Text()
	}

	calls := make(map[string]cohereToolCall)
	for i, m := range messages {
		if i == currentIdx {
			continue
		}
		cm, err := historyMessage(m, calls)
		if err != nil {
			return cohereChatRequest{}, nil, err
		}
		body.ChatHistory = append(body.ChatHistory, cm)
	}
	for _, m := range req.Messages[turnEnd:] {
		body.ToolResults = append(body.ToolResults, toolResult(m, calls))
	}

	// Build tools.
	if len(req.Tools) > 0 {
		body.Tools = make([]cohereToolDef, len(req.Tools))
		for i, t := range req.Tools {
			body.Tools[i] = cohereToolDef{
				Name:                 t.Name,
				Description:          t.Description,
				ParameterDefinitions: t.Parameters,
			}
		}
	}

	return body, nil, nil
}

// historyMessage encodes one completed message. Assistant tool calls are
// remembered so the tool messages answering them carry Cohere's call object.
func historyMessage(m chat.Message, calls map[string]cohereToolCall) (cohereChatMessage, error) {
	switch m.Role {
	case chat.RoleAssistant:
		cm := cohereChatMessage{Role: cohereRole(m.Role), Message: m.Text()}
		for _, tc := range m.ToolCalls {
			params, err := toolCallParameters(tc)
			if err != nil {
				return cohereChatMessage{}, err
			}
			call := cohereToolCall{Name: tc.Name, Parameters: params}
			cm.ToolCalls = append(cm.ToolCalls, call)
			calls[tc.ID] = call
		}
		return cm, nil
	case chat.RoleTool:
		return cohereChatMessage{
			Role:        cohereRole(m.Role),
			ToolResults: []cohereToolResult{toolResult(m, calls)},
		}, nil
	default:
		return cohereChatMessage{Role: cohereRole(m.Role), Message: m.Text()}, nil
	}
}

func toolCallParameters(tc chat.ToolCall) (jsontext.Value, error) {
	if strings.TrimSpace(tc.Arguments) == "" {
		return jsontext.Value(`{}`), nil
	}
	var params jsontext.Value
	if err := json.Unmarshal([]byte(tc.Arguments), &params); err != nil {
		return nil, fmt.Errorf("cohere: tool call %q has invalid JSON arguments: %w", tc.Name, chat.ErrInvalidRequest)
	}
	return params, nil
}

// toolResult pairs a tool message with the call it answers. A tool message that
// carries no call ID falls back to the name it reports itself.
func toolResult(m chat.Message, calls map[string]cohereToolCall) cohereToolResult {
	call, ok := calls[m.ToolCallID]
	if !ok {
		call = cohereToolCall{Name: m.Name, Parameters: jsontext.Value(`{}`)}
	}
	return cohereToolResult{Call: call, Outputs: toolOutputs(m.Text())}
}

// toolOutputs passes a JSON object output through and wraps anything else.
func toolOutputs(text string) []any {
	trimmed := strings.TrimSpace(text)
	if value := jsontext.Value(trimmed); len(trimmed) > 0 && trimmed[0] == '{' && value.IsValid() {
		return []any{value}
	}
	return []any{map[string]string{"result": text}}
}

// ---------------------------------------------------------------------------
// http helpers
// ---------------------------------------------------------------------------

func (p *Provider) doChat(ctx context.Context, body cohereChatRequest) (*http.Response, error) {
	buf, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("cohere: marshal request: %w", err)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/chat", bytes.NewReader(buf))
	if err != nil {
		return nil, fmt.Errorf("cohere: build request: %w", err)
	}
	httpReq.Header.Set("Authorization", "Bearer "+p.apiKey)
	httpReq.Header.Set("Content-Type", "application/json")
	ctxheaders.Apply(ctx, httpReq)
	return p.client.Do(httpReq)
}

var chatErrors = httperr.Config{
	Provider: "cohere",
	Sentinels: httperr.Sentinels{
		AuthFailed:          chat.ErrAuthFailed,
		RateLimited:         chat.ErrRateLimited,
		InvalidRequest:      chat.ErrInvalidRequest,
		ContextLength:       chat.ErrContextLength,
		ProviderUnavailable: chat.ErrProviderUnavailable,
	},
}

func classifyHTTPError(resp *http.Response) error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	return httperr.Classify(chatErrors, resp, chat.SanitizeErrorBody(body))
}

var embedErrors = httperr.Config{
	Provider: "cohere",
	Sentinels: httperr.Sentinels{
		AuthFailed:          embed.ErrAuthFailed,
		RateLimited:         embed.ErrRateLimited,
		InvalidRequest:      embed.ErrInvalidRequest,
		ProviderUnavailable: embed.ErrProviderUnavailable,
	},
}

func classifyEmbedHTTPError(resp *http.Response) error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	return httperr.Classify(embedErrors, resp, chat.SanitizeErrorBody(body))
}

var rerankErrors = httperr.Config{
	Provider: "cohere",
	Sentinels: httperr.Sentinels{
		AuthFailed:          rerank.ErrAuthFailed,
		RateLimited:         rerank.ErrRateLimited,
		InvalidRequest:      rerank.ErrInvalidRequest,
		ProviderUnavailable: rerank.ErrProviderUnavailable,
	},
}

func classifyRerankHTTPError(resp *http.Response) error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	return httperr.Classify(rerankErrors, resp, chat.SanitizeErrorBody(body))
}

// ---------------------------------------------------------------------------
// Chat (non-streaming)
// ---------------------------------------------------------------------------

// Chat performs a non-streaming chat completion.
func (p *Provider) Chat(ctx context.Context, req chat.Request) (chat.Response, error) {
	body, warnings, err := p.buildChatBody(req)
	if err != nil {
		return chat.Response{}, err
	}
	body.Stream = false

	resp, err := p.doChat(ctx, body)
	if err != nil {
		return chat.Response{}, fmt.Errorf("cohere: http do: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return chat.Response{}, classifyHTTPError(resp)
	}

	var cr cohereChatResponse
	if err := json.UnmarshalRead(resp.Body, &cr); err != nil {
		return chat.Response{}, fmt.Errorf("cohere: decode response: %w", err)
	}

	out := chat.Response{
		Model:    req.Model,
		Role:     chat.RoleAssistant,
		Content:  cr.Text,
		Warnings: warnings,
		ID:       cr.GenerationID,
	}

	// Map finish reason.
	out.FinishReason = finishReason(cr.FinishReason)

	// Populate Parts.
	if cr.Text != "" {
		out.Parts = chat.Parts{chat.TextPart{Text: cr.Text}}
	}

	// Tool calls — Cohere returns parameters as a JSON object, convert to
	// JSON string for the canonical ToolCall.Arguments.
	if len(cr.ToolCalls) > 0 {
		tcs := make([]chat.ToolCall, len(cr.ToolCalls))
		for i, tc := range cr.ToolCalls {
			argsStr := string(tc.Parameters)
			// If parameters is a valid JSON object, use it as-is.
			if len(tc.Parameters) > 0 && tc.Parameters[0] == '{' {
				argsStr = string(tc.Parameters)
			}
			tcs[i] = chat.ToolCall{
				ID:        fmt.Sprintf("call_%d", i),
				Name:      tc.Name,
				Arguments: argsStr,
			}
		}
		out.ToolCalls = tcs
		if out.FinishReason == "" || out.FinishReason == "stop" {
			out.FinishReason = "tool_calls"
		}
	}

	// Usage from meta.
	if cr.Meta != nil && cr.Meta.Tokens != nil {
		out.Usage = chat.Usage{
			PromptTokens:     cr.Meta.Tokens.InputTokens,
			CompletionTokens: cr.Meta.Tokens.OutputTokens,
			TotalTokens:      cr.Meta.Tokens.InputTokens + cr.Meta.Tokens.OutputTokens,
		}
	} else if cr.Meta != nil && cr.Meta.BilledUnits != nil {
		out.Usage = chat.Usage{
			PromptTokens:     cr.Meta.BilledUnits.InputTokens,
			CompletionTokens: cr.Meta.BilledUnits.OutputTokens,
			TotalTokens:      cr.Meta.BilledUnits.InputTokens + cr.Meta.BilledUnits.OutputTokens,
		}
	}

	return out, nil
}

// ---------------------------------------------------------------------------
// ChatStream
// ---------------------------------------------------------------------------

// stream implements chat.Stream for Cohere SSE streaming.
type stream struct {
	resp            *http.Response
	reader          *bufio.Reader
	closed          bool
	finished        bool
	pendingWarnings []chat.Warning
	doneEmitted     bool
	pendingUsage    *chat.Usage
}

// ChatStream performs a streaming chat completion. Callers must Close
// the returned Stream when finished.
func (p *Provider) ChatStream(ctx context.Context, req chat.Request) (chat.Stream, error) {
	body, warnings, err := p.buildChatBody(req)
	if err != nil {
		return nil, err
	}
	body.Stream = true

	resp, err := p.doChat(ctx, body)
	if err != nil {
		return nil, fmt.Errorf("cohere: http do: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		err := classifyHTTPError(resp)
		resp.Body.Close()
		return nil, err
	}
	return &stream{
		resp:            resp,
		reader:          bufio.NewReader(resp.Body),
		pendingWarnings: warnings,
	}, nil
}

// Next returns the next chunk in the stream.
func (s *stream) Next(ctx context.Context) (chat.Chunk, error) {
	if err := ctx.Err(); err != nil {
		return chat.Chunk{}, err
	}
	if s.closed {
		return chat.Chunk{}, io.EOF
	}
	if s.finished {
		return chat.Chunk{}, io.EOF
	}

	for {
		if err := ctx.Err(); err != nil {
			return chat.Chunk{}, err
		}
		line, err := s.reader.ReadBytes('\n')
		if len(line) == 0 && err != nil {
			if errors.Is(err, io.EOF) {
				s.finished = true
				if !s.doneEmitted {
					s.doneEmitted = true
					return s.attachWarnings(chat.Chunk{Done: true, Usage: s.pendingUsage}), nil
				}
				return chat.Chunk{}, io.EOF
			}
			return chat.Chunk{}, fmt.Errorf("cohere: stream read: %w", err)
		}
		trimmed := bytes.TrimRight(line, "\r\n")
		if len(trimmed) == 0 {
			continue
		}
		// Events arrive as SSE data: lines or, from some SDKs, as raw JSON lines.
		// event: lines carry no payload of their own.
		payload := trimmed
		if bytes.HasPrefix(payload, []byte("data:")) {
			payload = bytes.TrimSpace(payload[len("data:"):])
		}
		if len(payload) == 0 || payload[0] != '{' {
			continue
		}
		chunk, ok, err := s.processStreamLine(payload)
		if err != nil {
			return chat.Chunk{}, err
		}
		if !ok {
			continue
		}
		return s.attachWarnings(chunk), nil
	}
}

// attachWarnings delivers the request's warnings on the first chunk emitted and
// clears them, so the caller sees each one once.
func (s *stream) attachWarnings(c chat.Chunk) chat.Chunk {
	if len(s.pendingWarnings) > 0 {
		c.Warnings = s.pendingWarnings
		s.pendingWarnings = nil
	}
	return c
}

// processStreamLine reports whether the event carries a chunk to emit; events
// such as stream-start carry none.
func (s *stream) processStreamLine(data []byte) (chat.Chunk, bool, error) {
	var ev cohereStreamEvent
	if err := json.Unmarshal(data, &ev); err != nil {
		return chat.Chunk{}, false, fmt.Errorf("cohere: decode stream event: %w", err)
	}

	switch ev.EventType {
	case "text-generation":
		return chat.Chunk{
			Delta: ev.Text,
			Role:  chat.RoleAssistant,
		}, true, nil
	case "tool-calls-generation":
		// Tool call delta — Cohere sends full tool call objects in streaming.
		deltas := make([]chat.ToolCallDelta, len(ev.ToolCalls))
		for i, tc := range ev.ToolCalls {
			argsStr := string(tc.Parameters)
			deltas[i] = chat.ToolCallDelta{
				Index:     i,
				Name:      tc.Name,
				ArgsDelta: argsStr,
			}
		}
		return chat.Chunk{
			Role:           chat.RoleAssistant,
			ToolCallDeltas: deltas,
		}, true, nil
	case "stream-end":
		s.finished = true
		fr := finishReason(ev.FinishReason)
		out := chat.Chunk{
			Done:         true,
			Role:         chat.RoleAssistant,
			FinishReason: fr,
			Usage:        s.pendingUsage,
		}
		if ev.Response != nil {
			if ev.Response.Meta != nil && ev.Response.Meta.Tokens != nil {
				u := &chat.Usage{
					PromptTokens:     ev.Response.Meta.Tokens.InputTokens,
					CompletionTokens: ev.Response.Meta.Tokens.OutputTokens,
					TotalTokens:      ev.Response.Meta.Tokens.InputTokens + ev.Response.Meta.Tokens.OutputTokens,
				}
				out.Usage = u
			} else if ev.Response.Meta != nil && ev.Response.Meta.BilledUnits != nil {
				u := &chat.Usage{
					PromptTokens:     ev.Response.Meta.BilledUnits.InputTokens,
					CompletionTokens: ev.Response.Meta.BilledUnits.OutputTokens,
					TotalTokens:      ev.Response.Meta.BilledUnits.InputTokens + ev.Response.Meta.BilledUnits.OutputTokens,
				}
				out.Usage = u
			}
		}
		return out, true, nil
	default:
		return chat.Chunk{}, false, nil
	}
}

// Close releases resources associated with the stream.
func (s *stream) Close() error {
	if s.closed {
		return nil
	}
	s.closed = true
	if s.resp != nil && s.resp.Body != nil {
		return s.resp.Body.Close()
	}
	return nil
}

// ---------------------------------------------------------------------------
// Embed
// ---------------------------------------------------------------------------

type cohereEmbedRequest struct {
	Texts     []string `json:"texts"`
	Model     string   `json:"model"`
	InputType string   `json:"input_type"`
}

type cohereEmbedResponse struct {
	ID         string           `json:"id"`
	Texts      []string         `json:"texts"`
	Embeddings [][]float32      `json:"embeddings"`
	Meta       *cohereEmbedMeta `json:"meta,omitzero"`
}

type cohereEmbedMeta struct {
	BilledUnits *cohereBilledUnits `json:"billed_units,omitzero"`
}

// Embed produces one embedding vector per entry in req.Inputs.
func (p *Provider) Embed(ctx context.Context, req embed.Request) (embed.Response, error) {
	if req.Model == "" {
		return embed.Response{}, fmt.Errorf("cohere: embed model is required: %w", embed.ErrInvalidRequest)
	}
	if len(req.Inputs) == 0 {
		return embed.Response{}, fmt.Errorf("cohere: at least one input is required: %w", embed.ErrInvalidRequest)
	}

	body := cohereEmbedRequest{
		Texts:     req.Inputs,
		Model:     req.Model,
		InputType: "search_document",
	}

	buf, err := json.Marshal(body)
	if err != nil {
		return embed.Response{}, fmt.Errorf("cohere: marshal embed request: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/embed", bytes.NewReader(buf))
	if err != nil {
		return embed.Response{}, fmt.Errorf("cohere: build embed request: %w", err)
	}
	httpReq.Header.Set("Authorization", "Bearer "+p.apiKey)
	httpReq.Header.Set("Content-Type", "application/json")
	ctxheaders.Apply(ctx, httpReq)

	resp, err := p.client.Do(httpReq)
	if err != nil {
		return embed.Response{}, fmt.Errorf("cohere: embed http do: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return embed.Response{}, classifyEmbedHTTPError(resp)
	}

	var er cohereEmbedResponse
	if err := json.UnmarshalRead(resp.Body, &er); err != nil {
		return embed.Response{}, fmt.Errorf("cohere: decode embed response: %w", err)
	}

	out := embed.Response{
		Model:      req.Model,
		Embeddings: make([]embed.Embedding, len(er.Embeddings)),
	}
	for i, vec := range er.Embeddings {
		out.Embeddings[i] = embed.Embedding{
			Index:  i,
			Vector: vec,
		}
	}
	if er.Meta != nil && er.Meta.BilledUnits != nil {
		out.Usage = embed.Usage{
			PromptTokens: er.Meta.BilledUnits.InputTokens,
			TotalTokens:  er.Meta.BilledUnits.InputTokens,
		}
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// Rerank
// ---------------------------------------------------------------------------

type cohereRerankRequest struct {
	Query     string   `json:"query"`
	Documents []string `json:"documents"`
	Model     string   `json:"model"`
	TopN      int      `json:"top_n,omitzero"`
}

type cohereRerankResult struct {
	Index          int     `json:"index"`
	RelevanceScore float64 `json:"relevance_score"`
}

type cohereRerankResponse struct {
	Results []cohereRerankResult `json:"results"`
	Meta    *cohereRerankMeta    `json:"meta,omitzero"`
}

type cohereRerankMeta struct {
	BilledUnits *cohereBilledUnits `json:"billed_units,omitzero"`
}

// Rerank re-orders documents by relevance to the query.
func (p *Provider) Rerank(ctx context.Context, req rerank.Request) (rerank.Response, error) {
	if req.Model == "" {
		return rerank.Response{}, fmt.Errorf("cohere: rerank model is required: %w", rerank.ErrInvalidRequest)
	}
	if req.Query == "" {
		return rerank.Response{}, fmt.Errorf("cohere: query is required: %w", rerank.ErrInvalidRequest)
	}
	if len(req.Documents) == 0 {
		return rerank.Response{}, fmt.Errorf("cohere: at least one document is required: %w", rerank.ErrInvalidRequest)
	}

	body := cohereRerankRequest{
		Query:     req.Query,
		Documents: req.Documents,
		Model:     req.Model,
		TopN:      req.TopN,
	}

	buf, err := json.Marshal(body)
	if err != nil {
		return rerank.Response{}, fmt.Errorf("cohere: marshal rerank request: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/rerank", bytes.NewReader(buf))
	if err != nil {
		return rerank.Response{}, fmt.Errorf("cohere: build rerank request: %w", err)
	}
	httpReq.Header.Set("Authorization", "Bearer "+p.apiKey)
	httpReq.Header.Set("Content-Type", "application/json")
	ctxheaders.Apply(ctx, httpReq)

	resp, err := p.client.Do(httpReq)
	if err != nil {
		return rerank.Response{}, fmt.Errorf("cohere: rerank http do: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return rerank.Response{}, classifyRerankHTTPError(resp)
	}

	var rr cohereRerankResponse
	if err := json.UnmarshalRead(resp.Body, &rr); err != nil {
		return rerank.Response{}, fmt.Errorf("cohere: decode rerank response: %w", err)
	}

	out := rerank.Response{
		Model:   req.Model,
		Ranking: make([]rerank.RankingItem, len(rr.Results)),
	}
	for i, r := range rr.Results {
		doc := ""
		if r.Index < len(req.Documents) {
			doc = req.Documents[r.Index]
		}
		out.Ranking[i] = rerank.RankingItem{
			OriginalIndex: r.Index,
			Score:         r.RelevanceScore,
			Document:      doc,
		}
	}
	return out, nil
}
