package api

import (
	"fmt"
	"net/url"
	"strings"

	"github.com/giantswarm/mcp-oauth/providers/oidc"
)

// IDJAGConfig identifies the authorization server and resource of one backend.
// An unset Issuer or Resource is taken from the backend's RFC 9728 protected
// resource metadata before each exchange; a set one must match that metadata.
type IDJAGConfig struct {
	Issuer   string `yaml:"issuer,omitempty" json:"issuer,omitempty"`
	Resource string `yaml:"resource,omitempty" json:"resource,omitempty"`
	// ClientID defaults to muster's ID-JAG Client ID Metadata Document URL.
	ClientID string `yaml:"clientId,omitempty" json:"clientId,omitempty"`
}

// IdPAuthorizationServer issues the ID-JAG
// (draft-ietf-oauth-identity-assertion-authz-grant-06), together with muster's
// client there: muster's own Dex and sign-in client, or the Dex and client of
// the exchange that comes first (TokenExchangeConfig.ExchangesCallerTokenFirst).
type IdPAuthorizationServer struct {
	Issuer        string
	TokenEndpoint string
	ClientID      string
	ClientSecret  string
	// IsSignInDex marks the Dex of muster's own sign-in, which may be on a
	// private address.
	IsSignInDex bool
}

// ExchangesCallerTokenFirst reports whether the caller's token is exchanged at
// DexTokenEndpoint first and the ID-JAG requested there with the result. Dex
// issues an ID-JAG only for a token issued to the requesting client, which the
// exchange makes of a token issued to another client or by another Dex.
func (c *TokenExchangeConfig) ExchangesCallerTokenFirst() bool {
	return c != nil && c.IDJAG != nil && c.DexTokenEndpoint != ""
}

// ValidateIDJAG checks the explicit ID-JAG mode, including file-based definitions.
func ValidateIDJAG(auth *MCPServerAuth) error {
	if auth == nil || auth.TokenExchange == nil || auth.TokenExchange.IDJAG == nil {
		return nil
	}
	configuration := auth.TokenExchange
	if !configuration.Enabled || auth.Type != MCPServerAuthTypeOAuth || auth.ForwardToken || auth.ForwardIdentity || auth.AuthorizationServer != nil || len(auth.RequiredAudiences) != 0 || len(auth.ProviderApps) != 0 {
		return fmt.Errorf("ID-JAG needs enabled tokenExchange and type oauth, without forwarding, authorizationServer, providerApps or requiredAudiences")
	}
	if configuration.ExchangesCallerTokenFirst() {
		if configuration.ConnectorID == "" || configuration.ClientCredentialsSecretRef == nil {
			return fmt.Errorf("ID-JAG with dexTokenEndpoint exchanges the caller's token there first, which needs connectorId and clientCredentialsSecretRef")
		}
		if err := validateIDJAGURL(configuration.DexTokenEndpoint); err != nil {
			return fmt.Errorf("invalid dexTokenEndpoint: %w", err)
		}
	} else if configuration.ExpectedIssuer != "" || configuration.ClientCredentialsSecretRef != nil {
		return fmt.Errorf("ID-JAG without dexTokenEndpoint uses muster's own Dex client; expectedIssuer and clientCredentialsSecretRef need dexTokenEndpoint")
	}
	if configuration.IDJAG.Issuer != "" {
		if err := ValidateIDJAGIssuer(configuration.IDJAG.Issuer); err != nil {
			return err
		}
	}
	if configuration.IDJAG.Resource != "" {
		if err := ValidateIDJAGResource(configuration.IDJAG.Resource); err != nil {
			return err
		}
	}
	if configuration.ConnectorID == "" {
		return nil
	}
	return oidc.ValidateConnectorID(configuration.ConnectorID)
}

// ValidateResolvedIDJAG is ValidateIDJAG for the configuration of an exchange,
// whose issuer and resource are both known.
func ValidateResolvedIDJAG(auth *MCPServerAuth) error {
	if err := ValidateIDJAG(auth); err != nil {
		return err
	}
	if auth == nil || auth.TokenExchange == nil || auth.TokenExchange.IDJAG == nil {
		return nil
	}
	if grant := auth.TokenExchange.IDJAG; grant.Issuer == "" || grant.Resource == "" {
		return fmt.Errorf("ID-JAG issuer and resource must be resolved from the backend's protected resource metadata before the exchange")
	}
	return nil
}

// ValidateIDJAGIssuer checks a resource authorization server issuer, configured
// or discovered.
func ValidateIDJAGIssuer(issuer string) error {
	if err := oidc.ValidateIssuerURL(issuer); err != nil {
		return fmt.Errorf("invalid ID-JAG resource authorization server issuer: %w", err)
	}
	if err := validateIDJAGURL(issuer); err != nil {
		return fmt.Errorf("invalid ID-JAG resource authorization server issuer: %w", err)
	}
	return nil
}

// ValidateIDJAGResource checks a resource identifier, configured or discovered.
func ValidateIDJAGResource(resource string) error {
	if err := validateIDJAGURL(resource); err != nil {
		return fmt.Errorf("invalid ID-JAG resource: %w", err)
	}
	return nil
}

func validateIDJAGURL(value string) error {
	parsed, err := url.Parse(value)
	if err != nil || parsed.Scheme != "https" || parsed.Hostname() == "" || parsed.User != nil || strings.Contains(value, "#") {
		return fmt.Errorf("must be an absolute HTTPS URL without userinfo or fragment")
	}
	return nil
}
