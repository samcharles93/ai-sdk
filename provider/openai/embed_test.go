package openai

import (
	"context"
	"encoding/json/v2"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/samcharles93/ai-sdk/embed"
)

// TestEmbed_ProviderOptions verifies Go callers reach the wire whether they
// pass dimensions as int or as float64, which raw map assertions silently
// dropped.
func TestEmbed_ProviderOptions(t *testing.T) {
	cases := []struct {
		name    string
		options map[string]any
		want    float64
	}{
		{name: "int dimensions", options: map[string]any{"dimensions": 512}, want: 512},
		{name: "float64 dimensions", options: map[string]any{"dimensions": 512.0}, want: 512},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var gotBody map[string]any
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_ = json.UnmarshalRead(r.Body, &gotBody)
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{
					"object":"list",
					"data":[{"object":"embedding","index":0,"embedding":[0.1,0.2]}],
					"model":"text-embedding-3-small",
					"usage":{"prompt_tokens":1,"total_tokens":1}
				}`)
			}))
			defer srv.Close()

			p, err := New(Config{APIKey: "secret", BaseURL: srv.URL})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := p.Embed(context.Background(), embed.Request{
				Model:           "text-embedding-3-small",
				Inputs:          []string{"hello"},
				ProviderOptions: map[string]any{"openai": tc.options},
			}); err != nil {
				t.Fatalf("Embed: %v", err)
			}

			if got, ok := gotBody["dimensions"].(float64); !ok || got != tc.want {
				t.Errorf("dimensions = %v, want %v", gotBody["dimensions"], tc.want)
			}
		})
	}
}
