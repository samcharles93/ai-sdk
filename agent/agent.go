package agent

import (
	"context"
	"fmt"

	"github.com/samcharles93/ai-sdk/chat"
	"github.com/samcharles93/ai-sdk/core"
)

// EventType identifies the kind of a [StreamEvent].
type EventType string

// StreamEvent event type constants.
const (
	EventTextDelta      EventType = "text-delta"
	EventReasoningDelta EventType = "reasoning-delta"
	EventToolCall       EventType = "tool-call"
	EventToolResult     EventType = "tool-result"
	EventStartStep      EventType = "step-start"
	EventFinishStep     EventType = "finish-step"
	EventFinish         EventType = "finish"
	EventError          EventType = "error"
	EventAbort          EventType = "abort"
)

// StreamEvent is a single event emitted during agent execution. Each
// event has a [Type] and at most one payload field populated — the
// payload depends on the [Type].
type StreamEvent struct {
	Type           EventType         `json:"type"`
	TextDelta      string            `json:"text_delta,omitempty"`
	ReasoningDelta string            `json:"reasoning_delta,omitempty"`
	ToolCall       *core.ToolCall    `json:"tool_call,omitzero"`
	ToolResult     *core.ToolResult  `json:"tool_result,omitzero"`
	StepResult     *core.StepResult  `json:"step_result,omitzero"`
	Error          error             `json:"-"`
	FinishReason   core.FinishReason `json:"finish_reason,omitempty"`
	TotalUsage     *chat.Usage       `json:"total_usage,omitzero"`
}

// Agent orchestrates multi-step reasoning and tool execution by wrapping
// [core.StreamText]. Callers configure the agent and call [Agent.Run] to
// receive a channel of [StreamEvent] values.
type Agent struct {
	Provider    chat.Provider `json:"-"`
	Model       string        `json:"model,omitempty"`
	System      string        `json:"system,omitempty"`
	Tools       core.ToolSet  `json:"-"`
	MaxSteps    int           `json:"max_steps,omitzero"`
	Temperature float32       `json:"temperature,omitzero"`
	MaxTokens   int           `json:"max_tokens,omitzero"`
	// ProviderOptions carries provider-specific request options through to
	// core.StreamText.
	ProviderOptions map[string]any `json:"provider_options,omitempty"`
}

// Run starts the agent with the given prompt and returns a channel of
// stream events. The agent goroutine drives [core.StreamText], translates
// [core.StreamPart] events into [StreamEvent] values, and closes the
// channel when the run completes.
//
// The returned channel is unbuffered. The agent goroutine respects ctx
// cancellation: an [EventAbort] is delivered when the caller is still
// reading, and the channel closes either way.
func (a *Agent) Run(ctx context.Context, prompt string) (<-chan StreamEvent, error) {
	if a.Provider == nil {
		return nil, fmt.Errorf("agent: no provider configured")
	}

	maxSteps := max(a.MaxSteps, 1)

	result, err := core.StreamText(ctx, a.Provider, core.GenerateOptions{
		Model:           a.Model,
		System:          a.System,
		Prompt:          prompt,
		Tools:           a.Tools,
		MaxSteps:        maxSteps,
		Temperature:     a.Temperature,
		MaxTokens:       a.MaxTokens,
		ProviderOptions: a.ProviderOptions,
	})
	if err != nil {
		return nil, fmt.Errorf("agent: start stream: %w", err)
	}

	out := make(chan StreamEvent)
	go a.run(ctx, result.FullStream, out)
	return out, nil
}

// run is the event-translation goroutine. It reads from core's
// FullStream channel and emits [StreamEvent] values on out until the
// stream is exhausted or ctx is cancelled.
func (a *Agent) run(ctx context.Context, full <-chan core.StreamPart, out chan<- StreamEvent) {
	defer close(out)

	for {
		select {
		case <-ctx.Done():
			abort(ctx, full, out)
			return
		case part, ok := <-full:
			if !ok {
				return
			}
			ev, surfaced := translate(part)
			if !surfaced {
				continue
			}
			select {
			case out <- ev:
			case <-ctx.Done():
				abort(ctx, full, out)
				return
			}
		}
	}
}

// abort reports the cancellation and releases the stream. The event is
// sent without waiting, because a caller that cancelled ctx and stopped
// reading would otherwise pin this goroutine forever. The remaining parts
// are drained so core's producer and tee goroutines can exit.
func abort(ctx context.Context, full <-chan core.StreamPart, out chan<- StreamEvent) {
	select {
	case out <- StreamEvent{
		Type:  EventAbort,
		Error: fmt.Errorf("agent: context cancelled: %w", ctx.Err()),
	}:
	default:
	}
	for range full {
	}
}

// translate maps a single [core.StreamPart] to a [StreamEvent]. The second
// result is false for parts the agent does not surface, which the caller
// drops rather than forwarding.
//
// Parts outside this vocabulary are skipped rather than coerced into an
// event: core may add part types (tool input deltas, warnings) that predate
// no agent equivalent, and translating them into a finish would truncate the
// run for any consumer that stops on EventFinish.
func translate(p core.StreamPart) (StreamEvent, bool) {
	switch p.Type {
	case core.StreamPartTextDelta:
		return StreamEvent{Type: EventTextDelta, TextDelta: p.TextDelta}, true
	case core.StreamPartReasoningDelta:
		return StreamEvent{Type: EventReasoningDelta, ReasoningDelta: p.ReasoningDelta}, true
	case core.StreamPartToolCall:
		return StreamEvent{Type: EventToolCall, ToolCall: p.ToolCall}, true
	case core.StreamPartToolResult:
		return StreamEvent{Type: EventToolResult, ToolResult: p.ToolResult}, true
	case core.StreamPartStartStep:
		return StreamEvent{Type: EventStartStep}, true
	case core.StreamPartFinishStep:
		return StreamEvent{Type: EventFinishStep, StepResult: p.StepResult}, true
	case core.StreamPartFinish:
		return StreamEvent{
			Type:         EventFinish,
			FinishReason: p.FinishReason,
			TotalUsage:   p.TotalUsage,
		}, true
	case core.StreamPartError:
		return StreamEvent{Type: EventError, Error: p.Error}, true
	case core.StreamPartAbort:
		return StreamEvent{Type: EventAbort, Error: p.Error}, true
	default:
		return StreamEvent{}, false
	}
}
