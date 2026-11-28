package principal

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/giantswarm/mcp-oauth/providers/oidc"

	"github.com/giantswarm/muster/v5/internal/api"
	pkgoauth "github.com/giantswarm/muster/v5/pkg/oauth"
)

// tokenForRegistry is bumblebee's registry against dex, with its Secret
// readable and its client registered.
func tokenForRegistry(t *testing.T, dex *fakeDex, c *clock) *Registry {
	t.Helper()
	dex.setClient("bumblebee-principal", "s3cret")
	useSecrets(t, &fakeSecrets{secrets: map[string]api.ClientCredentials{
		"muster/bumblebee-principal": {ClientID: "bumblebee-principal", ClientSecret: "s3cret"},
	}})
	return actingRegistry(t, dex, c, bumblebee())
}

func TestTokenForObtainsThePrincipalsTokenForTheAudience(t *testing.T) {
	dex := newFakeDex(t)
	dex.trust("beekeeper", "bumblebee-principal")
	c := &clock{now: time.Now()}
	r := tokenForRegistry(t, dex, c)

	token, err := r.TokenFor(context.Background(), "org-bumblebee", "beekeeper")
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
	if again, err := r.TokenFor(context.Background(), "org-bumblebee", "beekeeper"); err != nil || again != token {
		t.Fatalf("second TokenFor = %v, a new token: %t", err, again != token)
	}
	if _, err := r.ActAs(context.Background(), "org-bumblebee"); err != nil {
		t.Fatalf("ActAs: %v", err)
	}
	if got := dex.requestedScopes(); len(got) != 2 || got[1] != "openid" {
		t.Fatalf("scopes = %q: ActAs uses the principal's own token", got)
	}
	c.advance(26 * time.Minute)
	if _, err := r.TokenFor(context.Background(), "org-bumblebee", "beekeeper"); err != nil {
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
		want                string
	}{
		"an organization without a principal": {namespace: "org-other", audience: "beekeeper", trusted: true, want: "no organization principal is configured for namespace org-other"},
		"a second scope in the audience":      {namespace: "org-bumblebee", audience: "beekeeper groups", trusted: true, want: `audience "beekeeper groups" is no Dex client ID`},
		"a server that does not trust it":     {namespace: "org-bumblebee", audience: "beekeeper", want: "invalid_scope"},
		"a token Dex issued for the client alone": {namespace: "org-bumblebee", audience: "beekeeper", trusted: true, drop: true,
			want: "the token Dex issued is not for audience beekeeper"},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			dex := newFakeDex(t)
			if tt.trusted {
				dex.trust("beekeeper", "bumblebee-principal")
			}
			dex.dropAudience = tt.drop
			r := tokenForRegistry(t, dex, &clock{now: time.Now()})
			token, err := r.TokenFor(context.Background(), tt.namespace, tt.audience)
			if err == nil || !strings.Contains(err.Error(), tt.want) || token != "" {
				t.Fatalf("TokenFor = %q, %v; want it to fail with %q", token, err, tt.want)
			}
		})
	}
}
