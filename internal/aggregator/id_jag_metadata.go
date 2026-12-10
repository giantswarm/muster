package aggregator

import (
	"context"
	"fmt"
	"net/url"
	"slices"

	"github.com/giantswarm/muster/v5/internal/api"
	pkgoauth "github.com/giantswarm/muster/v5/pkg/oauth"
)

// resolveIDJAG returns the server's ID-JAG configuration with the issuer and
// resource its exchanges use (ResolveIDJAG), or nil for a server without one.
func resolveIDJAG(ctx context.Context, info *ServerInfo) (*api.IDJAGConfig, error) {
	if info.AuthConfig == nil || info.AuthConfig.TokenExchange == nil || info.AuthConfig.TokenExchange.IDJAG == nil {
		return nil, nil
	}
	return ResolveIDJAG(ctx, info.Name, info.URL, info.AuthConfig.TokenExchange.IDJAG)
}

// exchangeBackendToken exchanges the subject token for the server's token. An
// ID-JAG server's issuer and resource are first resolved into configuration
// (resolveIDJAG), so a resolution failure takes the exchange failure's path:
// the server's state, the event and the audit.
func exchangeBackendToken(ctx context.Context, info *ServerInfo, handler api.OAuthHandler, subjectToken, userID string, configuration *api.TokenExchangeConfig) (*api.OAuthToken, error) {
	idJAG, err := resolveIDJAG(ctx, info)
	if err != nil {
		return nil, err
	}
	if idJAG != nil {
		configuration.IDJAG = idJAG
	}
	return api.ExchangeBackendToken(ctx, handler, subjectToken, userID, configuration)
}

// ResolveIDJAG reads the backend's RFC 9728 protected resource metadata, as
// the MCP authorization specification requires of a client, and returns a copy
// of grant with the issuer and resource taken from it. A configured issuer or
// resource is a pin: it must match the metadata. A discovered issuer must be
// the only authorization server the metadata lists and must be on the
// backend's origin; any other backend needs idJAG.issuer pinned.
//
// serverKey (api.MCPServerKey) chooses the transport (api.ServerTransport).
func ResolveIDJAG(ctx context.Context, serverKey, serverURL string, grant *api.IDJAGConfig) (*api.IDJAGConfig, error) {
	if grant == nil {
		return nil, nil
	}
	metadata, err := discoverProtectedResourceMetadata(ctx, serverKey, serverURL, nil)
	if err != nil {
		// A backend that is restarting or not yet serving its metadata answers
		// like one that is down, so the failure is retried rather than final.
		return nil, &api.TokenEndpointUnavailableError{Endpoint: serverURL, Err: fmt.Errorf("ID-JAG protected resource discovery: %w", err)}
	}
	resolved := *grant
	if resolved.Resource, err = resolveIDJAGResource(grant.Resource, serverURL, metadata); err != nil {
		return nil, &api.IDJAGMetadataError{Err: err}
	}
	if resolved.Issuer, err = resolveIDJAGIssuer(grant.Issuer, serverURL, metadata); err != nil {
		return nil, &api.IDJAGMetadataError{Err: err}
	}
	return &resolved, nil
}

// resolveIDJAGIssuer returns the pinned issuer when it is one of the
// metadata's authorization servers, else the metadata's only authorization
// server when it is on the backend's origin.
func resolveIDJAGIssuer(pinned, serverURL string, metadata *ProtectedResourceMetadata) (string, error) {
	if pinned != "" {
		if !slices.Contains(metadata.AuthorizationServers, pinned) {
			return "", fmt.Errorf("ID-JAG issuer %q is not among the backend's RFC 9728 authorization_servers %q", pinned, metadata.AuthorizationServers)
		}
		return pinned, nil
	}
	if len(metadata.AuthorizationServers) != 1 {
		return "", fmt.Errorf("the backend's RFC 9728 metadata lists %d authorization servers; pin one with idJAG.issuer", len(metadata.AuthorizationServers))
	}
	issuer := metadata.AuthorizationServers[0]
	if err := api.ValidateIDJAGIssuer(issuer); err != nil {
		return "", fmt.Errorf("discovered %w", err)
	}
	if err := pkgoauth.ValidateAdvertisedAuthorizationServer(issuer, serverURL); err != nil {
		return "", fmt.Errorf("ID-JAG issuer is not on the backend's origin, pin it with idJAG.issuer: %w", err)
	}
	return issuer, nil
}

// resolveIDJAGResource returns the metadata's resource, which a pinned resource
// must equal, after checking that it belongs to the backend: on its origin and
// bound to the URL the metadata was retrieved from (RFC 9728 section 3.3).
func resolveIDJAGResource(pinned, serverURL string, metadata *ProtectedResourceMetadata) (string, error) {
	resource := metadata.Resource
	switch {
	case resource == "":
		return "", fmt.Errorf("the backend's RFC 9728 metadata names no resource")
	case pinned != "" && pinned != resource:
		return "", fmt.Errorf("ID-JAG resource %q does not match the backend's RFC 9728 metadata resource %q", pinned, resource)
	}
	if err := pkgoauth.ValidateAdvertisedResource(resource, serverURL); err != nil {
		return "", fmt.Errorf("ID-JAG resource must belong to the backend's origin: %w", err)
	}
	if metadata.resourceRequestURL != "" {
		if metadata.resourceRequestURL != resource {
			return "", fmt.Errorf("ID-JAG challenged resource must match the backend request URL")
		}
		return resource, nil
	}
	metadataURL, err := url.Parse(resource)
	if err != nil {
		return "", err
	}
	path, escapedPath := metadataURL.Path, metadataURL.EscapedPath()
	metadataURL.Path, metadataURL.RawPath = pkgoauth.WellKnownProtectedResource, ""
	if path != "/" {
		metadataURL.Path += path
		metadataURL.RawPath = pkgoauth.WellKnownProtectedResource + escapedPath
	}
	if metadataURL.String() != metadata.metadataURL {
		return "", fmt.Errorf("ID-JAG resource must match the RFC 9728 metadata retrieval URL")
	}
	return resource, nil
}
