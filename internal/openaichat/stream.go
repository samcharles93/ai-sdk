package openaichat

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/samcharles93/ai-sdk/chat"
)

// ChatStream performs a streaming chat completion. Callers must Close the
// returned Stream when finished.
func ChatStream(ctx context.Context, cfg Config, req chat.Request) (chat.Stream, error) {
	body, warnings, err := buildBody(cfg, req, true)
	if err != nil {
		return nil, err
	}
	httpReq, err := newRequest(ctx, cfg, body)
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Accept", "text/event-stream")
	resp, err := cfg.httpClient().Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("%s: http do: %w", cfg.Provider, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		err := classifyHTTPError(cfg, resp)
		resp.Body.Close()
		return nil, err
	}
	return &stream{
		cfg:             cfg,
		resp:            resp,
		reader:          bufio.NewReader(resp.Body),
		pendingWarnings: warnings,
	}, nil
}

type stream struct {
	cfg             Config
	resp            *http.Response
	reader          *bufio.Reader
	closed          bool
	finished        bool
	doneEmitted     bool
	pendingUsage    *chat.Usage
	pendingWarnings []chat.Warning
	// bufferedFinal holds a Done=true chunk deferred when a finish_reason was
	// observed, so that the trailing usage-only chunk (which most servers emit
	// after finish_reason when stream_options.include_usage=true) can be
	// attached before emission.
	bufferedFinal *chat.Chunk
}

// Next returns the next chunk in the stream.
func (s *stream) Next(ctx context.Context) (chat.Chunk, error) {
	if err := ctx.Err(); err != nil {
		return chat.Chunk{}, err
	}
	if s.closed {
		return chat.Chunk{}, io.EOF
	}
	if s.finished {
		return chat.Chunk{}, io.EOF
	}
	for {
		if err := ctx.Err(); err != nil {
			return chat.Chunk{}, err
		}
		line, err := s.reader.ReadBytes('\n')
		if len(line) == 0 && err != nil {
			if errors.Is(err, io.EOF) {
				return s.final()
			}
			return chat.Chunk{}, fmt.Errorf("%s: stream read: %w", s.cfg.Provider, err)
		}
		trimmed := bytes.TrimRight(line, "\r\n")
		if len(trimmed) == 0 {
			if errors.Is(err, io.EOF) {
				return s.final()
			}
			continue
		}
		if trimmed[0] == ':' {
			continue
		}
		if !bytes.HasPrefix(trimmed, []byte("data:")) {
			continue
		}
		data := bytes.TrimSpace(trimmed[len("data:"):])
		if len(data) == 0 {
			continue
		}
		if bytes.Equal(data, []byte("[DONE]")) {
			return s.final()
		}
		var ch wireStreamChunk
		if jerr := json.Unmarshal(data, &ch); jerr != nil {
			return chat.Chunk{}, fmt.Errorf("%s: decode stream chunk: %w", s.cfg.Provider, jerr)
		}
		if ch.Usage != nil {
			s.pendingUsage = &chat.Usage{
				PromptTokens:     ch.Usage.PromptTokens,
				CompletionTokens: ch.Usage.CompletionTokens,
				TotalTokens:      ch.Usage.TotalTokens,
				CachedTokens:     ch.Usage.PromptCacheHitTokens,
			}
		}
		if len(ch.Choices) == 0 {
			continue
		}
		c := ch.Choices[0]
		role := chat.Role(c.Delta.Role)
		if role == "" {
			role = chat.RoleAssistant
		}
		deltaText, contentReasoning := ExtractContent(c.Delta.Content)
		// Some providers emit reasoning_content on every delta; others have no
		// such field, and a chunk carrying only one must not be read as content.
		var reasoning string
		if s.cfg.ReasoningContent {
			reasoning = c.Delta.ReasoningContent
		}
		if contentReasoning != "" {
			reasoning += contentReasoning
		}
		var tcDeltas []chat.ToolCallDelta
		if len(c.Delta.ToolCalls) > 0 {
			tcDeltas = make([]chat.ToolCallDelta, 0, len(c.Delta.ToolCalls))
			for _, tc := range c.Delta.ToolCalls {
				d := chat.ToolCallDelta{Index: tc.Index, ID: tc.ID}
				if tc.Function != nil {
					d.Name = tc.Function.Name
					d.ArgsDelta = tc.Function.Arguments
				}
				tcDeltas = append(tcDeltas, d)
			}
		}
		if c.FinishReason != "" {
			// Defer emission so we can attach trailing usage.
			final := chat.Chunk{
				Done:         true,
				Role:         role,
				FinishReason: c.FinishReason,
				Usage:        s.pendingUsage,
			}
			s.bufferedFinal = &final
			// If this same chunk also carried delta content or tool-call
			// deltas, emit those now and let the buffered final go out on
			// the next call.
			if deltaText != "" || reasoning != "" || len(tcDeltas) > 0 {
				out := chat.Chunk{
					Delta:          deltaText,
					ReasoningDelta: reasoning,
					Role:           role,
					ToolCallDeltas: tcDeltas,
				}
				if len(s.pendingWarnings) > 0 {
					out.Warnings = s.pendingWarnings
					s.pendingWarnings = nil
				}
				return out, nil
			}
			continue
		}
		out := chat.Chunk{
			Delta:          deltaText,
			ReasoningDelta: reasoning,
			Role:           role,
			ToolCallDeltas: tcDeltas,
		}
		if len(s.pendingWarnings) > 0 {
			out.Warnings = s.pendingWarnings
			s.pendingWarnings = nil
		}
		return out, nil
	}
}

// final emits the buffered Done chunk with its trailing usage, or a bare Done
// chunk when the stream ended without a finish_reason.
func (s *stream) final() (chat.Chunk, error) {
	s.finished = true
	if s.bufferedFinal != nil {
		out := *s.bufferedFinal
		s.bufferedFinal = nil
		if out.Usage == nil {
			out.Usage = s.pendingUsage
		}
		s.doneEmitted = true
		return out, nil
	}
	if !s.doneEmitted {
		s.doneEmitted = true
		return chat.Chunk{Done: true, Usage: s.pendingUsage}, nil
	}
	return chat.Chunk{}, io.EOF
}

// Close releases resources associated with the stream.
func (s *stream) Close() error {
	if s.closed {
		return nil
	}
	s.closed = true
	if s.resp != nil && s.resp.Body != nil {
		return s.resp.Body.Close()
	}
	return nil
}
