package agent

import (
	"context"

	"github.com/samcharles93/ai-sdk/chat"
	"github.com/samcharles93/ai-sdk/core"
)

// RunAgent is the function-based form of [Agent.Run]: it runs the prompt
// with the given provider, tool set, and step budget, and returns the same
// event channel.
//
// [core.StreamText] handles the full tool loop internally: executing
// tools, feeding results back to the model, and respecting maxSteps
// for termination.
func RunAgent(ctx context.Context, provider chat.Provider, prompt string, tools core.ToolSet, maxSteps int) (<-chan StreamEvent, error) {
	return (&Agent{Provider: provider, Tools: tools, MaxSteps: maxSteps}).Run(ctx, prompt)
}
