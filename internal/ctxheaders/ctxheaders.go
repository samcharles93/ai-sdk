// Package ctxheaders applies the per-request HTTP headers a caller attaches
// with chat.WithContextHeaders to the http.Request providers build.
package ctxheaders

import (
	"context"
	"net/http"

	"github.com/samcharles93/ai-sdk/chat"
)

// Apply sets every header carried by ctx on req, overwriting a value the
// provider set for the same name so the caller's headers win.
func Apply(ctx context.Context, req *http.Request) {
	headers, ok := chat.ContextHeaders(ctx)
	if !ok {
		return
	}
	for key, value := range headers {
		req.Header.Set(key, value)
	}
}
