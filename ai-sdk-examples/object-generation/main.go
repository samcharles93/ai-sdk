// Command object-generation demonstrates structured JSON output with
// core.GenerateTypedObject: a Go struct becomes the JSON Schema sent to the
// model, and the model's reply is decoded back into that struct.
//
//	Usage:
//	  OPENAI_API_KEY=sk-... go run ./ai-sdk-examples/object-generation/
package main

import (
	"context"
	"fmt"
	"log"
	"os"

	"github.com/samcharles93/ai-sdk/core"
	"github.com/samcharles93/ai-sdk/object"
	"github.com/samcharles93/ai-sdk/provider/openaiobject"
)

// profile is the shape the model must produce. The json tags name the schema
// properties, so no JSON Schema is written by hand.
type profile struct {
	Name    string   `json:"name"`
	Age     int      `json:"age"`
	Hobbies []string `json:"hobbies"`
}

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	apiKey := os.Getenv("OPENAI_API_KEY")
	if apiKey == "" {
		return fmt.Errorf("OPENAI_API_KEY environment variable is required")
	}

	// openaiobject serves object generation; provider/openai serves the
	// other capabilities.
	provider, err := openaiobject.New(openaiobject.Config{APIKey: apiKey})
	if err != nil {
		return fmt.Errorf("create openaiobject provider: %w", err)
	}

	// GenerateTypedObject derives object.Request.Schema from profile and
	// rejects a reply carrying fields profile does not declare, so schema
	// drift surfaces as an error instead of being silently dropped.
	got, err := core.GenerateTypedObject[profile](context.Background(), provider, object.Request{
		Model:  "gpt-5.4",
		Prompt: "Generate a profile for a fictional character named Alice who is a software engineer.",
	})
	if err != nil {
		return fmt.Errorf("generate object: %w", err)
	}

	fmt.Printf("name:    %s\n", got.Name)
	fmt.Printf("age:     %d\n", got.Age)
	fmt.Printf("hobbies: %v\n", got.Hobbies)
	return nil
}
