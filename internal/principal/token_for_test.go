package principal

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/giantswarm/mcp-oauth/providers/oidc"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/config"
	pkgoauth "github.com/giantswarm/muster/v5/pkg/oauth"
)

// beekeeperURL is the one URL the platform lists for audience beekeeper.
const beekeeperURL = "https://beekeeper.example.com/mcp"

// tokenForRegistry is bumblebee's registry against dex, with its Secret
// readable, its client registered, and beekeeperURL listed for beekeeper.
func tokenForRegistry(t *testing.T, dex *fakeDex, c *clock) *Registry {
	t.Helper()
	dex.setClient("bumblebee-principal", "s3cret")
	useSecrets(t, &fakeSecrets{secrets: map[string]api.ClientCredentials{
		"muster/bumblebee-principal": {ClientID: "bumblebee-principal", ClientSecret: "s3cret"},
	}})
	r := actingRegistry(t, dex, c, bumblebee())
	r.audiences = []config.PrincipalAudienceConfig{{Audience: "beekeeper", URLs: []string{beekeeperURL}}}
	return r
}

func TestTokenForObtainsThePrincipalsTokenForTheAudience(t *testing.T) {
	dex := newFakeDex(t)
	dex.trust("beekeeper", "bumblebee-principal")
	c := &clock{now: time.Now()}
	r := tokenForRegistry(t, dex, c)

	token, err := r.TokenFor(context.Background(), "org-bumblebee", "beekeeper", beekeeperURL)
	if err != nil {
		t.Fatalf("TokenFor: %v", err)
	}
	claims, err := oidc.ParseUnverifiedClaims(token)
	if err != nil {
		t.Fatal(err)
	}
	aud, _ := claims["aud"].([]any)
	if len(aud) != 2 || aud[0] != "beekeeper" || aud[1] != "bumblebee-principal" || claims["azp"] != "bumblebee-principal" || claims["sub"] != pkgoauth.DexClientSubject("bumblebee-principal") {
		t.Fatalf("claims = %v, want aud [beekeeper bumblebee-principal], azp and sub the client", claims)
	}
	if got := dex.requestedScopes(); len(got) != 1 || got[0] != "openid audience:server:client_id:beekeeper" {
		t.Fatalf("scopes = %q", got)
	}

	// Held per audience, apart from ActAs's own token, and renewed as it is.
	if again, err := r.TokenFor(context.Background(), "org-bumblebee", "beekeeper", beekeeperURL); err != nil || again != token {
		t.Fatalf("second TokenFor = %v, a new token: %t", err, again != token)
	}
	if _, err := r.ActAs(context.Background(), "org-bumblebee"); err != nil {
		t.Fatalf("ActAs: %v", err)
	}
	if got := dex.requestedScopes(); len(got) != 2 || got[1] != "openid" {
		t.Fatalf("scopes = %q: ActAs uses the principal's own token", got)
	}
	c.advance(26 * time.Minute)
	if _, err := r.TokenFor(context.Background(), "org-bumblebee", "beekeeper", beekeeperURL); err != nil {
		t.Fatalf("TokenFor after 26m: %v", err)
	}
	if got := dex.tokenRequests.Load(); got != 3 {
		t.Fatalf("token requests = %d, want 3: renewed 5 minutes before it expires", got)
	}
}

func TestTokenForFails(t *testing.T) {
	tests := map[string]struct {
		namespace, audience string
		trusted, drop       bool
		swap                string
		want                string
	}{
		"an organization without a principal": {namespace: "org-other", audience: "beekeeper", trusted: true, want: "no organization principal is configured for namespace org-other"},
		"a second scope in the audience":      {namespace: "org-bumblebee", audience: "beekeeper groups", trusted: true, want: `audience "beekeeper groups" is no Dex client ID`},
		"a server that does not trust it":     {namespace: "org-bumblebee", audience: "beekeeper", want: "invalid_scope"},
		"a token Dex issued for the client alone": {namespace: "org-bumblebee", audience: "beekeeper", trusted: true, drop: true,
			want: "the token Dex issued is not for audience beekeeper"},
		"a token Dex issued for another audience": {namespace: "org-bumblebee", audience: "beekeeper", trusted: true, swap: "pro",
			want: "the token Dex issued is not for audience beekeeper"},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			dex := newFakeDex(t)
			if tt.trusted {
				dex.trust("beekeeper", "bumblebee-principal")
			}
			dex.dropAudience, dex.swapAudience = tt.drop, tt.swap
			r := tokenForRegistry(t, dex, &clock{now: time.Now()})
			token, err := r.TokenFor(context.Background(), tt.namespace, tt.audience, beekeeperURL)
			if err == nil || !strings.Contains(err.Error(), tt.want) || token != "" {
				t.Fatalf("TokenFor = %q, %v; want it to fail with %q", token, err, tt.want)
			}
		})
	}
}

// TestTokenForRefusesAnUnlistedAudienceOrURL: whoever writes MCPServers in an
// organization's namespace chooses principalAudience and the URL; the
// platform's list decides where the token may go. Off the list, Dex is not
// asked, even for an audience whose client trusts the principal.
func TestTokenForRefusesAnUnlistedAudienceOrURL(t *testing.T) {
	tests := map[string]struct{ audience, url, want string }{
		"an unlisted audience": {audience: "pro", url: beekeeperURL,
			want: `principalAudience "pro" may not be sent to https://beekeeper.example.com/mcp: not in aggregator.oauth.server.principalAudiences`},
		"a listed audience to another URL": {audience: "beekeeper", url: "https://attacker.example.com/mcp",
			want: `principalAudience "beekeeper" may not be sent to https://attacker.example.com/mcp: not in aggregator.oauth.server.principalAudiences`},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			dex := newFakeDex(t)
			dex.trust("beekeeper", "bumblebee-principal")
			dex.trust("pro", "bumblebee-principal")
			r := tokenForRegistry(t, dex, &clock{now: time.Now()})

			token, err := r.TokenFor(context.Background(), "org-bumblebee", tt.audience, tt.url)
			if err == nil || !errors.Is(err, api.ErrPrincipalAudienceNotAllowed) || !strings.Contains(err.Error(), tt.want) || token != "" {
				t.Fatalf("TokenFor = %q, %v; want it refused with %q", token, err, tt.want)
			}
			if got := dex.tokenRequests.Load(); got != 0 {
				t.Fatalf("token requests = %d, want 0: Dex is not asked for an unlisted pair", got)
			}
			if err := r.AudienceRefusal(tt.audience, tt.url); err == nil || err.Error() != tt.want {
				t.Fatalf("AudienceRefusal = %v, want %q", err, tt.want)
			}
		})
	}

	// The listed pair, its URL written differently, is served.
	dex := newFakeDex(t)
	dex.trust("beekeeper", "bumblebee-principal")
	r := tokenForRegistry(t, dex, &clock{now: time.Now()})
	if _, err := r.TokenFor(context.Background(), "org-bumblebee", "beekeeper", "HTTPS://Beekeeper.example.com:443/mcp/"); err != nil {
		t.Fatalf("TokenFor of the listed pair: %v", err)
	}
	if got := dex.tokenRequests.Load(); got != 1 {
		t.Fatalf("token requests = %d, want 1", got)
	}
}

// TestTokenForDexFailures: TokenFor classifies Dex's failures as ActAs does.
// An outage (5xx, 429) is ErrOrganizationPrincipalUnavailable, to retry; a
// Dex muster cannot use until its configuration changes (a missing endpoint,
// keys at a restricted address) is ErrOrganizationPrincipalConfiguration, not
// to retry.
func TestTokenForDexFailures(t *testing.T) {
	const discovery = "/.well-known/openid-configuration"
	for _, tc := range []struct {
		name         string
		path         string
		status       int
		want, wantNo error
	}{
		{"token endpoint outage", "/token", http.StatusBadGateway, api.ErrOrganizationPrincipalUnavailable, api.ErrOrganizationPrincipalConfiguration},
		{"token endpoint rate limited", "/token", http.StatusTooManyRequests, api.ErrOrganizationPrincipalUnavailable, api.ErrOrganizationPrincipalConfiguration},
		{"discovery outage", discovery, http.StatusServiceUnavailable, api.ErrOrganizationPrincipalUnavailable, api.ErrOrganizationPrincipalConfiguration},
		{"missing discovery", discovery, http.StatusNotFound, api.ErrOrganizationPrincipalConfiguration, api.ErrOrganizationPrincipalUnavailable},
		{"missing keys", "/keys", http.StatusNotFound, api.ErrOrganizationPrincipalConfiguration, api.ErrOrganizationPrincipalUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dex := newFakeDexWithEndpointStatus(t, tc.path, tc.status)
			dex.trust("beekeeper", "bumblebee-principal")
			r := tokenForRegistry(t, dex, &clock{now: time.Now()})
			_, err := r.TokenFor(t.Context(), "org-bumblebee", "beekeeper", beekeeperURL)
			if !errors.Is(err, tc.want) || errors.Is(err, tc.wantNo) {
				t.Fatalf("err = %v, want %v and not %v", err, tc.want, tc.wantNo)
			}
		})
	}
	t.Run("keys at a restricted address", func(t *testing.T) {
		dex := newFakeDex(t)
		dex.trust("beekeeper", "bumblebee-principal")
		r := tokenForRegistry(t, dex, &clock{now: time.Now()})
		opts := dex.options(bumblebee())
		opts.Dex.AllowPrivateIPJWKS = false //nolint:staticcheck // SA1019: the default policy refuses the loopback test issuer
		restricted, err := New(opts)
		if err != nil {
			t.Fatal(err)
		}
		restricted.audiences = r.audiences
		_, err = restricted.TokenFor(t.Context(), "org-bumblebee", "beekeeper", beekeeperURL)
		if !errors.Is(err, oidc.ErrRestrictedAddress) || !errors.Is(err, api.ErrOrganizationPrincipalConfiguration) || errors.Is(err, api.ErrOrganizationPrincipalUnavailable) {
			t.Fatalf("err = %v, want a configuration refusal of the restricted address", err)
		}
	})
}
