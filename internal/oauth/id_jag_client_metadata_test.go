package oauth

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/giantswarm/mcp-oauth/server"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/config"
	pkgoauth "github.com/giantswarm/muster/v5/pkg/oauth"
)

const testIDJAGClientID = "https://muster.test/.well-known/oauth-client-id-jag.json"

func writeTestSigningKey(t *testing.T) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	encoded, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "client-key.pem")
	require.NoError(t, os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: encoded}), 0o600))
	return path
}

func TestIDJAGClientMetadataDocumentIsAcceptedByMCPOAuth(t *testing.T) {
	keyPath := writeTestSigningKey(t)
	manager := &Manager{config: config.OAuthMCPClientConfig{Enabled: true, PublicURL: "https://muster.test/", ClientAssertionSigningKeyFile: keyPath}}
	manager.handler = &Handler{manager: manager}

	recorder := httptest.NewRecorder()
	path, serve := manager.IDJAGClientMetadataDocument()
	require.Equal(t, config.DefaultOAuthIDJAGCIMDPath, path)
	serve(recorder, httptest.NewRequest(http.MethodGet, path, nil))
	require.Equal(t, http.StatusOK, recorder.Code)
	require.Equal(t, "application/json", recorder.Header().Get("Content-Type"))
	require.Equal(t, "public, max-age=300", recorder.Header().Get("Cache-Control"))

	var document server.ClientMetadata
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &document))
	require.Equal(t, testIDJAGClientID, document.ClientID)
	require.Equal(t, []string{server.GrantTypeJWTBearer}, document.GrantTypes)
	require.Equal(t, []string{server.TokenEndpointAuthMethodPrivateKeyJWT}, document.TokenEndpointAuthMethodsSupported)
	require.Empty(t, document.RedirectURIs)
	require.Empty(t, document.ResponseTypes)
	require.NoError(t, server.ValidateClientKeyMetadata(document.TokenEndpointAuthMethod, document.JWKS, document.TokenEndpointAuthSigningAlg, document.JWKSURI))

	var keys struct {
		Keys []map[string]any `json:"keys"`
	}
	require.NoError(t, json.Unmarshal(document.JWKS, &keys))
	require.Len(t, keys.Keys, 1)
	require.NotContains(t, keys.Keys[0], "d", "the document must not publish the private key")
	_, keyID, err := readClientAssertionSigningKey(keyPath)
	require.NoError(t, err)
	require.Equal(t, keyID, keys.Keys[0]["kid"], "the published kid must match the client assertion header")
}

func TestIDJAGClientMetadataDocumentNeedsPublicURLAndKey(t *testing.T) {
	for name, configuration := range map[string]config.OAuthMCPClientConfig{
		"no public URL": {Enabled: true, ClientAssertionSigningKeyFile: "/key.pem"},
		"no key":        {Enabled: true, PublicURL: "https://muster.test"},
		"disabled":      {PublicURL: "https://muster.test", ClientAssertionSigningKeyFile: "/key.pem"},
	} {
		t.Run(name, func(t *testing.T) {
			manager := &Manager{config: configuration}
			manager.handler = &Handler{manager: manager}
			require.Empty(t, configuration.GetIDJAGClientID())
			_, serve := manager.IDJAGClientMetadataDocument()
			require.Nil(t, serve)
		})
	}
}

func TestIDJAGDefaultsClientIDToMetadataDocument(t *testing.T) {
	exchanger, request, calls := idJAGFixture(t)
	request.Config.IDJAG.ClientID = ""
	exchanger.idJAGClientID = "muster"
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

func TestIDJAGRefusesBackendWithoutGrantProfile(t *testing.T) {
	exchanger, request, calls := idJAGFixture(t)
	base := exchanger.idJAGHTTPClient.Transport
	client := &http.Client{Transport: idJAGTransport(func(request *http.Request) (*http.Response, error) {
		if request.URL.Host == "backend.test" && strings.Contains(request.URL.Path, ".well-known") {
			body := `{"issuer":"https://backend.test","token_endpoint":"https://backend.test/token"}`
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), Request: request}, nil
		}
		return base.RoundTrip(request)
	})}
	exchanger.idJAGHTTPClient = client
	exchanger.idJAGMetadataClient = pkgoauth.NewClient(pkgoauth.WithHTTPClient(client))
	_, err := exchanger.Exchange(t.Context(), request)
	require.ErrorContains(t, err, pkgoauth.GrantProfileIDJAG)
	require.Zero(t, calls.Load())
}
