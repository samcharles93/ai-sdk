package core

import (
	"context"
	"errors"
	"testing"

	"github.com/samcharles93/ai-sdk/chat"
)

// TestGenerateText_OnStepRunsBetweenSteps checks the seam: the hook fires
// before the second model call (not the first), sees the accumulated history,
// and its replacement is what the next call receives.
func TestGenerateText_OnStepRunsBetweenSteps(t *testing.T) {
	calc := NewTool("calc", "", nil, func(context.Context, string) (string, error) {
		return "5", nil
	})
	p := &fakeProvider{
		chatScript: []chat.Response{
			{ToolCalls: []chat.ToolCall{{ID: "call_1", Name: "calc", Arguments: `{}`}}, FinishReason: "tool_calls"},
			{Content: "done", FinishReason: "stop"},
		},
	}

	var called int
	var sawHistory []chat.Message
	_, err := GenerateText(context.Background(), p, GenerateOptions{
		Model: "m", Prompt: "x", Tools: ToolSet{"calc": calc}, MaxSteps: 3,
		OnStep: func(ctx context.Context, messages []chat.Message) ([]chat.Message, error) {
			called++
			sawHistory = messages
			return []chat.Message{{Role: chat.RoleUser, Content: "compacted"}}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if called != 1 {
		t.Fatalf("OnStep called %d times, want 1", called)
	}
	// The history the hook saw includes the prompt, the assistant tool call
	// and the tool result from step 0.
	if len(sawHistory) < 3 {
		t.Fatalf("expected >=3 history messages, got %d: %+v", len(sawHistory), sawHistory)
	}
	// The second model call received the replaced history.
	if len(p.chatCalls) != 2 {
		t.Fatalf("calls = %d", len(p.chatCalls))
	}
	second := p.chatCalls[1].Messages
	if len(second) != 1 || second[0].Content != "compacted" {
		t.Fatalf("second call messages = %+v, want the compacted marker", second)
	}
}

// TestGenerateText_OnStepNotCalledBeforeFirstCall checks the hook is skipped
// for the initial call.
func TestGenerateText_OnStepNotCalledBeforeFirstCall(t *testing.T) {
	p := &fakeProvider{
		chatScript: []chat.Response{{Content: "done", FinishReason: "stop"}},
	}
	var called int
	_, err := GenerateText(context.Background(), p, GenerateOptions{
		Model: "m", Prompt: "x",
		OnStep: func(context.Context, []chat.Message) ([]chat.Message, error) {
			called++
			return nil, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if called != 0 {
		t.Fatalf("OnStep called %d times on a single-step run, want 0", called)
	}
}

// TestGenerateText_OnStepNilKeepsHistory checks returning nil leaves the
// history untouched for the next call.
func TestGenerateText_OnStepNilKeepsHistory(t *testing.T) {
	calc := NewTool("calc", "", nil, func(context.Context, string) (string, error) {
		return "5", nil
	})
	p := &fakeProvider{
		chatScript: []chat.Response{
			{ToolCalls: []chat.ToolCall{{ID: "call_1", Name: "calc", Arguments: `{}`}}, FinishReason: "tool_calls"},
			{Content: "done", FinishReason: "stop"},
		},
	}
	_, err := GenerateText(context.Background(), p, GenerateOptions{
		Model: "m", Prompt: "x", Tools: ToolSet{"calc": calc}, MaxSteps: 3,
		OnStep: func(context.Context, []chat.Message) ([]chat.Message, error) {
			return nil, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	second := p.chatCalls[1].Messages
	if len(second) != 3 {
		t.Fatalf("expected 3 messages (prompt, assistant, tool), got %d: %+v", len(second), second)
	}
}

// TestStreamText_OnStepRunsBetweenSteps checks StreamText calls the hook on
// the same seam as GenerateText: once, before the second model call, and the
// replacement history is what that call receives.
func TestStreamText_OnStepRunsBetweenSteps(t *testing.T) {
	calc := NewTool("calc", "", nil, func(context.Context, string) (string, error) {
		return "5", nil
	})
	p := &fakeProvider{
		streamScript: [][]chat.Chunk{
			{
				{ToolCallDeltas: []chat.ToolCallDelta{{Index: 0, ID: "call_1", Name: "calc"}}},
				{ToolCallDeltas: []chat.ToolCallDelta{{Index: 0, ArgsDelta: `{}`}}},
				{FinishReason: "tool_calls", Done: true},
			},
			{
				{Delta: "done"},
				{FinishReason: "stop", Done: true},
			},
		},
	}

	var called int
	r, err := StreamText(context.Background(), p, GenerateOptions{
		Model: "m", Prompt: "x", Tools: ToolSet{"calc": calc}, MaxSteps: 3,
		OnStep: func(ctx context.Context, messages []chat.Message) ([]chat.Message, error) {
			called++
			return []chat.Message{{Role: chat.RoleUser, Content: "compacted"}}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	for range r.FullStream { //nolint:revive // drain to release the producer
	}
	if _, err := r.FinishReason(); err != nil {
		t.Fatal(err)
	}
	if called != 1 {
		t.Fatalf("OnStep called %d times, want 1", called)
	}
	if len(p.streamCalls) != 2 {
		t.Fatalf("calls = %d", len(p.streamCalls))
	}
	second := p.streamCalls[1].Messages
	if len(second) != 1 || second[0].Content != "compacted" {
		t.Fatalf("second call messages = %+v, want the compacted marker", second)
	}
}

// TestStreamText_OnStepErrorAborts checks a failing hook ends the stream with
// an error part and surfaces the hook's error to the consumer.
func TestStreamText_OnStepErrorAborts(t *testing.T) {
	boom := errors.New("compaction failed")
	calc := NewTool("calc", "", nil, func(context.Context, string) (string, error) {
		return "5", nil
	})
	p := &fakeProvider{
		streamScript: [][]chat.Chunk{
			{
				{ToolCallDeltas: []chat.ToolCallDelta{{Index: 0, ID: "call_1", Name: "calc"}}},
				{ToolCallDeltas: []chat.ToolCallDelta{{Index: 0, ArgsDelta: `{}`}}},
				{FinishReason: "tool_calls", Done: true},
			},
		},
	}

	r, err := StreamText(context.Background(), p, GenerateOptions{
		Model: "m", Prompt: "x", Tools: ToolSet{"calc": calc}, MaxSteps: 3,
		OnStep: func(context.Context, []chat.Message) ([]chat.Message, error) {
			return nil, boom
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	var sawErr bool
	for part := range r.FullStream {
		if part.Type == StreamPartError && errors.Is(part.Error, boom) {
			sawErr = true
		}
	}
	if !sawErr {
		t.Fatal("expected an error part carrying the hook's error")
	}
	if _, err := r.FinishReason(); !errors.Is(err, boom) {
		t.Fatalf("finish reason error = %v, want %v", err, boom)
	}
}
