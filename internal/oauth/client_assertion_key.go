package oauth

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"os"

	"github.com/giantswarm/mcp-oauth/server"
	"github.com/go-jose/go-jose/v4"
)

func readClientAssertionSigningKey(path string) (*ecdsa.PrivateKey, string, error) {
	if path == "" {
		return nil, "", fmt.Errorf("ID-JAG requires oauth.mcpClient.clientAssertionSigningKeyFile")
	}
	encoded, err := os.ReadFile(path) //nolint:gosec // G304: path is installation configuration, never an MCPServer field.
	if err != nil {
		return nil, "", fmt.Errorf("read client assertion signing key: %w", err)
	}
	block, rest := pem.Decode(encoded)
	if block == nil || len(rest) != 0 || block.Type != "PRIVATE KEY" {
		return nil, "", fmt.Errorf("client assertion signing key must be one PKCS8 PEM private key")
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, "", fmt.Errorf("invalid client assertion signing key")
	}
	key, ok := parsed.(*ecdsa.PrivateKey)
	if !ok || key.Curve != elliptic.P256() {
		return nil, "", fmt.Errorf("ID-JAG requires an ES256 P-256 private key")
	}
	publicKey := jose.JSONWebKey{Key: &key.PublicKey}
	thumbprint, err := publicKey.Thumbprint(crypto.SHA256)
	if err != nil {
		return nil, "", fmt.Errorf("client assertion public key thumbprint: %w", err)
	}
	return key, base64.RawURLEncoding.EncodeToString(thumbprint), nil
}

// idJAGClientMetadata is the Client ID Metadata Document of muster's
// private_key_jwt client (draft-ietf-oauth-client-id-metadata-document
// section 5). It registers only the JWT bearer grant, so a backend treats it as
// a client that redeems ID-JAGs and never as a redirect-based client.
type idJAGClientMetadata struct {
	ClientID                          string             `json:"client_id"`
	ClientName                        string             `json:"client_name"`
	GrantTypes                        []string           `json:"grant_types"`
	TokenEndpointAuthMethodsSupported []string           `json:"token_endpoint_auth_methods_supported"`
	TokenEndpointAuthMethod           string             `json:"token_endpoint_auth_method"`
	TokenEndpointAuthSigningAlg       string             `json:"token_endpoint_auth_signing_alg"`
	JWKS                              jose.JSONWebKeySet `json:"jwks"`
}

// newIDJAGClientMetadata publishes the public half of the signing key, with the
// RFC 7638 key ID that muster's client assertions carry.
func newIDJAGClientMetadata(clientID, keyFile string) (*idJAGClientMetadata, error) {
	key, keyID, err := readClientAssertionSigningKey(keyFile)
	if err != nil {
		return nil, err
	}
	return &idJAGClientMetadata{ // #nosec G101 -- public client metadata; the private key is never published
		ClientID:                          clientID,
		ClientName:                        "Muster",
		GrantTypes:                        []string{server.GrantTypeJWTBearer},
		TokenEndpointAuthMethodsSupported: []string{server.TokenEndpointAuthMethodPrivateKeyJWT},
		TokenEndpointAuthMethod:           server.TokenEndpointAuthMethodPrivateKeyJWT,
		TokenEndpointAuthSigningAlg:       "ES256",
		JWKS: jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{
			Key: &key.PublicKey, KeyID: keyID, Algorithm: "ES256", Use: "sig",
		}}},
	}, nil
}
