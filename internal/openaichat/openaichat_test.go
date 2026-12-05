package openaichat

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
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
