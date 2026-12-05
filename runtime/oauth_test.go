package runtime

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestExchangeCodeUsesExpiresIn(t *testing.T) {
	tests := []struct {
		name    string
		status  int
		body    string
		wantTTL time.Duration
		wantErr string
	}{
		{name: "expires_in", status: http.StatusOK, body: `{"access_token":"tok","expires_in":3600}`, wantTTL: time.Hour - tokenExpirySkew},
		{name: "expires_in omitted", status: http.StatusOK, body: `{"access_token":"tok"}`, wantTTL: defaultTokenLifetime},
		{name: "expires_in below skew", status: http.StatusOK, body: `{"access_token":"tok","expires_in":30}`, wantTTL: 30 * time.Second},
		{name: "rejected", status: http.StatusBadRequest, body: `{"error":"invalid_grant"}`, wantErr: "HTTP 400"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tt.status)
				_, _ = w.Write([]byte(tt.body))
			}))
			defer ts.Close()

			resolver := &OAuthPKCEResolver{CacheDir: t.TempDir()}
			cfg := ProviderConfig{ID: "local", Auth: AuthConfig{
				Type:     AuthTypeOAuthPKCE,
				TokenURL: ts.URL,
				ClientID: "client",
			}}

			token, err := resolver.exchangeCode(context.Background(), cfg, "code", "http://127.0.0.1/callback", "verifier")
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want one containing %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := time.Until(token.Expiry); got < tt.wantTTL-time.Minute || got > tt.wantTTL+time.Minute {
				t.Fatalf("cached lifetime = %s, want about %s", got, tt.wantTTL)
			}
		})
	}
}

func TestProviderSetNotReusedAfterTokenExpiry(t *testing.T) {
	RegisterBuiltinClasses()
	resolver := &OAuthPKCEResolver{CacheDir: t.TempDir()}
	RegisterAuthResolver(AuthTypeOAuthPKCE, resolver)
	t.Cleanup(func() { RegisterAuthResolver(AuthTypeOAuthPKCE, &OAuthPKCEResolver{}) })

	rt := NewRuntime(Config{Providers: map[string]ProviderConfig{
		"local": {
			ID:      "local",
			Class:   "openai-compatible",
			BaseURL: "https://example.invalid/v1",
			Auth: AuthConfig{
				Type:         AuthTypeOAuthPKCE,
				AuthorizeURL: "https://idp.example/authorize",
				TokenURL:     "https://idp.example/token",
				ClientID:     "client",
			},
		},
	}})
	cfg, err := rt.buildProviderConfig("local")
	if err != nil {
		t.Fatal(err)
	}
	model := ModelInfo{ID: "test-model", ProviderID: "local"}

	if err := resolver.saveCachedToken(cfg, &tokenCache{AccessToken: "fresh", Expiry: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	set, err := rt.providerSetFor(context.Background(), "local", model)
	if err != nil {
		t.Fatalf("building a provider set from a valid token: %v", err)
	}
	if set.Chat == nil {
		t.Fatal("provider set has no chat provider")
	}

	if err := resolver.saveCachedToken(cfg, &tokenCache{AccessToken: "stale", Expiry: time.Now().Add(-time.Hour)}); err != nil {
		t.Fatal(err)
	}
	// Re-resolving an expired token starts the interactive login flow, which a
	// cancelled context aborts; reusing the cached set instead would succeed.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := rt.providerSetFor(ctx, "local", model); err == nil {
		t.Fatal("provider set built from an expired token was reused")
	}
}
