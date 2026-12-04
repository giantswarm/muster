package aggregator

import (
	"context"
	"fmt"
	"slices"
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
	return nil
}
