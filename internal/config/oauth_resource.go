package config

import (
	"strings"

	oauthserver "github.com/giantswarm/mcp-oauth/server"
)

// EffectiveResourceIdentifier returns the configured resource URI or the MCP endpoint URI.
func (c OAuthServerConfig) EffectiveResourceIdentifier() string {
	if c.ResourceIdentifier != "" || c.BaseURL == "" {
		return c.ResourceIdentifier
	}
	base := oauthserver.Config{Issuer: strings.TrimSuffix(c.BaseURL, "/")}
	return base.PathResourceIdentifier("/mcp", oauthserver.ProtectedResourceConfig{})
}
