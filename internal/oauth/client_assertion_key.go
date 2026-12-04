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
