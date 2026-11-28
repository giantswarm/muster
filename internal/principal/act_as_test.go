package principal

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/config"
)

// clock is a settable clock for the registry's renewals.
type clock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *clock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func actingRegistry(t *testing.T, dex *fakeDex, c *clock, principals ...config.OrganizationPrincipalConfig) *Registry {
	t.Helper()
	opts := dex.options(principals...)
	opts.Now = c.Now
	r, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestActAsObtainsTheTokenAtDexAndKeepsIt(t *testing.T) {
	dex := newFakeDex(t)
	dex.setClient("bumblebee-principal", "s3cret")
	secrets := &fakeSecrets{secrets: map[string]api.ClientCredentials{
		"muster/bumblebee-principal": {ClientID: "bumblebee-principal", ClientSecret: "s3cret"},
	}}
	useSecrets(t, secrets)
	c := &clock{now: time.Now()}
	r := actingRegistry(t, dex, c, bumblebee())

	ctx, err := r.ActAs(context.Background(), "org-bumblebee")
	if err != nil {
		t.Fatalf("ActAs: %v", err)
	}
	p, ok := api.OrganizationPrincipalFromContext(ctx)
	if !ok || p.Subject() != "client:bumblebee-principal" || api.GetSubjectFromContext(ctx) != p.Subject() || api.GetSessionIDFromContext(ctx) != p.SessionID() {
		t.Fatalf("ActAs context is not the principal's: %+v, %t", p, ok)
	}
	if _, err := r.ActAs(context.Background(), "org-bumblebee"); err != nil {
		t.Fatalf("second ActAs: %v", err)
	}
	if got := dex.tokenRequests.Load(); got != 1 {
		t.Fatalf("token requests = %d, want 1: a held token is reused", got)
	}

	// 30-minute tokens are renewed 5 minutes before they expire, at Dex,
	// with the Secret read again.
	c.advance(26 * time.Minute)
	if _, err := r.ActAs(context.Background(), "org-bumblebee"); err != nil {
		t.Fatalf("ActAs after 26m: %v", err)
	}
	if got := dex.tokenRequests.Load(); got != 2 {
		t.Fatalf("token requests = %d, want 2: a token due for renewal is replaced", got)
	}
	if secrets.reads != 2 {
		t.Fatalf("Secret reads = %d, want 2", secrets.reads)
	}
}

func TestActAsRenewsAShortTokenAtHalfItsLifetime(t *testing.T) {
	dex := newFakeDex(t)
	dex.setClient("bumblebee-principal", "s3cret")
	dex.lifetime = 4 * time.Minute
	useSecrets(t, &fakeSecrets{secrets: map[string]api.ClientCredentials{
		"muster/bumblebee-principal": {ClientID: "bumblebee-principal", ClientSecret: "s3cret"},
	}})
	c := &clock{now: time.Now()}
	r := actingRegistry(t, dex, c, bumblebee())
	for _, step := range []time.Duration{0, time.Minute, 90 * time.Second} {
		c.advance(step)
		if _, err := r.ActAs(context.Background(), "org-bumblebee"); err != nil {
			t.Fatalf("ActAs: %v", err)
		}
	}
	if got := dex.tokenRequests.Load(); got != 2 {
		t.Fatalf("token requests = %d, want 2: renewed once, past 2 of 4 minutes", got)
	}
}

func TestActAsTokenEndpointUnavailable(t *testing.T) {
	dex := newFakeDexWithEndpointStatus(t, "/token", http.StatusBadGateway)
	p := bumblebee()
	useSecrets(t, &fakeSecrets{secrets: map[string]api.ClientCredentials{
		"muster/" + p.ClientSecret.Name: {ClientID: p.ClientID, ClientSecret: "test-secret"},
	}})
	r := dex.registry(t, p)
	_, err := r.ActAs(t.Context(), p.Namespace)
	if !errors.Is(err, api.ErrOrganizationPrincipalUnavailable) {
		t.Fatalf("err = %v, want ErrOrganizationPrincipalUnavailable", err)
	}
}

func TestActAsFails(t *testing.T) {
	withoutSecret := bumblebee()
	withoutSecret.ClientSecret = nil
	tests := map[string]struct {
		principal config.OrganizationPrincipalConfig
		namespace string
		secrets   map[string]api.ClientCredentials
		noReader  bool
		want      string
	}{
		"an organization without a principal": {principal: bumblebee(), namespace: "org-other", want: "no organization principal is configured for namespace org-other"},
		"no clientSecret":                     {principal: withoutSecret, namespace: "org-bumblebee", want: "names no clientSecret"},
		"no Secret reader":                    {principal: bumblebee(), namespace: "org-bumblebee", noReader: true, want: "reads no Secrets"},
		"a Secret muster may not read":        {principal: bumblebee(), namespace: "org-bumblebee", secrets: map[string]api.ClientCredentials{}, want: "read the client Secret muster/bumblebee-principal in muster's namespace"},
		"a Secret in the organization's namespace": {principal: bumblebee(), namespace: "org-bumblebee", secrets: map[string]api.ClientCredentials{
			"org-bumblebee/bumblebee-principal": {ClientID: "bumblebee-principal", ClientSecret: "s3cret"},
		}, want: "read the client Secret muster/bumblebee-principal in muster's namespace"},
		"a Secret of another client": {principal: bumblebee(), namespace: "org-bumblebee", secrets: map[string]api.ClientCredentials{
			"muster/bumblebee-principal": {ClientID: "ci-bot", ClientSecret: "s3cret"},
		}, want: `holds client "ci-bot"`},
		"a secret Dex refuses": {principal: bumblebee(), namespace: "org-bumblebee", secrets: map[string]api.ClientCredentials{
			"muster/bumblebee-principal": {ClientID: "bumblebee-principal", ClientSecret: "wrong"},
		}, want: "invalid_client"},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			dex := newFakeDex(t)
			dex.setClient("bumblebee-principal", "s3cret")
			var reader api.SecretCredentialsHandler
			if !tt.noReader {
				reader = &fakeSecrets{secrets: tt.secrets}
			}
			useSecrets(t, reader)
			r := actingRegistry(t, dex, &clock{now: time.Now()}, tt.principal)
			_, err := r.ActAs(context.Background(), tt.namespace)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("err = %v, want it to contain %q", err, tt.want)
			}
		})
	}
}
