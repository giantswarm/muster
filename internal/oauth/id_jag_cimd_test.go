package oauth

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/giantswarm/mcp-oauth/providers/oidc"
	"github.com/giantswarm/mcp-oauth/security"
	"github.com/giantswarm/mcp-oauth/server"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/config"
)

const testIDJAGCIMDClientID = "https://muster.test/oauth/id-jag-client.json"

func testEncryptor(t *testing.T) *security.Encryptor {
	t.Helper()
	key, err := security.GenerateKey()
	require.NoError(t, err)
	encryptor, err := security.NewEncryptor(key)
	require.NoError(t, err)
	return encryptor
}

func newIDJAGManager(t *testing.T, configuration config.OAuthMCPClientConfig, encryptor *security.Encryptor) *Manager {
	t.Helper()
	configuration.CallbackPath = "/oauth/proxy/callback"
	manager := NewManager(configuration, WithClientAssertionKeyEncryptor(encryptor))
	require.NotNil(t, manager)
	t.Cleanup(manager.Stop)
	return manager
}

func serveIDJAGCIMDDocument(t *testing.T, manager *Manager) *httptest.ResponseRecorder {
	t.Helper()
	serve := manager.ClientIDMetadataDocuments()[config.DefaultOAuthIDJAGCIMDPath]
	require.NotNil(t, serve)
	recorder := httptest.NewRecorder()
	serve(recorder, httptest.NewRequest(http.MethodGet, config.DefaultOAuthIDJAGCIMDPath, nil))
	require.Equal(t, http.StatusOK, recorder.Code)
	return recorder
}

func publishedKeyIDs(t *testing.T, recorder *httptest.ResponseRecorder) []string {
	t.Helper()
	var document struct {
		JWKS struct {
			Keys []struct {
				KeyID string `json:"kid"`
			} `json:"keys"`
		} `json:"jwks"`
	}
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &document))
	identifiers := []string{}
	for _, key := range document.JWKS.Keys {
		identifiers = append(identifiers, key.KeyID)
	}
	return identifiers
}

func derivedKeyID(t *testing.T, encryptor *security.Encryptor, version uint) string {
	t.Helper()
	signer, err := encryptor.ClientAssertionSigningKey(version)
	require.NoError(t, err)
	public, err := oidc.ClientAssertionPublicJWK(signer)
	require.NoError(t, err)
	return public.KeyID
}

func TestIDJAGCIMDPublishesTheSigningAndNextKey(t *testing.T) {
	encryptor := testEncryptor(t)
	manager := newIDJAGManager(t, config.OAuthMCPClientConfig{Enabled: true, PublicURL: "https://muster.test"}, encryptor)
	require.Equal(t, []string{derivedKeyID(t, encryptor, 1), derivedKeyID(t, encryptor, 2)}, publishedKeyIDs(t, serveIDJAGCIMDDocument(t, manager)))
	require.Equal(t, derivedKeyID(t, encryptor, 1), manager.tokenExchanger.clientAssertionKeyID, "muster signs with the configured version")

	rotated := newIDJAGManager(t, config.OAuthMCPClientConfig{Enabled: true, PublicURL: "https://muster.test", ClientAssertionKeyVersion: 2}, encryptor)
	require.Equal(t, []string{derivedKeyID(t, encryptor, 2), derivedKeyID(t, encryptor, 3)}, publishedKeyIDs(t, serveIDJAGCIMDDocument(t, rotated)))
	require.Equal(t, derivedKeyID(t, encryptor, 2), rotated.tokenExchanger.clientAssertionKeyID, "raising the version signs with the key backends already hold")
}

func TestIDJAGCIMDIsAcceptedByMCPOAuth(t *testing.T) {
	manager := newIDJAGManager(t, config.OAuthMCPClientConfig{Enabled: true, PublicURL: "https://muster.test/"}, testEncryptor(t))
	recorder := serveIDJAGCIMDDocument(t, manager)
	require.Equal(t, "application/json", recorder.Header().Get("Content-Type"))
	require.Equal(t, "public, max-age=300", recorder.Header().Get("Cache-Control"))

	var published map[string]any
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &published))
	require.NotContains(t, published, "token_endpoint_auth_method", "CIMD draft 03 section 5: the singular property is not recommended")
	require.Equal(t, []any{server.GrantProfileIDJAG}, published["authorization_grant_profiles_supported"])
	require.Equal(t, []any{server.GrantTypeTokenExchange, server.GrantTypeJWTBearer}, published["grant_types"])

	var document server.ClientMetadata
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &document))
	require.Equal(t, testIDJAGCIMDClientID, document.ClientID)
	require.Empty(t, document.RedirectURIs)
	backend := &server.Config{Issuer: "https://backend.test", EnableClientIDMetadataDocuments: true, PreRegisteredClientIDMetadataDocuments: []server.ClientMetadata{document}}
	require.NoError(t, backend.Validate(), "mcp-oauth must accept the document as a pinned CIMD")
	require.Equal(t, server.TokenEndpointAuthMethodPrivateKeyJWT, backend.PreRegisteredClientIDMetadataDocuments[0].TokenEndpointAuthMethod)

	var keys struct {
		Keys []map[string]any `json:"keys"`
	}
	require.NoError(t, json.Unmarshal(document.JWKS, &keys))
	for _, key := range keys.Keys {
		require.NotContains(t, key, "d", "the document must not publish a private key")
	}
}

func TestIDJAGCIMDNeedsPublicURLAndEncryptionKey(t *testing.T) {
	for name, configuration := range map[string]struct {
		mcpClient config.OAuthMCPClientConfig
		encryptor *security.Encryptor
	}{
		"no public URL":     {config.OAuthMCPClientConfig{Enabled: true}, testEncryptor(t)},
		"no encryption key": {config.OAuthMCPClientConfig{Enabled: true, PublicURL: "https://muster.test"}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			manager := newIDJAGManager(t, configuration.mcpClient, configuration.encryptor)
			require.NotContains(t, manager.ClientIDMetadataDocuments(), config.DefaultOAuthIDJAGCIMDPath)
			require.Empty(t, manager.tokenExchanger.idJAGCIMDClientID)
		})
	}
}

func TestIDJAGDefaultsClientIDToCIMD(t *testing.T) {
	exchanger, request, calls := idJAGFixture(t)
	request.Config.IDJAG.ClientID = ""
	exchanger.idJAGCIMDClientID = "muster"
	_, err := exchanger.Exchange(t.Context(), request)
	require.NoError(t, err)
	require.EqualValues(t, 1, calls.Load())
}

func TestIDJAGWithoutAnyClientIDIsCredentialsFailure(t *testing.T) {
	exchanger, request, calls := idJAGFixture(t)
	request.Config.IDJAG.ClientID = ""
	_, err := exchanger.Exchange(t.Context(), request)
	var credentials *api.TokenExchangeCredentialsError
	require.ErrorAs(t, err, &credentials)
	require.Zero(t, calls.Load())
}
