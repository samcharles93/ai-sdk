package agent

import (
	"context"
	"io"
	"runtime"
	"testing"
	"time"

	"github.com/samcharles93/ai-sdk/chat"
)

type captureProvider struct {
	request chat.Request
}

func (*captureProvider) Name() string { return "capture" }

func (*captureProvider) Chat(context.Context, chat.Request) (chat.Response, error) {
	return chat.Response{}, nil
}

func (p *captureProvider) ChatStream(_ context.Context, request chat.Request) (chat.Stream, error) {
	p.request = request
	return &singleChunkStream{chunk: chat.Chunk{FinishReason: "stop", Done: true}}, nil
}

type singleChunkStream struct {
	chunk chat.Chunk
	read  bool
}

func (s *singleChunkStream) Next(context.Context) (chat.Chunk, error) {
	if s.read {
		return chat.Chunk{}, io.EOF
	}
	s.read = true
	return s.chunk, nil
}

func (*singleChunkStream) Close() error { return nil }

// endlessProvider streams text until the caller cancels, so an agent run
// stays live for as long as the test needs it.
type endlessProvider struct{}

func (*endlessProvider) Name() string { return "endless" }

func (*endlessProvider) Chat(context.Context, chat.Request) (chat.Response, error) {
	return chat.Response{}, nil
}

func (*endlessProvider) ChatStream(context.Context, chat.Request) (chat.Stream, error) {
	return endlessStream{}, nil
}

type endlessStream struct{}

func (endlessStream) Next(ctx context.Context) (chat.Chunk, error) {
	if err := ctx.Err(); err != nil {
		return chat.Chunk{}, err
	}
	return chat.Chunk{Delta: "tick"}, nil
}

func (endlessStream) Close() error { return nil }

// A caller that cancels and stops reading must not pin the run goroutine
// or the StreamText goroutines behind it.
func TestAgentRunCancelWithoutReaderReleasesGoroutines(t *testing.T) {
	before := runtime.NumGoroutine()

	ctx, cancel := context.WithCancel(context.Background())
	a := Agent{Provider: &endlessProvider{}}
	events, err := a.Run(ctx, "hello")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := <-events; !ok {
		t.Fatal("agent closed before emitting an event")
	}

	cancel()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if runtime.NumGoroutine() <= before {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("goroutines after cancel = %d, before run = %d", runtime.NumGoroutine(), before)
}

func TestAgentRunForwardsProviderOptions(t *testing.T) {
	provider := &captureProvider{}
	providerOptions := map[string]any{
		"openai": map[string]any{"reasoning_effort": "none"},
	}
	a := Agent{
		Provider:        provider,
		Model:           "gpt-5.6-terra",
		ProviderOptions: providerOptions,
	}

	events, err := a.Run(context.Background(), "hello")
	if err != nil {
		t.Fatal(err)
	}
	for range events {
	}

	openaiOptions, ok := provider.request.ProviderOptions["openai"].(map[string]any)
	if !ok || openaiOptions["reasoning_effort"] != "none" {
		t.Fatalf("provider options = %#v", provider.request.ProviderOptions)
	}
}
