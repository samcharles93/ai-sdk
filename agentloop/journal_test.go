package agentloop

import (
	"testing"

	"github.com/samcharles93/ai-sdk/chat"
)

// A resumed run compares digests of the same request, so repeated hashing of
// a request holding multi-key maps must not drift.
func TestDigestRequestCanonical(t *testing.T) {
	metadata := map[string]string{"a": "1", "b": "2", "c": "3", "d": "4", "e": "5", "f": "6"}
	options := map[string]any{"temperature": 0.2, "top_p": 0.9, "seed": 7, "verbosity": "low", "stop": []string{"x"}}
	tests := []struct {
		name string
		req  chat.Request
	}{
		{"metadata", chat.Request{Model: "m", Messages: []chat.Message{{Role: chat.RoleUser, Content: "hi"}}, Metadata: metadata}},
		{"provider options", chat.Request{Model: "m", ProviderOptions: options, Messages: []chat.Message{{Role: chat.RoleUser, Content: "hi"}}}},
		{"message provider options", chat.Request{Model: "m", Messages: []chat.Message{{
			Role:            chat.RoleUser,
			Content:         "hi",
			ProviderOptions: options,
		}}}},
		{"part provider metadata", chat.Request{Model: "m", Messages: []chat.Message{{
			Role:    chat.RoleUser,
			Content: "hi",
			Parts: chat.Parts{chat.ReasoningPart{
				Text:             "thinking",
				ProviderMetadata: options,
			}},
		}}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			first, err := digestRequest(tt.req)
			if err != nil {
				t.Fatalf("digest: %v", err)
			}
			for i := range 100 {
				got, err := digestRequest(tt.req)
				if err != nil {
					t.Fatalf("digest %d: %v", i, err)
				}
				if got != first {
					t.Fatalf("digest %d = %s, want %s", i, got, first)
				}
			}
		})
	}
}
