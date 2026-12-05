package runtime

import (
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/samcharles93/ai-sdk/chat"
	"github.com/samcharles93/ai-sdk/core"
	"github.com/samcharles93/ai-sdk/embed"
	"github.com/samcharles93/ai-sdk/speech"
	"github.com/samcharles93/ai-sdk/transcribe"
)

// openAICompatibleHandler is a minimal OpenAI-compatible chat completions
// endpoint for testing the runtime end-to-end. It supports both streaming
// and non-streaming requests.
func openAICompatibleHandler(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/v1/chat/completions" {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}

	body, _ := io.ReadAll(r.Body)
	var req struct {
		Model    string `json:"model"`
		Stream   bool   `json:"stream"`
		Messages []struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"messages"`
	}
	_ = json.Unmarshal(body, &req)

	if !req.Stream {
		resp := map[string]any{
			"id":      "chatcmpl-test",
			"model":   req.Model,
			"choices": []map[string]any{{"message": map[string]any{"role": "assistant", "content": "hello from " + req.Model}}},
			"usage":   map[string]any{"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15},
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.MarshalWrite(w, resp)
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}

	chunks := []map[string]any{
		{"id": "chatcmpl-test", "model": req.Model, "choices": []map[string]any{{"delta": map[string]any{"role": "assistant"}}}},
		{"id": "chatcmpl-test", "model": req.Model, "choices": []map[string]any{{"delta": map[string]any{"content": "hello"}}}},
		{"id": "chatcmpl-test", "model": req.Model, "choices": []map[string]any{{"delta": map[string]any{"content": " from "}}}},
		{"id": "chatcmpl-test", "model": req.Model, "choices": []map[string]any{{"delta": map[string]any{"content": req.Model}, "finish_reason": "stop"}}},
	}
	for _, ch := range chunks {
		data, _ := json.Marshal(ch)
		_, _ = w.Write([]byte("data: " + string(data) + "\n\n"))
		flusher.Flush()
	}
	_, _ = w.Write([]byte("data: [DONE]\n\n"))
	flusher.Flush()
}

func TestRuntimeChatWithCustomOpenAICompatibleProvider(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(openAICompatibleHandler))
	defer ts.Close()

	RegisterBuiltinClasses()

	rt := NewRuntime(Config{
		Providers: map[string]ProviderConfig{
			"local": {
				ID:      "local",
				Class:   "openai-compatible",
				BaseURL: ts.URL,
				Auth: AuthConfig{
					Type:   AuthTypeAPIKey,
					APIKey: "test-key",
				},
			},
		},
	})

	result, err := rt.Chat(context.Background(), "local/test-model", core.GenerateOptions{
		Messages: []chat.Message{{Role: chat.RoleUser, Content: "hi"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.Text != "hello from test-model" {
		t.Fatalf("text = %q", result.Text)
	}
	if result.TotalUsage.PromptTokens != 10 {
		t.Fatalf("prompt tokens = %d", result.TotalUsage.PromptTokens)
	}
}

func TestRuntimeChatStreamWithCustomProvider(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(openAICompatibleHandler))
	defer ts.Close()

	RegisterBuiltinClasses()

	rt := NewRuntime(Config{
		Providers: map[string]ProviderConfig{
			"local": {
				ID:      "local",
				Class:   "openai-compatible",
				BaseURL: ts.URL,
				Auth: AuthConfig{
					Type:   AuthTypeAPIKey,
					APIKey: "test-key",
				},
			},
		},
	})

	stream, err := rt.ChatStream(context.Background(), "local/test-model", core.GenerateOptions{
		Messages: []chat.Message{{Role: chat.RoleUser, Content: "hi"}},
	})
	if err != nil {
		t.Fatal(err)
	}

	var text strings.Builder
	for p := range stream.FullStream {
		if p.Type == core.StreamPartTextDelta {
			text.WriteString(p.TextDelta)
		}
	}

	got := text.String()
	if got != "hello from test-model" {
		t.Fatalf("streamed text = %q", got)
	}
}

func TestRuntimeSpeechAndTranscribeWithOpenAIClass(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/audio/speech", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/mpeg")
		_, _ = w.Write([]byte("fake-audio-bytes"))
	})
	mux.HandleFunc("/v1/audio/transcriptions", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"text":"hello world"}`))
	})
	ts := httptest.NewServer(mux)
	defer ts.Close()

	RegisterBuiltinClasses()

	rt := NewRuntime(Config{
		Providers: map[string]ProviderConfig{
			"local": {
				ID:      "local",
				Class:   "openai",
				BaseURL: ts.URL,
				Auth: AuthConfig{
					Type:   AuthTypeAPIKey,
					APIKey: "test-key",
				},
			},
		},
	})

	speechResp, err := rt.Speech(context.Background(), "local/tts-1", speech.GenerateSpeechRequest{
		Text: "hi there",
	})
	if err != nil {
		t.Fatalf("Speech: %v", err)
	}
	if string(speechResp.Audio) != "fake-audio-bytes" {
		t.Fatalf("audio = %q", speechResp.Audio)
	}

	transcribeResp, err := rt.Transcribe(context.Background(), "local/whisper-1", transcribe.TranscribeRequest{
		Audio: []byte("fake-input-audio"),
	})
	if err != nil {
		t.Fatalf("Transcribe: %v", err)
	}
	if transcribeResp.Text != "hello world" {
		t.Fatalf("text = %q", transcribeResp.Text)
	}
}

// TestRuntimeEmbedWithOpenAIClass checks the openai class surfaces an
// embed.Provider and that Runtime.Embed reaches /v1/embeddings with the model
// resolved from the reference.
func TestRuntimeEmbedWithOpenAIClass(t *testing.T) {
	var gotBody struct {
		Model string   `json:"model"`
		Input []string `json:"input"`
	}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/embeddings" {
			t.Errorf("path = %q, want /v1/embeddings", r.URL.Path)
		}
		body, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(body, &gotBody); err != nil {
			t.Errorf("decode request: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"object":"list","data":[{"object":"embedding","index":0,"embedding":[0.1,0.2]}],"model":"text-embedding-3-small","usage":{"prompt_tokens":1,"total_tokens":1}}`)
	}))
	defer ts.Close()

	RegisterBuiltinClasses()

	rt := NewRuntime(Config{
		Providers: map[string]ProviderConfig{
			"local": {
				ID:      "local",
				Class:   "openai",
				BaseURL: ts.URL,
				Auth: AuthConfig{
					Type:   AuthTypeAPIKey,
					APIKey: "test-key",
				},
			},
		},
	})

	resp, err := rt.Embed(context.Background(), "local/text-embedding-3-small", embed.Request{Inputs: []string{"hello"}})
	if err != nil {
		t.Fatalf("Embed: %v", err)
	}
	if len(resp.Embeddings) != 1 || len(resp.Embeddings[0].Vector) != 2 {
		t.Fatalf("embeddings = %+v, want a single two-dimensional vector", resp.Embeddings)
	}
	if gotBody.Model != "text-embedding-3-small" || len(gotBody.Input) != 1 {
		t.Fatalf("request = %+v, want the resolved model and one input", gotBody)
	}
}

func TestRuntimeDefaultProvider(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(openAICompatibleHandler))
	defer ts.Close()

	RegisterBuiltinClasses()

	rt := NewRuntime(Config{
		DefaultProvider: "local",
		Providers: map[string]ProviderConfig{
			"local": {
				ID:      "local",
				Class:   "openai-compatible",
				BaseURL: ts.URL,
				Auth: AuthConfig{
					Type:   AuthTypeAPIKey,
					APIKey: "test-key",
				},
			},
		},
	})

	ref, err := rt.ParseModelRef("test-model")
	if err != nil {
		t.Fatal(err)
	}
	if ref.ProviderID != "local" || ref.ModelID != "test-model" {
		t.Fatalf("ref = %+v", ref)
	}
}

func TestRuntimeCatalogProviderResolution(t *testing.T) {
	RegisterBuiltinClasses()

	catalog := NewCatalog(CatalogOptions{})
	if err := catalog.LoadFromJSON([]byte(`{
		"groq": {
			"id": "groq",
			"npm": "@ai-sdk/groq",
			"api": "https://api.groq.com/openai/v1",
			"env": ["GROQ_API_KEY"],
			"models": {
				"llama3-8b-8192": {"id": "llama3-8b-8192"}
			}
		}
	}`)); err != nil {
		t.Fatal(err)
	}

	rt := NewRuntimeWithCatalog(Config{}, catalog)

	cfg, err := rt.buildProviderConfig("groq")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Class != "groq" {
		t.Fatalf("class = %q, want groq", cfg.Class)
	}
	if cfg.BaseURL != "https://api.groq.com/openai/v1" {
		t.Fatalf("base_url = %q", cfg.BaseURL)
	}
}

func TestRuntimeGoogleSDKNameCompatibility(t *testing.T) {
	RegisterBuiltinClasses()

	catalog := NewCatalog(CatalogOptions{})
	if err := catalog.LoadFromJSON([]byte(`{
		"google": {
			"id": "google",
			"npm": "@ai-sdk/google",
			"api": "https://generativelanguage.googleapis.com/v1beta",
			"env": ["GEMINI_API_KEY"],
			"models": {
				"gemini-2.0-flash": {"id": "gemini-2.0-flash"}
			}
		}
	}`)); err != nil {
		t.Fatal(err)
	}

	rt := NewRuntimeWithCatalog(Config{}, catalog)

	cfg, err := rt.buildProviderConfig("google")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Class != "gemini-interactions" {
		t.Fatalf("class = %q, want gemini-interactions", cfg.Class)
	}
	if cfg.BaseURL != "https://generativelanguage.googleapis.com/v1beta" {
		t.Fatalf("base_url = %q, want https://generativelanguage.googleapis.com/v1beta", cfg.BaseURL)
	}

	class, err := rt.classForProvider(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if class.Name() != "gemini-interactions" {
		t.Fatalf("class.Name() = %q, want gemini-interactions", class.Name())
	}
}

func TestRuntimeTogetherAIProviderResolution(t *testing.T) {
	RegisterBuiltinClasses()

	catalog := NewCatalog(CatalogOptions{})
	if err := catalog.LoadFromJSON([]byte(`{
		"togetherai": {
			"id": "togetherai",
			"npm": "@ai-sdk/togetherai",
			"api": "https://api.together.xyz/v1",
			"env": ["TOGETHER_API_KEY"],
			"models": {
				"meta-llama/Meta-Llama-3.1-70B-Instruct-Turbo": {"id": "meta-llama/Meta-Llama-3.1-70B-Instruct-Turbo"}
			}
		}
	}`)); err != nil {
		t.Fatal(err)
	}

	rt := NewRuntimeWithCatalog(Config{}, catalog)

	cfg, err := rt.buildProviderConfig("togetherai")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Class != "togetherai" {
		t.Fatalf("class = %q, want togetherai", cfg.Class)
	}
	if cfg.BaseURL != "https://api.together.xyz/v1" {
		t.Fatalf("base_url = %q, want https://api.together.xyz/v1", cfg.BaseURL)
	}

	class, err := rt.classForProvider(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if class.Name() != "togetherai" {
		t.Fatalf("class.Name() = %q, want togetherai", class.Name())
	}
}

func TestRuntimeMissingProvider(t *testing.T) {
	RegisterBuiltinClasses()
	rt := NewRuntime(Config{})

	_, err := rt.Chat(context.Background(), "missing/model", core.GenerateOptions{})
	if !errors.Is(err, ErrProviderNotFound) {
		t.Fatalf("err = %v", err)
	}
}

// TestMergeModelInfoWithConfigExtra covers per-model Extra surviving the merge
// onto catalog metadata, and that a config entry wins a key collision.
func TestMergeModelInfoWithConfigExtra(t *testing.T) {
	tests := []struct {
		name  string
		base  map[string]any
		extra map[string]any
		want  map[string]any
	}{
		{
			name:  "config extra reaches a catalog model",
			extra: map[string]any{"deployment": "model-dep"},
			want:  map[string]any{"deployment": "model-dep"},
		},
		{
			name:  "config extra wins a collision",
			base:  map[string]any{"deployment": "catalog-dep", "api_version": "v1"},
			extra: map[string]any{"deployment": "model-dep"},
			want:  map[string]any{"deployment": "model-dep", "api_version": "v1"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			info := mergeModelInfoWithConfig(ModelInfo{ID: "m", Extra: tc.base}, ModelConfig{ID: "m", Extra: tc.extra})
			for k, want := range tc.want {
				if got := info.Extra[k]; got != want {
					t.Errorf("Extra[%q] = %v, want %v", k, got, want)
				}
			}
			if len(info.Extra) != len(tc.want) {
				t.Errorf("Extra = %v, want %v", info.Extra, tc.want)
			}
			info.Extra["written"] = true
			if _, ok := tc.extra["written"]; ok {
				t.Error("merge aliases the configured Extra map")
			}
			if _, ok := tc.base["written"]; ok {
				t.Error("merge aliases the catalog Extra map")
			}
		})
	}
}
