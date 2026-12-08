package oauth

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	pkgoauth "github.com/giantswarm/muster/v5/pkg/oauth"
)

// providerShape is how one authorization server answers the token requests
// of a connector: where its token endpoint is, how it rejects a refresh
// token, and what a successful answer carries.
type providerShape struct {
	name      string
	tokenPath string
	// rejectStatus is the HTTP status of a rejection; GitHub answers 200.
	rejectStatus int
	rejectCode   string
	// answer is the body of a successful token response.
	answer func(accessToken, refreshToken string) map[string]any
}

var connectorProviders = []providerShape{{
	name:         "Dex",
	tokenPath:    "/dex/token",
	rejectStatus: http.StatusBadRequest,
	rejectCode:   "invalid_grant",
	answer: func(accessToken, refreshToken string) map[string]any {
		return map[string]any{
			"access_token": accessToken, "token_type": "bearer", "expires_in": 86399,
			"refresh_token": refreshToken, "id_token": "eyJhbGciOiJSUzI1NiJ9.e30.sig",
		}
	},
}, {
	name:         "GitHub",
	tokenPath:    "/login/oauth/access_token",
	rejectStatus: http.StatusOK,
	rejectCode:   "bad_refresh_token",
	answer: func(accessToken, refreshToken string) map[string]any {
		return map[string]any{
			"access_token": accessToken, "token_type": "bearer", "scope": "",
			"expires_in": 28800, "refresh_token": refreshToken, "refresh_token_expires_in": 15811200,
		}
	},
}, {
	name:         "Slack",
	tokenPath:    "/api/oauth.v2.access",
	rejectStatus: http.StatusBadRequest,
	rejectCode:   "invalid_refresh_token",
	answer: func(accessToken, refreshToken string) map[string]any {
		return map[string]any{
			"ok": true, "access_token": accessToken, "token_type": "user", "scope": "channels:read",
			"expires_in": 43200, "refresh_token": refreshToken,
		}
	},
}}

// clientBoundAS is a token endpoint that holds every refresh token bound to
// the client it was issued to, as RFC 6749 §6 requires: a refresh with
// another client ID is rejected. It checks the client secret of the client
// ID it is sent with and records each request's client.
type clientBoundAS struct {
	shape providerShape

	mu sync.Mutex
	// secrets are the client secrets the AS accepts, by client ID.
	secrets map[string]string
	// boundTo maps each redeemable refresh token to its client ID.
	boundTo map[string]string
	issued  int
	// requests records the client_id and client_secret of each request.
	requests [][2]string
}

func newClientBoundAS(shape providerShape, secrets map[string]string) *clientBoundAS {
	return &clientBoundAS{shape: shape, secrets: secrets, boundTo: map[string]string{}}
}

func (a *clientBoundAS) issue(clientID string) (accessToken, refreshToken string) {
	a.issued++
	suffix := string(rune('a' + a.issued))
	accessToken, refreshToken = "at-"+a.shape.name+"-"+suffix, "rt-"+a.shape.name+"-"+suffix
	a.boundTo[refreshToken] = clientID
	return accessToken, refreshToken
}

func (a *clientBoundAS) reject(w http.ResponseWriter, code string) {
	w.WriteHeader(a.shape.rejectStatus)
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": code})
}

func (a *clientBoundAS) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != a.shape.tokenPath || r.ParseForm() != nil {
		http.NotFound(w, r)
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	clientID, secret := r.Form.Get("client_id"), r.Form.Get("client_secret")
	a.requests = append(a.requests, [2]string{clientID, secret})
	w.Header().Set("Content-Type", "application/json")
	if want, ok := a.secrets[clientID]; !ok || want != secret {
		w.WriteHeader(http.StatusUnauthorized)
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": "invalid_client"})
		return
	}
	switch r.Form.Get("grant_type") {
	case "authorization_code":
		_ = json.NewEncoder(w).Encode(a.shape.answer(a.issue(clientID)))
	case "refresh_token":
		refreshToken := r.Form.Get("refresh_token")
		boundTo, ok := a.boundTo[refreshToken]
		if !ok || boundTo != clientID {
			a.reject(w, a.shape.rejectCode)
			return
		}
		delete(a.boundTo, refreshToken)
		_ = json.NewEncoder(w).Encode(a.shape.answer(a.issue(clientID)))
	default:
		a.reject(w, "unsupported_grant_type")
	}
}

func (a *clientBoundAS) recorded() [][2]string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([][2]string(nil), a.requests...)
}

// pinConnector pins the issuer served by srv as a subject-scoped connector
// with the given client.
func pinConnector(client *Client, srv *httptest.Server, shape providerShape, clientID, clientSecret string) {
	client.PinIssuer(srv.URL, IssuerPin{ClientID: clientID, ClientSecret: clientSecret, SubjectScoped: true}, &pkgoauth.Metadata{
		AuthorizationEndpoint: srv.URL + "/authorize",
		TokenEndpoint:         srv.URL + shape.tokenPath,
	})
}

// signIn completes a sign-in of alice in session-a with the pinned client and
// makes the grant due for refresh.
func signIn(t *testing.T, client *Client, issuer string) *pkgoauth.Token {
	t.Helper()
	token, err := client.ExchangeCode(t.Context(), &OAuthState{
		Issuer: issuer, Scope: "repo", CodeVerifier: "verifier", PinDigest: client.issuerPin(issuer).stateDigest(),
	}, "code")
	require.NoError(t, err)
	token.ExpiresAt = time.Now().Add(20 * time.Second)
	client.StoreToken("session-a", "alice", token)
	return token
}

func newConnectorClient(t *testing.T, srv *httptest.Server) *Client {
	t.Helper()
	client := NewClient("https://muster.example.com/.well-known/oauth-client.json", "https://muster.example.com", "/oauth/proxy/callback", "openid")
	client.oauthClient = pkgoauth.NewClient(pkgoauth.WithHTTPClient(srv.Client()))
	t.Cleanup(client.Stop)
	return client
}

// TestSubjectGrant_FollowsTheClientID: a grant is refreshed only by the
// client it was issued to. A new client secret under the same client ID keeps
// the grant; a new client ID drops it without a token request, so the person
// signs in again.
func TestSubjectGrant_FollowsTheClientID(t *testing.T) {
	for _, shape := range connectorProviders {
		t.Run(shape.name, func(t *testing.T) {
			t.Run("the sign-in records the client", func(t *testing.T) {
				as := newClientBoundAS(shape, map[string]string{"connector-client": "first-secret"})
				srv := httptest.NewTLSServer(as)
				defer srv.Close()
				client := newConnectorClient(t, srv)
				pinConnector(client, srv, shape, "connector-client", "first-secret")

				require.Equal(t, "connector-client", signIn(t, client, srv.URL).ClientID)
			})

			t.Run("a new secret under the same client ID keeps the grant", func(t *testing.T) {
				as := newClientBoundAS(shape, map[string]string{"connector-client": "first-secret"})
				srv := httptest.NewTLSServer(as)
				defer srv.Close()
				client := newConnectorClient(t, srv)
				pinConnector(client, srv, shape, "connector-client", "first-secret")
				signedIn := signIn(t, client, srv.URL)

				as.mu.Lock()
				as.secrets["connector-client"] = "rotated-secret"
				as.mu.Unlock()
				pinConnector(client, srv, shape, "connector-client", "rotated-secret")

				got := client.GetByIssuerForUser("session-a", "alice", srv.URL)
				require.NotNil(t, got)
				require.NotEqual(t, signedIn.AccessToken, got.AccessToken, "the grant is refreshed")
				require.Equal(t, "connector-client", got.ClientID)
				require.Equal(t, [2]string{"connector-client", "rotated-secret"}, as.recorded()[1])
			})

			t.Run("a new client ID drops the grant", func(t *testing.T) {
				as := newClientBoundAS(shape, map[string]string{"connector-client": "first-secret", "other-client": "other-secret"})
				srv := httptest.NewTLSServer(as)
				defer srv.Close()
				client := newConnectorClient(t, srv)
				pinConnector(client, srv, shape, "connector-client", "first-secret")
				signIn(t, client, srv.URL)

				pinConnector(client, srv, shape, "other-client", "other-secret")

				require.Nil(t, client.GetByIssuerForUser("session-a", "alice", srv.URL))
				require.Len(t, as.recorded(), 1, "the refresh token is never sent with another client")
				require.Nil(t, client.tokenStore.GetByIssuerIncludingExpired(subjectSessionID("alice"), srv.URL))
				require.Nil(t, client.tokenStore.GetByIssuerIncludingExpired("session-a", srv.URL))
			})

			t.Run("a grant without a recorded client is refreshed and records it", func(t *testing.T) {
				as := newClientBoundAS(shape, map[string]string{"connector-client": "first-secret"})
				srv := httptest.NewTLSServer(as)
				defer srv.Close()
				client := newConnectorClient(t, srv)
				pinConnector(client, srv, shape, "connector-client", "first-secret")
				legacy := signIn(t, client, srv.URL)
				legacy.ClientID = ""
				client.StoreToken("session-a", "alice", legacy)

				got := client.GetByIssuerForUser("session-a", "alice", srv.URL)
				require.NotNil(t, got)
				require.NotEqual(t, legacy.AccessToken, got.AccessToken)
				require.Equal(t, "connector-client", got.ClientID)
				stored := client.tokenStore.GetByIssuerIncludingExpired(subjectSessionID("alice"), srv.URL)
				require.NotNil(t, stored)
				require.Equal(t, "connector-client", stored.ClientID)
			})

			t.Run("a grant without a recorded client that the new client may not refresh is dropped", func(t *testing.T) {
				as := newClientBoundAS(shape, map[string]string{"connector-client": "first-secret", "other-client": "other-secret"})
				srv := httptest.NewTLSServer(as)
				defer srv.Close()
				client := newConnectorClient(t, srv)
				pinConnector(client, srv, shape, "connector-client", "first-secret")
				legacy := signIn(t, client, srv.URL)
				legacy.ClientID = ""
				client.StoreToken("session-a", "alice", legacy)

				pinConnector(client, srv, shape, "other-client", "other-secret")

				require.Nil(t, client.GetByIssuerForUser("session-a", "alice", srv.URL))
				require.Nil(t, client.tokenStore.GetByIssuerIncludingExpired(subjectSessionID("alice"), srv.URL),
					"the authorization server's rejection removes the grant")
			})
		})
	}
}

// TestSubjectGrant_SignInUnderTheNewClientIsKept: a grant the person signed
// in for under the current client while the old one was being dropped is
// not removed.
func TestSubjectGrant_SignInUnderTheNewClientIsKept(t *testing.T) {
	shape := connectorProviders[0]
	as := newClientBoundAS(shape, map[string]string{"connector-client": "first-secret", "other-client": "other-secret"})
	srv := httptest.NewTLSServer(as)
	defer srv.Close()
	client := newConnectorClient(t, srv)
	pinConnector(client, srv, shape, "connector-client", "first-secret")
	old := signIn(t, client, srv.URL)

	pinConnector(client, srv, shape, "other-client", "other-secret")
	renewed := signIn(t, client, srv.URL)
	renewed.ExpiresAt = time.Now().Add(time.Hour)
	client.StoreToken("session-a", "alice", renewed)

	kept := client.dropGrantOfOtherClient("alice", srv.URL, old, "other-client")
	require.NotNil(t, kept)
	require.Equal(t, renewed.AccessToken, kept.AccessToken)
	stored := client.tokenStore.GetByIssuerIncludingExpired(subjectSessionID("alice"), srv.URL)
	require.NotNil(t, stored)
	require.Equal(t, renewed.RefreshToken, stored.RefreshToken)
}

// The client a grant was issued to survives the Valkey entry, so another
// replica refreshes it with that client only.
func TestValkeyTokenEntry_KeepsClientID(t *testing.T) {
	token := &pkgoauth.Token{AccessToken: "at", Issuer: "https://as.example.com", ClientID: "connector-client"}
	require.Equal(t, "connector-client", entryToToken(tokenToEntry(token, "alice")).ClientID)
}
