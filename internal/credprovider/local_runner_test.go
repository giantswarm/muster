package credprovider

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/muster/v5/internal/api"
)

const (
	testLocalIssuer = "https://dex.example.com"
	testLocalClient = "beekeeper-runner"
)

// localRunnerToken is an unsigned ID token with the given claims: the OAuth
// middleware verified the bearer before the handler runs.
func localRunnerToken(t *testing.T, claims string) string {
	t.Helper()
	return "eyJhbGciOiJSUzI1NiJ9." + base64.RawURLEncoding.EncodeToString([]byte(claims)) + ".sig"
}

func newLocalRunnerProvider(t *testing.T, grants fakeGrants) *Provider {
	t.Helper()
	p, err := NewProvider(Options{
		GatewayIdentity:    testGateway,
		Releasable:         map[string]string{"github": testIssuer, "gitlab": "https://gitlab.example.com"},
		GitUsers:           map[string]string{"gitlab": "oauth2"},
		ProviderApps:       []string{"github"},
		Store:              NewMemoryStore(),
		Grants:             grants.source,
		LocalRunnerIssuer:  testLocalIssuer + "/",
		LocalRunnerClients: []string{testLocalClient},
	})
	require.NoError(t, err)
	require.True(t, p.LocalRunners())
	return p
}

func fetchLocal(t *testing.T, p *Provider, sub, bearer, body string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, LocalRunnerPath, strings.NewReader(body))
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	asPerson(sub, p.HandleLocalRunnerCredential).ServeHTTP(rec, req)
	return rec
}

var runnerClaims = `{"iss":"` + testLocalIssuer + `","sub":"alice","aud":["muster","` + testLocalClient + `"],"azp":"` + testLocalClient + `"}`

// The person's own runner gets the person's token: for git with the
// provider's git user name, for the API alone, and never another person's.
func TestLocalRunnerGetsThePersonsToken(t *testing.T) {
	expires := time.Date(2026, 12, 15, 13, 0, 0, 0, time.UTC)
	p := newLocalRunnerProvider(t, fakeGrants{
		"alice": {testIssuer: {AccessToken: "alice-github", RefreshToken: "never", ExpiresAt: expires}, "https://gitlab.example.com": {AccessToken: "alice-gitlab"}},
		"bob":   {testIssuer: {AccessToken: "bob-github"}},
	})
	bearer := localRunnerToken(t, runnerClaims)

	for _, tc := range []struct {
		body, user, token string
	}{
		{`{"session":"archon/task-1","provider":"github","use":"git"}`, DefaultGitUser, "alice-github"},
		{`{"session":"archon/task-1","provider":"gitlab","use":"git"}`, "oauth2", "alice-gitlab"},
		{`{"session":"archon/task-1","provider":"github","use":"api"}`, "", "alice-github"},
	} {
		rec := fetchLocal(t, p, "alice", bearer, tc.body)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
		var got LocalRunnerCredential
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
		assert.Equal(t, tc.user, got.Username, tc.body)
		assert.Equal(t, tc.token, got.Token, tc.body)
		assert.NotContains(t, rec.Body.String(), "never", "the refresh token never leaves muster")
	}
	rec := fetchLocal(t, p, "alice", bearer, `{"session":"s","provider":"github","use":"git"}`)
	var got LocalRunnerCredential
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
	assert.True(t, expires.Equal(got.ExpiresAt))
}

// Only an ID token of muster's identity provider issued to a local runner
// client fetches: not muster's own access token, another client's token,
// another issuer's or one naming an acting party.
func TestLocalRunnerRefusesOtherSignIns(t *testing.T) {
	p := newLocalRunnerProvider(t, fakeGrants{"alice": {testIssuer: {AccessToken: "alice-github"}}})
	body := `{"session":"s","provider":"github","use":"git"}`
	for name, bearer := range map[string]string{
		"opaque access token": "muster-access-token",
		"another client":      localRunnerToken(t, `{"iss":"`+testLocalIssuer+`","sub":"alice","aud":["muster","portal"],"azp":"portal"}`),
		"no azp":              localRunnerToken(t, `{"iss":"`+testLocalIssuer+`","sub":"alice","aud":"`+testLocalClient+`"}`),
		"another issuer":      localRunnerToken(t, `{"iss":"https://idp.example.org","sub":"alice","aud":["muster","`+testLocalClient+`"],"azp":"`+testLocalClient+`"}`),
		"acting party":        localRunnerToken(t, `{"iss":"`+testLocalIssuer+`","sub":"alice","azp":"`+testLocalClient+`","act":{"sub":"agent"}}`),
		"no bearer":           "",
	} {
		rec := fetchLocal(t, p, "alice", bearer, body)
		assert.Equal(t, http.StatusForbidden, rec.Code, name)
		assert.NotContains(t, rec.Body.String(), "alice-github", name)
	}
	assert.Equal(t, http.StatusUnauthorized, fetchLocal(t, p, "", localRunnerToken(t, runnerClaims), body).Code, "no person")
}

func TestLocalRunnerRequestRefusals(t *testing.T) {
	p := newLocalRunnerProvider(t, fakeGrants{"alice": {testIssuer: {AccessToken: "alice-github"}}})
	bearer := localRunnerToken(t, runnerClaims)
	for body, want := range map[string]int{
		`{"session":"s","provider":"muster","use":"git"}`:          http.StatusForbidden,
		`{"session":"s","provider":"unknown","use":"git"}`:         http.StatusForbidden,
		`{"session":"s","provider":"github","use":"ssh"}`:          http.StatusBadRequest,
		`{"session":"","provider":"github","use":"git"}`:           http.StatusBadRequest,
		`{"session":"a b","provider":"github","use":"git"}`:        http.StatusBadRequest,
		`{"session":"s","provider":"github","use":"git","x":true}`: http.StatusBadRequest,
		`not json`: http.StatusBadRequest,
	} {
		assert.Equal(t, want, fetchLocal(t, p, "alice", bearer, body).Code, body)
	}
}

// A person without the grant is told how to sign in to the provider App.
func TestLocalRunnerWithoutTheGrant(t *testing.T) {
	p := newLocalRunnerProvider(t, fakeGrants{})
	rec := fetchLocal(t, p, "alice", localRunnerToken(t, runnerClaims), `{"session":"s","provider":"github","use":"git"}`)
	assert.Equal(t, http.StatusNotFound, rec.Code)
	assert.Contains(t, rec.Body.String(), `core_auth_login tool with app "github"`)
}

func TestNewProviderValidatesLocalRunners(t *testing.T) {
	base := Options{GatewayIdentity: testGateway, Releasable: map[string]string{"github": testIssuer}, Store: NewMemoryStore(), Grants: fakeGrants{}.source}

	off, err := NewProvider(base)
	require.NoError(t, err)
	assert.False(t, off.LocalRunners(), "off without clients")

	noIssuer := base
	noIssuer.LocalRunnerClients = []string{testLocalClient}
	_, err = NewProvider(noIssuer)
	assert.ErrorContains(t, err, "issuer")

	empty := base
	empty.LocalRunnerIssuer, empty.LocalRunnerClients = testLocalIssuer, []string{""}
	_, err = NewProvider(empty)
	assert.ErrorContains(t, err, "empty entry")
}

// The handler reads the subject the middleware put in the context, never
// the token's own claims.
func TestLocalRunnerServesTheValidatedSubject(t *testing.T) {
	p := newLocalRunnerProvider(t, fakeGrants{"alice": {testIssuer: {AccessToken: "alice-github"}}, "bob": {testIssuer: {AccessToken: "bob-github"}}})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, LocalRunnerPath, strings.NewReader(`{"session":"s","provider":"github","use":"api"}`))
	req.Header.Set("Authorization", "Bearer "+localRunnerToken(t, runnerClaims))
	p.HandleLocalRunnerCredential(rec, req.WithContext(api.WithSubject(req.Context(), "bob")))
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), "bob-github")
}
