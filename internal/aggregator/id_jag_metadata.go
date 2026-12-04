package aggregator

import (
	"context"
	"fmt"
	"net/url"
	"slices"

	pkgoauth "github.com/giantswarm/muster/v5/pkg/oauth"
)

func validateIDJAGResourceMetadata(ctx context.Context, info *ServerInfo) error {
	grant := info.AuthConfig.TokenExchange.IDJAG
	if grant == nil {
		return nil
	}
	metadata, err := discoverProtectedResourceMetadata(ctx, info.Name, info.URL, nil)
	if err != nil {
		return fmt.Errorf("ID-JAG protected resource discovery: %w", err)
	}
	if metadata.Resource != grant.Resource || !slices.Contains(metadata.AuthorizationServers, grant.Issuer) {
		return fmt.Errorf("ID-JAG issuer and resource must match the backend's RFC 9728 metadata exactly")
	}
	if err := pkgoauth.ValidateAdvertisedResource(grant.Resource, info.URL); err != nil {
		return fmt.Errorf("ID-JAG resource must belong to the backend's origin: %w", err)
	}
	if metadata.resourceRequestURL != "" {
		if metadata.resourceRequestURL != grant.Resource {
			return fmt.Errorf("ID-JAG challenged resource must match the backend request URL")
		}
		return nil
	}
	metadataURL, err := url.Parse(grant.Resource)
	if err != nil {
		return err
	}
	path, escapedPath := metadataURL.Path, metadataURL.EscapedPath()
	metadataURL.Path, metadataURL.RawPath = pkgoauth.WellKnownProtectedResource, ""
	if path != "/" {
		metadataURL.Path += path
		metadataURL.RawPath = pkgoauth.WellKnownProtectedResource + escapedPath
	}
	if metadataURL.String() != metadata.metadataURL {
		return fmt.Errorf("ID-JAG resource must match the RFC 9728 metadata retrieval URL")
	}
	return nil
}
