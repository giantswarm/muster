package principal

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/config"
	pkgoauth "github.com/giantswarm/muster/v5/pkg/oauth"
)

// fakeDex is muster's Dex for the tests: discovery, its keys, and a token
// endpoint serving the client_credentials grant as Dex does (sub naming the
// client with no connector, aud the client).
type fakeDex struct {
	srv    *httptest.Server
	signer jose.Signer
	keys   jose.JSONWebKeySet

	mu       sync.Mutex
	clients  map[string]string // client ID -> secret
	lifetime time.Duration
	down     bool

	tokenRequests atomic.Int32
}

const fakeKeyID = "test-key"

func newFakeDex(t *testing.T) *fakeDex {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.ES256, Key: jose.JSONWebKey{Key: key, KeyID: fakeKeyID}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	d := &fakeDex{
		signer:   signer,
		keys:     jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &key.PublicKey, KeyID: fakeKeyID, Algorithm: "ES256", Use: "sig"}}},
		clients:  map[string]string{},
		lifetime: 30 * time.Minute,
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		if d.isDown() {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{
			"issuer":         d.srv.URL,
			"jwks_uri":       d.srv.URL + "/keys",
			"token_endpoint": d.srv.URL + "/token",
		})
	})
	mux.HandleFunc("/keys", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(d.keys)
	})
	mux.HandleFunc("/token", d.token)
	d.srv = httptest.NewTLSServer(mux)
	t.Cleanup(d.srv.Close)
	return d
}

func (d *fakeDex) isDown() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.down
}

func (d *fakeDex) setClient(id, secret string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.clients[id] = secret
}

// token serves the client_credentials grant for a registered client.
func (d *fakeDex) token(w http.ResponseWriter, r *http.Request) {
	d.tokenRequests.Add(1)
	id, secret, ok := r.BasicAuth()
	d.mu.Lock()
	want, known := d.clients[id]
	lifetime := d.lifetime
	d.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	if !ok || !known || secret != want {
		w.WriteHeader(http.StatusUnauthorized)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "invalid_client", "error_description": "Invalid client credentials."})
		return
	}
	if r.FormValue("grant_type") != "client_credentials" || r.FormValue("scope") != "openid" {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "unsupported_grant_type"})
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"access_token": "opaque",
		"token_type":   "bearer",
		"expires_in":   int(lifetime.Seconds()),
		"id_token":     d.mintFor(id, lifetime),
	})
}

// mint signs claims with Dex's key; iss, iat and exp default to Dex's, now
// and now+30m.
func (d *fakeDex) mint(t *testing.T, claims map[string]any) string {
	t.Helper()
	token, err := d.sign(claims)
	if err != nil {
		t.Fatal(err)
	}
	return token
}

func (d *fakeDex) sign(claims map[string]any) (string, error) {
	now := time.Now()
	full := map[string]any{"iss": d.srv.URL, "iat": now.Unix(), "exp": now.Add(30 * time.Minute).Unix()}
	for k, v := range claims {
		full[k] = v
	}
	payload, err := json.Marshal(full)
	if err != nil {
		return "", err
	}
	object, err := d.signer.Sign(payload)
	if err != nil {
		return "", err
	}
	return object.CompactSerialize()
}

// mintFor is the client's own ID token as Dex's client_credentials grant
// issues it.
func (d *fakeDex) mintFor(clientID string, lifetime time.Duration) string {
	token, err := d.sign(map[string]any{
		"sub": pkgoauth.DexClientSubject(clientID),
		"aud": clientID,
		"exp": time.Now().Add(lifetime).Unix(),
	})
	if err != nil {
		panic(fmt.Sprintf("sign: %v", err))
	}
	return token
}

// ownToken is the client's own token, valid for 30 minutes.
func (d *fakeDex) ownToken(clientID string) string {
	return d.mintFor(clientID, 30*time.Minute)
}

// registry returns the principals' registry against this Dex.
func (d *fakeDex) registry(t *testing.T, principals ...config.OrganizationPrincipalConfig) *Registry {
	t.Helper()
	r, err := New(Options{
		Principals:      principals,
		Issuer:          d.srv.URL,
		MusterNamespace: "muster",
		HTTPClient:      d.srv.Client(),
	})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// bumblebee is an organization principal that may act as itself.
func bumblebee() config.OrganizationPrincipalConfig {
	return config.OrganizationPrincipalConfig{
		Organization: "bumblebee",
		Namespace:    "org-bumblebee",
		ClientID:     "bumblebee-principal",
		Toolset:      []string{"server:org-bumblebee/beekeeper", "tool:core_mcpserver_list"},
		ClientSecret: &config.OrganizationPrincipalSecretRef{Name: "bumblebee-principal"},
	}
}

// fakeSecrets serves the Secrets of the test, keyed namespace/name.
type fakeSecrets struct {
	mu      sync.Mutex
	secrets map[string]api.ClientCredentials
	reads   int
}

func (s *fakeSecrets) LoadClientCredentialsForConfig(_ context.Context, ref *api.ClientCredentialsSecretRef, defaultNamespace string) (*api.ClientCredentials, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reads++
	namespace := ref.Namespace
	if namespace == "" {
		namespace = defaultNamespace
	}
	creds, ok := s.secrets[namespace+"/"+ref.Name]
	if !ok {
		return nil, fmt.Errorf("secrets %q is forbidden", ref.Name)
	}
	return &creds, nil
}

func (s *fakeSecrets) LoadMCPServerClientCredentials(context.Context, api.SecretOwner, string, *api.ClientCredentialsSecretRef) (*api.ClientCredentials, error) {
	return nil, fmt.Errorf("not for MCPServers")
}

func (s *fakeSecrets) LoadMCPServerSecretKey(context.Context, api.SecretOwner, string, *api.ClientCredentialsSecretRef, string) ([]byte, error) {
	return nil, fmt.Errorf("not for MCPServers")
}

// useSecrets registers secrets as the api's Secret reader for the test.
func useSecrets(t *testing.T, secrets api.SecretCredentialsHandler) {
	t.Helper()
	previous := api.GetSecretCredentialsHandler()
	api.RegisterSecretCredentialsHandler(secrets)
	t.Cleanup(func() { api.RegisterSecretCredentialsHandler(previous) })
}
