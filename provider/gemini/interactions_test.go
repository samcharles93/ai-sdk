package gemini

import (
	"context"
	"encoding/base64"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/samcharles93/ai-sdk/chat"
)

func newTestInteractions(t *testing.T, h http.HandlerFunc) *Interactions {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	p, err := NewInteractions(Config{APIKey: "k", BaseURL: srv.URL + "/v1beta"})
	if err != nil {
		t.Fatal(err)
	}
	p.pollInterval = 0
	return p
}

func TestInteractionsRequestEncoding(t *testing.T) {
	thought := jsontext.Value(`{"type":"thought","signature":"sig"}`)
	tests := []struct {
		name     string
		req      chat.Request
		want     string
		wantWarn bool
	}{
		{
			name: "stateless history with replayed steps and tool result",
			req: chat.Request{
				Model: "gemini-4-argon",
				Messages: []chat.Message{
					{Role: chat.RoleSystem, Content: "be brief"},
					{Role: chat.RoleUser, Content: "weather?"},
					{
						Role:            chat.RoleAssistant,
						ToolCalls:       []chat.ToolCall{{ID: "c1", Name: "get_weather", Arguments: `{"city":"Paris"}`}},
						ProviderOptions: map[string]any{"gemini": map[string]any{"interaction_steps": []any{thought}}},
					},
					{Role: chat.RoleTool, ToolCallID: "c1", Content: "sunny"},
				},
				Tools:           []chat.Tool{{Name: "get_weather", Parameters: jsontext.Value(`{"type":"object"}`)}},
				ToolChoice:      &chat.ToolChoice{Type: chat.ToolChoiceTool, Name: "get_weather"},
				ProviderOptions: map[string]any{"gemini": map[string]any{"thinking_level": "high"}},
			},
			want: `{"model":"gemini-4-argon","store":false,"system_instruction":"be brief",
				"input":[
					{"type":"user_input","content":[{"type":"text","text":"weather?"}]},
					{"type":"thought","signature":"sig"},
					{"type":"function_result","name":"get_weather","call_id":"c1","result":[{"type":"text","text":"sunny"}]}],
				"tools":[{"type":"function","name":"get_weather","parameters":{"type":"object"}}],
				"generation_config":{"thinking_level":"high",
					"tool_choice":{"allowed_tools":{"mode":"any","tools":["get_weather"]}}}}`,
		},
		{
			name: "synthesised assistant steps without replay",
			req: chat.Request{
				Model: "m",
				Messages: []chat.Message{
					{Role: chat.RoleUser, Content: "hi"},
					{Role: chat.RoleAssistant, Content: "hello", ToolCalls: []chat.ToolCall{{ID: "c1", Name: "f"}}},
				},
			},
			want: `{"model":"m","store":false,"input":[
				{"type":"user_input","content":[{"type":"text","text":"hi"}]},
				{"type":"model_output","content":[{"type":"text","text":"hello"}]},
				{"type":"function_call","id":"c1","name":"f","arguments":{}}]}`,
		},
		{
			name: "background option runs long decode with storage",
			req: chat.Request{
				Model: "gemini-4-argon", MaxTokens: 262144, Messages: []chat.Message{{Role: chat.RoleUser, Content: "x"}},
				ProviderOptions: map[string]any{"gemini": map[string]any{"background": true}},
			},
			want: `{"model":"gemini-4-argon","store":true,"background":true,
				"input":[{"type":"user_input","content":[{"type":"text","text":"x"}]}],
				"generation_config":{"max_output_tokens":262144}}`,
		},
		{
			name:     "max tokens above foreground limit clamps without background",
			req:      chat.Request{Model: "gemini-4-argon", MaxTokens: 262144, Messages: []chat.Message{{Role: chat.RoleUser, Content: "x"}}},
			want:     `{"model":"gemini-4-argon","store":false,"input":[{"type":"user_input","content":[{"type":"text","text":"x"}]}],"generation_config":{"max_output_tokens":65536}}`,
			wantWarn: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got []byte
			p := newTestInteractions(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("x-goog-api-key") != "k" || r.Header.Get("Api-Revision") != interactionsAPIRevision {
					t.Errorf("headers: %v", r.Header)
				}
				if r.Method == http.MethodPost {
					got, _ = io.ReadAll(r.Body)
				}
				_, _ = io.WriteString(w, `{"id":"i1","status":"completed","steps":[]}`)
			})
			resp, err := p.Chat(context.Background(), tt.req)
			if err != nil {
				t.Fatal(err)
			}
			if got := len(resp.Warnings) > 0; got != tt.wantWarn {
				t.Errorf("warnings = %v, want present=%v", resp.Warnings, tt.wantWarn)
			}
			var gotV, wantV any
			if err := json.Unmarshal(got, &gotV); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal([]byte(tt.want), &wantV); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(gotV, wantV) {
				t.Errorf("body\n got: %s\nwant: %s", got, tt.want)
			}
		})
	}
}

func TestInteractionsChatResponse(t *testing.T) {
	const completed = `{"id":"i1","status":"requires_action","steps":[
		{"type":"user_input","content":[{"type":"text","text":"q"}]},
		{"type":"thought","signature":"sig","summary":[{"type":"text","text":"thinking"}]},
		{"type":"model_output","content":[{"type":"text","text":"Let me check."}]},
		{"type":"function_call","id":"c1","name":"get_weather","arguments":{"city":"Paris"}}],
		"usage":{"total_input_tokens":5,"total_output_tokens":3,"total_thought_tokens":2,"total_tokens":10}}`
	tests := []struct {
		name       string
		background bool
		calls      []string
		wantErr    error
		status     string
	}{
		{name: "foreground", calls: []string{"POST /v1beta/interactions"}},
		{
			name: "background polls then deletes", background: true,
			calls: []string{"POST /v1beta/interactions", "GET /v1beta/interactions/i1", "DELETE /v1beta/interactions/i1"},
		},
		{
			name: "failed interaction", status: "failed", wantErr: chat.ErrProviderUnavailable,
			calls: []string{"POST /v1beta/interactions"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var mu sync.Mutex
			var calls []string
			p := newTestInteractions(t, func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				calls = append(calls, r.Method+" "+r.URL.Path)
				mu.Unlock()
				switch {
				case tt.status != "":
					_, _ = io.WriteString(w, `{"id":"i1","status":"`+tt.status+`","errors":[{"message":"boom"}]}`)
				case r.Method == http.MethodPost && tt.background:
					_, _ = io.WriteString(w, `{"id":"i1","status":"in_progress"}`)
				case r.Method == http.MethodDelete:
				default:
					_, _ = io.WriteString(w, completed)
				}
			})
			resp, err := p.Chat(context.Background(), chat.Request{
				Model: "gemini-4-argon", Messages: []chat.Message{{Role: chat.RoleUser, Content: "q"}},
				ProviderOptions: map[string]any{"gemini": InteractionsOptions{Background: tt.background}},
			})
			if !reflect.DeepEqual(calls, tt.calls) {
				t.Errorf("calls = %v, want %v", calls, tt.calls)
			}
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("err = %v, want %v", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			want := chat.Response{
				ID: "i1", Model: "gemini-4-argon", Role: chat.RoleAssistant, Content: "Let me check.",
				Parts: chat.Parts{
					chat.ReasoningPart{
						Text:             "thinking",
						ProviderMetadata: map[string]any{thoughtSignatureKey: "sig"},
					},
					chat.TextPart{Text: "Let me check."},
				},
				ToolCalls:    []chat.ToolCall{{ID: "c1", Name: "get_weather", Arguments: `{"city":"Paris"}`}},
				FinishReason: "tool_calls",
				Usage:        chat.Usage{PromptTokens: 5, CompletionTokens: 5, TotalTokens: 10},
			}
			steps := resp.ProviderMetadata["gemini"].(interactionsMessageOptions).InteractionSteps
			resp.ProviderMetadata = nil
			if !reflect.DeepEqual(resp, want) {
				t.Errorf("response\n got: %+v\nwant: %+v", resp, want)
			}
			if len(steps) != 3 {
				t.Errorf("replay steps = %d, want 3 (user_input excluded)", len(steps))
			}
		})
	}
}

func TestInteractionsStream(t *testing.T) {
	events := []string{
		`{"event_type":"interaction.created","event_id":"e1","interaction":{"id":"i1","status":"in_progress"}}`,
		`{"event_type":"step.start","event_id":"e2","index":0,"step":{"type":"thought"}}`,
		`{"event_type":"step.delta","event_id":"e3","index":0,"delta":{"type":"thought_summary","content":{"type":"text","text":"hmm"}}}`,
		`{"event_type":"step.delta","event_id":"e4","index":0,"delta":{"type":"thought_signature","signature":"sig"}}`,
		`{"event_type":"step.start","event_id":"e5","index":1,"step":{"type":"model_output"}}`,
		`{"event_type":"step.delta","event_id":"e6","index":1,"delta":{"type":"text","text":"Hi "}}`,
		`{"event_type":"step.start","event_id":"e7","index":2,"step":{"type":"function_call","id":"c1","name":"f"}}`,
		`{"event_type":"step.delta","event_id":"e8","index":2,"delta":{"type":"arguments_delta","arguments":"{\"a\":"}}`,
		`{"event_type":"step.delta","event_id":"e9","index":2,"delta":{"type":"arguments_delta","arguments":"1}"}}`,
		`{"event_type":"interaction.completed","event_id":"e10","interaction":{"id":"i1","status":"requires_action","usage":{"total_tokens":7}}}`,
	}
	tests := []struct {
		name       string
		background bool
		dropAfter  int // first connection ends after this many events
		wantCalls  []string
	}{
		{name: "foreground", dropAfter: len(events), wantCalls: []string{"POST /v1beta/interactions?"}},
		{
			name: "background resumes after drop", background: true, dropAfter: 5,
			wantCalls: []string{
				"POST /v1beta/interactions?",
				"GET /v1beta/interactions/i1?last_event_id=e5&stream=true",
				"DELETE /v1beta/interactions/i1?",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var calls []string
			p := newTestInteractions(t, func(w http.ResponseWriter, r *http.Request) {
				calls = append(calls, r.Method+" "+r.URL.Path+"?"+r.URL.RawQuery)
				send := events[:tt.dropAfter]
				switch r.Method {
				case http.MethodGet:
					send = events[tt.dropAfter:]
				case http.MethodDelete:
					return
				}
				for _, e := range send {
					_, _ = io.WriteString(w, "event: x\ndata: "+e+"\n\n")
				}
				if tt.dropAfter == len(events) || r.Method == http.MethodGet {
					_, _ = io.WriteString(w, "event: done\ndata: [DONE]\n\n")
				}
			})
			s, err := p.ChatStream(context.Background(), chat.Request{
				Model: "m", Messages: []chat.Message{{Role: chat.RoleUser, Content: "q"}},
				ProviderOptions: map[string]any{"gemini": InteractionsOptions{Background: tt.background}},
			})
			if err != nil {
				t.Fatal(err)
			}
			var text, reasoning, args strings.Builder
			var last chat.Chunk
			for {
				c, err := s.Next(context.Background())
				if err == io.EOF {
					break
				}
				if err != nil {
					t.Fatal(err)
				}
				text.WriteString(c.Delta)
				reasoning.WriteString(c.ReasoningDelta)
				for _, d := range c.ToolCallDeltas {
					args.WriteString(d.ArgsDelta)
				}
				last = c
			}
			_ = s.Close()
			if text.String() != "Hi " || reasoning.String() != "hmm" || args.String() != `{"a":1}` {
				t.Errorf("text=%q reasoning=%q args=%q", text.String(), reasoning.String(), args.String())
			}
			if !last.Done || last.FinishReason != "tool_calls" || last.Usage == nil || last.Usage.TotalTokens != 7 {
				t.Errorf("final chunk = %+v", last)
			}
			steps := last.ProviderMetadata["gemini"].(interactionsMessageOptions).InteractionSteps
			wantSteps := []string{
				`{"type":"thought","signature":"sig","summary":[{"type":"text","text":"hmm"}]}`,
				`{"type":"model_output","content":[{"type":"text","text":"Hi "}]}`,
				`{"type":"function_call","id":"c1","name":"f","arguments":{"a":1}}`,
			}
			for i, w := range wantSteps {
				if i >= len(steps) || string(steps[i]) != w {
					t.Errorf("replay steps = %s", steps)
					break
				}
			}
			if !reflect.DeepEqual(calls, tt.wantCalls) {
				t.Errorf("calls = %v, want %v", calls, tt.wantCalls)
			}
		})
	}
}

// TestInteractionsStreamToolArguments pins how a function call's arguments
// are assembled: a start step may carry a placeholder that deltas replace,
// or carry the whole arguments with no deltas.
func TestInteractionsStreamToolArguments(t *testing.T) {
	start := func(args string) string {
		return `{"event_type":"step.start","event_id":"e1","index":0,"step":{"type":"function_call","id":"c1","name":"f"` + args + `}}`
	}
	delta := func(id, args string) string {
		return `{"event_type":"step.delta","event_id":"` + id + `","index":0,"delta":{"type":"arguments_delta","arguments":` + strconv.Quote(args) + `}}`
	}
	done := `{"event_type":"interaction.completed","event_id":"e9","interaction":{"id":"i1","status":"requires_action"}}`
	tests := []struct {
		name   string
		events []string
		want   string
	}{
		{"placeholder replaced by deltas", []string{start(`,"arguments":{}`), delta("e2", `{"path":`), delta("e3", `"/w"}`), done}, `{"path":"/w"}`},
		{"whole arguments on start", []string{start(`,"arguments":{"path":"/w"}`), done}, `{"path":"/w"}`},
		{"deltas only", []string{start(""), delta("e2", `{"path":"/w"}`), done}, `{"path":"/w"}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := newTestInteractions(t, func(w http.ResponseWriter, _ *http.Request) {
				for _, e := range tt.events {
					_, _ = io.WriteString(w, "event: x\ndata: "+e+"\n\n")
				}
				_, _ = io.WriteString(w, "event: done\ndata: [DONE]\n\n")
			})
			s, err := p.ChatStream(context.Background(), chat.Request{Model: "m", Messages: []chat.Message{{Role: chat.RoleUser, Content: "q"}}})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = s.Close() }()
			var deltas []chat.ToolCallDelta
			var last chat.Chunk
			for {
				c, err := s.Next(context.Background())
				if err == io.EOF {
					break
				}
				if err != nil {
					t.Fatal(err)
				}
				deltas = append(deltas, c.ToolCallDeltas...)
				last = c
			}
			calls := chat.AssembleToolCalls(deltas)
			if len(calls) != 1 || calls[0].Arguments != tt.want {
				t.Fatalf("calls = %+v, want arguments %s", calls, tt.want)
			}
			steps := last.ProviderMetadata["gemini"].(interactionsMessageOptions).InteractionSteps
			if want := `{"type":"function_call","id":"c1","name":"f","arguments":` + tt.want + `}`; len(steps) != 1 || string(steps[0]) != want {
				t.Errorf("replay = %s, want %s", steps, want)
			}
		})
	}
}

func TestInteractions_ReasoningPartRoundTrip(t *testing.T) {
	var got []byte
	p := newTestInteractions(t, func(w http.ResponseWriter, r *http.Request) {
		got, _ = io.ReadAll(r.Body)
		_, _ = io.WriteString(w, `{"id":"i1","status":"completed","steps":[
			{"type":"thought","signature":"new_sig","summary":[{"type":"text","text":"evaluating"}]},
			{"type":"model_output","content":[{"type":"text","text":"done"}]}
		]}`)
	})

	req := chat.Request{
		Model: "gemini-4-hydrogen",
		Messages: []chat.Message{
			{Role: chat.RoleUser, Content: "solve this"},
			{
				Role: chat.RoleAssistant,
				Parts: chat.Parts{
					chat.ReasoningPart{
						Text: "step 1 reasoning",
						ProviderMetadata: map[string]any{
							thoughtSignatureKey: "sig_turn1",
						},
					},
					chat.TextPart{Text: "step 1 answer"},
				},
			},
			{Role: chat.RoleUser, Content: "next step"},
		},
	}

	resp, err := p.Chat(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}

	wantBody := `{"model":"gemini-4-hydrogen","store":false,"input":[
		{"type":"user_input","content":[{"type":"text","text":"solve this"}]},
		{"type":"thought","signature":"sig_turn1","summary":[{"type":"text","text":"step 1 reasoning"}]},
		{"type":"model_output","content":[{"type":"text","text":"step 1 answer"}]},
		{"type":"user_input","content":[{"type":"text","text":"next step"}]}]}`

	var gotV, wantV any
	if err := json.Unmarshal(got, &gotV); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(wantBody), &wantV); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(gotV, wantV) {
		t.Errorf("request body\n got: %s\nwant: %s", got, wantBody)
	}

	if len(resp.Parts) != 2 {
		t.Fatalf("resp.Parts len = %d, want 2", len(resp.Parts))
	}
	rp, ok := resp.Parts[0].(chat.ReasoningPart)
	if !ok {
		t.Fatalf("parts[0] is %T, want ReasoningPart", resp.Parts[0])
	}
	if rp.Text != "evaluating" {
		t.Errorf("rp.Text = %q, want evaluating", rp.Text)
	}
	sig := extractThoughtSignature(rp.ProviderMetadata)
	if sig != "new_sig" {
		t.Errorf("rp signature = %q, want new_sig", sig)
	}
}

func TestInteractions_ThoughtEmptySummary(t *testing.T) {
	p := newTestInteractions(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"id":"i1","status":"completed","steps":[
			{"type":"thought","signature":"minimal_sig"},
			{"type":"model_output","content":[{"type":"text","text":"Paris"}]}
		]}`)
	})

	resp, err := p.Chat(context.Background(), chat.Request{
		Model:    "gemini-3.5-flash-lite",
		Messages: []chat.Message{{Role: chat.RoleUser, Content: "capital of France"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.Parts) != 2 {
		t.Fatalf("parts len = %d, want 2 (thought + text)", len(resp.Parts))
	}
	rp, ok := resp.Parts[0].(chat.ReasoningPart)
	if !ok {
		t.Fatalf("parts[0] is %T, want ReasoningPart", resp.Parts[0])
	}
	if rp.Text != "" {
		t.Errorf("rp.Text = %q, want empty summary", rp.Text)
	}
	if sig := extractThoughtSignature(rp.ProviderMetadata); sig != "minimal_sig" {
		t.Errorf("rp signature = %q, want minimal_sig", sig)
	}
}

func TestInteractions_StreamInitialStepContent(t *testing.T) {
	events := []string{
		`{"event_type":"interaction.created","event_id":"e1","interaction":{"id":"i1","status":"in_progress"}}`,
		`{"event_type":"step.start","event_id":"e2","index":0,"step":{"type":"thought","signature":"","summary":[{"type":"text","text":"initial thought"}]}}`,
		`{"event_type":"step.delta","event_id":"e3","index":0,"delta":{"type":"thought_signature","signature":"sig_123"}}`,
		`{"event_type":"step.stop","event_id":"e4","index":0}`,
		`{"event_type":"step.start","event_id":"e5","index":1,"step":{"type":"model_output","content":[{"type":"text","text":"hello "}]}}`,
		`{"event_type":"step.delta","event_id":"e6","index":1,"delta":{"type":"text","text":"world"}}`,
		`{"event_type":"step.stop","event_id":"e7","index":1}`,
		`{"event_type":"interaction.completed","event_id":"e8","interaction":{"id":"i1","status":"completed","usage":{"total_tokens":10}}}`,
	}

	p := newTestInteractions(t, func(w http.ResponseWriter, _ *http.Request) {
		for _, e := range events {
			_, _ = io.WriteString(w, "event: x\ndata: "+e+"\n\n")
		}
		_, _ = io.WriteString(w, "event: done\ndata: [DONE]\n\n")
	})

	s, err := p.ChatStream(context.Background(), chat.Request{
		Model:    "gemini-4-hydrogen",
		Messages: []chat.Message{{Role: chat.RoleUser, Content: "hi"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	var text, reasoning strings.Builder
	var last chat.Chunk
	for {
		c, err := s.Next(context.Background())
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		text.WriteString(c.Delta)
		reasoning.WriteString(c.ReasoningDelta)
		last = c
	}

	if reasoning.String() != "initial thought" {
		t.Errorf("reasoning = %q, want 'initial thought'", reasoning.String())
	}
	if text.String() != "hello world" {
		t.Errorf("text = %q, want 'hello world'", text.String())
	}
	steps := last.ProviderMetadata["gemini"].(interactionsMessageOptions).InteractionSteps
	wantSteps := []string{
		`{"type":"thought","signature":"sig_123","summary":[{"type":"text","text":"initial thought"}]}`,
		`{"type":"model_output","content":[{"type":"text","text":"hello world"}]}`,
	}
	for i, w := range wantSteps {
		if i >= len(steps) || string(steps[i]) != w {
			t.Errorf("step[%d] = %s, want %s", i, steps[i], w)
		}
	}
}

func TestInteractions_StreamBuiltinToolSignature(t *testing.T) {
	events := []string{
		`{"event_type":"interaction.created","event_id":"e1","interaction":{"id":"i1","status":"in_progress"}}`,
		`{"event_type":"step.start","event_id":"e2","index":0,"step":{"type":"google_search_call","id":"s1","arguments":{"queries":["weather"]}}}`,
		`{"event_type":"step.delta","event_id":"e3","index":0,"delta":{"type":"google_search_call","signature":"search_sig_1"}}`,
		`{"event_type":"step.stop","event_id":"e4","index":0}`,
		`{"event_type":"step.start","event_id":"e5","index":1,"step":{"type":"model_output"}}`,
		`{"event_type":"step.delta","event_id":"e6","index":1,"delta":{"type":"text","text":"Sunny in Paris"}}`,
		`{"event_type":"step.stop","event_id":"e7","index":1}`,
		`{"event_type":"interaction.completed","event_id":"e8","interaction":{"id":"i1","status":"completed"}}`,
	}

	p := newTestInteractions(t, func(w http.ResponseWriter, _ *http.Request) {
		for _, e := range events {
			_, _ = io.WriteString(w, "event: x\ndata: "+e+"\n\n")
		}
		_, _ = io.WriteString(w, "event: done\ndata: [DONE]\n\n")
	})

	s, err := p.ChatStream(context.Background(), chat.Request{
		Model:    "gemini-4-hydrogen",
		Messages: []chat.Message{{Role: chat.RoleUser, Content: "weather"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	var last chat.Chunk
	for {
		c, err := s.Next(context.Background())
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		last = c
	}

	steps := last.ProviderMetadata["gemini"].(interactionsMessageOptions).InteractionSteps
	if len(steps) != 2 {
		t.Fatalf("steps len = %d, want 2", len(steps))
	}
	wantStep0 := `{"type":"google_search_call","id":"s1","arguments":{"queries":["weather"]},"signature":"search_sig_1"}`
	if string(steps[0]) != wantStep0 {
		t.Errorf("step[0] = %s, want %s", steps[0], wantStep0)
	}
}

func TestInteractions_BuiltinToolsAndOptions(t *testing.T) {
	var got []byte
	p := newTestInteractions(t, func(w http.ResponseWriter, r *http.Request) {
		got, _ = io.ReadAll(r.Body)
		_, _ = io.WriteString(w, `{"id":"i1","status":"completed","steps":[]}`)
	})

	schema := map[string]any{
		"type":       "object",
		"properties": map[string]any{"city": map[string]any{"type": "string"}},
		"required":   []any{"city"},
	}

	_, err := p.Chat(context.Background(), chat.Request{
		Model:    "gemini-4-hydrogen",
		Messages: []chat.Message{{Role: chat.RoleUser, Content: "search and extract"}},
		ProviderOptions: map[string]any{
			"gemini": InteractionsOptions{
				BuiltinTools: []map[string]any{
					{"type": "google_search"},
					{"type": "code_execution"},
					{"type": "url_context"},
				},
				ReasoningEffort: "high",
				ResponseFormat: map[string]any{
					"type":      "text",
					"mime_type": "application/json",
					"schema":    schema,
				},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	var gotBody map[string]any
	if err := json.Unmarshal(got, &gotBody); err != nil {
		t.Fatal(err)
	}

	tools, ok := gotBody["tools"].([]any)
	if !ok || len(tools) != 3 {
		t.Fatalf("tools = %v, want 3 built-in tools", gotBody["tools"])
	}
	wantToolTypes := []string{"google_search", "code_execution", "url_context"}
	for i, wt := range wantToolTypes {
		toolMap := tools[i].(map[string]any)
		if toolMap["type"] != wt {
			t.Errorf("tools[%d].type = %v, want %s", i, toolMap["type"], wt)
		}
	}

	gen := gotBody["generation_config"].(map[string]any)
	if gen["thinking_level"] != "high" {
		t.Errorf("thinking_level = %v, want high", gen["thinking_level"])
	}

	rf, ok := gotBody["response_format"].(map[string]any)
	if !ok || rf["type"] != "text" || rf["mime_type"] != "application/json" {
		t.Errorf("response_format = %v", gotBody["response_format"])
	}
}

func TestInteractions_StatusErrorClassification(t *testing.T) {
	tests := []struct {
		code    string
		msg     string
		wantErr error
	}{
		{"RESOURCE_EXHAUSTED", "quota exceeded", chat.ErrRateLimited},
		{"rate_limit_exceeded", "too many requests", chat.ErrRateLimited},
		{"PERMISSION_DENIED", "api key invalid", chat.ErrAuthFailed},
		{"INVALID_ARGUMENT", "bad request parameter", chat.ErrInvalidRequest},
		{"UNAVAILABLE", "backend down", chat.ErrProviderUnavailable},
	}
	for _, tt := range tests {
		t.Run(tt.code, func(t *testing.T) {
			p := newTestInteractions(t, func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, `{"id":"i1","status":"failed","errors":[{"code":"`+tt.code+`","message":"`+tt.msg+`"}]}`)
			})
			_, err := p.Chat(context.Background(), chat.Request{
				Model:    "gemini-4-argon",
				Messages: []chat.Message{{Role: chat.RoleUser, Content: "test"}},
			})
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("err = %v, want errors.Is %v", err, tt.wantErr)
			}
		})
	}
}

func TestInteractions_Citations(t *testing.T) {
	const answer = `{"id":"i1","status":"completed","steps":[
		{"type":"google_search_call","id":"s1","arguments":{"queries":["euro 2024"]}},
		{"type":"model_output","content":[{"type":"text","text":"Spain won.","annotations":[
			{"type":"url_citation","url":"https://example.com/a","title":"example.com","start_index":0,"end_index":5},
			{"type":"url_citation","url":"https://example.com/b","title":"other.example","start_index":6,"end_index":9}]}]}
	]}`
	want := []Citation{
		{Type: "url_citation", URL: "https://example.com/a", Title: "example.com", StartIndex: 0, EndIndex: 5},
		{Type: "url_citation", URL: "https://example.com/b", Title: "other.example", StartIndex: 6, EndIndex: 9},
	}

	t.Run("non-streaming", func(t *testing.T) {
		p := newTestInteractions(t, func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, answer)
		})
		resp, err := p.Chat(context.Background(), chat.Request{
			Model:    "gemini-4-hydrogen",
			Messages: []chat.Message{{Role: chat.RoleUser, Content: "who won"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		got, ok := resp.ProviderMetadata[citationsKey].([]Citation)
		if !ok || !reflect.DeepEqual(got, want) {
			t.Fatalf("citations = %#v, want %#v", resp.ProviderMetadata[citationsKey], want)
		}
	})

	t.Run("streaming", func(t *testing.T) {
		events := []string{
			`{"event_type":"interaction.created","event_id":"e1","interaction":{"id":"i1","status":"in_progress"}}`,
			`{"event_type":"step.start","event_id":"e2","index":0,"step":{"type":"model_output"}}`,
			`{"event_type":"step.delta","event_id":"e3","index":0,"delta":{"type":"text","text":"Spain won."}}`,
			`{"event_type":"step.delta","event_id":"e4","index":0,"delta":{"type":"text_annotation_delta","annotations":[{"type":"url_citation","url":"https://example.com/a","title":"example.com","start_index":0,"end_index":5}]}}`,
			`{"event_type":"step.stop","event_id":"e5","index":0}`,
			`{"event_type":"interaction.completed","event_id":"e6","interaction":{"id":"i1","status":"completed"}}`,
		}
		p := newTestInteractions(t, func(w http.ResponseWriter, _ *http.Request) {
			for _, e := range events {
				_, _ = io.WriteString(w, "event: x\ndata: "+e+"\n\n")
			}
			_, _ = io.WriteString(w, "event: done\ndata: [DONE]\n\n")
		})
		s, err := p.ChatStream(context.Background(), chat.Request{
			Model:    "gemini-4-hydrogen",
			Messages: []chat.Message{{Role: chat.RoleUser, Content: "who won"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = s.Close() }()
		var last chat.Chunk
		for {
			c, err := s.Next(context.Background())
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
			last = c
		}
		got, ok := last.ProviderMetadata[citationsKey].([]Citation)
		if !ok || !reflect.DeepEqual(got, want[:1]) {
			t.Fatalf("citations = %#v, want %#v", last.ProviderMetadata[citationsKey], want[:1])
		}
	})
}

// TestInteractions_GeneratedMediaParts pins how generated audio and video
// reach the caller: chat.Parts has no audio or video kind, so they ride as
// file parts with their original media type.
func TestInteractions_GeneratedMediaParts(t *testing.T) {
	img := base64.StdEncoding.EncodeToString([]byte{1, 2, 3})
	audio := base64.StdEncoding.EncodeToString([]byte{4, 5, 6})
	p := newTestInteractions(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"id":"i1","status":"completed","steps":[{"type":"model_output","content":[
			{"type":"text","text":"here"},
			{"type":"image","data":"`+img+`","mime_type":"image/png"},
			{"type":"audio","data":"`+audio+`","mime_type":"audio/wav"}]}]}`)
	})
	resp, err := p.Chat(context.Background(), chat.Request{
		Model:    "gemini-4-hydrogen",
		Messages: []chat.Message{{Role: chat.RoleUser, Content: "make media"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.Parts) != 3 {
		t.Fatalf("parts = %d, want 3", len(resp.Parts))
	}
	if _, ok := resp.Parts[0].(chat.TextPart); !ok {
		t.Errorf("parts[0] = %T, want TextPart", resp.Parts[0])
	}
	if ip, ok := resp.Parts[1].(chat.ImagePart); !ok || ip.MediaType != "image/png" {
		t.Errorf("parts[1] = %#v, want image/png ImagePart", resp.Parts[1])
	}
	fp, ok := resp.Parts[2].(chat.FilePart)
	if !ok || fp.MediaType != "audio/wav" || len(fp.Data) != 3 {
		t.Errorf("parts[2] = %#v, want audio/wav FilePart", resp.Parts[2])
	}
}

// TestInteractions_ForegroundContinuation pins the client-side long decode
// loop: a hop that ends requires_continuation is resumed from its token, and
// the caller sees one answer with the summed usage.
func TestInteractions_ForegroundContinuation(t *testing.T) {
	hop1 := `{"id":"h1","status":"requires_continuation","continuation_token":"tok1",
		"steps":[{"type":"model_output","content":[{"type":"text","text":"part one "}]}],
		"usage":{"total_tokens":10}}`
	hop2 := `{"id":"h2","status":"completed",
		"steps":[{"type":"model_output","content":[{"type":"text","text":"part two"}]}],
		"usage":{"total_tokens":5}}`

	var bodies []map[string]any
	p := newTestInteractions(t, func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.UnmarshalRead(r.Body, &body)
		bodies = append(bodies, body)
		if len(bodies) == 1 {
			_, _ = io.WriteString(w, hop1)
			return
		}
		_, _ = io.WriteString(w, hop2)
	})

	req := chat.Request{
		Model:     "gemini-4-carbon",
		MaxTokens: 262144,
		Messages:  []chat.Message{{Role: chat.RoleUser, Content: "prove it"}},
		Tools:     []chat.Tool{{Name: "f", Parameters: jsontext.Value(`{"type":"object"}`)}},
		ProviderOptions: map[string]any{
			"gemini": InteractionsOptions{Continuation: true},
		},
	}

	t.Run("non-streaming", func(t *testing.T) {
		bodies = nil
		resp, err := p.Chat(context.Background(), req)
		if err != nil {
			t.Fatal(err)
		}
		if resp.Content != "part one part two" {
			t.Errorf("content = %q", resp.Content)
		}
		if resp.Usage.TotalTokens != 15 {
			t.Errorf("total tokens = %d, want 15 (summed across hops)", resp.Usage.TotalTokens)
		}
		if len(bodies) != 2 {
			t.Fatalf("requests = %d, want 2 hops", len(bodies))
		}
		gen := bodies[0]["generation_config"].(map[string]any)
		if gen["max_output_tokens"] != float64(262144) {
			t.Errorf("hop 1 max_output_tokens = %v, want the caller's 262144", gen["max_output_tokens"])
		}
		second := bodies[1]
		if second["previous_interaction_id"] != "h1" || second["continuation_token"] != "tok1" {
			t.Errorf("hop 2 body = %v", second)
		}
		if second["tools"] == nil || second["generation_config"] == nil {
			t.Errorf("hop 2 must resend tools and generation_config: %v", second)
		}
		if _, ok := second["input"]; ok {
			t.Errorf("hop 2 must resume from the token, not resend input: %v", second)
		}
	})

	t.Run("streaming", func(t *testing.T) {
		bodies = nil
		streamed := newTestInteractions(t, func(w http.ResponseWriter, r *http.Request) {
			var body map[string]any
			_ = json.UnmarshalRead(r.Body, &body)
			bodies = append(bodies, body)
			var events []string
			if len(bodies) == 1 {
				events = []string{
					`{"event_type":"interaction.created","event_id":"e1","interaction":{"id":"h1","status":"in_progress"}}`,
					`{"event_type":"step.start","event_id":"e2","index":0,"step":{"type":"model_output"}}`,
					`{"event_type":"step.delta","event_id":"e3","index":0,"delta":{"type":"text","text":"part one "}}`,
					`{"event_type":"step.stop","event_id":"e4","index":0}`,
					`{"event_type":"interaction.completed","event_id":"e5","interaction":{"id":"h1","status":"requires_continuation","continuation_token":"tok1","usage":{"total_tokens":10}}}`,
				}
			} else {
				events = []string{
					`{"event_type":"interaction.created","event_id":"f1","interaction":{"id":"h2","status":"in_progress"}}`,
					`{"event_type":"step.start","event_id":"f2","index":0,"step":{"type":"model_output"}}`,
					`{"event_type":"step.delta","event_id":"f3","index":0,"delta":{"type":"text","text":"part two"}}`,
					`{"event_type":"step.stop","event_id":"f4","index":0}`,
					`{"event_type":"interaction.completed","event_id":"f5","interaction":{"id":"h2","status":"completed","usage":{"total_tokens":5}}}`,
				}
			}
			for _, e := range events {
				_, _ = io.WriteString(w, "event: x\ndata: "+e+"\n\n")
			}
			_, _ = io.WriteString(w, "event: done\ndata: [DONE]\n\n")
		})
		s, err := streamed.ChatStream(context.Background(), req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = s.Close() }()
		var text strings.Builder
		var last chat.Chunk
		for {
			c, err := s.Next(context.Background())
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
			text.WriteString(c.Delta)
			last = c
		}
		if text.String() != "part one part two" {
			t.Errorf("text = %q", text.String())
		}
		if last.Usage == nil || last.Usage.TotalTokens != 15 {
			t.Errorf("usage = %+v, want 15 summed across hops", last.Usage)
		}
		steps := last.ProviderMetadata["gemini"].(interactionsMessageOptions).InteractionSteps
		if len(steps) != 2 {
			t.Fatalf("replay steps = %s, want one per hop", steps)
		}
		if len(bodies) != 2 || bodies[1]["continuation_token"] != "tok1" {
			t.Errorf("hop 2 request = %v", bodies)
		}
	})
}

func TestInteractions_AgentOption(t *testing.T) {
	var bodies []map[string]any
	p := newTestInteractions(t, func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.UnmarshalRead(r.Body, &body)
		bodies = append(bodies, body)
		_, _ = io.WriteString(w, `{"id":"i1","status":"completed","steps":[]}`)
	})

	_, err := p.Chat(context.Background(), chat.Request{
		Messages: []chat.Message{{Role: chat.RoleUser, Content: "research this"}},
		ProviderOptions: map[string]any{
			"gemini": InteractionsOptions{Agent: "deep-research-preview-04-2026"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if bodies[0]["agent"] != "deep-research-preview-04-2026" {
		t.Errorf("agent = %v", bodies[0]["agent"])
	}
	if _, ok := bodies[0]["model"]; ok {
		t.Errorf("model must be omitted for an agent interaction: %v", bodies[0])
	}

	if _, err := p.Chat(context.Background(), chat.Request{
		Messages: []chat.Message{{Role: chat.RoleUser, Content: "no model, no agent"}},
	}); !errors.Is(err, chat.ErrInvalidRequest) {
		t.Fatalf("err = %v, want ErrInvalidRequest", err)
	}
}
