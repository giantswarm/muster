package api

import (
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/giantswarm/mcp-oauth/providers/dex"
)

// ErrPrincipalAudienceIdentity is why a server for an organization's
// principal takes no person's sign-in, Dex token or other grant.
var ErrPrincipalAudienceIdentity = errors.New("auth.principalAudience reaches the server with the organization principal's token or a person's grant of auth.grantApp only")

// grantAppName is the form of a provider App's name
// (aggregator.providerApps[].name), which spec.auth.grantApp names.
var grantAppName = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// ServesOrganizationPrincipal reports whether the server is one for the
// organization principal of its namespace (spec.auth.principalAudience):
// muster reaches it on the principal's own connection with the principal's
// Dex token for the server's audience, and on a person's own connection only
// with that person's grant of the provider App the server names in
// spec.auth.grantApp (ReachesPeopleWithGrant). No Dex identity of a person
// ever goes to it.
func (a *MCPServerAuth) ServesOrganizationPrincipal() bool {
	return a != nil && a.PrincipalAudience != ""
}

// ReachesPeopleWithGrant reports whether the people who see a server for an
// organization's principal reach it too, each with their own grant of the
// provider App spec.auth.grantApp names.
func (a *MCPServerAuth) ReachesPeopleWithGrant() bool {
	return a.ServesOrganizationPrincipal() && a.GrantApp != ""
}

// ValidatePrincipalAudience reports whether spec.auth.principalAudience and
// spec.auth.grantApp are usable with the rest of the server's configuration.
// The server is reached over streamable-http with the principal's token, or a
// person's grant of grantApp, in Authorization, so it takes no person's
// sign-in, Dex token or other grants (type none, and no forwardToken,
// forwardIdentity, tokenExchange, authorizationServer, providerApps or
// requiredAudiences), and no muster signature (sigv4). The audience is one
// Dex client ID, as the scope audience:server:client_id:<audience> takes it:
// letters, digits, '-' and '_'. grantApp names a provider App and needs
// principalAudience: it lets the organization's people reach a server for its
// principal.
//
// The CRD states the same rules in CEL; keep the two in step.
func ValidatePrincipalAudience(serverType string, auth *MCPServerAuth) error {
	if auth != nil && auth.GrantApp != "" {
		if !grantAppName.MatchString(auth.GrantApp) {
			return fmt.Errorf("auth.grantApp %q is no provider App name: lower-case letters, digits and '-', at most 63", auth.GrantApp)
		}
		if !auth.ServesOrganizationPrincipal() {
			return fmt.Errorf("auth.grantApp lets people reach a server for the organization principal with their grant of a provider App, so it needs auth.principalAudience")
		}
	}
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
		return fmt.Errorf("%w, so it takes no %s", ErrPrincipalAudienceIdentity, strings.Join(refused, ", "))
	}
	return nil
}
