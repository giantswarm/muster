package principal

import (
	"context"
	"crypto/x509"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/giantswarm/mcp-oauth/providers/oidc"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/config"
	"github.com/giantswarm/muster/v5/internal/toolset"
	pkgoauth "github.com/giantswarm/muster/v5/pkg/oauth"
)

func TestAuthenticateAcceptsThePrincipalsOwnToken(t *testing.T) {
	dex := newFakeDex(t)
	r := dex.registry(t, bumblebee())

	ctx, p, err := r.Authenticate(context.Background(), dex.ownToken("bumblebee-principal"))
	if err != nil {
		t.Fatalf("Authenticate: %v", err)
	}
	if p.Organization != "bumblebee" || p.Namespace != "org-bumblebee" || p.Subject() != "client:bumblebee-principal" {
		t.Fatalf("principal = %+v", p)
	}
	if got := api.GetSubjectFromContext(ctx); got != "client:bumblebee-principal" {
		t.Errorf("subject = %q", got)
	}
	if got := api.GetSessionIDFromContext(ctx); got != p.SessionID() || !api.IsOrganizationPrincipalSession(got) {
		t.Errorf("session = %q, want the principal's %q", got, p.SessionID())
	}
	inCtx, ok := api.OrganizationPrincipalFromContext(ctx)
	if !ok || inCtx.ClientID != "bumblebee-principal" {
		t.Errorf("principal in the context = %+v, %t", inCtx, ok)
	}
	bound, present, err := toolset.BoundFromContext(ctx)
	if err != nil || !present || !slices.Equal(bound.Raw, bumblebee().Toolset) {
		t.Errorf("bound toolset = %v, %t, %v; want %v", bound.Raw, present, err, bumblebee().Toolset)
	}
	if view := api.CallerVisibility(ctx); view.Sees("beekeeper") || !view.Sees("org-bumblebee/beekeeper") || view.Sees("org-other/beekeeper") {
		t.Errorf("the principal sees outside its namespace or not its own")
	}
}

func TestAuthenticatePrincipalLoopbackIssuer(t *testing.T) {
	dex := newFakeDex(t)
	p := bumblebee()
	dex.setClient(p.ClientID, "test-secret")
	useSecrets(t, &fakeSecrets{secrets: map[string]api.ClientCredentials{
		"muster/" + p.ClientSecret.Name: {ClientID: p.ClientID, ClientSecret: "test-secret"},
	}})
	for _, tc := range []struct {
		name               string
		allowPrivateIPOIDC bool
	}{
		{name: "former setting permits loopback", allowPrivateIPOIDC: true},
		{name: "default policy refuses loopback"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := dex.options(p)
			opts.Dex = config.DexConfig{IssuerURL: dex.srv.URL, AllowPrivateIPOIDC: tc.allowPrivateIPOIDC} //nolint:staticcheck // SA1019: exercise the former setting on its own
			r, err := New(opts)
			require.NoError(t, err)
			_, principal, bearerErr := r.Authenticate(t.Context(), dex.ownToken(p.ClientID))
			ctx, grantErr := r.ActAs(t.Context(), p.Namespace)
			if tc.allowPrivateIPOIDC {
				require.NoError(t, bearerErr)
				require.NoError(t, grantErr)
				require.Equal(t, p.ClientID, principal.ClientID)
				require.Equal(t, principal.Subject(), api.GetSubjectFromContext(ctx))
				return
			}
			for _, err := range []error{bearerErr, grantErr} {
				require.ErrorIs(t, err, oidc.ErrRestrictedAddress)
				require.ErrorIs(t, err, api.ErrOrganizationPrincipalConfiguration)
				require.NotErrorIs(t, err, api.ErrOrganizationPrincipalUnavailable)
			}
		})
	}
}

func TestAuthenticateAcceptsACrossClientToken(t *testing.T) {
	dex := newFakeDex(t)
	r := dex.registry(t, bumblebee())
	token := dex.mint(t, map[string]any{
		"sub": pkgoauth.DexClientSubject("bumblebee-principal"),
		"aud": []string{"muster", "bumblebee-principal"},
		"azp": "bumblebee-principal",
	})
	if _, _, err := r.Authenticate(context.Background(), token); err != nil {
		t.Fatalf("Authenticate: %v", err)
	}
}

func TestAuthenticateLeavesOtherTokensToPeoplesAuthentication(t *testing.T) {
	dex := newFakeDex(t)
	r := dex.registry(t, bumblebee())
	tests := map[string]string{
		"opaque":             "muster-opaque-access-token",
		"another issuer":     dex.mint(t, map[string]any{"iss": "https://other.example.com", "sub": pkgoauth.DexClientSubject("bumblebee-principal"), "aud": "bumblebee-principal"}),
		"a person's of Dex":  dex.mint(t, map[string]any{"sub": "CgcxMjM0NTY3EgZnaXRodWI", "aud": "muster", "email": "jane@example.com"}),
		"a person forwarded": dex.mint(t, map[string]any{"sub": "CgcxMjM0NTY3EgZnaXRodWI", "aud": []string{"muster", "portal"}, "azp": "portal"}),
	}
	for name, token := range tests {
		t.Run(name, func(t *testing.T) {
			_, _, err := r.Authenticate(context.Background(), token)
			if !errors.Is(err, api.ErrNotOrganizationPrincipal) {
				t.Fatalf("err = %v, want ErrNotOrganizationPrincipal", err)
			}
		})
	}
}

func TestAuthenticateRefusesClientTokensThatAreNoPrincipals(t *testing.T) {
	dex := newFakeDex(t)
	r := dex.registry(t, bumblebee())
	tests := map[string]struct {
		token string
		want  string
	}{
		"a client no organization names": {
			token: dex.ownToken("ci-bot"),
			want:  `client "ci-bot" is none`,
		},
		"the principal's client for a person": {
			token: dex.mint(t, map[string]any{"sub": "CgcxMjM0NTY3EgZnaXRodWI", "aud": "bumblebee-principal", "email": "jane@example.com"}),
			want:  "not one it obtained for a person",
		},
		"another client's subject through the principal's client": {
			token: dex.mint(t, map[string]any{"sub": pkgoauth.DexClientSubject("ci-bot"), "aud": "bumblebee-principal"}),
			want:  "not one it obtained for a person",
		},
		"acting for someone": {
			token: dex.mint(t, map[string]any{"sub": pkgoauth.DexClientSubject("bumblebee-principal"), "aud": "bumblebee-principal", "act": map[string]any{"sub": "agent"}}),
			want:  "acts for nobody",
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			_, _, err := r.Authenticate(context.Background(), tt.token)
			var refusal *api.OrganizationPrincipalRefusal
			if !errors.As(err, &refusal) || !strings.Contains(refusal.Reason, tt.want) {
				t.Fatalf("err = %v, want a refusal containing %q", err, tt.want)
			}
		})
	}
}

func TestAuthenticateRejectsTokensThatDoNotVerify(t *testing.T) {
	dex := newFakeDex(t)
	r := dex.registry(t, bumblebee())
	other := newFakeDex(t)
	forged, err := other.sign(map[string]any{"iss": dex.srv.URL, "sub": pkgoauth.DexClientSubject("bumblebee-principal"), "aud": "bumblebee-principal"})
	if err != nil {
		t.Fatal(err)
	}
	tests := map[string]string{
		"expired":            dex.mint(t, map[string]any{"sub": pkgoauth.DexClientSubject("bumblebee-principal"), "aud": "bumblebee-principal", "iat": time.Now().Add(-2 * time.Hour).Unix(), "exp": time.Now().Add(-time.Hour).Unix()}),
		"another key":        forged,
		"not for the client": dex.mint(t, map[string]any{"sub": pkgoauth.DexClientSubject("bumblebee-principal"), "aud": []string{"muster", "portal"}, "azp": "bumblebee-principal"}),
	}
	for name, token := range tests {
		t.Run(name, func(t *testing.T) {
			_, _, err := r.Authenticate(context.Background(), token)
			var refusal *api.OrganizationPrincipalRefusal
			if err == nil || errors.Is(err, api.ErrNotOrganizationPrincipal) || errors.As(err, &refusal) || errors.Is(err, api.ErrOrganizationPrincipalUnavailable) {
				t.Fatalf("err = %v, want a verification error", err)
			}
		})
	}
}

func TestAuthenticatePrincipalDexFailures(t *testing.T) {
	const discovery = "/.well-known/openid-configuration"
	for _, tc := range []struct {
		name   string
		path   string
		status int
		want   error
	}{
		{"missing discovery", discovery, http.StatusNotFound, api.ErrOrganizationPrincipalConfiguration},
		{"discovery outage", discovery, http.StatusServiceUnavailable, api.ErrOrganizationPrincipalUnavailable},
		{"missing keys", "/keys", http.StatusNotFound, api.ErrOrganizationPrincipalConfiguration},
		{"keys outage", "/keys", http.StatusBadGateway, api.ErrOrganizationPrincipalUnavailable},
		{"keys rate limited", "/keys", http.StatusTooManyRequests, api.ErrOrganizationPrincipalUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dex := newFakeDexWithEndpointStatus(t, tc.path, tc.status)
			r := dex.registry(t, bumblebee())
			_, _, err := r.Authenticate(t.Context(), dex.ownToken(bumblebee().ClientID))
			require.ErrorIs(t, err, tc.want)
		})
	}
	t.Run("connection refused", func(t *testing.T) {
		dex := newFakeDex(t)
		r := dex.registry(t, bumblebee())
		dex.srv.Close()
		_, _, err := r.Authenticate(t.Context(), dex.ownToken(bumblebee().ClientID))
		require.ErrorIs(t, err, api.ErrOrganizationPrincipalUnavailable)
	})
	t.Run("untrusted certificate", func(t *testing.T) {
		dex := newFakeDex(t)
		opts := dex.options(bumblebee())
		opts.RootCAs = x509.NewCertPool()
		r, err := New(opts)
		require.NoError(t, err)
		_, _, err = r.Authenticate(t.Context(), dex.ownToken(bumblebee().ClientID))
		require.ErrorIs(t, err, api.ErrOrganizationPrincipalConfiguration)
	})
}

func TestNewRefusesAToolsetThatDoesNotParse(t *testing.T) {
	p := bumblebee()
	p.Toolset = []string{"everything"}
	if _, err := New(Options{Principals: []config.OrganizationPrincipalConfig{p}, Dex: config.DexConfig{IssuerURL: "https://dex.example.com"}}); err == nil || !strings.Contains(err.Error(), "malformed") {
		t.Fatalf("err = %v, want the selector refused", err)
	}
	if _, err := New(Options{}); err == nil {
		t.Fatal("New without an issuer succeeded")
	}
}

func TestPrincipalOf(t *testing.T) {
	r, err := New(Options{Principals: []config.OrganizationPrincipalConfig{bumblebee()}, Dex: config.DexConfig{IssuerURL: "https://dex.example.com/"}})
	if err != nil {
		t.Fatal(err)
	}
	p, ok := r.PrincipalOf("org-bumblebee")
	if !ok || p.ClientID != "bumblebee-principal" || p.Issuer != "https://dex.example.com" {
		t.Fatalf("PrincipalOf = %+v, %t", p, ok)
	}
	if _, ok := r.PrincipalOf("org-other"); ok {
		t.Fatal("PrincipalOf found a principal for an organization without one")
	}
}
