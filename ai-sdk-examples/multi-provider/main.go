// Command multi-provider demonstrates resolving several providers through one
// runtime and using it for different model capabilities (chat, embedding,
// reranking) without holding a provider instance per backend.
//
//	Usage:
//	  OPENAI_API_KEY=sk-... COHERE_API_KEY=... go run ./ai-sdk-examples/multi-provider/
package main

import (
	"context"
	"fmt"
	"log"
	"os"

	"github.com/samcharles93/ai-sdk/chat"
	"github.com/samcharles93/ai-sdk/core"
	"github.com/samcharles93/ai-sdk/embed"
	"github.com/samcharles93/ai-sdk/rerank"
	"github.com/samcharles93/ai-sdk/runtime"
)

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

// model declares a model explicitly so the example does not depend on the
// models.dev catalog, which does not list every model these providers serve.
func model(id string, caps ...runtime.Capability) runtime.ModelConfig {
	return runtime.ModelConfig{ID: id, Capabilities: caps}
}

func run() error {
	openaiKey := os.Getenv("OPENAI_API_KEY")
	if openaiKey == "" {
		return fmt.Errorf("OPENAI_API_KEY environment variable is required")
	}
	cohereKey := os.Getenv("COHERE_API_KEY")
	if cohereKey == "" {
		return fmt.Errorf("COHERE_API_KEY environment variable is required")
	}

	runtime.RegisterBuiltinClasses()

	rt := runtime.NewRuntime(runtime.Config{
		Providers: map[string]runtime.ProviderConfig{
			"openai": {
				ID:    "openai",
				Class: "openai",
				Auth:  runtime.AuthConfig{Type: runtime.AuthTypeAPIKey, APIKey: openaiKey},
				Models: []runtime.ModelConfig{
					model("text-embedding-3-small", runtime.CapabilityEmbed),
					model("gpt-5.4", runtime.CapabilityChat),
				},
			},
			"cohere": {
				ID:    "cohere",
				Class: "cohere",
				Auth:  runtime.AuthConfig{Type: runtime.AuthTypeAPIKey, APIKey: cohereKey},
				Models: []runtime.ModelConfig{
					model("embed-english-v3.0", runtime.CapabilityEmbed),
					model("rerank-english-v3.0", runtime.CapabilityRerank),
				},
			},
		},
	})

	ctx := context.Background()

	fmt.Println("=== Embedding (OpenAI) ===")
	embResp, err := rt.Embed(ctx, "openai/text-embedding-3-small", embed.Request{
		Inputs: []string{"Hello, world!"},
	})
	if err != nil {
		return fmt.Errorf("embed: %w", err)
	}
	fmt.Printf("  Dimensions: %d\n", len(embResp.Embeddings[0].Vector))
	fmt.Printf("  Tokens:     %d prompt / %d total\n",
		embResp.Usage.PromptTokens, embResp.Usage.TotalTokens)

	fmt.Println("\n=== Embedding (Cohere) ===")
	cohereEmbResp, err := rt.Embed(ctx, "cohere/embed-english-v3.0", embed.Request{
		Inputs: []string{"Multi-provider AI SDK example"},
	})
	if err != nil {
		return fmt.Errorf("cohere embed: %w", err)
	}
	fmt.Printf("  Dimensions: %d\n", len(cohereEmbResp.Embeddings[0].Vector))
	fmt.Printf("  Tokens:     %d prompt / %d total\n",
		cohereEmbResp.Usage.PromptTokens, cohereEmbResp.Usage.TotalTokens)

	fmt.Println("\n=== Reranking (Cohere) ===")
	rerankResp, err := rt.Rerank(ctx, "cohere/rerank-english-v3.0", rerank.Request{
		Query: "Go language features and deployment",
		Documents: []string{
			"Go compiles to static binaries for simple deployment.",
			"Docker is useful for containerizing Python applications.",
			"Go's goroutines provide lightweight concurrency for high-throughput services.",
		},
		TopN: 2,
	})
	if err != nil {
		return fmt.Errorf("rerank: %w", err)
	}
	for i, item := range rerankResp.Ranking {
		fmt.Printf("  %d. Score: %.4f: %s\n", i+1, item.Score, item.Document)
	}

	fmt.Println("\n=== Chat (OpenAI) ===")
	chatResp, err := rt.Chat(ctx, "openai/gpt-5.4", core.GenerateOptions{
		Messages: []chat.Message{
			{Role: chat.RoleUser, Content: "What is Go best known for? Answer in one sentence."},
		},
	})
	if err != nil {
		return fmt.Errorf("chat: %w", err)
	}
	content := chatResp.Text
	if len(content) > 120 {
		content = content[:120] + "..."
	}
	fmt.Printf("  Response: %s\n", content)
	fmt.Printf("  Tokens:   %d prompt / %d completion / %d total\n",
		chatResp.TotalUsage.PromptTokens, chatResp.TotalUsage.CompletionTokens, chatResp.TotalUsage.TotalTokens)

	return nil
}
