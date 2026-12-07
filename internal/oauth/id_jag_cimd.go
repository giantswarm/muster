package oauth

import (
	"encoding/json"

	"github.com/giantswarm/mcp-oauth/server"
	"github.com/go-jose/go-jose/v4"
)

// idJAGCIMD is the Client ID Metadata Document of the confidential client muster
// uses at Resource Authorization Servers (draft-ietf-oauth-client-id-metadata-document-03
// sections 4 and 5). It names no redirect URI, so no redirect-based flow can use it.
// The grant types and authorization_grant_profiles_supported follow
// draft-ietf-oauth-identity-assertion-authz-grant-06 section 8.
type idJAGCIMD struct {
	ClientID                            string             `json:"client_id"`
	ClientName                          string             `json:"client_name"`
	GrantTypes                          []string           `json:"grant_types"`
	AuthorizationGrantProfilesSupported []string           `json:"authorization_grant_profiles_supported"`
	TokenEndpointAuthMethodsSupported   []string           `json:"token_endpoint_auth_methods_supported"`
	TokenEndpointAuthSigningAlg         string             `json:"token_endpoint_auth_signing_alg"`
	JWKS                                jose.JSONWebKeySet `json:"jwks"`
}

// marshalIDJAGCIMD encodes the document that publishes keys, which hold public
// keys only.
func marshalIDJAGCIMD(clientID string, keys jose.JSONWebKeySet) ([]byte, error) {
	return json.Marshal(idJAGCIMD{ // #nosec G101 -- public client metadata; the private keys are never published
		ClientID:                            clientID,
		ClientName:                          "Muster",
		GrantTypes:                          []string{server.GrantTypeTokenExchange, server.GrantTypeJWTBearer},
		AuthorizationGrantProfilesSupported: []string{server.GrantProfileIDJAG},
		TokenEndpointAuthMethodsSupported:   []string{server.TokenEndpointAuthMethodPrivateKeyJWT},
		TokenEndpointAuthSigningAlg:         "ES256",
		JWKS:                                keys,
	})
}
