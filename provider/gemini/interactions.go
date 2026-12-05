package gemini

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/samcharles93/ai-sdk/chat"
	"github.com/samcharles93/ai-sdk/internal/ctxheaders"
)

const (
	// interactionsAPIRevision selects the steps schema; the outputs schema
	// was removed on 2026-06-08.
	interactionsAPIRevision = "2026-05-20"
	// maxForegroundOutputTokens is the largest max_output_tokens the API
	// accepts without background execution.
	maxForegroundOutputTokens = 65536
	defaultPollInterval       = 2 * time.Second
	maxStreamReconnects       = 3
	// maxContinuationHops bounds how many foreground long-decode hops one
	// request chains, so a misconfigured MaxTokens cannot run forever.
	maxContinuationHops = 16
)

// Interactions implements chat.Provider over the Gemini Interactions API.
//
// Requests are stateless: the full history is sent as steps with store
// disabled, and model steps are replayed verbatim through message provider
// options so thought signatures survive. Long decode is opt-in: the
// "background" provider option runs a stored background interaction that is
// deleted once its result has been read, and "continuation" chains foreground
// hops from the returned continuation token. Without either, MaxTokens is
// clamped to the 65,536 foreground limit with a warning.
//
// Grounding citations are returned under the "gemini:citations" key of
// ProviderMetadata. Generated audio and video arrive as file parts, because
// chat.Parts has no audio or video kind.
type Interactions struct {
	apiKey       string
	baseURL      string
	client       *http.Client
	pollInterval time.Duration
}

// NewInteractions constructs an Interactions provider. APIKey is required.
func NewInteractions(cfg Config) (*Interactions, error) {
	p, err := New(cfg)
	if err != nil {
		return nil, err
	}
	return &Interactions{apiKey: p.apiKey, baseURL: p.baseURL, client: p.client, pollInterval: defaultPollInterval}, nil
}

// Name returns the provider identifier.
func (p *Interactions) Name() string { return "gemini" }

var _ chat.Provider = (*Interactions)(nil)

// InteractionsOptions is the request provider-options bucket "gemini".
type InteractionsOptions struct {
	// Background runs the request as a stored background interaction,
	// required for long decode (max_output_tokens above 65,536).
	Background bool `json:"background,omitzero"`
	// Continuation runs a foreground long decode by chaining hops from the
	// returned continuation token until the interaction finishes.
	Continuation bool `json:"continuation,omitzero"`
	// Agent names a managed agent (for example "deep-research-preview-04-2026")
	// instead of a model. Most agents need Background.
	Agent string `json:"agent,omitempty"`
	// ThinkingLevel controls the reasoning effort: "minimal", "low",
	// "medium", "high", "xhigh".
	ThinkingLevel string `json:"thinking_level,omitempty"`
	// ThinkingSummaries controls thought summaries: "auto", "none".
	ThinkingSummaries string `json:"thinking_summaries,omitempty"`
	// ReasoningEffort is an alias for ThinkingLevel for provider neutrality.
	ReasoningEffort string `json:"reasoning_effort,omitempty"`
	// BuiltinTools declares server-side tools as wire objects, for example
	// {"type": "google_search"}, {"type": "code_execution"},
	// {"type": "url_context"} or {"type": "google_maps", "latitude": ...}.
	BuiltinTools []map[string]any `json:"builtin_tools,omitempty"`
	// ResponseFormat enables structured output (e.g. JSON schema).
	ResponseFormat any `json:"response_format,omitempty"`
}

// Citation is a source the model attributed part of its answer to. Responses
// and chunks carry them under the "gemini:citations" key of ProviderMetadata.
// Grounding tools (google_search, url_context, google_maps, file_search) fill
// StartIndex and EndIndex with byte offsets into the text part they annotate.
type Citation struct {
	Type        string `json:"type,omitempty"`
	URL         string `json:"url,omitempty"`
	Title       string `json:"title,omitempty"`
	DocumentURI string `json:"document_uri,omitempty"`
	FileName    string `json:"file_name,omitempty"`
	PageNumber  int    `json:"page_number,omitempty"`
	StartIndex  int    `json:"start_index,omitempty"`
	EndIndex    int    `json:"end_index,omitempty"`
}

// citationsKey is the ProviderMetadata key holding a response's []Citation.
const citationsKey = "gemini:citations"

// interactionsMessageOptions is the message provider-options bucket "gemini"
// carrying the model steps of an assistant turn for verbatim replay.
type interactionsMessageOptions struct {
	InteractionSteps []jsontext.Value `json:"interaction_steps,omitempty"`
}

// --- wire types -------------------------------------------------------------

type ixContent struct {
	Type        string     `json:"type"`
	Text        string     `json:"text,omitempty"`
	Data        string     `json:"data,omitempty"`
	MimeType    string     `json:"mime_type,omitempty"`
	URI         string     `json:"uri,omitempty"`
	Annotations []Citation `json:"annotations,omitempty"`
}

type ixStep struct {
	Type      string         `json:"type"`
	Content   []ixContent    `json:"content,omitempty"`
	ID        string         `json:"id,omitempty"`
	Name      string         `json:"name,omitempty"`
	Arguments jsontext.Value `json:"arguments,omitzero"`
	CallID    string         `json:"call_id,omitempty"`
	Result    any            `json:"result,omitempty"`
	Signature string         `json:"signature,omitempty"`
	Summary   []ixContent    `json:"summary,omitempty"`
}

type ixUsage struct {
	TotalInputTokens   int `json:"total_input_tokens"`
	TotalOutputTokens  int `json:"total_output_tokens"`
	TotalThoughtTokens int `json:"total_thought_tokens"`
	TotalCachedTokens  int `json:"total_cached_tokens"`
	TotalTokens        int `json:"total_tokens"`
}

func (u *ixUsage) toUsage() chat.Usage {
	return chat.Usage{
		PromptTokens:     u.TotalInputTokens,
		CompletionTokens: u.TotalOutputTokens + u.TotalThoughtTokens,
		TotalTokens:      u.TotalTokens,
		CachedTokens:     u.TotalCachedTokens,
	}
}

// add folds one hop's usage into a running total across continuation hops.
func (u *ixUsage) add(v *ixUsage) {
	if v == nil {
		return
	}
	u.TotalInputTokens += v.TotalInputTokens
	u.TotalOutputTokens += v.TotalOutputTokens
	u.TotalThoughtTokens += v.TotalThoughtTokens
	u.TotalCachedTokens += v.TotalCachedTokens
	u.TotalTokens += v.TotalTokens
}

type ixError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type ixInteraction struct {
	ID                string           `json:"id"`
	Status            string           `json:"status"`
	Steps             []jsontext.Value `json:"steps"`
	Usage             *ixUsage         `json:"usage"`
	Errors            []ixError        `json:"errors"`
	ContinuationToken string           `json:"continuation_token"`
}

type ixEvent struct {
	EventType         string         `json:"event_type"`
	EventID           string         `json:"event_id"`
	Index             int            `json:"index"`
	Step              *ixStep        `json:"step"`
	Delta             jsontext.Value `json:"delta"`
	Interaction       *ixInteraction `json:"interaction"`
	InteractionID     string         `json:"interaction_id"`
	Status            string         `json:"status"`
	Error             *ixError       `json:"error"`
	Usage             *ixUsage       `json:"usage,omitempty"`
	ContinuationToken string         `json:"continuation_token,omitempty"`
}

type ixDelta struct {
	Type        string     `json:"type"`
	Text        string     `json:"text"`
	Signature   string     `json:"signature"`
	Arguments   string     `json:"arguments"`
	Content     *ixContent `json:"content"`
	Data        string     `json:"data"`
	MimeType    string     `json:"mime_type"`
	URI         string     `json:"uri"`
	Annotations []Citation `json:"annotations"`
}

// --- request ----------------------------------------------------------------

func ixContentFromParts(parts chat.Parts) []ixContent {
	var out []ixContent
	for _, part := range parts {
		switch p := part.(type) {
		case chat.TextPart:
			if p.Text != "" {
				out = append(out, ixContent{Type: "text", Text: p.Text})
			}
		case chat.ImagePart:
			mt := p.MediaType
			if mt == "" && len(p.Data) > 0 {
				mt = "image/png"
			}
			out = append(out, ixMedia("image", mt, p.Data, p.URL))
		case chat.FilePart:
			out = append(out, ixMedia(mediaKind(p.MediaType), p.MediaType, p.Data, p.URL))
		}
	}
	return out
}

func ixMedia(kind, mimeType string, data []byte, uri string) ixContent {
	if len(data) > 0 {
		return ixContent{Type: kind, MimeType: mimeType, Data: base64.StdEncoding.EncodeToString(data)}
	}
	return ixContent{Type: kind, MimeType: mimeType, URI: uri}
}

func mediaKind(mimeType string) string {
	for _, kind := range []string{"image", "audio", "video"} {
		if strings.HasPrefix(mimeType, kind+"/") {
			return kind
		}
	}
	return "document"
}

func assistantSteps(m chat.Message) ([]jsontext.Value, error) {
	opts, err := chat.ProviderOptionsFor[interactionsMessageOptions](m.ProviderOptions, "gemini")
	if err != nil {
		return nil, err
	}
	if len(opts.InteractionSteps) > 0 {
		return opts.InteractionSteps, nil
	}
	var steps []any

	// Extract reasoning text and thought signature from ReasoningPart or message options.
	var reasoningText, reasoningSig string
	for _, part := range m.GetParts() {
		if rp, ok := part.(chat.ReasoningPart); ok {
			reasoningText = rp.Text
			reasoningSig = extractThoughtSignature(rp.ProviderMetadata)
			break
		}
	}
	if reasoningSig == "" {
		reasoningSig = extractThoughtSignature(m.ProviderOptions)
	}
	if reasoningText != "" || reasoningSig != "" {
		var summary []ixContent
		if reasoningText != "" {
			summary = []ixContent{{Type: "text", Text: reasoningText}}
		}
		steps = append(steps, ixStep{
			Type:      "thought",
			Signature: reasoningSig,
			Summary:   summary,
		})
	}

	if content := ixContentFromParts(m.GetParts()); len(content) > 0 {
		steps = append(steps, ixStep{Type: "model_output", Content: content})
	}
	for _, tc := range m.ToolCalls {
		args := jsontext.Value(`{}`)
		if strings.TrimSpace(tc.Arguments) != "" {
			if !jsontext.Value([]byte(tc.Arguments)).IsValid() {
				return nil, fmt.Errorf("assistant tool call %q has invalid JSON arguments: %w", tc.Name, chat.ErrInvalidRequest)
			}
			args = jsontext.Value(tc.Arguments)
		}
		steps = append(steps, ixStep{Type: "function_call", ID: tc.ID, Name: tc.Name, Arguments: args})
	}
	raw := make([]jsontext.Value, 0, len(steps))
	for _, s := range steps {
		b, err := json.Marshal(s)
		if err != nil {
			return nil, err
		}
		raw = append(raw, b)
	}
	return raw, nil
}

// thoughtSignatureKey carries a thought's replay signature on a ReasoningPart's
// ProviderMetadata, mirrored from the provider-options bucket.
const thoughtSignatureKey = "gemini:thought_signature"

func extractThoughtSignature(meta map[string]any) string {
	sig, _ := meta[thoughtSignatureKey].(string)
	return sig
}

func (p *Interactions) buildBody(req chat.Request, stream bool) (map[string]any, InteractionsOptions, []chat.Warning, error) {
	opts, err := chat.ProviderOptionsFor[InteractionsOptions](req.ProviderOptions, "gemini")
	if err != nil {
		return nil, opts, nil, err
	}

	var system []string
	var input []any
	toolNames := map[string]string{}
	for _, m := range req.Messages {
		switch m.Role {
		case chat.RoleSystem:
			if t := m.Text(); t != "" {
				system = append(system, t)
			}
		case chat.RoleAssistant:
			for _, tc := range m.ToolCalls {
				toolNames[tc.ID] = tc.Name
			}
			steps, err := assistantSteps(m)
			if err != nil {
				return nil, opts, nil, err
			}
			if len(m.ToolCalls) == 0 {
				// Replayed steps carry the call IDs a later tool result must
				// name, so index them when the message itself has no ToolCalls.
				for _, rawStep := range steps {
					var s ixStep
					if err := json.Unmarshal(rawStep, &s); err == nil && s.Type == "function_call" {
						toolNames[s.ID] = s.Name
					}
				}
			}
			for _, s := range steps {
				input = append(input, s)
			}
		case chat.RoleTool:
			name := m.Name
			if name == "" {
				name = toolNames[m.ToolCallID]
			}
			resultContent := ixContentFromParts(m.GetParts())
			var result any
			if len(resultContent) > 0 {
				result = resultContent
			} else {
				result = []ixContent{{Type: "text", Text: m.Text()}}
			}
			input = append(input, ixStep{
				Type: "function_result", Name: name, CallID: m.ToolCallID,
				Result: result,
			})
		default:
			content := ixContentFromParts(m.GetParts())
			if len(content) == 0 {
				content = []ixContent{{Type: "text", Text: ""}}
			}
			input = append(input, ixStep{Type: "user_input", Content: content})
		}
	}

	body := map[string]any{"input": input, "store": false}
	switch {
	case opts.Agent != "":
		body["agent"] = opts.Agent
	case strings.TrimSpace(req.Model) != "":
		body["model"] = req.Model
	default:
		return nil, opts, nil, fmt.Errorf("gemini: model or agent is required: %w", chat.ErrInvalidRequest)
	}
	if stream {
		body["stream"] = true
	}
	if len(system) > 0 {
		body["system_instruction"] = strings.Join(system, "\n")
	}

	tools := append([]map[string]any(nil), opts.BuiltinTools...)
	for _, t := range req.Tools {
		tool := map[string]any{"type": "function", "name": t.Name}
		if t.Description != "" {
			tool["description"] = t.Description
		}
		if len(t.Parameters) > 0 {
			tool["parameters"] = t.Parameters
		}
		tools = append(tools, tool)
	}
	if len(tools) > 0 {
		body["tools"] = tools
	}
	if opts.ResponseFormat != nil {
		body["response_format"] = opts.ResponseFormat
	}

	var warnings []chat.Warning
	maxTokens := req.MaxTokens
	if opts.Background {
		body["background"] = true
		body["store"] = true
	} else if maxTokens > maxForegroundOutputTokens && !opts.Continuation {
		maxTokens = maxForegroundOutputTokens
		warnings = append(warnings, chat.Warning{
			Type:    "clamped-option",
			Message: fmt.Sprintf("gemini: max_output_tokens %d clamped to %d per hop; set provider option continuation or background for long decode", req.MaxTokens, maxForegroundOutputTokens),
		})
	}
	gen := map[string]any{}
	if maxTokens != 0 {
		gen["max_output_tokens"] = maxTokens
	}
	if req.Temperature != 0 && req.ModelInfo.TemperatureSupported() {
		gen["temperature"] = req.Temperature
	}
	if req.TopP != 0 && req.ModelInfo.TemperatureSupported() {
		gen["top_p"] = req.TopP
	}
	if len(req.Stop) > 0 {
		gen["stop_sequences"] = req.Stop
	}
	thinkingLevel := opts.ThinkingLevel
	if thinkingLevel == "" {
		thinkingLevel = opts.ReasoningEffort
	}
	if thinkingLevel != "" {
		gen["thinking_level"] = thinkingLevel
	}
	if opts.ThinkingSummaries != "" {
		gen["thinking_summaries"] = opts.ThinkingSummaries
	}
	if req.ToolChoice != nil {
		switch req.ToolChoice.Type {
		case chat.ToolChoiceAuto:
			gen["tool_choice"] = "auto"
		case chat.ToolChoiceNone:
			gen["tool_choice"] = "none"
		case chat.ToolChoiceRequired:
			gen["tool_choice"] = "any"
		case chat.ToolChoiceTool:
			if req.ToolChoice.Name == "" {
				return nil, opts, nil, fmt.Errorf("ToolChoiceTool requires Name: %w", chat.ErrInvalidRequest)
			}
			gen["tool_choice"] = map[string]any{
				"allowed_tools": map[string]any{"mode": "any", "tools": []string{req.ToolChoice.Name}},
			}
		default:
			return nil, opts, nil, fmt.Errorf("unknown ToolChoice type %q: %w", req.ToolChoice.Type, chat.ErrInvalidRequest)
		}
	}
	if len(gen) > 0 {
		body["generation_config"] = gen
	}
	return body, opts, warnings, nil
}

func validate(req chat.Request) error {
	if len(req.Messages) == 0 {
		return fmt.Errorf("gemini: at least one message is required: %w", chat.ErrInvalidRequest)
	}
	return nil
}

// --- transport --------------------------------------------------------------

func (p *Interactions) do(ctx context.Context, method, path string, body any, accept string) (*http.Response, error) {
	var reader io.Reader
	if body != nil {
		buf, err := json.Marshal(body)
		if err != nil {
			return nil, fmt.Errorf("gemini: marshal request: %w", err)
		}
		reader = bytes.NewReader(buf)
	}
	httpReq, err := http.NewRequestWithContext(ctx, method, p.baseURL+"/v1beta/interactions"+path, reader)
	if err != nil {
		return nil, fmt.Errorf("gemini: build request: %w", err)
	}
	httpReq.Header.Set("x-goog-api-key", p.apiKey)
	httpReq.Header.Set("Api-Revision", interactionsAPIRevision)
	httpReq.Header.Set("Accept", accept)
	if body != nil {
		httpReq.Header.Set("Content-Type", "application/json")
	}
	ctxheaders.Apply(ctx, httpReq)
	resp, err := p.client.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("gemini: do request: %w", errors.Join(err, chat.ErrProviderUnavailable))
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		defer resp.Body.Close()
		return nil, classifyHTTP(resp)
	}
	return resp, nil
}

func (p *Interactions) fetch(ctx context.Context, method, path string, body any) (ixInteraction, error) {
	resp, err := p.do(ctx, method, path, body, "application/json")
	if err != nil {
		return ixInteraction{}, err
	}
	defer resp.Body.Close()
	var ix ixInteraction
	if err := json.UnmarshalRead(resp.Body, &ix); err != nil {
		return ixInteraction{}, fmt.Errorf("gemini: decode interaction: %w", err)
	}
	return ix, nil
}

// discard cancels (when unfinished) and deletes a stored background
// interaction so long-decode prompts do not stay on the server for 7 days.
func (p *Interactions) discard(ctx context.Context, id string, cancel bool) {
	ctx, stop := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer stop()
	escaped := "/" + url.PathEscape(id)
	if cancel {
		if resp, err := p.do(ctx, http.MethodPost, escaped+"/cancel", nil, "application/json"); err == nil {
			resp.Body.Close()
		}
	}
	if resp, err := p.do(ctx, http.MethodDelete, escaped, nil, "application/json"); err == nil {
		resp.Body.Close()
	}
}

func pending(status string) bool { return status == "in_progress" || status == "queued" }

// --- non-streaming ----------------------------------------------------------

// Chat performs a non-streaming chat completion. Background requests are
// polled until the interaction finishes; foreground long decode chains
// continuation hops when the Continuation option is set.
func (p *Interactions) Chat(ctx context.Context, req chat.Request) (chat.Response, error) {
	if err := validate(req); err != nil {
		return chat.Response{}, err
	}
	body, opts, warnings, err := p.buildBody(req, false)
	if err != nil {
		return chat.Response{}, fmt.Errorf("gemini: %w", err)
	}
	ix, err := p.fetch(ctx, http.MethodPost, "", body)
	if err != nil {
		return chat.Response{}, err
	}
	switch {
	case opts.Background:
		defer func() { p.discard(ctx, ix.ID, pending(ix.Status)) }()
		for pending(ix.Status) {
			select {
			case <-ctx.Done():
				return chat.Response{}, ctx.Err()
			case <-time.After(p.pollInterval):
			}
			next, err := p.fetch(ctx, http.MethodGet, "/"+url.PathEscape(ix.ID), nil)
			if err != nil {
				return chat.Response{}, err
			}
			ix = next
		}
	case opts.Continuation:
		if ix, err = p.continueForeground(ctx, ix, body); err != nil {
			return chat.Response{}, err
		}
	}
	resp, err := interactionResponse(req.Model, ix)
	resp.Warnings = warnings
	return resp, err
}

// continueForeground chains hops while the interaction reports
// requires_continuation, accumulating each hop's steps and usage so the
// caller sees one answer. Each hop resumes from the previous interaction ID
// and its continuation token, with the original model, tools and config
// resent as the API requires.
func (p *Interactions) continueForeground(ctx context.Context, ix ixInteraction, body map[string]any) (ixInteraction, error) {
	merged := ix
	var usage ixUsage
	usage.add(ix.Usage)
	for hop := 0; ix.Status == "requires_continuation"; hop++ {
		if ix.ContinuationToken == "" || hop >= maxContinuationHops {
			break
		}
		next := map[string]any{"previous_interaction_id": ix.ID, "continuation_token": ix.ContinuationToken}
		for _, key := range []string{"model", "agent", "system_instruction", "tools", "generation_config", "store"} {
			if v, ok := body[key]; ok {
				next[key] = v
			}
		}
		hopIx, err := p.fetch(ctx, http.MethodPost, "", next)
		if err != nil {
			return merged, err
		}
		usage.add(hopIx.Usage)
		merged.ID, merged.Status, merged.Errors = hopIx.ID, hopIx.Status, hopIx.Errors
		merged.Steps = append(merged.Steps, hopIx.Steps...)
		ix = hopIx
	}
	merged.Usage = &usage
	return merged, nil
}

func interactionResponse(model string, ix ixInteraction) (chat.Response, error) {
	if err := statusError(ix.Status, ix.Errors); err != nil {
		return chat.Response{}, err
	}
	out := chat.Response{ID: ix.ID, Model: model, Role: chat.RoleAssistant}
	var replay []jsontext.Value
	var text strings.Builder
	var citations []Citation
	for i, raw := range ix.Steps {
		var step ixStep
		if err := json.Unmarshal(raw, &step); err != nil {
			return chat.Response{}, fmt.Errorf("gemini: decode step %d: %w", i, err)
		}
		if step.Type == "user_input" || step.Type == "function_result" {
			continue
		}
		replay = append(replay, raw)
		switch step.Type {
		case "thought":
			summary := contentText(step.Summary)
			var meta map[string]any
			if step.Signature != "" {
				meta = map[string]any{thoughtSignatureKey: step.Signature}
			}
			if summary != "" || step.Signature != "" {
				out.Parts = append(out.Parts, chat.ReasoningPart{
					Text:             summary,
					ProviderMetadata: meta,
				})
			}
		case "model_output":
			for _, c := range step.Content {
				switch c.Type {
				case "text":
					text.WriteString(c.Text)
					out.Parts = append(out.Parts, chat.TextPart{Text: c.Text})
					citations = append(citations, c.Annotations...)
				case "image":
					if data, err := base64.StdEncoding.DecodeString(c.Data); err == nil && len(data) > 0 {
						out.Parts = append(out.Parts, chat.ImagePart{Data: data, MediaType: c.MimeType})
					}
				case "audio", "video":
					// chat.Parts has no audio or video kind, so generated media rides
					// as a file part: same bytes, same media type.
					if data, err := base64.StdEncoding.DecodeString(c.Data); err == nil && len(data) > 0 {
						out.Parts = append(out.Parts, chat.FilePart{Data: data, MediaType: c.MimeType})
					}
				}
			}
		case "function_call":
			args := string(step.Arguments)
			if args == "" {
				args = "{}"
			}
			out.ToolCalls = append(out.ToolCalls, chat.ToolCall{ID: step.ID, Name: step.Name, Arguments: args})
		}
	}
	out.Content = text.String()
	out.FinishReason = finishReason(ix.Status, len(out.ToolCalls) > 0)
	if ix.Usage != nil {
		out.Usage = ix.Usage.toUsage()
	}
	meta := map[string]any{}
	if len(replay) > 0 {
		meta["gemini"] = interactionsMessageOptions{InteractionSteps: replay}
	}
	if len(citations) > 0 {
		meta[citationsKey] = citations
	}
	if len(meta) > 0 {
		out.ProviderMetadata = meta
	}
	return out, nil
}

func contentText(content []ixContent) string {
	var sb strings.Builder
	for _, c := range content {
		if c.Type == "text" {
			sb.WriteString(c.Text)
		}
	}
	return sb.String()
}

func statusError(status string, errs []ixError) error {
	switch status {
	case "failed":
		msg := "interaction failed"
		var code string
		if len(errs) > 0 {
			msg = errs[0].Message
			code = errs[0].Code
		}
		lower := strings.ToLower(code + " " + msg)
		if strings.Contains(lower, "resource_exhausted") || strings.Contains(lower, "rate_limit") || strings.Contains(lower, "quota") || strings.Contains(lower, "too_many_requests") {
			return fmt.Errorf("gemini: %s: %w", msg, chat.ErrRateLimited)
		}
		if strings.Contains(lower, "unauthenticated") || strings.Contains(lower, "permission_denied") || strings.Contains(lower, "auth") {
			return fmt.Errorf("gemini: %s: %w", msg, chat.ErrAuthFailed)
		}
		if strings.Contains(lower, "invalid_argument") || strings.Contains(lower, "bad_request") {
			return fmt.Errorf("gemini: %s: %w", msg, chat.ErrInvalidRequest)
		}
		return fmt.Errorf("gemini: %s: %w", msg, chat.ErrProviderUnavailable)
	case "cancelled":
		return fmt.Errorf("gemini: interaction cancelled: %w", chat.ErrProviderUnavailable)
	}
	return nil
}

func finishReason(status string, toolCalls bool) string {
	switch {
	case toolCalls || status == "requires_action":
		return "tool_calls"
	case status == "incomplete", status == "requires_continuation":
		return "length"
	default:
		return "stop"
	}
}

// --- streaming --------------------------------------------------------------

// ChatStream performs a streaming chat completion. Long-decode streams
// reconnect from the last event ID when the connection drops, and chain
// continuation hops when the Continuation option is set.
func (p *Interactions) ChatStream(ctx context.Context, req chat.Request) (chat.Stream, error) {
	if err := validate(req); err != nil {
		return nil, err
	}
	body, opts, warnings, err := p.buildBody(req, true)
	if err != nil {
		return nil, fmt.Errorf("gemini: %w", err)
	}
	resp, err := p.do(ctx, http.MethodPost, "", body, "text/event-stream")
	if err != nil {
		return nil, err
	}
	return &ixStream{
		p: p, resp: resp, reader: bufio.NewReader(resp.Body), body: body,
		background: opts.Background, continuation: opts.Continuation, warnings: warnings,
		toolIndex: map[int]int{}, steps: map[int]*ixStepAcc{},
	}, nil
}

type ixStepAcc struct {
	step ixStep
	text strings.Builder
	args strings.Builder
	sum  strings.Builder
}

func (a *ixStepAcc) raw() jsontext.Value {
	s := a.step
	switch s.Type {
	case "model_output":
		var content []ixContent
		for _, c := range a.step.Content {
			if c.Type != "text" {
				content = append(content, c)
			}
		}
		if a.text.Len() > 0 {
			content = append([]ixContent{{Type: "text", Text: a.text.String()}}, content...)
		}
		s.Content = content
	case "function_call":
		if a.args.Len() > 0 && jsontext.Value([]byte(a.args.String())).IsValid() {
			s.Arguments = jsontext.Value(a.args.String())
		}
		if len(s.Arguments) == 0 {
			s.Arguments = jsontext.Value(`{}`)
		}
	case "thought":
		if a.sum.Len() > 0 {
			s.Summary = []ixContent{{Type: "text", Text: a.sum.String()}}
		}
	}
	b, _ := json.Marshal(s)
	return b
}

type ixStream struct {
	p            *Interactions
	resp         *http.Response
	reader       *bufio.Reader
	body         map[string]any
	background   bool
	continuation bool
	warnings     []chat.Warning
	id           string
	lastEventID  string
	lastUsage    *ixUsage
	usage        ixUsage
	citations    []Citation
	contToken    string
	hops         int
	hopBase      int
	hopMax       int
	reconnects   int
	toolIndex    map[int]int
	steps        map[int]*ixStepAcc
	order        []int
	status       string
	finished     bool
	closed       bool
}

func (s *ixStream) Close() error {
	if s.closed {
		return nil
	}
	s.closed = true
	err := s.resp.Body.Close()
	if s.background && s.id != "" {
		s.p.discard(context.Background(), s.id, !s.finished)
	}
	return err
}

// Next returns the next streaming chunk.
func (s *ixStream) Next(ctx context.Context) (chat.Chunk, error) {
	for {
		if err := ctx.Err(); err != nil {
			return chat.Chunk{}, err
		}
		if s.finished {
			return chat.Chunk{}, io.EOF
		}
		data, err := readSSEData(s.reader)
		if err != nil {
			if rerr := s.reconnect(ctx, err); rerr != nil {
				return chat.Chunk{}, rerr
			}
			continue
		}
		if string(data) == "[DONE]" {
			if err := s.reconnect(ctx, io.EOF); err != nil {
				return chat.Chunk{}, err
			}
			continue
		}
		var ev ixEvent
		if err := json.Unmarshal(data, &ev); err != nil {
			continue
		}
		if ev.EventID != "" {
			s.lastEventID = ev.EventID
		}
		chunk, emit, err := s.apply(ctx, ev)
		if err != nil {
			return chat.Chunk{}, err
		}
		if emit {
			chunk.Warnings, s.warnings = s.warnings, nil
			return chunk, nil
		}
	}
}

// reconnect resumes a background stream that ended before completion. A
// foreground stream cannot be resumed, so it ends with the read error.
func (s *ixStream) reconnect(ctx context.Context, cause error) error {
	if !s.background || s.id == "" || s.reconnects >= maxStreamReconnects {
		if cause == io.EOF {
			return fmt.Errorf("gemini: stream ended before interaction completed: %w", chat.ErrProviderUnavailable)
		}
		return fmt.Errorf("gemini: read stream: %w", cause)
	}
	s.reconnects++
	s.resp.Body.Close()
	q := url.Values{"stream": {"true"}}
	if s.lastEventID != "" {
		q.Set("last_event_id", s.lastEventID)
	}
	resp, err := s.p.do(ctx, http.MethodGet, "/"+url.PathEscape(s.id)+"?"+q.Encode(), nil, "text/event-stream")
	if err != nil {
		return err
	}
	s.resp, s.reader = resp, bufio.NewReader(resp.Body)
	return nil
}

func (s *ixStream) apply(ctx context.Context, ev ixEvent) (chat.Chunk, bool, error) {
	if ev.Usage != nil {
		s.lastUsage = ev.Usage
	}
	if ev.ContinuationToken != "" {
		s.contToken = ev.ContinuationToken
	}
	switch ev.EventType {
	case "interaction.created":
		if ev.Interaction != nil {
			s.id, s.status = ev.Interaction.ID, ev.Interaction.Status
			if ev.Interaction.Usage != nil {
				s.lastUsage = ev.Interaction.Usage
			}
		}
	case "interaction.status_update":
		s.status = ev.Status
	case "step.start":
		if ev.Step == nil {
			return chat.Chunk{}, false, nil
		}
		key := s.hopBase + ev.Index
		s.hopMax = max(s.hopMax, ev.Index)
		acc := &ixStepAcc{step: *ev.Step}
		if _, seen := s.steps[key]; !seen {
			s.order = append(s.order, key)
		}
		s.steps[key] = acc
		if acc.step.Type == "function_call" {
			idx := len(s.toolIndex)
			s.toolIndex[key] = idx
			// Arguments on the start step may be a placeholder ("{}") that
			// arguments_delta events then replace, so they are held back and
			// sent only if no delta arrives (see complete).
			delta := chat.ToolCallDelta{Index: idx, ID: acc.step.ID, Name: acc.step.Name}
			return chat.Chunk{Role: chat.RoleAssistant, ToolCallDeltas: []chat.ToolCallDelta{delta}}, true, nil
		}
		if acc.step.Type == "thought" {
			if initSum := contentText(acc.step.Summary); initSum != "" {
				acc.sum.WriteString(initSum)
				return chat.Chunk{Role: chat.RoleAssistant, ReasoningDelta: initSum}, true, nil
			}
		}
		if acc.step.Type == "model_output" {
			if initText := contentText(acc.step.Content); initText != "" {
				acc.text.WriteString(initText)
				return chat.Chunk{Role: chat.RoleAssistant, Delta: initText}, true, nil
			}
		}
	case "step.delta":
		return s.applyDelta(s.hopBase+ev.Index, ev)
	case "step.stop":
		return chat.Chunk{}, false, nil
	case "interaction.completed":
		return s.complete(ctx, ev.Interaction)
	case "error":
		msg := "stream error"
		var code string
		if ev.Error != nil {
			msg = ev.Error.Message
			code = ev.Error.Code
		}
		lower := strings.ToLower(code + " " + msg)
		if strings.Contains(lower, "resource_exhausted") || strings.Contains(lower, "rate_limit") || strings.Contains(lower, "quota") || strings.Contains(lower, "too_many_requests") {
			return chat.Chunk{}, false, fmt.Errorf("gemini: %s: %w", msg, chat.ErrRateLimited)
		}
		if strings.Contains(lower, "unauthenticated") || strings.Contains(lower, "permission_denied") || strings.Contains(lower, "auth") {
			return chat.Chunk{}, false, fmt.Errorf("gemini: %s: %w", msg, chat.ErrAuthFailed)
		}
		if strings.Contains(lower, "invalid_argument") || strings.Contains(lower, "bad_request") {
			return chat.Chunk{}, false, fmt.Errorf("gemini: %s: %w", msg, chat.ErrInvalidRequest)
		}
		return chat.Chunk{}, false, fmt.Errorf("gemini: %s: %w", msg, chat.ErrProviderUnavailable)
	}
	return chat.Chunk{}, false, nil
}

func (s *ixStream) applyDelta(key int, ev ixEvent) (chat.Chunk, bool, error) {
	acc := s.steps[key]
	if acc == nil {
		return chat.Chunk{}, false, nil
	}
	var d ixDelta
	// An undecodable delta leaves Type empty and is skipped like any
	// unknown delta type the API may add.
	_ = json.Unmarshal(ev.Delta, &d)
	if d.Signature != "" {
		acc.step.Signature += d.Signature
	}
	chunk := chat.Chunk{Role: chat.RoleAssistant}
	switch d.Type {
	case "text":
		acc.text.WriteString(d.Text)
		chunk.Delta = d.Text
	case "thought_summary":
		text := d.Text
		if d.Content != nil && d.Content.Type == "text" {
			text = d.Content.Text
		}
		if text == "" {
			return chat.Chunk{}, false, nil
		}
		acc.sum.WriteString(text)
		chunk.ReasoningDelta = text
	case "text_annotation_delta":
		s.citations = append(s.citations, d.Annotations...)
		return chat.Chunk{}, false, nil
	case "thought_signature":
		return chat.Chunk{}, false, nil
	case "arguments_delta":
		acc.step.Arguments = nil
		acc.args.WriteString(d.Arguments)
		chunk.ToolCallDeltas = []chat.ToolCallDelta{{Index: s.toolIndex[key], ArgsDelta: d.Arguments}}
	case "image", "audio", "video", "document":
		// Generated media has no chat.Chunk field; keep it on the step so the
		// turn replays intact on the next request.
		if d.Data != "" {
			acc.step.Content = append(acc.step.Content, ixContent{Type: d.Type, MimeType: d.MimeType, Data: d.Data, URI: d.URI})
		}
		return chat.Chunk{}, false, nil
	default:
		return chat.Chunk{}, false, nil
	}
	return chunk, true, nil
}

func (s *ixStream) complete(ctx context.Context, ix *ixInteraction) (chat.Chunk, bool, error) {
	if ix != nil {
		if ix.Status != "" {
			s.status = ix.Status
		}
		if ix.ContinuationToken != "" {
			s.contToken = ix.ContinuationToken
		}
		if err := statusError(s.status, ix.Errors); err != nil {
			return chat.Chunk{}, false, err
		}
		s.usage.add(ix.Usage)
	}
	if s.status == "requires_continuation" && s.continuation && s.contToken != "" && s.hops < maxContinuationHops {
		if err := s.nextHop(ctx); err != nil {
			return chat.Chunk{}, false, err
		}
		return chat.Chunk{}, false, nil
	}
	s.finished = true
	chunk := chat.Chunk{Role: chat.RoleAssistant, Done: true}
	if s.usage.TotalTokens > 0 {
		usage := s.usage.toUsage()
		chunk.Usage = &usage
	} else if s.lastUsage != nil {
		usage := s.lastUsage.toUsage()
		chunk.Usage = &usage
	}
	chunk.FinishReason = finishReason(s.status, len(s.toolIndex) > 0)
	replay := make([]jsontext.Value, 0, len(s.order))
	for _, idx := range s.order {
		acc := s.steps[idx]
		if acc.step.Type == "function_call" && acc.args.Len() == 0 && len(acc.step.Arguments) > 0 {
			acc.args.Write(acc.step.Arguments)
			chunk.ToolCallDeltas = append(chunk.ToolCallDeltas, chat.ToolCallDelta{Index: s.toolIndex[idx], ArgsDelta: string(acc.step.Arguments)})
		}
		replay = append(replay, acc.raw())
	}
	meta := map[string]any{}
	if len(replay) > 0 {
		meta["gemini"] = interactionsMessageOptions{InteractionSteps: replay}
	}
	if len(s.citations) > 0 {
		meta[citationsKey] = s.citations
	}
	if len(meta) > 0 {
		chunk.ProviderMetadata = meta
	}
	return chunk, true, nil
}

// nextHop opens the next foreground long-decode hop, resending the original
// model, tools and config with the previous interaction ID and its token.
// Step indices restart at 0 per hop, so hopBase offsets them into one order.
func (s *ixStream) nextHop(ctx context.Context) error {
	s.hops++
	s.hopBase += s.hopMax + 1
	s.hopMax = 0
	body := map[string]any{"previous_interaction_id": s.id, "continuation_token": s.contToken, "stream": true}
	for _, key := range []string{"model", "agent", "system_instruction", "tools", "generation_config", "store"} {
		if v, ok := s.body[key]; ok {
			body[key] = v
		}
	}
	s.contToken = ""
	s.resp.Body.Close()
	resp, err := s.p.do(ctx, http.MethodPost, "", body, "text/event-stream")
	if err != nil {
		return err
	}
	s.resp, s.reader = resp, bufio.NewReader(resp.Body)
	return nil
}
