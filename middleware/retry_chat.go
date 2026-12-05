package middleware

import (
	"context"

	"github.com/samcharles93/ai-sdk/chat"
)

// RetryChat returns a ChatMiddleware that retries failed Chat and ChatStream
// calls according to cfg, using backoff for delay and retryable to decide
// whether an error is transient.
//
// ChatStream retries only on stream-creation failure; mid-stream errors are
// NOT retried.
func RetryChat(cfg RetryConfig, backoff BackoffStrategy, retryable RetryableError) ChatMiddleware {
	return func(next chat.Provider) chat.Provider {
		return &retryChatProvider{next: next, cfg: cfg, backoff: backoff, retryable: retryable}
	}
}

type retryChatProvider struct {
	next      chat.Provider
	cfg       RetryConfig
	backoff   BackoffStrategy
	retryable RetryableError
}

func (p *retryChatProvider) Name() string { return p.next.Name() }

func (p *retryChatProvider) Chat(ctx context.Context, req chat.Request) (chat.Response, error) {
	var resp chat.Response
	var err error
	maxAttempts := p.cfg.attempts()
	for attempt := 0; attempt < maxAttempts; attempt++ {
		resp, err = p.next.Chat(ctx, req)
		if err == nil || !p.retryable(err) {
			return resp, err
		}
		delay := nextAttemptDelay(p.backoff, attempt, maxAttempts, err)
		if p.cfg.OnAttempt != nil {
			p.cfg.OnAttempt(attempt, err, delay)
		}
		if attempt < maxAttempts-1 {
			if waitErr := sleepContext(ctx, delay); waitErr != nil {
				return resp, waitErr
			}
		}
	}
	return resp, err
}

func (p *retryChatProvider) ChatStream(ctx context.Context, req chat.Request) (chat.Stream, error) {
	var stream chat.Stream
	var err error
	maxAttempts := p.cfg.attempts()
	for attempt := 0; attempt < maxAttempts; attempt++ {
		stream, err = p.next.ChatStream(ctx, req)
		if err == nil || !p.retryable(err) {
			return stream, err
		}
		delay := nextAttemptDelay(p.backoff, attempt, maxAttempts, err)
		if p.cfg.OnAttempt != nil {
			p.cfg.OnAttempt(attempt, err, delay)
		}
		if attempt < maxAttempts-1 {
			if waitErr := sleepContext(ctx, delay); waitErr != nil {
				return stream, waitErr
			}
		}
	}
	// All attempts exhausted: return the last captured error rather than
	// issuing an additional unscheduled call (which would exceed MaxAttempts).
	return stream, err
}
