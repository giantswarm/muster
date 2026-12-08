package api

import (
	"fmt"
	"net/url"
	"strings"

	"github.com/giantswarm/mcp-oauth/providers/dex"
	"github.com/giantswarm/mcp-oauth/providers/oidc"
)

// IDJAGConfig identifies the authorization server and resource of one backend.
type IDJAGConfig struct {
	Issuer   string `yaml:"issuer" json:"issuer"`
	Resource string `yaml:"resource" json:"resource"`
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
	if err := oidc.ValidateIssuerURL(configuration.IDJAG.Issuer); err != nil {
		return fmt.Errorf("invalid ID-JAG resource authorization server issuer: %w", err)
	}
	for _, value := range []string{configuration.IDJAG.Issuer, configuration.IDJAG.Resource} {
		parsed, err := url.Parse(value)
		if err != nil || parsed.Scheme != "https" || parsed.Hostname() == "" || parsed.User != nil || strings.Contains(value, "#") {
			return fmt.Errorf("ID-JAG issuer and resource must be absolute HTTPS URLs without userinfo or fragments")
		}
	}
	if configuration.ConnectorID == "" {
		return nil
	}
	return oidc.ValidateConnectorID(configuration.ConnectorID)
}

// IDJAGConnectorID is the Dex connector_id of an ID-JAG request for subject:
// the configured ConnectorID, else the connector Dex encoded in the subject.
// Dex refuses any connector other than the one the subject token was issued
// through, so without a configured one people of every connector are served.
func (c *TokenExchangeConfig) IDJAGConnectorID(subject string) (string, error) {
	if c.ConnectorID != "" {
		return c.ConnectorID, nil
	}
	connectorID, ok := dex.ConnectorFromSubject(subject)
	if !ok {
		return "", fmt.Errorf("ID-JAG needs a Dex connector: the subject names none and the server sets no connectorId")
	}
	return connectorID, nil
}
