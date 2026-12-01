package aggregator

import (
	"context"
	"fmt"

	"github.com/giantswarm/muster/v5/internal/api"
)

// checkIssuerClientConsumer checks a shared client's Secret for the server
// using it. The issuer owner's permission does not authorize another consumer.
func (a *AggregatorServer) checkIssuerClientConsumer(ctx context.Context, info *ServerInfo) error {
	if info == nil {
		return nil
	}
	issuer, _ := sessionOAuthIssuer(info)
	if issuer == "" {
		return nil
	}
	described := a.describedServers()
	described[info.Name] = info
	owner := issuerOwner(described, issuer)
	if owner == nil {
		return nil
	}
	as, _ := pinnedDescription(owner)
	if as == nil || as.ClientCredentialsSecretRef == nil {
		return nil
	}
	secrets := api.GetSecretCredentialsHandler()
	if secrets == nil {
		return fmt.Errorf("server %s uses a client Secret but no secret handler is registered", info.Name)
	}
	_, err := secrets.LoadMCPServerClientCredentials(ctx, info.SecretOwner().ForAuthorizationServer(as),
		api.SecretFieldAuthorizationServer, as.ClientCredentialsSecretRef)
	if err != nil {
		return fmt.Errorf("load client credentials for server %s: %w", info.Name,
			tenantSecretReadError(info.Name, info.GetNamespace(), as.ClientCredentialsSecretRef.Name, err))
	}
	return nil
}
