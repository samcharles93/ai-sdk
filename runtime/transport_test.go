package runtime

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestProviderConfigHTTPClientHeaders(t *testing.T) {
	var got http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
	}))
	defer srv.Close()

	cfg := ProviderConfig{Headers: map[string]string{"X-Gateway": "gateway-token"}}
	auth := AuthResult{Headers: map[string]string{"X-Identity": "resolved-token"}}
	resp, err := cfg.httpClient(auth).Get(srv.URL)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	resp.Body.Close()

	if want := "gateway-token"; got.Get("X-Gateway") != want {
		t.Errorf("X-Gateway = %q, want %q", got.Get("X-Gateway"), want)
	}
	if want := "resolved-token"; got.Get("X-Identity") != want {
		t.Errorf("X-Identity = %q, want %q", got.Get("X-Identity"), want)
	}
}

func TestProviderConfigHTTPClientInsecure(t *testing.T) {
	base := &http.Transport{}
	got := transportFor(ProviderConfig{Insecure: true, Transport: base}, AuthResult{})
	tr, ok := got.(*http.Transport)
	if !ok {
		t.Fatalf("transport = %T, want *http.Transport", got)
	}
	if tr.TLSClientConfig == nil || !tr.TLSClientConfig.InsecureSkipVerify {
		t.Fatal("Insecure did not disable TLS verification")
	}
	if tr.TLSClientConfig == base.TLSClientConfig {
		t.Fatal("Insecure reused the caller's TLS config")
	}
	if base.TLSClientConfig != nil && base.TLSClientConfig.InsecureSkipVerify {
		t.Fatal("Insecure disabled verification on the caller's transport")
	}
}
