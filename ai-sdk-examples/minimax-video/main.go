// Command minimax-video submits a text-to-video job to MiniMax through the
// ai-sdk runtime, the way an operator (or archie) wires a provider.
//
// models.dev does publish minimax, but only as its Anthropic-compatible
// entry: npm "@ai-sdk/anthropic" against https://api.minimax.io/anthropic/v1.
// A runtime that leaves Class and BaseURL blank therefore resolves minimax as
// the "anthropic" class pointing at the Anthropic path, and that class serves
// chat alone. Setting both explicitly below is what reaches the native
// endpoints. The minimax class serves chat (OpenAI-compatible), image,
// speech, video and music, each with its own model ID (for example MiniMax-H3,
// image-01, speech-2.8-hd).
//
// With MINIMAX_API_KEY set it submits a short text-to-video job, which can take
// minutes and polls internally. Without the key it prints the config and
// resolve pattern for reference.
//
//	Usage:
//	  MINIMAX_API_KEY=... go run ./ai-sdk-examples/minimax-video/
//	  (without key — prints API documentation)
package main

import (
	"context"
	"fmt"
	"log"
	"os"

	"github.com/samcharles93/ai-sdk/runtime"
	"github.com/samcharles93/ai-sdk/video"
)

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	apiKey := os.Getenv("MINIMAX_API_KEY")
	if apiKey == "" {
		printDocs()
		return nil
	}

	// Register the built-in provider classes (includes minimax) once at startup.
	runtime.RegisterBuiltinClasses()

	// The class and base URL are set by config, not inherited from the catalog;
	// see the package comment above. This is the custom-class pattern the
	// reference provider demonstrates for archie adoption.
	cfg := runtime.Config{
		Providers: map[string]runtime.ProviderConfig{
			"minimax": {
				ID:      "minimax",
				Class:   "minimax",
				BaseURL: "https://api.minimax.io",
				Auth: runtime.AuthConfig{
					Type:   runtime.AuthTypeAPIKey,
					APIKey: apiKey,
				},
			},
		},
	}
	rt := runtime.NewRuntime(cfg)

	resp, err := rt.Video(context.Background(), "minimax/MiniMax-H3", video.GenerateVideoRequest{
		Prompt: "A drone flyover of a misty mountain valley at sunrise",
	})
	if err != nil {
		return fmt.Errorf("generate video: %w", err)
	}

	for i, v := range resp.Videos {
		fmt.Printf("Video %d: %s (%s)\n", i+1, v.URL, v.MediaType)
	}
	return nil
}

func printDocs() {
	fmt.Println("MiniMax Video Generation — reference provider (runtime config pattern):")
	fmt.Println("  MINIMAX_API_KEY=... go run ./ai-sdk-examples/minimax-video/")
	fmt.Println()
	fmt.Println("models.dev lists minimax only as its Anthropic-compatible entry, so the")
	fmt.Println("class and base URL are set explicitly to reach the native video API:")
	fmt.Println("the catalog would otherwise send you to the anthropic class, which has no video.")
	fmt.Println()
	fmt.Println("Config + resolve pattern:")
	fmt.Println("  runtime.RegisterBuiltinClasses()  // includes minimax")
	fmt.Println("  rt := runtime.NewRuntime(runtime.Config{Providers: map[string]runtime.ProviderConfig{")
	fmt.Println("      \"minimax\": {ID: \"minimax\", Class: \"minimax\", BaseURL: \"https://api.minimax.io\",")
	fmt.Println("        Auth: runtime.AuthConfig{Type: runtime.AuthTypeAPIKey, APIKey: apiKey}},")
	fmt.Println("  }})")
	fmt.Println("  resp, err := rt.Video(ctx, \"minimax/MiniMax-H3\", video.GenerateVideoRequest{")
	fmt.Println("      Prompt: \"A drone flyover...\",")
	fmt.Println("  })")
	fmt.Println()
	fmt.Println("Note: video generation is expensive and may take minutes to complete.")
	fmt.Println("The provider handles the submit-and-poll loop internally.")
	fmt.Println()
	fmt.Println("MiniMax also serves chat (OpenAI-compatible), image, speech and music through")
	fmt.Println("the same runtime config: rt.Chat/rt.Image/rt.Speech/rt.Music with the right model refs.")
	fmt.Println()
	fmt.Println("For a provider not shipped here, register a custom runtime.ProviderClass")
	fmt.Println("and return a ProviderSet with the domain interface(s) you implement.")
}
