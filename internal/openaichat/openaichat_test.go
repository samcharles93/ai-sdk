package openaichat

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/samcharles93/ai-sdk/chat"
)

// TestContextHeaders checks that headers attached with chat.WithContextHeaders
// reach the outbound request from both the Chat and ChatStream paths.
func TestContextHeaders(t *testing.T) {
	bodies := map[string]string{
		"chat":   `{"id":"1","model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}]}`,
		"stream": "data: {\"id\":\"1\",\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"},\"finish_reason\":\"stop\"}]}\n\n",
	}
	tests := []struct {
		name    string
		headers map[string]string
		stream  bool
		// want is the value expected on the header named by key.
		key  string
		want string
	}{
		{
			name:    "chat adds a caller header",
			headers: map[string]string{"X-Trace-Id": "trace-1"},
			key:     "X-Trace-Id",
			want:    "trace-1",
		},
		{
			name:    "chat caller header wins over the provider value",
			headers: map[string]string{"Authorization": "Bearer caller"},
			key:     "Authorization",
			want:    "Bearer caller",
		},
		{
			name:    "stream adds a caller header",
			headers: map[string]string{"X-Trace-Id": "trace-2"},
			stream:  true,
			key:     "X-Trace-Id",
			want:    "trace-2",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got http.Header
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				got = r.Header.Clone()
				kind := "chat"
				if tt.stream {
					kind = "stream"
				}
				_, _ = io.WriteString(w, bodies[kind])
			}))
			defer srv.Close()

			cfg := Config{
				Provider:   "test",
				URL:        srv.URL,
				AuthHeader: "Authorization",
				AuthValue:  "Bearer key",
				HTTPClient: srv.Client(),
			}
			ctx := chat.WithContextHeaders(context.Background(), tt.headers)
			req := chat.Request{Model: "m", Messages: []chat.Message{{Role: chat.RoleUser, Content: "hi"}}}
			if tt.stream {
				stream, err := ChatStream(ctx, cfg, req)
				if err != nil {
					t.Fatalf("ChatStream: %v", err)
				}
				_ = stream.Close()
			} else if _, err := Chat(ctx, cfg, req); err != nil {
				t.Fatalf("Chat: %v", err)
			}

			if got.Get(tt.key) != tt.want {
				t.Errorf("%s: got %q, want %q", tt.key, got.Get(tt.key), tt.want)
			}
		})
	}
}

func TestExtractContent(t *testing.T) {
	tests := []struct {
		name          string
		in            any
		wantText      string
		wantReasoning string
	}{
		{name: "nil", in: nil},
		{name: "string", in: "plain", wantText: "plain"},
		{
			name: "mixed blocks",
			in: []any{
				"lead ",
				map[string]any{"type": "text", "text": "a"},
				map[string]any{"type": "output_text", "text": "b"},
				map[string]any{"text": "c"},
				map[string]any{"type": "thinking", "thinking": "t1"},
				map[string]any{"type": "thinking", "thinking": []any{map[string]any{"type": "text", "text": "t2"}}},
				map[string]any{"type": "reasoning", "text": "t3"},
				map[string]any{"type": "thought", "content": "t4"},
			},
			wantText:      "lead abc",
			wantReasoning: "t1t2t3t4",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gotText, gotReasoning := ExtractContent(tc.in)
			if gotText != tc.wantText || gotReasoning != tc.wantReasoning {
				t.Errorf("ExtractContent() = (%q, %q), want (%q, %q)", gotText, gotReasoning, tc.wantText, tc.wantReasoning)
			}
		})
	}
}

func TestChatStream_ArrayDeltaContent(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for _, event := range []string{
			`data: {"id":"1","model":"m","choices":[{"index":0,"delta":{"role":"assistant","content":[{"type":"thinking","text":"hmm"}]}}]}` + "\n\n",
			`data: {"id":"1","model":"m","choices":[{"index":0,"delta":{"content":[{"type":"text","text":"hi"}]}}]}` + "\n\n",
			`data: {"id":"1","model":"m","choices":[{"index":0,"delta":{"content":"!"},"finish_reason":"stop"}]}` + "\n\n",
			"data: [DONE]\n\n",
		} {
			_, _ = io.WriteString(w, event)
		}
	}))
	defer srv.Close()

	cfg := Config{
		Provider:   "test",
		URL:        srv.URL,
		AuthHeader: "Authorization",
		AuthValue:  "Bearer key",
		HTTPClient: srv.Client(),
	}
	stream, err := ChatStream(context.Background(), cfg, chat.Request{
		Model:    "m",
		Messages: []chat.Message{{Role: chat.RoleUser, Content: "hi"}},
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
	if text.String() != "hi!" {
		t.Errorf("text = %q, want %q", text.String(), "hi!")
	}
	if reasoning.String() != "hmm" {
		t.Errorf("reasoning = %q, want %q", reasoning.String(), "hmm")
	}
}
