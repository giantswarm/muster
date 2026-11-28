package principal

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// dexRequestTimeout bounds one request to Dex: discovery, keys or token.
const dexRequestTimeout = 10 * time.Second

// discoveryTTL is how long Dex's discovery document is kept.
const discoveryTTL = time.Hour

// maxDexResponseBytes bounds a discovery or token response.
const maxDexResponseBytes = 1 << 20

// dexEndpoints are the endpoints of muster's Dex that the principals use.
type dexEndpoints struct {
	JWKSURI       string `json:"jwks_uri"`
	TokenEndpoint string `json:"token_endpoint"`
	Issuer        string `json:"issuer"`
	fetched       time.Time
}

// endpoints returns Dex's discovery document, fetched at most once per
// discoveryTTL. Its issuer must be muster's Dex issuer.
func (r *Registry) endpoints(ctx context.Context) (*dexEndpoints, error) {
	r.discoveredMu.Lock()
	defer r.discoveredMu.Unlock()
	if d := r.discovered; d != nil && r.now().Sub(d.fetched) < discoveryTTL {
		return d, nil
	}
	ctx, cancel := context.WithTimeout(ctx, dexRequestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, r.issuer+"/.well-known/openid-configuration", nil)
	if err != nil {
		return nil, err
	}
	resp, err := r.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("discover muster's Dex: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("discover muster's Dex: %s", resp.Status)
	}
	var d dexEndpoints
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxDexResponseBytes)).Decode(&d); err != nil {
		return nil, fmt.Errorf("discover muster's Dex: %w", err)
	}
	if strings.TrimSuffix(d.Issuer, "/") != r.issuer {
		return nil, fmt.Errorf("discover muster's Dex: its document names issuer %q, not %q", d.Issuer, r.issuer)
	}
	if d.JWKSURI == "" || d.TokenEndpoint == "" {
		return nil, fmt.Errorf("discover muster's Dex: its document names no jwks_uri or token_endpoint")
	}
	d.fetched = r.now()
	r.discovered = &d
	return &d, nil
}
