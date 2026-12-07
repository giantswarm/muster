package oauth

import (
	"crypto"
	"fmt"

	"github.com/giantswarm/mcp-oauth/providers/oidc"
	"github.com/giantswarm/mcp-oauth/security"
	"github.com/go-jose/go-jose/v4"
)

// clientAssertionKeys derives muster's private_key_jwt keys from the OAuth
// server's encryption key. Version signs; version+1 is published beside it so
// Resource Authorization Servers hold it before muster signs with it (OpenID
// Connect Core 1.0 section 10.1.1).
func clientAssertionKeys(encryptor *security.Encryptor, version uint) (crypto.Signer, jose.JSONWebKeySet, error) {
	signer, err := encryptor.ClientAssertionSigningKey(version)
	if err != nil {
		return nil, jose.JSONWebKeySet{}, err
	}
	next, err := encryptor.ClientAssertionSigningKey(version + 1)
	if err != nil {
		return nil, jose.JSONWebKeySet{}, err
	}
	keys := jose.JSONWebKeySet{}
	for _, key := range []crypto.Signer{signer, next} {
		public, err := oidc.ClientAssertionPublicJWK(key)
		if err != nil {
			return nil, jose.JSONWebKeySet{}, fmt.Errorf("client assertion public key: %w", err)
		}
		keys.Keys = append(keys.Keys, public)
	}
	return signer, keys, nil
}
