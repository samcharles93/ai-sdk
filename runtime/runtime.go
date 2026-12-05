package runtime

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/samcharles93/ai-sdk/catalog"
	"github.com/samcharles93/ai-sdk/chat"
	"github.com/samcharles93/ai-sdk/core"
	"github.com/samcharles93/ai-sdk/embed"
	"github.com/samcharles93/ai-sdk/image"
	"github.com/samcharles93/ai-sdk/music"
	"github.com/samcharles93/ai-sdk/object"
	"github.com/samcharles93/ai-sdk/rerank"
	"github.com/samcharles93/ai-sdk/speech"
	"github.com/samcharles93/ai-sdk/transcribe"
	"github.com/samcharles93/ai-sdk/video"
)

// ErrProviderNotFound is returned when a model reference cannot be mapped
// to a configured or catalog provider.
var ErrProviderNotFound = fmt.Errorf("runtime: provider not found")

// ErrClassNotFound is returned when a provider's class is not registered.
var ErrClassNotFound = fmt.Errorf("runtime: provider class not found")

// ErrCapabilityNotSupported is returned when the resolved provider cannot
// satisfy the requested capability.
var ErrCapabilityNotSupported = fmt.Errorf("runtime: capability not supported")

// Runtime resolves model references to provider instances and exposes a
// high-level chat/embed API. It caches provider instances so repeated
// calls to the same provider/model/URL reuse the same underlying HTTP
// client.
type Runtime struct {
	catalog   *Catalog
	config    Config
	instances map[string]ProviderSet
	mu        sync.RWMutex
}

// NewRuntime creates a Runtime from the supplied configuration. It does
// not load the catalog automatically; call LoadCatalog (or supply a
// pre-populated Catalog) before making calls.
func NewRuntime(cfg Config) *Runtime {
	return &Runtime{
		catalog:   NewCatalog(CatalogOptions{}),
		config:    cfg,
		instances: make(map[string]ProviderSet),
	}
}

// NewRuntimeWithCatalog creates a Runtime that uses an already-populated
// catalog.
func NewRuntimeWithCatalog(cfg Config, catalog *Catalog) *Runtime {
	r := NewRuntime(cfg)
	r.catalog = catalog
	return r
}

// LoadCatalog fetches or loads the models.dev catalog according to the
// runtime configuration. If cfg.CatalogURL or cfg.CatalogCachePath are
// set, they override the catalog defaults.
func (r *Runtime) LoadCatalog(ctx context.Context) error {
	opts := CatalogOptions{
		URL:       r.config.CatalogURL,
		CachePath: r.config.CatalogCachePath,
	}
	if r.catalog == nil {
		r.catalog = NewCatalog(opts)
	} else {
		r.catalog.SetOptions(opts)
	}
	return r.catalog.Load(ctx)
}

// ResolveAuth resolves credentials for a configured provider using its
// registered auth resolver.
func (r *Runtime) ResolveAuth(ctx context.Context, providerID string) (AuthResult, error) {
	cfg, err := r.buildProviderConfig(providerID)
	if err != nil {
		return AuthResult{}, err
	}
	return resolveAuth(ctx, cfg)
}

// Catalog returns the runtime's catalog. It may be nil until LoadCatalog
// is called.
func (r *Runtime) Catalog() *Catalog {
	return r.catalog
}

// ModelRef is a parsed model reference of the form "provider/model" or
// just "model" when a default provider is configured.
type ModelRef struct {
	ProviderID string
	ModelID    string
}

// ParseModelRef splits a model reference into provider and model IDs. If
// the reference has no "/" separator and a default provider is configured,
// the default provider is used.
func (r *Runtime) ParseModelRef(ref string) (ModelRef, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return ModelRef{}, fmt.Errorf("%w: empty model reference", ErrProviderNotFound)
	}

	providerID, modelID, hasSlash := strings.Cut(ref, "/")
	if !hasSlash {
		if r.config.DefaultProvider == "" {
			return ModelRef{}, fmt.Errorf("%w: model reference %q has no provider prefix and no default provider is configured", ErrProviderNotFound, ref)
		}
		return ModelRef{ProviderID: r.config.DefaultProvider, ModelID: ref}, nil
	}

	providerID = strings.TrimSpace(providerID)
	modelID = strings.TrimSpace(modelID)
	if providerID == "" {
		return ModelRef{}, fmt.Errorf("%w: empty provider in model reference %q", ErrProviderNotFound, ref)
	}
	if modelID == "" {
		return ModelRef{}, fmt.Errorf("%w: empty model in model reference %q", ErrProviderNotFound, ref)
	}
	return ModelRef{ProviderID: providerID, ModelID: modelID}, nil
}

// ChatProvider resolves a model reference to a chat.Provider. It returns
// the provider instance and the resolved model ID that should be passed
// to requests.
func (r *Runtime) ChatProvider(ctx context.Context, ref string) (chat.Provider, string, error) {
	provider, model, err := r.chatProvider(ctx, ref)
	if err != nil {
		return nil, "", err
	}
	return provider, model.ID, nil
}

// ChatModelInfo resolves a model reference to the request-shaping flags
// that belong on a chat request, without building the provider. Callers
// that resolve their own provider (for example agentloop) use it so their
// requests carry the same shaping flags as Chat and ChatStream.
func (r *Runtime) ChatModelInfo(ref string) (chat.ModelInfo, error) {
	mref, err := r.ParseModelRef(ref)
	if err != nil {
		return chat.ModelInfo{}, err
	}
	model, err := r.resolveModel(mref)
	if err != nil {
		return chat.ModelInfo{}, err
	}
	return chatModelInfo(model), nil
}

// chatProvider resolves a model reference to both the chat provider and
// the resolved model metadata, so callers can carry the model's
// request-shaping capabilities onto the request.
func (r *Runtime) chatProvider(ctx context.Context, ref string) (chat.Provider, ModelInfo, error) {
	mref, err := r.ParseModelRef(ref)
	if err != nil {
		return nil, ModelInfo{}, err
	}
	model, err := r.resolveModel(mref)
	if err != nil {
		return nil, ModelInfo{}, err
	}
	set, err := r.providerSetFor(ctx, mref.ProviderID, model)
	if err != nil {
		return nil, ModelInfo{}, err
	}
	if set.Chat == nil {
		return nil, ModelInfo{}, fmt.Errorf("%w: provider %q does not support chat", ErrCapabilityNotSupported, mref.ProviderID)
	}
	return set.Chat, model, nil
}

// chatModelInfo snapshots the request-shaping subset of the runtime's
// resolved model metadata for the domain-layer request.
func chatModelInfo(model ModelInfo) chat.ModelInfo {
	return chat.ModelInfo{
		Reasoning:   model.Reasoning,
		Temperature: model.Temperature,
	}
}

// Chat performs a non-streaming chat completion for the given model
// reference. The model field inside opts is overwritten with the
// resolved model ID.
func (r *Runtime) Chat(ctx context.Context, ref string, opts core.GenerateOptions) (core.GenerateResult, error) {
	provider, model, err := r.chatProvider(ctx, ref)
	if err != nil {
		return core.GenerateResult{}, err
	}
	opts.Model = model.ID
	opts.ModelInfo = chatModelInfo(model)
	return core.GenerateText(ctx, provider, opts)
}

// ChatStream performs a streaming chat completion for the given model
// reference.
func (r *Runtime) ChatStream(ctx context.Context, ref string, opts core.GenerateOptions) (core.StreamResult, error) {
	provider, model, err := r.chatProvider(ctx, ref)
	if err != nil {
		return core.StreamResult{}, err
	}
	opts.Model = model.ID
	opts.ModelInfo = chatModelInfo(model)
	return core.StreamText(ctx, provider, opts)
}

// EmbedProvider resolves a model reference to an embed.Provider. It
// returns the provider instance and the resolved model ID that should be
// passed to requests.
func (r *Runtime) EmbedProvider(ctx context.Context, ref string) (embed.Provider, string, error) {
	mref, err := r.ParseModelRef(ref)
	if err != nil {
		return nil, "", err
	}
	model, err := r.resolveModel(mref)
	if err != nil {
		return nil, "", err
	}
	set, err := r.providerSetFor(ctx, mref.ProviderID, model)
	if err != nil {
		return nil, "", err
	}
	if set.Embed == nil {
		return nil, "", fmt.Errorf("%w: provider %q does not support embeddings", ErrCapabilityNotSupported, mref.ProviderID)
	}
	return set.Embed, model.ID, nil
}

// Embed produces embeddings for the given model reference. The model field
// inside req is overwritten with the resolved model ID.
func (r *Runtime) Embed(ctx context.Context, ref string, req embed.Request) (embed.Response, error) {
	provider, modelID, err := r.EmbedProvider(ctx, ref)
	if err != nil {
		return embed.Response{}, err
	}
	req.Model = modelID
	return embed.NewClient(provider).Embed(ctx, req)
}

// SpeechProvider resolves a model reference to a speech.Provider. It
// returns the provider instance and the resolved model ID that should be
// passed to requests.
func (r *Runtime) SpeechProvider(ctx context.Context, ref string) (speech.Provider, string, error) {
	mref, err := r.ParseModelRef(ref)
	if err != nil {
		return nil, "", err
	}
	model, err := r.resolveModel(mref)
	if err != nil {
		return nil, "", err
	}
	if supported, known := modelSupports(model, CapabilitySpeech); known && !supported {
		return nil, "", fmt.Errorf("%w: model %q on provider %q does not declare speech output", ErrCapabilityNotSupported, model.ID, mref.ProviderID)
	}
	set, err := r.providerSetFor(ctx, mref.ProviderID, model)
	if err != nil {
		return nil, "", err
	}
	if set.Speech == nil {
		return nil, "", fmt.Errorf("%w: provider %q does not support speech", ErrCapabilityNotSupported, mref.ProviderID)
	}
	return set.Speech, model.ID, nil
}

// Speech performs a non-streaming text-to-speech generation for the given
// model reference. The model field inside req is overwritten with the
// resolved model ID.
func (r *Runtime) Speech(ctx context.Context, ref string, req speech.GenerateSpeechRequest) (speech.GenerateSpeechResponse, error) {
	provider, modelID, err := r.SpeechProvider(ctx, ref)
	if err != nil {
		return speech.GenerateSpeechResponse{}, err
	}
	req.Model = modelID
	return core.GenerateSpeech(ctx, provider, req)
}

// SpeechStreamProvider resolves a model reference to a speech.Streamer. It
// returns ErrCapabilityNotSupported when the resolved provider cannot stream.
func (r *Runtime) SpeechStreamProvider(ctx context.Context, ref string) (speech.Streamer, string, error) {
	provider, modelID, err := r.SpeechProvider(ctx, ref)
	if err != nil {
		return nil, "", err
	}
	streamer, ok := provider.(speech.Streamer)
	if !ok {
		return nil, "", fmt.Errorf("%w: provider for %q does not support streaming speech", ErrCapabilityNotSupported, ref)
	}
	return streamer, modelID, nil
}

// SpeechStream starts a streaming text-to-speech generation for the given
// model reference. The model field inside req is overwritten with the
// resolved model ID, and the caller must Close the returned stream when
// finished.
func (r *Runtime) SpeechStream(ctx context.Context, ref string, req speech.GenerateSpeechRequest) (speech.SpeechStream, error) {
	provider, modelID, err := r.SpeechProvider(ctx, ref)
	if err != nil {
		return nil, err
	}
	req.Model = modelID
	return core.StreamSpeech(ctx, provider, req)
}

// TranscribeProvider resolves a model reference to a transcribe.Provider.
// It returns the provider instance and the resolved model ID that should
// be passed to requests.
func (r *Runtime) TranscribeProvider(ctx context.Context, ref string) (transcribe.Provider, string, error) {
	mref, err := r.ParseModelRef(ref)
	if err != nil {
		return nil, "", err
	}
	model, err := r.resolveModel(mref)
	if err != nil {
		return nil, "", err
	}
	set, err := r.providerSetFor(ctx, mref.ProviderID, model)
	if err != nil {
		return nil, "", err
	}
	if set.Transcribe == nil {
		return nil, "", fmt.Errorf("%w: provider %q does not support transcription", ErrCapabilityNotSupported, mref.ProviderID)
	}
	return set.Transcribe, model.ID, nil
}

// Transcribe performs a non-streaming audio transcription for the given
// model reference. The model field inside req is overwritten with the
// resolved model ID.
func (r *Runtime) Transcribe(ctx context.Context, ref string, req transcribe.TranscribeRequest) (transcribe.TranscribeResponse, error) {
	provider, modelID, err := r.TranscribeProvider(ctx, ref)
	if err != nil {
		return transcribe.TranscribeResponse{}, err
	}
	req.Model = modelID
	return core.Transcribe(ctx, provider, req)
}

// ImageProvider resolves a model reference to an image.Provider. It
// returns the provider instance and the resolved model ID that should be
// passed to requests.
func (r *Runtime) ImageProvider(ctx context.Context, ref string) (image.Provider, string, error) {
	mref, err := r.ParseModelRef(ref)
	if err != nil {
		return nil, "", err
	}
	model, err := r.resolveModel(mref)
	if err != nil {
		return nil, "", err
	}
	set, err := r.providerSetFor(ctx, mref.ProviderID, model)
	if err != nil {
		return nil, "", err
	}
	if set.Image == nil {
		return nil, "", fmt.Errorf("%w: provider %q does not support image generation", ErrCapabilityNotSupported, mref.ProviderID)
	}
	return set.Image, model.ID, nil
}

// Image performs a non-streaming image generation for the given model
// reference. The model field inside req is overwritten with the resolved
// model ID.
func (r *Runtime) Image(ctx context.Context, ref string, req image.GenerateImageRequest) (image.GenerateImageResponse, error) {
	provider, modelID, err := r.ImageProvider(ctx, ref)
	if err != nil {
		return image.GenerateImageResponse{}, err
	}
	req.Model = modelID
	return core.GenerateImage(ctx, provider, req)
}

// VideoProvider resolves a model reference to a video.Provider. It
// returns the provider instance and the resolved model ID that should be
// passed to requests.
func (r *Runtime) VideoProvider(ctx context.Context, ref string) (video.Provider, string, error) {
	mref, err := r.ParseModelRef(ref)
	if err != nil {
		return nil, "", err
	}
	model, err := r.resolveModel(mref)
	if err != nil {
		return nil, "", err
	}
	set, err := r.providerSetFor(ctx, mref.ProviderID, model)
	if err != nil {
		return nil, "", err
	}
	if set.Video == nil {
		return nil, "", fmt.Errorf("%w: provider %q does not support video generation", ErrCapabilityNotSupported, mref.ProviderID)
	}
	return set.Video, model.ID, nil
}

// Video performs a non-streaming video generation for the given model
// reference. The model field inside req is overwritten with the resolved
// model ID.
func (r *Runtime) Video(ctx context.Context, ref string, req video.GenerateVideoRequest) (video.GenerateVideoResponse, error) {
	provider, modelID, err := r.VideoProvider(ctx, ref)
	if err != nil {
		return video.GenerateVideoResponse{}, err
	}
	req.Model = modelID
	return core.GenerateVideo(ctx, provider, req)
}

// ObjectProvider resolves a model reference to an object.Provider. It
// returns the provider instance and the resolved model ID that should be
// passed to requests.
func (r *Runtime) ObjectProvider(ctx context.Context, ref string) (object.Provider, string, error) {
	mref, err := r.ParseModelRef(ref)
	if err != nil {
		return nil, "", err
	}
	model, err := r.resolveModel(mref)
	if err != nil {
		return nil, "", err
	}
	set, err := r.providerSetFor(ctx, mref.ProviderID, model)
	if err != nil {
		return nil, "", err
	}
	if set.Object == nil {
		return nil, "", fmt.Errorf("%w: provider %q does not support object generation", ErrCapabilityNotSupported, mref.ProviderID)
	}
	return set.Object, model.ID, nil
}

// Object performs a non-streaming object generation for the given model
// reference. The model field inside req is overwritten with the resolved
// model ID.
func (r *Runtime) Object(ctx context.Context, ref string, req object.Request) (object.ObjectResult, error) {
	provider, modelID, err := r.ObjectProvider(ctx, ref)
	if err != nil {
		return nil, err
	}
	req.Model = modelID
	return core.GenerateObject(ctx, provider, req)
}

// RerankProvider resolves a model reference to a rerank.Provider. It
// returns the provider instance and the resolved model ID that should be
// passed to requests.
func (r *Runtime) RerankProvider(ctx context.Context, ref string) (rerank.Provider, string, error) {
	mref, err := r.ParseModelRef(ref)
	if err != nil {
		return nil, "", err
	}
	model, err := r.resolveModel(mref)
	if err != nil {
		return nil, "", err
	}
	set, err := r.providerSetFor(ctx, mref.ProviderID, model)
	if err != nil {
		return nil, "", err
	}
	if set.Rerank == nil {
		return nil, "", fmt.Errorf("%w: provider %q does not support reranking", ErrCapabilityNotSupported, mref.ProviderID)
	}
	return set.Rerank, model.ID, nil
}

// Rerank re-orders documents for the given model reference. The model
// field inside req is overwritten with the resolved model ID.
func (r *Runtime) Rerank(ctx context.Context, ref string, req rerank.Request) (rerank.Response, error) {
	provider, modelID, err := r.RerankProvider(ctx, ref)
	if err != nil {
		return rerank.Response{}, err
	}
	req.Model = modelID
	return core.Rerank(ctx, provider, req)
}

// MusicProvider resolves a model reference to a music.Provider. It returns
// the provider instance and the resolved model ID that should be passed to
// requests.
func (r *Runtime) MusicProvider(ctx context.Context, ref string) (music.Provider, string, error) {
	mref, err := r.ParseModelRef(ref)
	if err != nil {
		return nil, "", err
	}
	model, err := r.resolveModel(mref)
	if err != nil {
		return nil, "", err
	}
	set, err := r.providerSetFor(ctx, mref.ProviderID, model)
	if err != nil {
		return nil, "", err
	}
	if set.Music == nil {
		return nil, "", fmt.Errorf("%w: provider %q does not support music generation", ErrCapabilityNotSupported, mref.ProviderID)
	}
	return set.Music, model.ID, nil
}

// Music generates a music track for the given model reference. The model
// field inside req is overwritten with the resolved model ID.
func (r *Runtime) Music(ctx context.Context, ref string, req music.GenerateMusicRequest) (music.GenerateMusicResponse, error) {
	provider, modelID, err := r.MusicProvider(ctx, ref)
	if err != nil {
		return music.GenerateMusicResponse{}, err
	}
	req.Model = modelID
	return core.GenerateMusic(ctx, provider, req)
}

// Models returns the resolved model information for a provider, merged
// from configured overrides and the catalog.
func (r *Runtime) Models(providerID string) ([]ModelInfo, error) {
	id := catalog.NormaliseProviderID(providerID)
	cfg, cfgOK := r.config.ProviderByID(id)

	configured := make(map[string]ModelConfig)
	if cfgOK {
		for _, m := range cfg.Models {
			configured[strings.TrimSpace(m.ID)] = m
		}
	}

	var catalogModels []CatalogModel
	if r.catalog != nil {
		var err error
		catalogModels, err = r.catalog.Models(id)
		if err != nil && !cfgOK {
			return nil, fmt.Errorf("%w: %q", ErrProviderNotFound, providerID)
		}
	}

	seen := make(map[string]struct{})
	out := make([]ModelInfo, 0, len(configured)+len(catalogModels))

	for _, cm := range catalogModels {
		mid := strings.TrimSpace(cm.ID)
		if mid == "" {
			continue
		}
		seen[mid] = struct{}{}
		info := catalogToModelInfo(id, cm)
		if override, ok := configured[mid]; ok {
			info = mergeModelInfoWithConfig(info, override)
		}
		out = append(out, info)
	}

	for mid, mc := range configured {
		if _, ok := seen[mid]; ok {
			continue
		}
		out = append(out, configToModelInfo(id, mc))
	}

	sort.Slice(out, func(i, j int) bool {
		return out[i].ID < out[j].ID
	})
	return out, nil
}

// resolveModel merges catalog and configured metadata for a model reference.
func (r *Runtime) resolveModel(ref ModelRef) (ModelInfo, error) {
	models, err := r.Models(ref.ProviderID)
	if err != nil {
		return ModelInfo{}, err
	}
	for _, m := range models {
		if m.ID == ref.ModelID {
			return m, nil
		}
	}

	// If the model is not advertised anywhere, fall back to a synthetic
	// ModelInfo using the provider base URL. This lets users target
	// arbitrary model IDs on custom providers.
	cfg, ok := r.config.ProviderByID(ref.ProviderID)
	if !ok {
		if r.catalog == nil {
			return ModelInfo{}, fmt.Errorf("%w: provider %q", ErrProviderNotFound, ref.ProviderID)
		}
		if _, ok := r.catalog.Provider(ref.ProviderID); !ok {
			return ModelInfo{}, fmt.Errorf("%w: provider %q", ErrProviderNotFound, ref.ProviderID)
		}
	}
	return ModelInfo{
		ID:         ref.ModelID,
		ProviderID: ref.ProviderID,
		URL:        strings.TrimRight(cfg.BaseURL, "/"),
	}, nil
}

// providerSetFor returns a cached or freshly-built provider set for the
// given provider/model. The cache key includes the model URL so that
// per-model endpoints (e.g. MaaS) get distinct HTTP clients.
func (r *Runtime) providerSetFor(ctx context.Context, providerID string, model ModelInfo) (ProviderSet, error) {
	url := model.providerURL("")
	key := fmt.Sprintf("%s\x00%s\x00%s", catalog.NormaliseProviderID(providerID), model.ID, url)

	cfg, err := r.buildProviderConfig(providerID)
	if err != nil {
		return ProviderSet{}, err
	}

	// A bearer token can expire while its set is cached, so a cached set is
	// reused only while the credential behind it is still valid.
	r.mu.RLock()
	set, ok := r.instances[key]
	r.mu.RUnlock()
	if ok && !credentialExpired(cfg) {
		return set, nil
	}

	class, err := r.classForProvider(cfg)
	if err != nil {
		return ProviderSet{}, err
	}

	set, err = class.New(ctx, cfg, model)
	if err != nil {
		return ProviderSet{}, err
	}

	r.mu.Lock()
	r.instances[key] = set
	r.mu.Unlock()
	return set, nil
}

// credentialExpired reports whether a cached provider set was built from an
// OAuth token that has since expired. Only the built-in PKCE resolver keeps
// its credential on disk with an expiry; every other auth type resolves once.
func credentialExpired(cfg ProviderConfig) bool {
	if cfg.Auth.Type != AuthTypeOAuthPKCE {
		return false
	}
	resolver, _ := GetAuthResolver(AuthTypeOAuthPKCE)
	pkce, ok := resolver.(*OAuthPKCEResolver)
	return ok && !pkce.tokenValid(cfg)
}

// buildProviderConfig constructs a ProviderConfig for a provider ID using
// the runtime configuration first, then falling back to the catalog.
func (r *Runtime) buildProviderConfig(providerID string) (ProviderConfig, error) {
	cfg, err := r.resolveProviderConfig(providerID)
	if err != nil {
		return ProviderConfig{}, err
	}
	if cfg.Transport == nil {
		cfg.Transport = r.config.HTTPTransport
	}
	return cfg, nil
}

func (r *Runtime) resolveProviderConfig(providerID string) (ProviderConfig, error) {
	id := catalog.NormaliseProviderID(providerID)
	if cfg, ok := r.config.ProviderByID(id); ok {
		return r.enrichFromCatalog(cfg), nil
	}

	if r.catalog == nil {
		return ProviderConfig{}, fmt.Errorf("%w: %q", ErrProviderNotFound, providerID)
	}

	_, ok := r.catalog.Provider(id)
	if !ok {
		return ProviderConfig{}, fmt.Errorf("%w: %q", ErrProviderNotFound, providerID)
	}

	baseURL, _ := r.catalog.API(id)
	npm, _ := r.catalog.NPM(id)
	class := "openai-compatible"
	if npm != "" {
		if mapped, ok := NPMClassMapping[npm]; ok {
			class = mapped
		}
	}

	return ProviderConfig{
		ID:      id,
		Class:   class,
		BaseURL: baseURL,
		// Auth is left empty; callers using catalog-only providers should
		// set it via the runtime config.
	}, nil
}

// enrichFromCatalog fills fields a configured provider left blank using the
// models.dev catalog, so callers may register a provider with just an ID and
// auth and inherit the rest. An empty BaseURL falls back to the provider's
// published api endpoint; an empty Class falls back to the npm-package mapping.
// Explicitly set values are never overridden.
func (r *Runtime) enrichFromCatalog(cfg ProviderConfig) ProviderConfig {
	if r.catalog == nil {
		return cfg
	}
	if strings.TrimSpace(cfg.BaseURL) == "" {
		if api, ok := r.catalog.API(cfg.ID); ok {
			cfg.BaseURL = api
		}
	}
	if strings.TrimSpace(cfg.Class) == "" {
		if npm, ok := r.catalog.NPM(cfg.ID); ok {
			if mapped, ok := NPMClassMapping[npm]; ok {
				cfg.Class = mapped
			}
		}
	}
	return cfg
}

// classForProvider returns the ProviderClass for cfg, using an explicit
// Class if set, otherwise the catalog npm mapping, otherwise the generic
// openai-compatible class.
func (r *Runtime) classForProvider(cfg ProviderConfig) (ProviderClass, error) {
	className := strings.TrimSpace(cfg.Class)
	if className == "" {
		if r.catalog != nil {
			if npm, ok := r.catalog.NPM(cfg.ID); ok {
				if mapped, ok := NPMClassMapping[npm]; ok {
					className = mapped
				}
			}
		}
	}
	if className == "" {
		className = "openai-compatible"
	}
	class, ok := GetClass(className)
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrClassNotFound, className)
	}
	return class, nil
}

func catalogToModelInfo(providerID string, cm CatalogModel) ModelInfo {
	return ModelInfo{
		ID:               cm.ID,
		ProviderID:       providerID,
		Name:             cm.Name,
		Reasoning:        cm.Reasoning,
		ReasoningOptions: cm.ReasoningOptions,
		ToolCall:         cm.ToolCall,
		StructuredOutput: cm.Structured,
		Temperature:      cm.Temperature,
		InputModalities:  cm.Modalities.Input,
		OutputModalities: cm.Modalities.Output,
		ContextWindow:    cm.Limit.Context,
		MaxOutputTokens:  cm.Limit.Output,
		Cost: CostConfig{
			Input:      cm.Cost.Input,
			Output:     cm.Cost.Output,
			CacheRead:  cm.Cost.CacheRead,
			CacheWrite: cm.Cost.CacheWrite,
		},
	}
}

func configToModelInfo(providerID string, mc ModelConfig) ModelInfo {
	return ModelInfo{
		ID:               mc.ID,
		ProviderID:       providerID,
		Name:             mc.Name,
		URL:              strings.TrimRight(mc.URL, "/"),
		Reasoning:        mc.Reasoning,
		ToolCall:         mc.ToolCall,
		StructuredOutput: mc.StructuredOutput,
		Temperature:      mc.Temperature,
		ContextWindow:    mc.ContextWindow,
		MaxOutputTokens:  mc.MaxOutputTokens,
		Capabilities:     mc.Capabilities,
		Cost:             mc.Cost,
		Extra:            mc.Extra,
	}
}

func mergeModelInfoWithConfig(base ModelInfo, mc ModelConfig) ModelInfo {
	if strings.TrimSpace(mc.Name) != "" {
		base.Name = mc.Name
	}
	if strings.TrimSpace(mc.URL) != "" {
		base.URL = strings.TrimRight(mc.URL, "/")
	}
	if mc.ContextWindow > 0 {
		base.ContextWindow = mc.ContextWindow
	}
	if mc.MaxOutputTokens > 0 {
		base.MaxOutputTokens = mc.MaxOutputTokens
	}
	if mc.Reasoning {
		base.Reasoning = true
	}
	if mc.ToolCall {
		base.ToolCall = true
	}
	if mc.StructuredOutput {
		base.StructuredOutput = true
	}
	if mc.Temperature != nil {
		base.Temperature = mc.Temperature
	}
	if len(mc.Capabilities) > 0 {
		base.Capabilities = mc.Capabilities
	}
	if mc.Cost.Input != 0 {
		base.Cost.Input = mc.Cost.Input
	}
	if mc.Cost.Output != 0 {
		base.Cost.Output = mc.Cost.Output
	}
	if mc.Cost.CacheRead != 0 {
		base.Cost.CacheRead = mc.Cost.CacheRead
	}
	if mc.Cost.CacheWrite != 0 {
		base.Cost.CacheWrite = mc.Cost.CacheWrite
	}
	if len(mc.Extra) > 0 {
		extra := make(map[string]any, len(base.Extra)+len(mc.Extra))
		for k, v := range base.Extra {
			extra[k] = v
		}
		// The configured entry wins so a per-model override beats catalog data.
		for k, v := range mc.Extra {
			extra[k] = v
		}
		base.Extra = extra
	}
	return base
}
