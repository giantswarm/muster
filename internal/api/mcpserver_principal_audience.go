package api

import (
	"fmt"
	"strings"

	"github.com/giantswarm/mcp-oauth/providers/dex"
)

// ServesOrganizationPrincipal reports whether the server serves the
// organization principal of its namespace and no one else
// (spec.auth.principalAudience): muster reaches it only on the principal's own
// connection, with the principal's Dex token for the server's audience, and
// refuses every other caller, a person included.
func (a *MCPServerAuth) ServesOrganizationPrincipal() bool {
	return a != nil && a.PrincipalAudience != ""
}

// ValidatePrincipalAudience reports whether spec.auth.principalAudience is
// usable with the rest of the server's configuration. The server is reached
// over streamable-http with the principal's token in Authorization, so it
// takes no person's sign-in, token or grants (type none, and no
// forwardToken, forwardIdentity, tokenExchange, authorizationServer,
// providerApps or requiredAudiences), and no muster signature (sigv4). The
// audience is one Dex client ID, as the scope
// audience:server:client_id:<audience> takes it: letters, digits, '-' and '_'.
//
// The CRD states the same rules in CEL; keep the two in step.
func ValidatePrincipalAudience(serverType string, auth *MCPServerAuth) error {
	if !auth.ServesOrganizationPrincipal() {
		return nil
	}
	if err := dex.ValidateAudience(auth.PrincipalAudience); err != nil {
		return fmt.Errorf("auth.principalAudience %q is no Dex client ID: %w", auth.PrincipalAudience, err)
	}
	if serverType != string(MCPServerTypeStreamableHTTP) {
		return fmt.Errorf("auth.principalAudience is only allowed when type is %q, not %q", MCPServerTypeStreamableHTTP, serverType)
	}
	var refused []string
	if auth.Type != "" && auth.Type != "none" {
		refused = append(refused, "auth.type "+auth.Type)
	}
	if auth.ForwardToken {
		refused = append(refused, "auth.forwardToken")
	}
	if auth.ForwardIdentity {
		refused = append(refused, "auth.forwardIdentity")
	}
	if auth.TokenExchange != nil {
		refused = append(refused, "auth.tokenExchange")
	}
	if auth.AuthorizationServer != nil {
		refused = append(refused, "auth.authorizationServer")
	}
	if len(auth.ProviderApps) > 0 {
		refused = append(refused, "auth.providerApps")
	}
	if len(auth.RequiredAudiences) > 0 {
		refused = append(refused, "auth.requiredAudiences")
	}
	if len(refused) > 0 {
		return fmt.Errorf("auth.principalAudience reaches the server as the organization principal only, so it takes no %s", strings.Join(refused, ", "))
	}
	return nil
}
