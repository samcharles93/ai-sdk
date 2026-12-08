package openai

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/samcharles93/ai-sdk/chat"
	errx "github.com/samcharles93/ai-sdk/error"
)

func TestNew_RequiresAPIKey(t *testing.T) {
	if _, err := New(Config{}); err == nil {
		t.Fatal("expected error when APIKey is empty")
	}
	if _, err := New(Config{APIKey: "k"}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestNew_UsesConfiguredHTTPClient(t *testing.T) {
	client := &http.Client{}
	p, err := New(Config{APIKey: "k", HTTPClient: client})
	if err != nil {
		t.Fatal(err)
	}
	if p.client != client {
		t.Fatal("provider did not retain configured HTTP client")
	}
}

func TestNormaliseBaseURL(t *testing.T) {
	cases := map[string]string{
		// Host-only URLs get the conventional /v1 appended.
		"https://api.openai.com":  "https://api.openai.com/v1",
		"https://api.openai.com/": "https://api.openai.com/v1",
		"http://localhost:11434":  "http://localhost:11434/v1",
		// URLs that already carry a path are taken as the complete base.
		"https://api.deepseek.com/v1":                             "https://api.deepseek.com/v1",
		"https://openrouter.ai/api/v1":                            "https://openrouter.ai/api/v1",
		"https://api.groq.com/openai/v1":                          "https://api.groq.com/openai/v1",
		"https://generativelanguage.googleapis.com/v1beta/openai": "https://generativelanguage.googleapis.com/v1beta/openai",
		// Trailing slashes are trimmed before the decision.
		"https://api.deepseek.com/v1/": "https://api.deepseek.com/v1",
	}
	for in, want := range cases {
		if got := normaliseBaseURL(in); got != want {
			t.Errorf("normaliseBaseURL(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestChat_NonStreaming(t *testing.T) {
	var gotPath, gotAuth, gotCT string
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		gotCT = r.Header.Get("Content-Type")
		_ = json.UnmarshalRead(r.Body, &gotBody)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{
			"id":"resp-1",
			"model":"gpt-5.4",
			"choices":[{"index":0,"message":{"role":"assistant","content":"hi there"},"finish_reason":"stop"}],
			"usage":{"prompt_tokens":7,"completion_tokens":3,"total_tokens":10}
		}`)
	}))
	defer srv.Close()

	p, err := New(Config{APIKey: "secret", BaseURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	resp, err := p.Chat(context.Background(), chat.Request{
		Model:       "gpt-5.4",
		Messages:    []chat.Message{{Role: chat.RoleUser, Content: "hello"}},
		Temperature: 0.5,
		MaxTokens:   64,
	})
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if gotPath != "/v1/chat/completions" {
		t.Errorf("path: %s", gotPath)
	}
	if gotAuth != "Bearer secret" {
		t.Errorf("auth: %s", gotAuth)
	}
	if !strings.HasPrefix(gotCT, "application/json") {
		t.Errorf("content-type: %s", gotCT)
	}
	if gotBody["stream"] != false {
		t.Errorf("stream: %v", gotBody["stream"])
	}
	if gotBody["model"] != "gpt-5.4" {
		t.Errorf("model: %v", gotBody["model"])
	}
	if _, ok := gotBody["temperature"]; !ok {
		t.Errorf("expected temperature in body")
	}
	if resp.ID != "resp-1" || resp.Model != "gpt-5.4" {
		t.Errorf("resp meta: %+v", resp)
	}
	if resp.Content != "hi there" || resp.FinishReason != "stop" || resp.Role != chat.RoleAssistant {
		t.Errorf("resp body: %+v", resp)
	}
	if resp.Usage.TotalTokens != 10 {
		t.Errorf("usage: %+v", resp.Usage)
	}
}

func TestChat_ToolCalls(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{
			"id":"resp-tc",
			"model":"gpt-5.4",
			"choices":[{
				"index":0,
				"message":{
					"role":"assistant",
					"content":null,
					"tool_calls":[
						{"id":"call_abc","type":"function","function":{"name":"get_weather","arguments":"{\"city\":\"Paris\"}"}}
					]
				},
				"finish_reason":"tool_calls"
			}],
			"usage":{"prompt_tokens":50,"completion_tokens":15,"total_tokens":65}
		}`)
	}))
	defer srv.Close()

	p, err := New(Config{APIKey: "k", BaseURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	resp, err := p.Chat(context.Background(), chat.Request{
		Model:    "gpt-5.4",
		Messages: []chat.Message{{Role: chat.RoleUser, Content: "What's the weather in Paris?"}},
		Tools: []chat.Tool{{
			Name:        "get_weather",
			Description: "Get weather",
			Parameters:  jsontext.Value(`{"type":"object"}`),
		}},
	})
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if len(resp.ToolCalls) != 1 {
		t.Fatalf("expected 1 tool call, got %d", len(resp.ToolCalls))
	}
	tc := resp.ToolCalls[0]
	if tc.ID != "call_abc" {
		t.Errorf("tool call id: %s", tc.ID)
	}
	if tc.Name != "get_weather" {
		t.Errorf("tool call name: %s", tc.Name)
	}
	if tc.Arguments != `{"city":"Paris"}` {
		t.Errorf("tool call arguments: %s", tc.Arguments)
	}
	if resp.FinishReason != "tool_calls" {
		t.Errorf("finish_reason: %s", resp.FinishReason)
	}
}

func TestChatStream_SSE(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.UnmarshalRead(r.Body, &body)
		if body["stream"] != true {
			t.Errorf("stream flag missing: %v", body["stream"])
		}
		so, _ := body["stream_options"].(map[string]any)
		if so == nil || so["include_usage"] != true {
			t.Errorf("stream_options.include_usage missing: %v", body["stream_options"])
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fl, _ := w.(http.Flusher)
		writes := []string{
			`data: {"id":"s1","model":"gpt-5.4","choices":[{"index":0,"delta":{"role":"assistant","content":"He"}}]}` + "\n\n",
			`data: {"id":"s1","model":"gpt-5.4","choices":[{"index":0,"delta":{"content":"llo"}}]}` + "\n\n",
			`: keepalive` + "\n\n",
			`data: {"id":"s1","model":"gpt-5.4","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}` + "\n\n",
			`data: {"id":"s1","model":"gpt-5.4","choices":[],"usage":{"prompt_tokens":4,"completion_tokens":2,"total_tokens":6}}` + "\n\n",
			`data: [DONE]` + "\n\n",
		}
		for _, s := range writes {
			_, _ = io.WriteString(w, s)
			if fl != nil {
				fl.Flush()
			}
		}
	}))
	defer srv.Close()

	p, err := New(Config{APIKey: "k", BaseURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	st, err := p.ChatStream(context.Background(), chat.Request{
		Model:    "gpt-5.4",
		Messages: []chat.Message{{Role: chat.RoleUser, Content: "hi"}},
	})
	if err != nil {
		t.Fatalf("ChatStream: %v", err)
	}
	defer st.Close()

	var deltas []string
	var doneChunk *chat.Chunk
	ctx := context.Background()
	for {
		c, err := st.Next(ctx)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("Next: %v", err)
		}
		if c.Done {
			cc := c
			doneChunk = &cc
		} else {
			deltas = append(deltas, c.Delta)
		}
		if c.Done {
			c2, err2 := st.Next(ctx)
			if !errors.Is(err2, io.EOF) {
				t.Fatalf("expected EOF after Done, got chunk=%+v err=%v", c2, err2)
			}
			break
		}
	}
	got := strings.Join(deltas, "")
	if got != "Hello" {
		t.Errorf("deltas concat = %q, want %q", got, "Hello")
	}
	if doneChunk == nil {
		t.Fatal("never saw a Done=true chunk")
	}
	if doneChunk.FinishReason != "stop" {
		t.Errorf("finish_reason = %q", doneChunk.FinishReason)
	}
	if doneChunk.Usage == nil || doneChunk.Usage.TotalTokens != 6 {
		t.Errorf("usage on done chunk: %+v", doneChunk.Usage)
	}
}

func TestChatStream_ToolCalls(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fl, _ := w.(http.Flusher)
		writes := []string{
			`data: {"id":"s2","model":"gpt-5.4","choices":[{"index":0,"delta":{"role":"assistant","content":null,"tool_calls":[{"index":0,"id":"call_xyz","type":"function","function":{"name":"get_weather","arguments":""}}]}}]}` + "\n\n",
			`data: {"id":"s2","model":"gpt-5.4","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"city\":\"Tokyo\"}"}}]}}]}` + "\n\n",
			`data: {"id":"s2","model":"gpt-5.4","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}` + "\n\n",
			`data: {"id":"s2","model":"gpt-5.4","choices":[],"usage":{"prompt_tokens":50,"completion_tokens":20,"total_tokens":70}}` + "\n\n",
			`data: [DONE]` + "\n\n",
		}
		for _, s := range writes {
			_, _ = io.WriteString(w, s)
			if fl != nil {
				fl.Flush()
			}
		}
	}))
	defer srv.Close()

	p, err := New(Config{APIKey: "k", BaseURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	st, err := p.ChatStream(context.Background(), chat.Request{
		Model:    "gpt-5.4",
		Messages: []chat.Message{{Role: chat.RoleUser, Content: "Weather in Tokyo?"}},
		Tools: []chat.Tool{{
			Name:        "get_weather",
			Description: "Get weather",
			Parameters:  jsontext.Value(`{"type":"object"}`),
		}},
	})
	if err != nil {
		t.Fatalf("ChatStream: %v", err)
	}
	defer st.Close()

	ctx := context.Background()
	var toolCallDeltas []chat.ToolCallDelta
	for {
		c, err := st.Next(ctx)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("Next: %v", err)
		}
		toolCallDeltas = append(toolCallDeltas, c.ToolCallDeltas...)
		if c.Done {
			c2, err2 := st.Next(ctx)
			if !errors.Is(err2, io.EOF) {
				t.Fatalf("expected EOF after Done, got chunk=%+v err=%v", c2, err2)
			}
			break
		}
	}
	if len(toolCallDeltas) == 0 {
		t.Fatal("expected tool call deltas")
	}
	// First delta should have name, second should have args
	first := toolCallDeltas[0]
	if first.Name != "get_weather" {
		t.Errorf("first delta name: %q", first.Name)
	}
	if first.ID != "call_xyz" {
		t.Errorf("first delta id: %q", first.ID)
	}
	// Reconstruct arguments
	var argsBuilder strings.Builder
	for _, d := range toolCallDeltas {
		argsBuilder.WriteString(d.ArgsDelta)
	}
	got := argsBuilder.String()
	want := `{"city":"Tokyo"}`
	if got != want {
		t.Errorf("reconstructed args = %q, want %q", got, want)
	}
}

func TestChat_AuthError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"error":"invalid api key"}`)
	}))
	defer srv.Close()
	p, _ := New(Config{APIKey: "k", BaseURL: srv.URL})
	_, err := p.Chat(context.Background(), chat.Request{
		Model:    "gpt-5.4",
		Messages: []chat.Message{{Role: chat.RoleUser, Content: "x"}},
	})
	if !errors.Is(err, chat.ErrAuthFailed) {
		t.Fatalf("expected ErrAuthFailed, got %v", err)
	}
}

func TestChat_RateLimit(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"error":"slow down"}`)
	}))
	defer srv.Close()
	p, _ := New(Config{APIKey: "k", BaseURL: srv.URL})
	_, err := p.Chat(context.Background(), chat.Request{
		Model:    "gpt-5.4",
		Messages: []chat.Message{{Role: chat.RoleUser, Content: "x"}},
	})
	if !errors.Is(err, chat.ErrRateLimited) {
		t.Fatalf("expected ErrRateLimited, got %v", err)
	}
}

func TestChat_RateLimit_TypedProviderError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "7")
		w.Header().Set("X-Request-Id", "req-openai-123")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"error":"slow down"}`)
	}))
	defer srv.Close()
	p, _ := New(Config{APIKey: "k", BaseURL: srv.URL})
	_, err := p.Chat(context.Background(), chat.Request{
		Model:    "gpt-5.4",
		Messages: []chat.Message{{Role: chat.RoleUser, Content: "x"}},
	})

	var perr *errx.ProviderError
	if !errors.As(err, &perr) {
		t.Fatalf("expected *errx.ProviderError, got %T: %v", err, err)
	}
	if perr.Provider != "openai" {
		t.Errorf("Provider = %q, want openai", perr.Provider)
	}
	if perr.StatusCode != http.StatusTooManyRequests {
		t.Errorf("StatusCode = %d, want %d", perr.StatusCode, http.StatusTooManyRequests)
	}
	if perr.RequestID != "req-openai-123" {
		t.Errorf("RequestID = %q, want req-openai-123", perr.RequestID)
	}
	if perr.RetryAfter != 7*time.Second {
		t.Errorf("RetryAfter = %v, want 7s", perr.RetryAfter)
	}
	if !perr.Retryable {
		t.Error("Retryable = false, want true for 429")
	}
}

func TestChat_AuthError_TypedProviderErrorNotRetryable(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"error":"invalid api key"}`)
	}))
	defer srv.Close()
	p, _ := New(Config{APIKey: "k", BaseURL: srv.URL})
	_, err := p.Chat(context.Background(), chat.Request{
		Model:    "gpt-5.4",
		Messages: []chat.Message{{Role: chat.RoleUser, Content: "x"}},
	})

	var perr *errx.ProviderError
	if !errors.As(err, &perr) {
		t.Fatalf("expected *errx.ProviderError, got %T: %v", err, err)
	}
	if perr.Retryable {
		t.Error("Retryable = true, want false for 401")
	}
}

func TestChat_EmptyModel(t *testing.T) {
	p, _ := New(Config{APIKey: "k", BaseURL: "http://example.invalid"})
	_, err := p.Chat(context.Background(), chat.Request{
		Messages: []chat.Message{{Role: chat.RoleUser, Content: "x"}},
	})
	if !errors.Is(err, chat.ErrInvalidRequest) {
		t.Fatalf("expected ErrInvalidRequest, got %v", err)
	}
}

func TestChat_EmptyMessages(t *testing.T) {
	p, _ := New(Config{APIKey: "k", BaseURL: "http://example.invalid"})
	_, err := p.Chat(context.Background(), chat.Request{
		Model: "gpt-5.4",
	})
	if !errors.Is(err, chat.ErrInvalidRequest) {
		t.Fatalf("expected ErrInvalidRequest, got %v", err)
	}
}

// TestChat_ReasoningEffortWithTools_UsesResponsesReasoningShape covers a
// regression: tools + a non-"none" reasoning_effort routes the request to
// the /responses endpoint, which rejects the flat Chat Completions
// "reasoning_effort" field and requires it nested as reasoning.effort.
func TestChat_ReasoningEffortWithTools_UsesResponsesReasoningShape(t *testing.T) {
	var gotPath string
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		_ = json.UnmarshalRead(r.Body, &gotBody)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{
			"id":"resp-1",
			"model":"gpt-5.4",
			"output":[{"type":"message","content":[{"type":"output_text","text":"ok"}]}],
			"usage":{"input_tokens":10,"output_tokens":2,"total_tokens":12}
		}`)
	}))
	defer srv.Close()

	p, err := New(Config{APIKey: "k", BaseURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	_, err = p.Chat(context.Background(), chat.Request{
		Model:    "gpt-5.4",
		Messages: []chat.Message{{Role: chat.RoleUser, Content: "hi"}},
		Tools: []chat.Tool{{
			Name:        "get_weather",
			Description: "Get weather",
			Parameters:  jsontext.Value(`{"type":"object"}`),
		}},
		ToolChoice: &chat.ToolChoice{Type: chat.ToolChoiceTool, Name: "get_weather"},
		ProviderOptions: map[string]any{
			"openai": openaiProviderOptions{ReasoningEffort: "medium"},
		},
	})
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if !strings.HasSuffix(gotPath, "/responses") {
		t.Fatalf("path = %q, want suffix /responses", gotPath)
	}
	if _, ok := gotBody["reasoning_effort"]; ok {
		t.Errorf("body still has flat reasoning_effort: %v", gotBody["reasoning_effort"])
	}
	reasoning, ok := gotBody["reasoning"].(map[string]any)
	if !ok {
		t.Fatalf("body missing nested reasoning object: %v", gotBody)
	}
	if reasoning["effort"] != "medium" {
		t.Errorf("reasoning.effort = %v, want %q", reasoning["effort"], "medium")
	}

	// The Responses API flattens tool/tool_choice: no nested "function" key.
	tools, ok := gotBody["tools"].([]any)
	if !ok || len(tools) != 1 {
		t.Fatalf("tools = %v", gotBody["tools"])
	}
	tool, _ := tools[0].(map[string]any)
	if _, hasNested := tool["function"]; hasNested {
		t.Errorf("tools[0] still has nested function key: %v", tool)
	}
	if tool["name"] != "get_weather" {
		t.Errorf("tools[0].name = %v, want get_weather", tool["name"])
	}
	toolChoice, _ := gotBody["tool_choice"].(map[string]any)
	if _, hasNested := toolChoice["function"]; hasNested {
		t.Errorf("tool_choice still has nested function key: %v", toolChoice)
	}
	if toolChoice["name"] != "get_weather" {
		t.Errorf("tool_choice.name = %v, want get_weather", toolChoice["name"])
	}
}

// TestChat_ResponsesAPI_TopLevelFunctionCall covers a regression: the
// Responses API returns a tool call as its own top-level output item
// (type: "function_call") with call_id/name/arguments set directly on the
// item, not nested inside a "message" item's content blocks.
func TestChat_ResponsesAPI_TopLevelFunctionCall(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{
			"id":"resp-2",
			"model":"gpt-5.4",
			"output":[
				{"type":"reasoning","summary":"thinking"},
				{"type":"function_call","call_id":"call_xyz","name":"get_weather","arguments":"{\"city\":\"Paris\"}"}
			],
			"usage":{"input_tokens":10,"output_tokens":5,"total_tokens":15}
		}`)
	}))
	defer srv.Close()

	p, err := New(Config{APIKey: "k", BaseURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	resp, err := p.Chat(context.Background(), chat.Request{
		Model:    "gpt-5.4",
		Messages: []chat.Message{{Role: chat.RoleUser, Content: "hi"}},
		Tools: []chat.Tool{{
			Name:        "get_weather",
			Description: "Get weather",
			Parameters:  jsontext.Value(`{"type":"object"}`),
		}},
		ProviderOptions: map[string]any{
			"openai": openaiProviderOptions{ReasoningEffort: "low"},
		},
	})
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if len(resp.ToolCalls) != 1 {
		t.Fatalf("expected 1 tool call, got %d: %+v", len(resp.ToolCalls), resp.ToolCalls)
	}
	tc := resp.ToolCalls[0]
	if tc.ID != "call_xyz" || tc.Name != "get_weather" || tc.Arguments != `{"city":"Paris"}` {
		t.Errorf("tool call = %+v", tc)
	}
	if resp.FinishReason != "tool_calls" {
		t.Errorf("finish_reason = %q, want tool_calls", resp.FinishReason)
	}
}

func TestResponsesDecodeReasoningSummaryBlocks(t *testing.T) {
	response, err := (responsesAPI{}).decodeResponse(strings.NewReader(`{
		"id":"resp-summary",
		"model":"gpt-5.4",
		"output":[{"type":"reasoning","summary":[
			{"type":"summary_text","text":"first "},
			{"type":"summary_text","text":"second"}
		]}],
		"usage":{"input_tokens":4,"output_tokens":2,"total_tokens":6}
	}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(response.Parts) != 1 {
		t.Fatalf("parts = %#v", response.Parts)
	}
	reasoning, ok := response.Parts[0].(chat.ReasoningPart)
	if !ok || reasoning.Text != "first second" {
		t.Fatalf("reasoning = %#v", response.Parts[0])
	}
}

func TestResponsesOutputItemsRoundTripForToolContinuation(t *testing.T) {
	response, err := (responsesAPI{}).decodeResponse(strings.NewReader(`{
		"id":"resp-replay",
		"model":"gpt-5.6-terra",
		"output":[
			{
				"id":"rs_123",
				"type":"reasoning",
				"encrypted_content":"opaque",
				"summary":[],
				"phase":"analysis"
			},
			{
				"id":"fc_123",
				"type":"function_call",
				"call_id":"call_123",
				"name":"run_shell",
				"arguments":"{\"command\":\"pwd\"}",
				"phase":"analysis"
			}
		],
		"usage":{"input_tokens":4,"output_tokens":2,"total_tokens":6}
	}`), nil)
	if err != nil {
		t.Fatal(err)
	}

	body, _, err := (responsesAPI{}).buildBody(chat.Request{
		Model: "gpt-5.6-terra",
		Messages: []chat.Message{
			{Role: chat.RoleUser, Content: "inspect"},
			{
				Role:            chat.RoleAssistant,
				ToolCalls:       response.ToolCalls,
				ProviderOptions: response.ProviderMetadata,
			},
			{Role: chat.RoleTool, ToolCallID: "call_123", Content: "ok"},
		},
		Tools: []chat.Tool{{Name: "run_shell", Parameters: jsontext.Value(`{"type":"object"}`)}},
	}, false)
	if err != nil {
		t.Fatal(err)
	}

	input, ok := body["input"].([]map[string]any)
	if !ok || len(input) != 4 {
		t.Fatalf("input = %#v", body["input"])
	}
	if input[1]["type"] != "reasoning" || input[1]["encrypted_content"] != "opaque" || input[1]["phase"] != "analysis" {
		t.Fatalf("reasoning item = %#v", input[1])
	}
	if input[2]["type"] != "function_call" || input[2]["id"] != "fc_123" || input[2]["call_id"] != "call_123" {
		t.Fatalf("function call item = %#v", input[2])
	}
	if input[3]["type"] != "function_call_output" || input[3]["call_id"] != "call_123" {
		t.Fatalf("function output item = %#v", input[3])
	}
}

func TestParseResponsesCompletedPreservesOutputForReplay(t *testing.T) {
	chunk, ok, err := (responsesAPI{}).parseStreamEvent([]byte(`{
		"type":"response.completed",
		"response":{
			"output":[
				{"id":"rs_123","type":"reasoning","encrypted_content":"opaque","summary":[]},
				{"id":"fc_123","type":"function_call","call_id":"call_123","name":"run_shell","arguments":"{}"}
			],
			"usage":{"input_tokens":4,"output_tokens":2,"total_tokens":6}
		}
	}`))
	if err != nil {
		t.Fatal(err)
	}
	if !ok || !chunk.Done {
		t.Fatalf("chunk = %#v, ok = %v", chunk, ok)
	}
	openaiMetadata, ok := chunk.ProviderMetadata["openai"].(openaiMessageOptions)
	if !ok {
		t.Fatalf("openai metadata = %#v", chunk.ProviderMetadata["openai"])
	}
	if len(openaiMetadata.ResponseOutput) != 2 {
		t.Fatalf("response output = %#v", openaiMetadata.ResponseOutput)
	}
}

func TestParseResponsesSSEChunkBackfillsFunctionNameWhenArgumentsDone(t *testing.T) {
	chunk, ok, err := (responsesAPI{}).parseStreamEvent([]byte(`{
		"type":"response.function_call_arguments.done",
		"output_index":0,
		"item_id":"fc_123",
		"name":"spawn_agent",
		"arguments":"{\"task_name\":\"investigate\"}"
	}`))
	if err != nil {
		t.Fatal(err)
	}
	if !ok || len(chunk.ToolCallDeltas) != 1 {
		t.Fatalf("chunk = %#v, ok = %v", chunk, ok)
	}
	delta := chunk.ToolCallDeltas[0]
	if delta.ID != "fc_123" || delta.Name != "spawn_agent" || delta.Index != 0 {
		t.Fatalf("delta = %#v", delta)
	}
	if delta.ArgsDelta != "" {
		t.Fatalf("ArgsDelta = %q, want empty to avoid duplicating streamed arguments", delta.ArgsDelta)
	}
}

func TestParseResponsesSSEChunkReadsNestedOutputItem(t *testing.T) {
	chunk, ok, err := (responsesAPI{}).parseStreamEvent([]byte(`{
		"type":"response.output_item.added",
		"output_index":1,
		"item":{"id":"fc_item","call_id":"call_native","name":"read","type":"function_call"}
	}`))
	if err != nil {
		t.Fatal(err)
	}
	if !ok || len(chunk.ToolCallDeltas) != 1 {
		t.Fatalf("chunk = %#v, ok = %v", chunk, ok)
	}
	delta := chunk.ToolCallDeltas[0]
	if delta.ID != "call_native" || delta.Name != "read" || delta.Index != 1 {
		t.Fatalf("delta = %#v", delta)
	}
}

func TestChatCompletionsFinishChunkPreservesDelta(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"final\"},\"finish_reason\":\"stop\"}]}\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer server.Close()

	provider, err := New(Config{APIKey: "k", BaseURL: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	stream, err := provider.ChatStream(context.Background(), chat.Request{
		Model: "gpt-4o", Messages: []chat.Message{{Role: chat.RoleUser, Content: "hi"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()

	payload, err := stream.Next(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if payload.Delta != "final" || payload.Done {
		t.Fatalf("payload = %#v", payload)
	}
	terminal, err := stream.Next(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !terminal.Done || terminal.FinishReason != "stop" || terminal.Delta != "" {
		t.Fatalf("terminal = %#v", terminal)
	}
}

func TestResponsesBuildBodyUsesNativeToolHistoryItems(t *testing.T) {
	body, _, err := (responsesAPI{}).buildBody(chat.Request{
		Model: "gpt-5.4",
		Messages: []chat.Message{
			{Role: chat.RoleUser, Content: "inspect this"},
			{Role: chat.RoleAssistant, ToolCalls: []chat.ToolCall{{
				ID: "fc_123", Name: "read", Arguments: `{"path":"README.md"}`,
			}}},
			{Role: chat.RoleTool, ToolCallID: "fc_123", Parts: chat.Parts{chat.TextPart{Text: "contents"}}},
		},
		Tools:      []chat.Tool{{Name: "read", Parameters: jsontext.Value(`{"type":"object"}`)}},
		ToolChoice: &chat.ToolChoice{Type: chat.ToolChoiceTool, Name: "read"},
		ProviderOptions: map[string]any{
			"openai": openaiProviderOptions{ReasoningEffort: "medium", ReasoningSummary: "auto"},
		},
	}, true)
	if err != nil {
		t.Fatal(err)
	}
	if _, exists := body["messages"]; exists {
		t.Fatal("Responses body must not contain Chat Completions messages")
	}
	input, ok := body["input"].([]map[string]any)
	if !ok || len(input) != 3 {
		t.Fatalf("input = %#v", body["input"])
	}
	if input[1]["type"] != "function_call" || input[1]["call_id"] != "fc_123" || input[1]["name"] != "read" {
		t.Fatalf("function call item = %#v", input[1])
	}
	if input[2]["type"] != "function_call_output" || input[2]["call_id"] != "fc_123" {
		t.Fatalf("function output item = %#v", input[2])
	}
	if input[2]["output"] != "contents" {
		t.Fatalf("function output text = %#v", input[2]["output"])
	}
	tools, ok := body["tools"].([]map[string]any)
	if !ok || len(tools) != 1 || tools[0]["name"] != "read" {
		t.Fatalf("tools = %#v", body["tools"])
	}
	if _, nested := tools[0]["function"]; nested {
		t.Fatalf("Responses tool uses Chat Completions nesting: %#v", tools[0])
	}
	choice, ok := body["tool_choice"].(map[string]any)
	if !ok || choice["name"] != "read" {
		t.Fatalf("tool_choice = %#v", body["tool_choice"])
	}
	reasoning, ok := body["reasoning"].(map[string]any)
	if !ok || reasoning["effort"] != "medium" || reasoning["summary"] != "auto" {
		t.Fatalf("reasoning = %#v", body["reasoning"])
	}
}

func TestResponsesAssistantHistoryUsesOutputText(t *testing.T) {
	content, warnings := buildResponsesContent(chat.Message{
		Role: chat.RoleAssistant, Content: "prior answer",
	})
	if len(warnings) != 0 {
		t.Fatalf("warnings = %#v", warnings)
	}
	if len(content) != 1 || content[0]["type"] != "output_text" || content[0]["text"] != "prior answer" {
		t.Fatalf("content = %#v", content)
	}
}

func TestSelectWireAPI(t *testing.T) {
	tests := []struct {
		name       string
		model      string
		effort     string
		withTools  bool
		compatible bool
		responses  bool
	}{
		{name: "compatible provider never uses responses", model: "gpt-5.5", effort: "medium", withTools: true, compatible: true},
		{name: "gpt 5.4 keeps legacy default", model: "gpt-5.4", withTools: true},
		{name: "gpt 5.5 default", model: "gpt-5.5", withTools: true, responses: true},
		{name: "gpt 5.6 alias default", model: "gpt-5.6", withTools: true, responses: true},
		{name: "gpt 5.6 sol default", model: "gpt-5.6-sol", withTools: true, responses: true},
		{name: "gpt 5.6 terra default", model: "gpt-5.6-terra", withTools: true, responses: true},
		{name: "gpt 5.6 luna default", model: "gpt-5.6-luna", withTools: true, responses: true},
		{name: "dated gpt 5.6 model default", model: "gpt-5.6-terra-2026-07-27", withTools: true, responses: true},
		{name: "gpt 6 luna default", model: "gpt-6-luna", withTools: true, responses: true},
		{name: "gpt 6.1 default", model: "gpt-6.1", withTools: true, responses: true},
		{name: "gpt 4o keeps legacy default", model: "gpt-4o", withTools: true},
		{name: "explicit reasoning", model: "gpt-5.4", effort: "medium", withTools: true, responses: true},
		{name: "explicit none stays chat completions", model: "gpt-5.6-terra", effort: "none", withTools: true},
		{name: "no tools stays chat completions", model: "gpt-5.6-terra"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			request := chat.Request{Model: tt.model}
			if tt.withTools {
				request.Tools = []chat.Tool{{Name: "read"}}
			}
			if tt.effort != "" {
				request.ProviderOptions = map[string]any{
					"openai": openaiProviderOptions{ReasoningEffort: tt.effort},
				}
			}
			_, gotResponses := (&Provider{compatible: tt.compatible}).selectWireAPI(request).(responsesAPI)
			if gotResponses != tt.responses {
				t.Fatalf("selectWireAPI(%q, effort %q, tools %v) responses = %v, want %v",
					tt.model, tt.effort, tt.withTools, gotResponses, tt.responses)
			}
		})
	}
}

// TestChat_ResponsesAPI_RenamesAndDropsUnsupportedFields covers a
// regression: the Responses API renames max_tokens to max_output_tokens,
// and rejects stop/temperature/top_p outright on reasoning-effort requests
// (reasoning models use fixed sampling), so all three must be dropped
// rather than passed through unchanged from Chat Completions.
func TestChat_ResponsesAPI_RenamesAndDropsUnsupportedFields(t *testing.T) {
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.UnmarshalRead(r.Body, &gotBody)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{
			"id":"resp-3",
			"model":"gpt-5.4",
			"output":[{"type":"message","content":[{"type":"output_text","text":"ok"}]}],
			"usage":{"input_tokens":10,"output_tokens":2,"total_tokens":12}
		}`)
	}))
	defer srv.Close()

	p, err := New(Config{APIKey: "k", BaseURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	_, err = p.Chat(context.Background(), chat.Request{
		Model:       "gpt-5.4",
		Messages:    []chat.Message{{Role: chat.RoleUser, Content: "hi"}},
		Temperature: 0.7,
		TopP:        0.9,
		MaxTokens:   64,
		Stop:        []string{"###"},
		Tools: []chat.Tool{{
			Name:        "get_weather",
			Description: "Get weather",
			Parameters:  jsontext.Value(`{"type":"object"}`),
		}},
		ProviderOptions: map[string]any{
			"openai": openaiProviderOptions{ReasoningEffort: "low"},
		},
	})
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	for _, unsupported := range []string{"stop", "temperature", "top_p", "max_tokens"} {
		if v, ok := gotBody[unsupported]; ok {
			t.Errorf("body still has %s: %v", unsupported, v)
		}
	}
	if gotBody["max_output_tokens"] != float64(64) {
		t.Errorf("max_output_tokens = %v, want 64", gotBody["max_output_tokens"])
	}
}

// TestChat_CachedTokens_ChatCompletions covers parsing
// prompt_tokens_details.cached_tokens from the Chat Completions API.
func TestChat_CachedTokens_ChatCompletions(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{
			"id":"resp-cached",
			"model":"gpt-5.4",
			"choices":[{"index":0,"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}],
			"usage":{"prompt_tokens":2000,"completion_tokens":10,"total_tokens":2010,"prompt_tokens_details":{"cached_tokens":1920}}
		}`)
	}))
	defer srv.Close()

	p, err := New(Config{APIKey: "k", BaseURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	resp, err := p.Chat(context.Background(), chat.Request{
		Model:    "gpt-5.4",
		Messages: []chat.Message{{Role: chat.RoleUser, Content: "hi"}},
	})
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if resp.Usage.CachedTokens != 1920 {
		t.Errorf("CachedTokens = %d, want 1920", resp.Usage.CachedTokens)
	}
	if resp.Usage.PromptTokens != 2000 {
		t.Errorf("PromptTokens = %d, want 2000", resp.Usage.PromptTokens)
	}
}

// TestChat_CachedTokens_ChatCompletions_DeepSeekFallback covers DeepSeek's
// prompt_cache_hit_tokens, which that API reports instead of OpenAI's nested
// prompt_tokens_details shape.
func TestChat_CachedTokens_ChatCompletions_DeepSeekFallback(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{
			"id":"ds-cached",
			"model":"deepseek-chat",
			"choices":[{"index":0,"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}],
			"usage":{"prompt_tokens":1000,"completion_tokens":10,"total_tokens":1010,"prompt_cache_hit_tokens":768}
		}`)
	}))
	defer srv.Close()

	p, err := New(Config{APIKey: "k", BaseURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	resp, err := p.Chat(context.Background(), chat.Request{
		Model:    "deepseek-chat",
		Messages: []chat.Message{{Role: chat.RoleUser, Content: "hi"}},
	})
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if resp.Usage.CachedTokens != 768 {
		t.Errorf("CachedTokens = %d, want 768", resp.Usage.CachedTokens)
	}
}

// TestChatCompletions_ModelInfoParameters covers the Chat Completions body
// shaping driven by the resolved model flags: against OpenAI's own API a
// reasoning model takes max_completion_tokens and a model that rejects
// temperature does not get it, while a classic/unknown model keeps max_tokens
// and temperature. An OpenAI-compatible endpoint ignores those flags: it keeps
// max_tokens and sends temperature whenever the caller set one.
func TestChatCompletions_ModelInfoParameters(t *testing.T) {
	trueValue, falseValue := true, false
	tests := []struct {
		name            string
		info            chat.ModelInfo
		compatible      bool
		wantMaxKey      string
		wantTemperature bool
	}{
		{
			name:            "classic model keeps max_tokens and temperature",
			info:            chat.ModelInfo{},
			wantMaxKey:      "max_tokens",
			wantTemperature: true,
		},
		{
			name:            "reasoning model uses max_completion_tokens and keeps temperature when supported",
			info:            chat.ModelInfo{Reasoning: true, Temperature: &trueValue},
			wantMaxKey:      "max_completion_tokens",
			wantTemperature: true,
		},
		{
			name:            "reasoning model drops temperature when unsupported",
			info:            chat.ModelInfo{Reasoning: true, Temperature: &falseValue},
			wantMaxKey:      "max_completion_tokens",
			wantTemperature: false,
		},
		{
			name:            "unknown temperature is sent",
			info:            chat.ModelInfo{Reasoning: true},
			wantMaxKey:      "max_completion_tokens",
			wantTemperature: true,
		},
		{
			name:            "compatible endpoint keeps max_tokens for a reasoning model",
			info:            chat.ModelInfo{Reasoning: true, Temperature: &trueValue},
			compatible:      true,
			wantMaxKey:      "max_tokens",
			wantTemperature: true,
		},
		{
			name:            "compatible endpoint keeps temperature when the model flags it unsupported",
			info:            chat.ModelInfo{Reasoning: true, Temperature: &falseValue},
			compatible:      true,
			wantMaxKey:      "max_tokens",
			wantTemperature: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body, _, err := (chatCompletionsAPI{compatible: tt.compatible}).buildBody(chat.Request{
				Model:       "test-model",
				Messages:    []chat.Message{{Role: chat.RoleUser, Content: "hi"}},
				MaxTokens:   64,
				Temperature: 0.7,
				ModelInfo:   tt.info,
			}, false)
			if err != nil {
				t.Fatalf("buildBody: %v", err)
			}
			if body[tt.wantMaxKey] != 64 {
				t.Errorf("%s = %v, want 64; body=%v", tt.wantMaxKey, body[tt.wantMaxKey], body)
			}
			otherKey := "max_tokens"
			if tt.wantMaxKey == "max_tokens" {
				otherKey = "max_completion_tokens"
			}
			if _, ok := body[otherKey]; ok {
				t.Errorf("body unexpectedly carries %s: %v", otherKey, body)
			}
			_, hasTemperature := body["temperature"]
			if hasTemperature != tt.wantTemperature {
				t.Errorf("temperature present = %v, want %v; body=%v", hasTemperature, tt.wantTemperature, body)
			}
		})
	}
}

// TestChat_ReasoningModelRequestParams exercises the full provider request path
// for a classic and a reasoning model and asserts the wire body. The compatible
// endpoint keeps the classic wire shape no matter what the model flags say.
func TestChat_ReasoningModelRequestParams(t *testing.T) {
	falseValue := false
	tests := []struct {
		name            string
		info            chat.ModelInfo
		compatible      bool
		wantMaxKey      string
		wantTemperature bool
	}{
		{
			name:            "classic",
			info:            chat.ModelInfo{},
			wantMaxKey:      "max_tokens",
			wantTemperature: true,
		},
		{
			name:            "reasoning",
			info:            chat.ModelInfo{Reasoning: true, Temperature: &falseValue},
			wantMaxKey:      "max_completion_tokens",
			wantTemperature: false,
		},
		{
			name:            "compatible reasoning",
			info:            chat.ModelInfo{Reasoning: true, Temperature: &falseValue},
			compatible:      true,
			wantMaxKey:      "max_tokens",
			wantTemperature: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var gotBody map[string]any
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_ = json.UnmarshalRead(r.Body, &gotBody)
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"id":"x","model":"test-model","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`)
			}))
			defer srv.Close()

			p, err := New(Config{APIKey: "k", BaseURL: srv.URL, Compatible: tt.compatible})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := p.Chat(context.Background(), chat.Request{
				Model:       "test-model",
				Messages:    []chat.Message{{Role: chat.RoleUser, Content: "hi"}},
				MaxTokens:   64,
				Temperature: 0.7,
				ModelInfo:   tt.info,
			}); err != nil {
				t.Fatalf("Chat: %v", err)
			}
			if gotBody[tt.wantMaxKey] != float64(64) {
				t.Errorf("%s = %v, want 64; body=%v", tt.wantMaxKey, gotBody[tt.wantMaxKey], gotBody)
			}
			otherKey := "max_tokens"
			if tt.wantMaxKey == "max_tokens" {
				otherKey = "max_completion_tokens"
			}
			if _, ok := gotBody[otherKey]; ok {
				t.Errorf("body unexpectedly carries %s: %v", otherKey, gotBody)
			}
			if _, ok := gotBody["temperature"]; ok != tt.wantTemperature {
				t.Errorf("temperature present = %v, want %v; body=%v", ok, tt.wantTemperature, gotBody)
			}
		})
	}
}

// TestChat_CachedTokens_ResponsesAPI covers parsing
// input_tokens_details.cached_tokens from the Responses API.
func TestChat_CachedTokens_ResponsesAPI(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{
			"id":"resp-cached-2",
			"model":"gpt-5.4",
			"output":[{"type":"message","content":[{"type":"output_text","text":"ok"}]}],
			"usage":{"input_tokens":2000,"output_tokens":10,"total_tokens":2010,"input_tokens_details":{"cached_tokens":1920}}
		}`)
	}))
	defer srv.Close()

	p, err := New(Config{APIKey: "k", BaseURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	resp, err := p.Chat(context.Background(), chat.Request{
		Model:    "gpt-5.4",
		Messages: []chat.Message{{Role: chat.RoleUser, Content: "hi"}},
		Tools: []chat.Tool{{
			Name:        "get_weather",
			Description: "Get weather",
			Parameters:  jsontext.Value(`{"type":"object"}`),
		}},
		ProviderOptions: map[string]any{
			"openai": openaiProviderOptions{ReasoningEffort: "low"},
		},
	})
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if resp.Usage.CachedTokens != 1920 {
		t.Errorf("CachedTokens = %d, want 1920", resp.Usage.CachedTokens)
	}
}

// TestChat_Compatible_ToolsWithReasoningEffort covers a compatible server
// that serves only /chat/completions: tools plus a reasoning effort must not
// divert the request to /responses, and the body keeps the classic shape.
func TestChat_Compatible_ToolsWithReasoningEffort(t *testing.T) {
	var gotPath string
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		_ = json.UnmarshalRead(r.Body, &gotBody)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"x","model":"m","choices":[{"index":0,"message":{"role":"assistant","content":null,"tool_calls":[{"id":"c1","type":"function","function":{"name":"report_findings","arguments":{"findings":[]}}}]},"finish_reason":"stop"}]}`)
	}))
	defer srv.Close()

	p, err := New(Config{APIKey: "k", BaseURL: srv.URL, Compatible: true})
	if err != nil {
		t.Fatal(err)
	}
	resp, err := p.Chat(context.Background(), chat.Request{
		Model:           "m",
		Messages:        []chat.Message{{Role: chat.RoleUser, Content: "hi"}},
		Tools:           []chat.Tool{{Name: "report_findings", Parameters: jsontext.Value(`{"type":"object"}`)}},
		ToolChoice:      &chat.ToolChoice{Type: chat.ToolChoiceTool, Name: "report_findings"},
		MaxTokens:       64,
		Temperature:     0.2,
		ProviderOptions: map[string]any{"openai": Options{ReasoningEffort: "medium"}},
	})
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if gotPath != "/v1/chat/completions" {
		t.Errorf("path = %q, want /v1/chat/completions", gotPath)
	}
	if gotBody["reasoning_effort"] != "medium" || gotBody["stream"] != false {
		t.Errorf("body = %v", gotBody)
	}
	wantChoice := map[string]any{"type": "function", "function": map[string]any{"name": "report_findings"}}
	if !reflect.DeepEqual(gotBody["tool_choice"], wantChoice) {
		t.Errorf("tool_choice = %v", gotBody["tool_choice"])
	}
	// An object-valued arguments field still decodes, as its JSON text.
	if len(resp.ToolCalls) != 1 || resp.ToolCalls[0].Arguments != `{"findings":[]}` {
		t.Errorf("tool calls = %+v", resp.ToolCalls)
	}
}

func TestChatCompletions_DecodeResponse_RejectsOversizedBody(t *testing.T) {
	body := `{"id":"x","choices":[],"pad":"` + strings.Repeat("a", maxResponseBytes) + `"}`
	if _, err := (chatCompletionsAPI{}).decodeResponse(strings.NewReader(body), nil); err == nil {
		t.Fatal("expected an error for an oversized body")
	}
}

func TestChatStream_ArrayDeltaContent(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for _, event := range []string{
			`data: {"id":"s1","model":"m","choices":[{"index":0,"delta":{"role":"assistant","content":[{"type":"thinking","thinking":[{"type":"text","text":"plan"}]}]}}]}` + "\n\n",
			`data: {"id":"s1","model":"m","choices":[{"index":0,"delta":{"content":[{"type":"text","text":"He"},{"type":"output_text","text":"llo"}]}}]}` + "\n\n",
			`data: {"id":"s1","model":"m","choices":[{"index":0,"delta":{"content":" world"}}]}` + "\n\n",
			`data: {"id":"s1","model":"m","choices":[{"index":0,"delta":{"content":null},"finish_reason":"stop"}]}` + "\n\n",
			"data: [DONE]\n\n",
		} {
			_, _ = io.WriteString(w, event)
		}
	}))
	defer srv.Close()

	p, err := New(Config{APIKey: "k", BaseURL: srv.URL, Compatible: true})
	if err != nil {
		t.Fatal(err)
	}
	stream, err := p.ChatStream(context.Background(), chat.Request{
		Model:    "m",
		Messages: []chat.Message{{Role: chat.RoleUser, Content: "hello"}},
	})
	if err != nil {
		t.Fatalf("ChatStream: %v", err)
	}
	defer stream.Close()

	var text, reasoning strings.Builder
	for {
		chunk, err := stream.Next(context.Background())
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("stream.Next: %v", err)
		}
		text.WriteString(chunk.Delta)
		reasoning.WriteString(chunk.ReasoningDelta)
	}
	if text.String() != "Hello world" {
		t.Errorf("text = %q, want %q", text.String(), "Hello world")
	}
	if reasoning.String() != "plan" {
		t.Errorf("reasoning = %q, want %q", reasoning.String(), "plan")
	}
}

func TestChat_NonStreamingArrayContent(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{
			"id":"resp-arr",
			"model":"m",
			"choices":[{"index":0,"message":{"role":"assistant","content":[
				{"type":"thinking","thinking":[{"type":"text","text":"step 1"}]},
				{"type":"text","text":"answer"}
			]},"finish_reason":"stop"}]
		}`)
	}))
	defer srv.Close()

	p, err := New(Config{APIKey: "k", BaseURL: srv.URL, Compatible: true})
	if err != nil {
		t.Fatal(err)
	}
	resp, err := p.Chat(context.Background(), chat.Request{
		Model:    "m",
		Messages: []chat.Message{{Role: chat.RoleUser, Content: "hello"}},
	})
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if resp.Content != "answer" {
		t.Errorf("Content = %q, want %q", resp.Content, "answer")
	}
	wantParts := chat.Parts{
		chat.ReasoningPart{Text: "step 1"},
		chat.TextPart{Text: "answer"},
	}
	if !reflect.DeepEqual(resp.Parts, wantParts) {
		t.Errorf("Parts = %#v, want %#v", resp.Parts, wantParts)
	}
}
