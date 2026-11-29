package principal

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/giantswarm/mcp-oauth/providers/dex"
	"github.com/giantswarm/mcp-oauth/providers/oidc"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/pkg/logging"
	pkgoauth "github.com/giantswarm/muster/v5/pkg/oauth"
)

// renewBefore is how long before its expiry a held token is replaced. A token
// that lives less than twice as long is replaced at half its lifetime.
const renewBefore = 5 * time.Minute

// heldToken is a token muster holds for one principal and audience, and the
// lock that lets one caller at a time obtain a new one.
type heldToken struct {
	mu      sync.Mutex
	token   string
	renewAt time.Time
}

// heldKey names a held token: the principal's client, and the audience it was
// obtained for ("" for the principal's own token, the one ActAs uses).
type heldKey struct {
	clientID, audience string
}

// ActAs implements api.OrganizationPrincipalHandler.
func (r *Registry) ActAs(ctx context.Context, namespace string) (context.Context, error) {
	p, ok := r.byNamespace[namespace]
	if !ok {
		return ctx, fmt.Errorf("no organization principal is configured for namespace %s", namespace)
	}
	if _, err := r.token(ctx, p, ""); err != nil {
		return ctx, fmt.Errorf("act as the principal of organization %s: %w", p.Organization, err)
	}
	return ContextAs(ctx, p), nil
}

// TokenFor implements api.OrganizationPrincipalHandler.
func (r *Registry) TokenFor(ctx context.Context, namespace, audience, serverURL string) (string, error) {
	p, ok := r.byNamespace[namespace]
	if !ok {
		return "", fmt.Errorf("no organization principal is configured for namespace %s", namespace)
	}
	if err := dex.ValidateAudience(audience); err != nil {
		return "", fmt.Errorf("the token of the principal of organization %s: audience %q is no Dex client ID: %w", p.Organization, audience, err)
	}
	// Dex issues the token to whoever names the audience; the platform's
	// list decides where it may go, so Dex is not asked for any other.
	if err := r.AudienceRefusal(audience, serverURL); err != nil {
		return "", fmt.Errorf("the token of the principal of organization %s: %w", p.Organization, err)
	}
	token, err := r.token(ctx, p, audience)
	if err != nil {
		return "", fmt.Errorf("the token of the principal of organization %s for %s: %w", p.Organization, audience, err)
	}
	return token, nil
}

// token returns the principal's held token for audience ("" for its own),
// obtaining a new one at Dex when none is held or the held one is due for
// renewal. A token from Dex is verified before it is held.
func (r *Registry) token(ctx context.Context, p api.OrganizationPrincipal, audience string) (string, error) {
	key := heldKey{clientID: p.ClientID, audience: audience}
	r.tokensMu.Lock()
	held, ok := r.tokens[key]
	if !ok {
		held = &heldToken{}
		r.tokens[key] = held
	}
	r.tokensMu.Unlock()

	held.mu.Lock()
	defer held.mu.Unlock()
	if held.token != "" && r.now().Before(held.renewAt) {
		return held.token, nil
	}
	token, lifetime, err := r.clientCredentials(ctx, p, audience)
	if err != nil {
		return "", err
	}
	if err := r.verifyOwn(ctx, token, p, audience); err != nil {
		return "", err
	}
	before := renewBefore
	if lifetime < 2*renewBefore {
		before = lifetime / 2
	}
	held.token, held.renewAt = token, r.now().Add(lifetime-before)
	details := fmt.Sprintf("organization=%s namespace=%s expires_in=%s", p.Organization, p.Namespace, lifetime.Round(time.Second))
	if audience != "" {
		details += " audience=" + audience
	}
	logging.Audit(logging.AuditEvent{
		Action:  "organization_principal_token",
		Outcome: "success",
		Subject: p.Subject(),
		Target:  "dex",
		Details: details,
	})
	return token, nil
}

// verifyOwn holds a token muster obtained at Dex for p to the rules of one it
// receives (Authenticate): the principal's own token, signed by Dex, for its
// client. A token for an audience must also name that audience in aud.
func (r *Registry) verifyOwn(ctx context.Context, token string, p api.OrganizationPrincipal, audience string) error {
	_, verified, err := r.Authenticate(ctx, token)
	if err != nil {
		return fmt.Errorf("the token Dex issued: %w", err)
	}
	if verified.ClientID != p.ClientID {
		return fmt.Errorf("the token Dex issued names client %q", verified.ClientID)
	}
	if audience == "" {
		return nil
	}
	// Authenticate verified the signature: the claims can be read now.
	claims, err := oidc.ParseUnverifiedClaims(token)
	if err != nil {
		return fmt.Errorf("the token Dex issued: %w", err)
	}
	if !audienceNames(claims["aud"], audience) {
		return fmt.Errorf("the token Dex issued is not for audience %s: Dex did not grant audience:server:client_id:%s (is %s among that client's trustedPeers?)", audience, audience, p.ClientID)
	}
	return nil
}

// audienceNames reports whether an aud claim, a string or a list, names
// audience.
func audienceNames(aud any, audience string) bool {
	switch aud := aud.(type) {
	case string:
		return aud == audience
	case []any:
		for _, a := range aud {
			if s, _ := a.(string); s == audience {
				return true
			}
		}
	}
	return false
}

// tokenResponse is the part of Dex's token response muster reads.
type tokenResponse struct {
	IDToken          string `json:"id_token"`
	Error            string `json:"error"`
	ErrorDescription string `json:"error_description"`
}

// clientCredentials obtains the principal's own ID token at Dex with the
// client_credentials grant, authenticating with the client Secret read in
// muster's own namespace, for audience as well when one is given (Dex's
// cross-client scope). It returns the token and how long it lives.
func (r *Registry) clientCredentials(ctx context.Context, p api.OrganizationPrincipal, audience string) (string, time.Duration, error) {
	ref, ok := r.secrets[p.Namespace]
	if !ok {
		return "", 0, fmt.Errorf("organizationPrincipals %s names no clientSecret", p.Organization)
	}
	secrets := api.GetSecretCredentialsHandler()
	if secrets == nil {
		return "", 0, fmt.Errorf("muster reads no Secrets here (Kubernetes mode only)")
	}
	creds, err := secrets.LoadClientCredentialsForConfig(ctx, &api.ClientCredentialsSecretRef{
		Name:            ref.Name,
		Namespace:       p.MusterNamespace,
		ClientIDKey:     ref.ClientIDKey,
		ClientSecretKey: ref.ClientSecretKey,
	}, p.MusterNamespace)
	if err != nil {
		return "", 0, fmt.Errorf("read the client Secret %s/%s in muster's namespace: %w", p.MusterNamespace, ref.Name, err)
	}
	if creds.ClientID != p.ClientID {
		return "", 0, fmt.Errorf("the client Secret %s/%s holds client %q, not %q", p.MusterNamespace, ref.Name, creds.ClientID, p.ClientID)
	}

	endpoints, err := r.endpoints(ctx)
	if err != nil {
		return "", 0, err
	}
	ctx, cancel := context.WithTimeout(ctx, dexRequestTimeout)
	defer cancel()
	scope := "openid"
	if audience != "" {
		scope += " " + dex.AudienceScopePrefix + audience
	}
	form := url.Values{"grant_type": {"client_credentials"}, "scope": {scope}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoints.TokenEndpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return "", 0, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetBasicAuth(url.QueryEscape(creds.ClientID), url.QueryEscape(creds.ClientSecret))
	resp, err := r.httpClient.Do(req)
	if err != nil {
		return "", 0, fmt.Errorf("token endpoint of muster's Dex: %w", dexRequestError(err))
	}
	defer func() { _ = resp.Body.Close() }()
	if retryableDexStatus(resp.StatusCode) {
		return "", 0, fmt.Errorf("%w: token endpoint of muster's Dex: %s", api.ErrOrganizationPrincipalUnavailable, resp.Status)
	}
	var body tokenResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxDexResponseBytes)).Decode(&body); err != nil {
		return "", 0, fmt.Errorf("token endpoint of muster's Dex: %s: %w", resp.Status, dexRequestError(err))
	}
	if resp.StatusCode != http.StatusOK {
		return "", 0, fmt.Errorf("token endpoint of muster's Dex: %s: %s %s", resp.Status, body.Error, body.ErrorDescription)
	}
	if body.IDToken == "" {
		return "", 0, fmt.Errorf("token endpoint of muster's Dex returned no id_token")
	}
	exp, err := pkgoauth.Expiry(body.IDToken)
	if err != nil {
		return "", 0, fmt.Errorf("token endpoint of muster's Dex returned an id_token without exp: %w", err)
	}
	lifetime := exp.Sub(r.now())
	if lifetime <= 0 {
		return "", 0, fmt.Errorf("token endpoint of muster's Dex returned an expired id_token")
	}
	return body.IDToken, lifetime, nil
}
