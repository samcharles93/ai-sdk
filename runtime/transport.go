package runtime

import (
	"crypto/tls"
	"maps"
	"net/http"
)

// providerTransport merges the provider's configured headers into every
// outbound request.
type providerTransport struct {
	base    http.RoundTripper
	headers map[string]string
}

func (t *providerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	for k, v := range t.headers {
		clone.Header.Set(k, v)
	}
	return t.base.RoundTrip(clone)
}

// transportFor builds the transport a provider instance keeps for its whole
// lifetime, so the header map and TLS settings are resolved once per provider
// rather than per request.
//
// TLS verification is disabled on a clone of the base transport: the caller's
// transport is never mutated. shortcut: Insecure only reaches a base transport
// that is an *http.Transport (which covers nil, http.DefaultTransport and any
// transport derived from them); a custom RoundTripper configures its own TLS.
func transportFor(cfg ProviderConfig, auth AuthResult) http.RoundTripper {
	base := cfg.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	if cfg.Insecure {
		if tr, ok := base.(*http.Transport); ok {
			clone := tr.Clone()
			if clone.TLSClientConfig == nil {
				clone.TLSClientConfig = &tls.Config{}
			}
			// Self-signed endpoints are the reason the option exists.
			clone.TLSClientConfig.InsecureSkipVerify = true
			base = clone
		}
	}
	if len(cfg.Headers) == 0 && len(auth.Headers) == 0 {
		return base
	}
	// A resolved credential is more specific than static config, so it wins a
	// key collision.
	headers := make(map[string]string, len(cfg.Headers)+len(auth.Headers))
	maps.Copy(headers, cfg.Headers)
	maps.Copy(headers, auth.Headers)
	return &providerTransport{base: base, headers: headers}
}
