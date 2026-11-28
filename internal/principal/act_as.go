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

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/pkg/logging"
	pkgoauth "github.com/giantswarm/muster/v5/pkg/oauth"
)

// renewBefore is how long before its expiry a held token is replaced. A token
// that lives less than twice as long is replaced at half its lifetime.
const renewBefore = 5 * time.Minute

// heldToken is the token muster acts as one principal with, and the lock
// that lets one caller at a time obtain a new one.
type heldToken struct {
	mu      sync.Mutex
	token   string
	renewAt time.Time
}

// ActAs implements api.OrganizationPrincipalHandler.
func (r *Registry) ActAs(ctx context.Context, namespace string) (context.Context, error) {
	p, ok := r.byNamespace[namespace]
	if !ok {
		return ctx, fmt.Errorf("no organization principal is configured for namespace %s", namespace)
	}
	token, err := r.token(ctx, p)
	if err != nil {
		return ctx, fmt.Errorf("act as the principal of organization %s: %w", p.Organization, err)
	}
	// The token muster obtained is held to the rules of one it received.
	asPrincipal, verified, err := r.Authenticate(ctx, token)
	if err != nil {
		return ctx, fmt.Errorf("act as the principal of organization %s: Dex's token: %w", p.Organization, err)
	}
	if verified.ClientID != p.ClientID {
		return ctx, fmt.Errorf("act as the principal of organization %s: Dex's token names client %q", p.Organization, verified.ClientID)
	}
	return asPrincipal, nil
}

// token returns the principal's held token, obtaining a new one at Dex when
// none is held or the held one is due for renewal.
func (r *Registry) token(ctx context.Context, p api.OrganizationPrincipal) (string, error) {
	r.tokensMu.Lock()
	held, ok := r.tokens[p.ClientID]
	if !ok {
		held = &heldToken{}
		r.tokens[p.ClientID] = held
	}
	r.tokensMu.Unlock()

	held.mu.Lock()
	defer held.mu.Unlock()
	if held.token != "" && r.now().Before(held.renewAt) {
		return held.token, nil
	}
	token, lifetime, err := r.clientCredentials(ctx, p)
	if err != nil {
		return "", err
	}
	before := renewBefore
	if lifetime < 2*renewBefore {
		before = lifetime / 2
	}
	held.token, held.renewAt = token, r.now().Add(lifetime-before)
	logging.Audit(logging.AuditEvent{
		Action:  "organization_principal_token",
		Outcome: "success",
		Subject: p.Subject(),
		Target:  "dex",
		Details: fmt.Sprintf("organization=%s namespace=%s expires_in=%s", p.Organization, p.Namespace, lifetime.Round(time.Second)),
	})
	return token, nil
}

// tokenResponse is the part of Dex's token response muster reads.
type tokenResponse struct {
	IDToken          string `json:"id_token"`
	Error            string `json:"error"`
	ErrorDescription string `json:"error_description"`
}

// clientCredentials obtains the principal's own ID token at Dex with the
// client_credentials grant, authenticating with the client Secret read in
// muster's own namespace. It returns the token and how long it lives.
func (r *Registry) clientCredentials(ctx context.Context, p api.OrganizationPrincipal) (string, time.Duration, error) {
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
	form := url.Values{"grant_type": {"client_credentials"}, "scope": {"openid"}}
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
