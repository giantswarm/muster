package principal

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"time"

	"github.com/giantswarm/mcp-oauth/providers/oidc"

	"github.com/giantswarm/muster/v5/internal/api"
)

// dexRequestTimeout bounds one request to Dex.
const dexRequestTimeout = 10 * time.Second

// maxDexResponseBytes bounds a token response.
const maxDexResponseBytes = 1 << 20

func (r *Registry) endpoints(ctx context.Context) (*oidc.DiscoveryDocument, error) {
	doc, err := r.discovery.Discover(ctx, r.discoveryIssuer)
	if err != nil {
		return nil, fmt.Errorf("discover muster's Dex: %w", dexRequestError(err))
	}
	return doc, nil
}

// dexRequestError classifies failures fetching provider data, before any
// judgment about the token. Keep the original error for the audit log.
func dexRequestError(err error) error {
	kind := api.ErrOrganizationPrincipalConfiguration
	if isTransientDexError(err) {
		kind = api.ErrOrganizationPrincipalUnavailable
	}
	return fmt.Errorf("%w: %w", kind, err)
}

func isTransientDexError(err error) bool {
	if errors.Is(err, oidc.ErrRestrictedAddress) {
		return false
	}
	var discovery *oidc.DiscoveryStatusError
	if errors.As(err, &discovery) {
		return retryableDexStatus(discovery.StatusCode)
	}
	var keys *oidc.JWKSStatusError
	if errors.As(err, &keys) {
		return retryableDexStatus(keys.StatusCode)
	}
	var request *url.Error
	if errors.As(err, &request) {
		// url.Error implements net.Error even for a redirect or TLS refusal.
		err = request.Err
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return true
		}
	}
	var network net.Error
	return errors.As(err, &network) || errors.Is(err, context.Canceled)
}

func retryableDexStatus(status int) bool {
	return status >= http.StatusInternalServerError && status < 600 || status == http.StatusTooManyRequests
}
