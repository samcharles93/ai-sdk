# AI SDK Examples

Example programs demonstrating the Go AI SDK.

## Examples

| Name | Description | Required Env Vars | Run Command |
|------|-------------|-------------------|-------------|
| openai-chat | Interactive chat with OpenAI models via `core.GenerateText` | `OPENAI_API_KEY` | `go run ./ai-sdk-examples/openai-chat/` |
| anthropic-agent | Agent with tool use, multi-step reasoning, streaming, and **extended thinking support** | `ANTHROPIC_API_KEY` | `go run ./ai-sdk-examples/anthropic-agent/ "prompt"` |
| embedding | Generate embeddings with OpenAI and compute cosine similarity between vectors | `OPENAI_API_KEY` | `go run ./ai-sdk-examples/embedding/` |
| image-generation | Image generation with TogetherAI Flux (`TOGETHER_API_KEY`) or informational without | `TOGETHER_API_KEY` (optional) | `go run ./ai-sdk-examples/image-generation/` |
| multi-provider | Resolve several providers through one runtime and switch between them for chat, embedding, and reranking | `OPENAI_API_KEY`, `COHERE_API_KEY` | `go run ./ai-sdk-examples/multi-provider/` |
| object-generation | Structured JSON output: `core.GenerateTypedObject` derives the schema from a Go struct and decodes the reply into it via `provider/openaiobject` | `OPENAI_API_KEY` | `go run ./ai-sdk-examples/object-generation/` |
| production-setup | Production middleware pipeline: telemetry tracing, exponential-backoff retry, and circuit breaker | `OPENAI_API_KEY` | `go run ./ai-sdk-examples/production-setup/ "prompt"` |
| rerank | Document reranking with Cohere for RAG and search quality improvement | `COHERE_API_KEY` | `go run ./ai-sdk-examples/rerank/` |
| speech-to-text | Audio transcription with OpenAI Whisper — generates test tone and transcribes it | `OPENAI_API_KEY` | `go run ./ai-sdk-examples/speech-to-text/` |
| streaming-chat | Real-time streaming text generation via `core.StreamText` with token usage reporting | `OPENAI_API_KEY` | `go run ./ai-sdk-examples/streaming-chat/ "prompt"` |
| minimax-music | Music generation with the reference MiniMax provider via the runtime config pattern (`MINIMAX_API_KEY`) or informational without | `MINIMAX_API_KEY` (optional) | `go run ./ai-sdk-examples/minimax-music/` |
| minimax-video | Video generation with the reference MiniMax provider via the runtime config pattern (`MINIMAX_API_KEY`) or informational without | `MINIMAX_API_KEY` (optional) | `go run ./ai-sdk-examples/minimax-video/` |
| video-generation | Video generation with xAI grok-imagine-video (`XAI_API_KEY`) or informational without | `XAI_API_KEY` (optional) | `go run ./ai-sdk-examples/video-generation/` |
| headless-toolkit | Toolkit read/write/edit/shell/grep/find tools jailed to a scratch directory, auto-approved by `HeadlessBridge` in place of a UI | `ANTHROPIC_API_KEY` | `go run ./ai-sdk-examples/headless-toolkit/ [model-ref]` |
| runtime-custom-class | Register a custom `runtime.ProviderClass` for a backend the built-in classes don't cover | — | `go run ./ai-sdk-examples/runtime-custom-class/` |
| runtime-custom-provider | Configure a custom OpenAI-compatible endpoint against a local mock server and stream through it | — | `go run ./ai-sdk-examples/runtime-custom-provider/` |

## Concepts Demonstrated

- **`core.GenerateText`** — Non-streaming text generation with optional tool calling (openai-chat, production-setup)
- **`core.StreamText`** — Real-time streaming with deltas, usage futures, and finish reasons (streaming-chat, anthropic-agent)
- **`core.GenerateVideo`** — Provider-agnostic video generation (video-generation, minimax-video)
- **`core.GenerateMusic`** — Provider-agnostic music generation (minimax-music)
- **`core.GenerateImage`** — Provider-agnostic image generation (image-generation)
- **`core.GenerateTypedObject`** — Structured JSON output decoded into a Go struct whose json tags supply the schema (object-generation)
- **embedding** — Vector embeddings with cosine similarity, dot product, and vector norm (embedding, multi-provider)
- **reranking** — Document reranking by relevance score (rerank, multi-provider)
- **agent** — Tool-loop agent with event-driven streaming (anthropic-agent)
- **runtime** — Provider resolution, capability gating, and switching (multi-provider)
- **middleware** — Retry with exponential backoff, circuit breaker, and telemetry tracing (production-setup)
- **informational examples** — API pattern documentation when providers or keys are unavailable (image-generation, video-generation, minimax-video)
- **runtime config / custom class** — Wiring a provider whose catalog entry doesn't fit it (minimax) through the runtime config (minimax-video, runtime-custom-class, runtime-custom-provider)

## Provider Support

| Example | Provider(s) Used |
|---------|-----------------|
| openai-chat | OpenAI |
| anthropic-agent | Anthropic |
| embedding | OpenAI |
| multi-provider | OpenAI, Cohere |
| production-setup | OpenAI |
| rerank | Cohere |
| streaming-chat | OpenAI |
| minimax-music | MiniMax |
| minimax-video | MiniMax |
