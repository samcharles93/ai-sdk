package middleware

import "github.com/samcharles93/ai-sdk/chat"

// ChatMiddleware wraps a chat.Provider to intercept and potentially modify
// requests and responses. Middleware can be stacked to compose behaviour.
//
// Example (logging middleware):
//
//	func LoggingMiddleware(next chat.Provider) chat.Provider {
//	    return &loggingProvider{next: next}
//	}
type ChatMiddleware func(next chat.Provider) chat.Provider

// ChainChat composes ChatMiddleware slices using the generic ChainGeneric.
func ChainChat(ms ...ChatMiddleware) ChatMiddleware {
	return ChainGeneric(ms...)
}
