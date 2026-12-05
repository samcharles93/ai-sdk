package azure

import (
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/samcharles93/ai-sdk/chat"
	"github.com/samcharles93/ai-sdk/embed"
	errx "github.com/samcharles93/ai-sdk/error"
	"github.com/samcharles93/ai-sdk/image"
)

// falseValue is a ModelInfo.Temperature explicit false ("this model rejects
// temperature"), as opposed to nil ("unknown").
var falseValue = false

func TestChat_BodyShapesFromResolvedModelFlags(t *testing.T) {
	// The runtime resolves model flags onto the request. Azure must shape
	// the body from them: an o-series or gpt-5 deployment rejects
	// max_tokens, and a model flagged temperature-unsupported rejects
	// temperature.
	tests := []struct {
		name       string
		info       chat.ModelInfo
		wantMaxKey string
		wantTemp   bool
	}{
		{name: "classic model", wantMaxKey: "max_tokens", wantTemp: true},
		{name: "reasoning model", info: chat.ModelInfo{Reasoning: true}, wantMaxKey: "max_completion_tokens", wantTemp: true},
		{name: "temperature unsupported", info: chat.ModelInfo{Temperature: &falseValue}, wantMaxKey: "max_tokens"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var gotBody map[string]any
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if err := json.UnmarshalRead(r.Body, &gotBody); err != nil {
					t.Errorf("decode body: %v", err)
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`)
			}))
			defer srv.Close()

			p, err := New(Config{APIKey: "k", Endpoint: srv.URL, Deployment: "d"})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := p.Chat(context.Background(), chat.Request{
				Model:       "gpt-5.4",
				Messages:    []chat.Message{{Role: chat.RoleUser, Content: "x"}},
				ModelInfo:   tc.info,
				MaxTokens:   64,
				Temperature: 0.5,
			}); err != nil {
				t.Fatalf("Chat: %v", err)
			}

			if gotBody[tc.wantMaxKey] != float64(64) {
				t.Errorf("%s = %v, want 64 (body %v)", tc.wantMaxKey, gotBody[tc.wantMaxKey], gotBody)
			}
			for _, key := range []string{"max_tokens", "max_completion_tokens"} {
				if key != tc.wantMaxKey && gotBody[key] != nil {
					t.Errorf("body sent %s = %v, want it omitted", key, gotBody[key])
				}
			}
			if _, ok := gotBody["temperature"]; ok != tc.wantTemp {
				t.Errorf("temperature present = %v, want %v (body %v)", ok, tc.wantTemp, gotBody)
			}
		})
	}
}

func TestChat_RateLimit_TypedProviderError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "7")
		w.Header().Set("X-Request-Id", "req-azure-123")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"error":"slow down"}`)
	}))
	defer srv.Close()
	p, err := New(Config{APIKey: "k", Endpoint: srv.URL, Deployment: "d"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = p.Chat(context.Background(), chat.Request{
		Model:    "gpt-5.4",
		Messages: []chat.Message{{Role: chat.RoleUser, Content: "x"}},
	})

	var perr *errx.ProviderError
	if !errors.As(err, &perr) {
		t.Fatalf("expected *errx.ProviderError, got %T: %v", err, err)
	}
	if perr.Provider != "azure" {
		t.Errorf("Provider = %q, want azure", perr.Provider)
	}
	if perr.StatusCode != http.StatusTooManyRequests {
		t.Errorf("StatusCode = %d, want %d", perr.StatusCode, http.StatusTooManyRequests)
	}
	if perr.RequestID != "req-azure-123" {
		t.Errorf("RequestID = %q, want req-azure-123", perr.RequestID)
	}
	if perr.RetryAfter != 7*time.Second {
		t.Errorf("RetryAfter = %v, want 7s", perr.RetryAfter)
	}
	if !perr.Retryable {
		t.Error("Retryable = false, want true for 429")
	}
}

func TestNew_RequiresAllFields(t *testing.T) {
	if _, err := New(Config{}); err == nil {
		t.Fatal("expected error for empty config")
	}
	if _, err := New(Config{APIKey: "k"}); err == nil {
		t.Fatal("expected error when Endpoint and Deployment missing")
	}
	if _, err := New(Config{APIKey: "k", Endpoint: "https://e.com"}); err == nil {
		t.Fatal("expected error when Deployment missing")
	}
	if _, err := New(Config{APIKey: "k", Endpoint: "https://e.com", Deployment: "d"}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestNew_UsesConfiguredHTTPClient(t *testing.T) {
	client := &http.Client{}
	p, err := New(Config{APIKey: "k", Endpoint: "https://e.com", Deployment: "d", HTTPClient: client})
	if err != nil {
		t.Fatal(err)
	}
	if p.client != client {
		t.Fatal("provider did not retain configured HTTP client")
	}
}

func TestChat_NonStreaming(t *testing.T) {
	var gotURL, gotAuth, gotCT string
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotURL = r.URL.String()
		gotAuth = r.Header.Get("api-key")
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

	p, err := New(Config{
		APIKey:     "secret",
		Endpoint:   srv.URL,
		Deployment: "my-deployment",
	})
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

	// Verify Azure-specific URL path
	const wantPath = "/openai/deployments/my-deployment/chat/completions?api-version=2024-02-01"
	if gotURL != wantPath {
		t.Errorf("URL = %q, want %q", gotURL, wantPath)
	}
	// Verify api-key header (not Bearer)
	if gotAuth != "secret" {
		t.Errorf("api-key header = %q, want %q", gotAuth, "secret")
	}
	if !strings.HasPrefix(gotCT, "application/json") {
		t.Errorf("Content-Type = %q", gotCT)
	}
	if gotBody["stream"] != false {
		t.Errorf("stream = %v", gotBody["stream"])
	}
	if gotBody["model"] != "gpt-5.4" {
		t.Errorf("model = %v", gotBody["model"])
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

func TestChatStream_SSE(t *testing.T) {
	var gotURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotURL = r.URL.String()
		if r.Header.Get("Accept") != "text/event-stream" {
			t.Errorf("Accept = %q", r.Header.Get("Accept"))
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

	p, err := New(Config{APIKey: "k", Endpoint: srv.URL, Deployment: "my-dep"})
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

	// Verify Azure URL
	const wantPath = "/openai/deployments/my-dep/chat/completions?api-version=2024-02-01"
	if gotURL != wantPath {
		t.Errorf("URL = %q, want %q", gotURL, wantPath)
	}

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

func TestEmbed(t *testing.T) {
	var gotURL, gotAuth string
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotURL = r.URL.String()
		gotAuth = r.Header.Get("api-key")
		_ = json.UnmarshalRead(r.Body, &gotBody)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{
			"object":"list",
			"data":[
				{"object":"embedding","index":0,"embedding":[0.1,0.2,0.3]},
				{"object":"embedding","index":1,"embedding":[0.4,0.5,0.6]}
			],
			"model":"text-embedding-ada-002",
			"usage":{"prompt_tokens":5,"total_tokens":5}
		}`)
	}))
	defer srv.Close()

	p, err := New(Config{APIKey: "k", Endpoint: srv.URL, Deployment: "emb-dep"})
	if err != nil {
		t.Fatal(err)
	}
	resp, err := p.Embed(context.Background(), embed.Request{
		Model:  "text-embedding-ada-002",
		Inputs: []string{"hello", "world"},
	})
	if err != nil {
		t.Fatalf("Embed: %v", err)
	}

	const wantPath = "/openai/deployments/emb-dep/embeddings?api-version=2024-02-01"
	if gotURL != wantPath {
		t.Errorf("URL = %q, want %q", gotURL, wantPath)
	}
	if gotAuth != "k" {
		t.Errorf("api-key = %q", gotAuth)
	}
	if gotBody["model"] != "text-embedding-ada-002" {
		t.Errorf("model = %v", gotBody["model"])
	}
	if resp.Model != "text-embedding-ada-002" {
		t.Errorf("resp model = %q", resp.Model)
	}
	if len(resp.Embeddings) != 2 {
		t.Fatalf("expected 2 embeddings, got %d", len(resp.Embeddings))
	}
	if resp.Embeddings[0].Index != 0 || len(resp.Embeddings[0].Vector) != 3 {
		t.Errorf("embedding 0: %+v", resp.Embeddings[0])
	}
	if resp.Embeddings[1].Index != 1 || len(resp.Embeddings[1].Vector) != 3 {
		t.Errorf("embedding 1: %+v", resp.Embeddings[1])
	}
	if resp.Usage.TotalTokens != 5 {
		t.Errorf("usage: %+v", resp.Usage)
	}
}

func TestEmbed_OutOfRangeIndex(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{
			"object":"list",
			"data":[
				{"object":"embedding","index":7,"embedding":[0.1,0.2]},
				{"object":"embedding","index":-1,"embedding":[0.3,0.4]}
			],
			"model":"text-embedding-ada-002",
			"usage":{"prompt_tokens":2,"total_tokens":2}
		}`)
	}))
	defer srv.Close()

	p, err := New(Config{APIKey: "k", Endpoint: srv.URL, Deployment: "emb-dep"})
	if err != nil {
		t.Fatal(err)
	}
	resp, err := p.Embed(context.Background(), embed.Request{
		Model:  "text-embedding-ada-002",
		Inputs: []string{"hello", "world"},
	})
	if err != nil {
		t.Fatalf("Embed: %v", err)
	}
	if len(resp.Embeddings) != 2 {
		t.Fatalf("expected 2 embeddings, got %d", len(resp.Embeddings))
	}
	for i := range resp.Embeddings {
		if resp.Embeddings[i].Index != i {
			t.Errorf("embedding %d Index = %d, want %d", i, resp.Embeddings[i].Index, i)
		}
	}
}

func TestImage_GenerateImage(t *testing.T) {
	var gotURL, gotAuth string
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotURL = r.URL.String()
		gotAuth = r.Header.Get("api-key")
		_ = json.UnmarshalRead(r.Body, &gotBody)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{
			"created":1713139200,
			"data":[
				{"url":"https://example.com/img1.png","b64_json":"base64data","media_type":"image/png"},
				{"url":"https://example.com/img2.png"}
			]
		}`)
	}))
	defer srv.Close()

	p, err := New(Config{APIKey: "k", Endpoint: srv.URL, Deployment: "dall-e-3"})
	if err != nil {
		t.Fatal(err)
	}
	resp, err := p.GenerateImage(context.Background(), image.GenerateImageRequest{
		Model:  "dall-e-3",
		Prompt: "a cat",
		N:      2,
		Size:   "1024x1024",
	})
	if err != nil {
		t.Fatalf("GenerateImage: %v", err)
	}

	const wantPath = "/openai/deployments/dall-e-3/images/generations?api-version=2024-02-01"
	if gotURL != wantPath {
		t.Errorf("URL = %q, want %q", gotURL, wantPath)
	}
	if gotAuth != "k" {
		t.Errorf("api-key = %q", gotAuth)
	}
	if gotBody["model"] != "dall-e-3" {
		t.Errorf("model = %v", gotBody["model"])
	}
	if gotBody["prompt"] != "a cat" {
		t.Errorf("prompt = %v", gotBody["prompt"])
	}
	if len(resp.Images) != 2 {
		t.Fatalf("expected 2 images, got %d", len(resp.Images))
	}
	if resp.Images[0].URL != "https://example.com/img1.png" {
		t.Errorf("image 0 URL = %q", resp.Images[0].URL)
	}
	if resp.Images[0].Base64 != "base64data" {
		t.Errorf("image 0 Base64 = %q", resp.Images[0].Base64)
	}
	if resp.Images[0].MediaType != "image/png" {
		t.Errorf("image 0 MediaType = %q", resp.Images[0].MediaType)
	}
}

func TestChat_AuthError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"error":"access denied"}`)
	}))
	defer srv.Close()
	p, _ := New(Config{APIKey: "k", Endpoint: srv.URL, Deployment: "d"})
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
	p, _ := New(Config{APIKey: "k", Endpoint: srv.URL, Deployment: "d"})
	_, err := p.Chat(context.Background(), chat.Request{
		Model:    "gpt-5.4",
		Messages: []chat.Message{{Role: chat.RoleUser, Content: "x"}},
	})
	if !errors.Is(err, chat.ErrRateLimited) {
		t.Fatalf("expected ErrRateLimited, got %v", err)
	}
}

func TestEmbed_AuthError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"error":"access denied"}`)
	}))
	defer srv.Close()
	p, _ := New(Config{APIKey: "k", Endpoint: srv.URL, Deployment: "d"})
	_, err := p.Embed(context.Background(), embed.Request{
		Model:  "text-embedding-ada-002",
		Inputs: []string{"x"},
	})
	if !errors.Is(err, embed.ErrAuthFailed) {
		t.Fatalf("expected embed.ErrAuthFailed, got %v", err)
	}
}

func TestImage_AuthError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, `{"error":"forbidden"}`)
	}))
	defer srv.Close()
	p, _ := New(Config{APIKey: "k", Endpoint: srv.URL, Deployment: "d"})
	_, err := p.GenerateImage(context.Background(), image.GenerateImageRequest{
		Model:  "dall-e-3",
		Prompt: "cat",
	})
	if !errors.Is(err, image.ErrAuthFailed) {
		t.Fatalf("expected image.ErrAuthFailed, got %v", err)
	}
}
