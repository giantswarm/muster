package mock

import (
	"context"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/go-jose/go-jose/v4"
	"google.golang.org/protobuf/encoding/protowire"

	pkgoauth "github.com/giantswarm/muster/v5/pkg/oauth"
)

// GrantTypeClientCredentials is the OAuth 2.0 client credentials grant, the
// one an organization's principal signs in with at Dex.
const GrantTypeClientCredentials = "client_credentials"

// crossClientScopePrefix is Dex's scope for a token another client of the
// same Dex accepts: audience:server:client_id:<client>.
const crossClientScopePrefix = "audience:server:client_id:"

// principalTokenSkew is the clock skew a server verifying a principal's
// token allows on its exp, as the forge and Beekeeper do.
const principalTokenSkew = 30 * time.Second

// DexClientSubject is the sub Dex gives a client's own token: base64url,
// unpadded, of the protobuf IDTokenSubject{user_id: clientID} with no
// conn_id -- for an ID shorter than 128 bytes the bytes 0x0a,
// len(clientID), clientID.
func DexClientSubject(clientID string) string {
	b := protowire.AppendTag(nil, 1, protowire.BytesType)
	b = protowire.AppendString(b, clientID)
	return base64.RawURLEncoding.EncodeToString(b)
}

// AddPrincipalClient registers a confidential client that may use the
// client_credentials grant: an organization's principal.
func (s *OAuthServer) AddPrincipalClient(clientID, secret string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.principalClients == nil {
		s.principalClients = make(map[string]string)
	}
	s.principalClients[clientID] = secret
}

// TrustPeer makes audience, another client of this Dex, list principal in its
// trustedPeers: principal may then ask for a token for audience.
func (s *OAuthServer) TrustPeer(audience, principal string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.trustedPeers == nil {
		s.trustedPeers = make(map[string]map[string]bool)
	}
	if s.trustedPeers[audience] == nil {
		s.trustedPeers[audience] = make(map[string]bool)
	}
	s.trustedPeers[audience][principal] = true
}

// tokenError is an OAuth error answer of the token endpoint.
type tokenError struct {
	status      int
	code        string
	description string
}

func (e *tokenError) Error() string { return e.code + ": " + e.description }

// ClientCredentialsToken issues what Dex v2.46 issues a confidential client
// for grant_type=client_credentials with scope: an ID token signed with the
// server's key (kid header, published at jwks_uri) whose sub is the client's
// own subject (DexClientSubject), aud the client -- or, for every
// audience:server:client_id:<server> scope whose server trusts the client,
// [<server>..., <client>] with azp the client -- and no email; the access
// token is the same JWT.
func (s *OAuthServer) ClientCredentialsToken(clientID, secret, scope string) (*TokenResponse, error) {
	s.mu.RLock()
	want, known := s.principalClients[clientID]
	trusted := s.trustedPeers
	s.mu.RUnlock()
	if !known || subtle.ConstantTimeCompare([]byte(want), []byte(secret)) != 1 {
		return nil, &tokenError{http.StatusUnauthorized, pkgoauth.ErrInvalidClient, "invalid client credentials"}
	}
	scopes := strings.Fields(scope)
	if !slices.Contains(scopes, "openid") {
		return nil, &tokenError{http.StatusBadRequest, pkgoauth.ErrInvalidScope, "the client_credentials grant needs scope openid"}
	}
	var audiences []string
	for _, sc := range scopes {
		peer, ok := strings.CutPrefix(sc, crossClientScopePrefix)
		if !ok {
			continue
		}
		if peer != clientID && !trusted[peer][clientID] {
			return nil, &tokenError{http.StatusBadRequest, pkgoauth.ErrInvalidClient, fmt.Sprintf("client %s is not trusted to request a token for client %s", clientID, peer)}
		}
		if peer != clientID && !slices.Contains(audiences, peer) {
			audiences = append(audiences, peer)
		}
	}
	claims := map[string]any{"sub": DexClientSubject(clientID)}
	if len(audiences) == 0 {
		claims["aud"] = clientID
	} else {
		claims["aud"] = append(audiences, clientID)
		claims["azp"] = clientID
	}
	token, err := s.MintSignedJWT(claims, "")
	if err != nil {
		return nil, &tokenError{http.StatusInternalServerError, pkgoauth.ErrServerError, err.Error()}
	}
	return &TokenResponse{
		AccessToken: token,
		IDToken:     token,
		TokenType:   "bearer",
		ExpiresIn:   int(s.config.TokenLifetime.Seconds()),
	}, nil
}

// handleClientCredentials answers grant_type=client_credentials, the client
// authenticated with HTTP basic (or client_id and client_secret in the form).
func (s *OAuthServer) handleClientCredentials(w http.ResponseWriter, r *http.Request) {
	clientID, secret, ok := r.BasicAuth()
	if !ok {
		clientID, secret = r.FormValue(pkgoauth.FormFieldClientID), r.FormValue(pkgoauth.FormFieldClientSecret) //nolint:gosec
	}
	resp, err := s.ClientCredentialsToken(clientID, secret, r.FormValue("scope")) //nolint:gosec
	w.Header().Set("Content-Type", "application/json")
	var te *tokenError
	if errors.As(err, &te) {
		w.WriteHeader(te.status)
		_ = json.NewEncoder(w).Encode(map[string]string{
			pkgoauth.JSONFieldError:            te.code,
			pkgoauth.JSONFieldErrorDescription: te.description,
		})
		return
	}
	_ = json.NewEncoder(w).Encode(resp) //nolint:gosec // a token endpoint answers with the token
}

// principalClaims are the claims a server checks on a principal's token.
type principalClaims struct {
	Iss string          `json:"iss"`
	Sub string          `json:"sub"`
	Aud json.RawMessage `json:"aud"`
	Azp string          `json:"azp"`
	Exp int64           `json:"exp"`
}

// audiences reads aud, a string or a list.
func (c principalClaims) audiences() []string {
	var one string
	if json.Unmarshal(c.Aud, &one) == nil {
		return []string{one}
	}
	var many []string
	_ = json.Unmarshal(c.Aud, &many)
	return many
}

// VerifyPrincipalToken checks a principal's token the way a tool server of an
// organization does: signed with this server's key, issued by it, aud
// containing audience, azp one of principals, sub the azp client's own
// subject (not a person signed in through that client), not expired on this
// server's clock beyond principalTokenSkew. It returns the azp.
func (s *OAuthServer) VerifyPrincipalToken(token, audience string, principals map[string]bool) (string, error) {
	s.mu.RLock()
	key, issuer, now := s.signingKey, s.config.Issuer, s.clock.Now()
	s.mu.RUnlock()
	if key == nil {
		return "", fmt.Errorf("mock OAuth server %q signs no tokens", issuer)
	}
	parsed, err := jose.ParseSignedCompact(token, []jose.SignatureAlgorithm{jose.ES256})
	if err != nil {
		return "", fmt.Errorf("not a signed JWT: %w", err)
	}
	payload, err := parsed.Verify(key.Public())
	if err != nil {
		return "", fmt.Errorf("signature: %w", err)
	}
	var claims principalClaims
	if err := json.Unmarshal(payload, &claims); err != nil {
		return "", fmt.Errorf("claims: %w", err)
	}
	switch {
	case claims.Iss != issuer:
		return "", fmt.Errorf("issuer %q is not %q", claims.Iss, issuer)
	case !slices.Contains(claims.audiences(), audience):
		return "", fmt.Errorf("audience %v does not contain %q", claims.audiences(), audience)
	case !principals[claims.Azp]:
		return "", fmt.Errorf("azp %q is no organization's principal", claims.Azp)
	case claims.Sub != DexClientSubject(claims.Azp):
		return "", fmt.Errorf("sub %q is not the client %s itself: a person signed in through it", claims.Sub, claims.Azp)
	case now.After(time.Unix(claims.Exp, 0).Add(principalTokenSkew)):
		return "", fmt.Errorf("expired at %s", time.Unix(claims.Exp, 0).UTC().Format(time.RFC3339))
	}
	return claims.Azp, nil
}

// principalContextKey carries the azp of a verified principal token from the
// principal gate to the recorder.
type principalContextKey struct{}

// PrincipalVerifier verifies a bearer token for a server and returns its
// azp, the principal's client.
type PrincipalVerifier func(token string) (string, error)

// principalGate refuses a request whose bearer does not verify with 401
// invalid_token, before anything records or answers it, and hands a verified
// principal to the recorder. A request without a bearer passes: muster's
// own connection carries none, and the recorder records it as "".
func principalGate(verify func() PrincipalVerifier, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		v := verify()
		token := ExtractBearerToken(r.Header.Get("Authorization"))
		if v == nil || token == "" {
			next.ServeHTTP(w, r)
			return
		}
		azp, err := v(token)
		if err != nil {
			w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token", error_description="`+strings.ReplaceAll(err.Error(), `"`, `'`)+`"`)
			http.Error(w, "invalid token: "+err.Error(), http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), principalContextKey{}, azp)))
	})
}

// verifiedPrincipal is the azp principalGate verified for r, if any.
func verifiedPrincipal(r *http.Request) (string, bool) {
	azp, ok := r.Context().Value(principalContextKey{}).(string)
	return azp, ok
}
