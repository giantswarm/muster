package mock

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	pkgoauth "github.com/giantswarm/muster/v5/pkg/oauth"

	"github.com/stretchr/testify/require"
)

// claimsOf decodes a JWT's payload without checking it.
func claimsOf(t *testing.T, token string) map[string]any {
	t.Helper()
	parts := strings.Split(token, ".")
	require.Len(t, parts, 3)
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	require.NoError(t, err)
	var claims map[string]any
	require.NoError(t, json.Unmarshal(raw, &claims))
	return claims
}

func newDex(t *testing.T) (*OAuthServer, *MockClock) {
	return newDexAt(t, "https://dex.example.com")
}

// newDexAt is a signing mock Dex with two principals, forge-pro trusting
// bumblebee's; issuer "" lets Start name it after its port.
func newDexAt(t *testing.T, issuer string) (*OAuthServer, *MockClock) {
	t.Helper()
	clock := NewMockClock(time.Date(2026, 11, 23, 9, 0, 0, 0, time.UTC))
	dex := NewOAuthServer(OAuthServerConfig{Issuer: issuer, SignTokens: true, Clock: clock})
	dex.AddPrincipalClient("bumblebee-principal", "s3cret")
	dex.AddPrincipalClient("other-principal", "0ther")
	dex.TrustPeer("forge-pro", "bumblebee-principal")
	return dex, clock
}

func TestDexClientSubjectIsDexsEncodingOfTheClient(t *testing.T) {
	require.Equal(t, "ChNidW1ibGViZWUtcHJpbmNpcGFs", pkgoauth.DexClientSubject("bumblebee-principal"), "the subject Dex 2.46 issued in the lab")
}

func TestClientCredentialsIssuesThePrincipalsOwnToken(t *testing.T) {
	dex, _ := newDex(t)
	resp, err := dex.ClientCredentialsToken("bumblebee-principal", "s3cret", "openid")
	require.NoError(t, err)
	require.Equal(t, "bearer", resp.TokenType)
	require.Equal(t, 3600, resp.ExpiresIn)
	require.Equal(t, resp.IDToken, resp.AccessToken)
	claims := claimsOf(t, resp.IDToken)
	require.Equal(t, "https://dex.example.com", claims["iss"])
	require.Equal(t, "bumblebee-principal", claims["aud"], "a single audience is the client")
	require.NotContains(t, claims, "azp")
	require.NotContains(t, claims, "email")
	require.Equal(t, pkgoauth.DexClientSubject("bumblebee-principal"), claims["sub"])
	require.Equal(t, float64(time.Date(2026, 11, 23, 10, 0, 0, 0, time.UTC).Unix()), claims["exp"], "stamped on the server's clock")

	forServer, err := dex.ClientCredentialsToken("bumblebee-principal", "s3cret", "openid audience:server:client_id:forge-pro")
	require.NoError(t, err)
	claims = claimsOf(t, forServer.IDToken)
	require.Equal(t, []any{"forge-pro", "bumblebee-principal"}, claims["aud"], "the server first, then the client")
	require.Equal(t, "bumblebee-principal", claims["azp"])

	var te *tokenError
	_, err = dex.ClientCredentialsToken("bumblebee-principal", "wrong", "openid")
	require.True(t, errors.As(err, &te))
	require.Equal(t, http.StatusUnauthorized, te.status)
	_, err = dex.ClientCredentialsToken("nobody", "", "openid")
	require.ErrorContains(t, err, "invalid_client")
	_, err = dex.ClientCredentialsToken("bumblebee-principal", "s3cret", "profile")
	require.ErrorContains(t, err, "needs scope openid")
	_, err = dex.ClientCredentialsToken("other-principal", "0ther", "openid audience:server:client_id:forge-pro")
	require.ErrorContains(t, err, "client other-principal is not trusted to request a token for client forge-pro")

	plain := NewOAuthServer(OAuthServerConfig{Issuer: "https://plain.example.com"})
	plain.AddPrincipalClient("p", "s")
	_, err = plain.ClientCredentialsToken("p", "s", "openid")
	require.ErrorContains(t, err, "SignTokens")
}

func TestClientCredentialsGrantAtTheTokenEndpoint(t *testing.T) {
	dex, _ := newDexAt(t, "")
	ctx := context.Background()
	port, err := dex.Start(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = dex.Stop(ctx) })
	require.NotZero(t, port)
	readyCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	require.NoError(t, dex.WaitForReady(readyCtx))

	resp, err := http.Get(dex.GetIssuerURL() + "/.well-known/openid-configuration") //nolint:noctx
	require.NoError(t, err)
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	require.Contains(t, string(body), GrantTypeClientCredentials)
	require.Contains(t, string(body), `"jwks_uri"`)

	post := func(user, pass string, form url.Values) (int, map[string]any) {
		req, err := http.NewRequest(http.MethodPost, dex.GetIssuerURL()+"/token", strings.NewReader(form.Encode())) //nolint:noctx
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if user != "" {
			req.SetBasicAuth(user, pass)
		}
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		var answer map[string]any
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&answer))
		return resp.StatusCode, answer
	}
	status, answer := post("bumblebee-principal", "s3cret", url.Values{"grant_type": {"client_credentials"}, "scope": {"openid"}})
	require.Equal(t, http.StatusOK, status)
	require.NotEmpty(t, answer["id_token"])
	require.Equal(t, "bearer", answer["token_type"])

	status, answer = post("other-principal", "0ther", url.Values{"grant_type": {"client_credentials"}, "scope": {"openid audience:server:client_id:forge-pro"}})
	require.Equal(t, http.StatusBadRequest, status)
	require.Equal(t, "invalid_scope", answer["error"])

	status, answer = post("", "", url.Values{"grant_type": {"client_credentials"}, "scope": {"openid"}, "client_id": {"bumblebee-principal"}, "client_secret": {"nope"}})
	require.Equal(t, http.StatusUnauthorized, status)
	require.Equal(t, "invalid_client", answer["error"])
}

func TestVerifyPrincipalTokenChecksWhatAToolServerChecks(t *testing.T) {
	dex, clock := newDex(t)
	principals := map[string]bool{"bumblebee-principal": true}
	token, err := dex.ClientCredentialsToken("bumblebee-principal", "s3cret", "openid audience:server:client_id:forge-pro")
	require.NoError(t, err)
	azp, err := dex.VerifyPrincipalToken(token.IDToken, "forge-pro", principals)
	require.NoError(t, err)
	require.Equal(t, "bumblebee-principal", azp)

	_, err = dex.VerifyPrincipalToken(token.IDToken, "forge-devctl", principals)
	require.ErrorContains(t, err, `does not contain "forge-devctl"`)
	_, err = dex.VerifyPrincipalToken(token.IDToken, "forge-pro", map[string]bool{"other-principal": true})
	require.ErrorContains(t, err, "is no organization's principal")
	person, err := dex.MintSignedJWT(map[string]any{"sub": "a-person", "aud": []string{"forge-pro", "bumblebee-principal"}, "azp": "bumblebee-principal"}, "")
	require.NoError(t, err)
	_, err = dex.VerifyPrincipalToken(person, "forge-pro", principals)
	require.ErrorContains(t, err, "a person signed in through it")
	other, _ := newDex(t)
	foreign, err := other.ClientCredentialsToken("bumblebee-principal", "s3cret", "openid audience:server:client_id:forge-pro")
	require.NoError(t, err)
	_, err = dex.VerifyPrincipalToken(foreign.IDToken, "forge-pro", principals)
	require.ErrorContains(t, err, "signature")
	_, err = dex.VerifyPrincipalToken("not-a-jwt", "forge-pro", principals)
	require.ErrorContains(t, err, "not a signed JWT")

	clock.Advance(time.Hour + principalTokenSkew + time.Second)
	_, err = dex.VerifyPrincipalToken(token.IDToken, "forge-pro", principals)
	require.ErrorContains(t, err, "expired at 2026-11-23T10:00:00Z")
}

// TestPrincipalGateRecordsTheVerifiedClient: a mock with a principal
// verifier refuses a bearer that does not verify before recording it,
// records a verified one's azp, and rejects an anonymous request.
func TestPrincipalGateRecordsTheVerifiedClient(t *testing.T) {
	srv := startRecordingMock(t, HTTPTransportStreamableHTTP)
	srv.SetPrincipalVerifier(func(token string) (string, error) {
		if token == "good" {
			return "bumblebee-principal", nil
		}
		return "", errors.New(`audience "x" is wrong`)
	})
	status, _, _ := mcpPost(t, srv.Endpoint(), initializeBody, "", "")
	require.Equal(t, http.StatusUnauthorized, status)
	status, session, _ := mcpPost(t, srv.Endpoint(), initializeBody, "good", "")
	require.Equal(t, http.StatusOK, status)
	status, _, _ = mcpPost(t, srv.Endpoint(), toolCallBody(2, "check", `{}`, ""), "good", session)
	require.Equal(t, http.StatusOK, status)
	status, _, _ = mcpPost(t, srv.Endpoint(), toolCallBody(3, "check", `{}`, ""), "bad", session)
	require.Equal(t, http.StatusUnauthorized, status)
	status, _, _ = mcpPost(t, srv.Endpoint(), toolCallBody(4, "check", `{}`, ""), unsignedJWT("someone"), session)
	require.Equal(t, http.StatusUnauthorized, status, "an unverifiable JWT is refused too")

	calls := srv.Calls()
	require.Len(t, calls, 2, "the refused requests were never recorded")
	require.Equal(t, "bumblebee-principal", calls[0].Principal, "the authenticated initialize")
	require.Equal(t, "bumblebee-principal", calls[1].Principal)
}
