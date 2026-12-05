package middleware

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/samcharles93/ai-sdk/chat"
)

// TestCircuitBreakerChat_FailureThreshold drives the breaker through the chat
// middleware with a provider that always fails: a zero threshold never trips,
// and a threshold of n rejects the call after the nth consecutive failure.
//
// shortcut: SuccessThreshold=0 (half-open never recovers) is not covered.
// Reaching half-open needs a real OpenTimeout wait, and open versus half-open
// is otherwise unobservable through the middleware; upgrade to a state-machine
// test if the breaker grows a way to report its state.
func TestCircuitBreakerChat_FailureThreshold(t *testing.T) {
	const calls = 5
	cases := []struct {
		name              string
		failureThreshold  uint32
		wantProviderCalls int64
	}{
		{name: "zero threshold never trips", failureThreshold: 0, wantProviderCalls: calls},
		{name: "trips after threshold reached", failureThreshold: 2, wantProviderCalls: 2},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := &countingChatProvider{
				name: "always-fail",
				chatFn: func(context.Context, chat.Request) (chat.Response, error) {
					return chat.Response{}, errRetryable
				},
			}
			wrapped := CircuitBreakerChat(CircuitBreakerConfig{
				FailureThreshold: tc.failureThreshold,
				SuccessThreshold: 1,
				OpenTimeout:      time.Hour,
			})(p)

			var rejected int
			for range calls {
				_, err := wrapped.Chat(context.Background(), chat.Request{Model: "m"})
				if errors.Is(err, ErrCircuitOpen) {
					rejected++
				}
			}

			if got := p.chatCalls.Load(); got != tc.wantProviderCalls {
				t.Errorf("provider calls = %d, want %d", got, tc.wantProviderCalls)
			}
			if want := calls - int(tc.wantProviderCalls); rejected != want {
				t.Errorf("rejected calls = %d, want %d", rejected, want)
			}
		})
	}
}
