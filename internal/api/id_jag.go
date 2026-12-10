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

// IDJAGSource is the installation's Dex client, never selected by an MCPServer.
type IDJAGSource struct {
	Issuer        string
	TokenEndpoint string
	ClientID      string
	ClientSecret  string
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
	if configuration.DexTokenEndpoint != "" || configuration.ExpectedIssuer != "" || configuration.ClientCredentialsSecretRef != nil {
		return fmt.Errorf("ID-JAG uses muster's own Dex client; per-server Dex endpoints and credentials are not allowed")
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
	return validateIDJAGURL(issuer)
}

// ValidateIDJAGResource checks a resource identifier, configured or discovered.
func ValidateIDJAGResource(resource string) error {
	return validateIDJAGURL(resource)
}

func validateIDJAGURL(value string) error {
	parsed, err := url.Parse(value)
	if err != nil || parsed.Scheme != "https" || parsed.Hostname() == "" || parsed.User != nil || strings.Contains(value, "#") {
		return fmt.Errorf("ID-JAG issuer and resource must be absolute HTTPS URLs without userinfo or fragments")
	}
	return nil
}
