package principal

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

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

func TestAuthenticateReportsDexUnavailable(t *testing.T) {
	dex := newFakeDex(t)
	r := dex.registry(t, bumblebee())
	dex.mu.Lock()
	dex.down = true
	dex.mu.Unlock()
	_, _, err := r.Authenticate(context.Background(), dex.ownToken("bumblebee-principal"))
	if !errors.Is(err, api.ErrOrganizationPrincipalUnavailable) {
		t.Fatalf("err = %v, want ErrOrganizationPrincipalUnavailable", err)
	}
}

func TestNewRefusesAToolsetThatDoesNotParse(t *testing.T) {
	p := bumblebee()
	p.Toolset = []string{"everything"}
	if _, err := New(Options{Principals: []config.OrganizationPrincipalConfig{p}, Issuer: "https://dex.example.com"}); err == nil || !strings.Contains(err.Error(), "malformed") {
		t.Fatalf("err = %v, want the selector refused", err)
	}
	if _, err := New(Options{}); err == nil {
		t.Fatal("New without an issuer succeeded")
	}
}

func TestPrincipalOf(t *testing.T) {
	r, err := New(Options{Principals: []config.OrganizationPrincipalConfig{bumblebee()}, Issuer: "https://dex.example.com/"})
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
