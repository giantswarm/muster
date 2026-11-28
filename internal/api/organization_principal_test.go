package api

import (
	"context"
	"errors"
	"fmt"
	"testing"
)

type seesEverything struct{}

func (seesEverything) CallerVisibility(context.Context) ServerVisibility { return AllServersVisible() }
func (seesEverything) LoginAudience() string                             { return "" }

func TestOrganizationPrincipal(t *testing.T) {
	p := OrganizationPrincipal{Organization: "bumblebee", Namespace: "org-bumblebee", ClientID: "bumblebee-principal", Issuer: "https://dex.example.com", MusterNamespace: "muster"}

	if got := p.Subject(); got != "client:bumblebee-principal" {
		t.Errorf("Subject = %q", got)
	}
	session := p.SessionID()
	if !IsOrganizationPrincipalSession(session) || IsForwardedSession(session) || IsActorSession(session) {
		t.Errorf("SessionID %q is not marked as a principal's", session)
	}
	other := p
	other.ClientID = "other"
	if other.SessionID() == session {
		t.Error("two principals share a session")
	}
	if IsOrganizationPrincipalSession("ext-0123") {
		t.Error("a forwarded session counts as a principal's")
	}

	// Its own namespace, and no other, whatever the registered handler sees.
	RegisterMCPServerVisibility(seesEverything{})
	t.Cleanup(func() { RegisterMCPServerVisibility(nil) })
	if !CallerVisibility(context.Background()).Sees("beekeeper") {
		t.Fatal("test setup: a person sees every server")
	}
	ctx := WithOrganizationPrincipal(context.Background(), p)
	view := CallerVisibility(ctx)
	for key, want := range map[string]bool{"org-bumblebee/beekeeper": true, "beekeeper": false, "org-other/beekeeper": false} {
		if got := view.Sees(key); got != want {
			t.Errorf("Sees(%q) = %t, want %t", key, got, want)
		}
	}
	if got, ok := OrganizationPrincipalFromContext(ctx); !ok || got.ClientID != p.ClientID {
		t.Errorf("OrganizationPrincipalFromContext = %+v, %t", got, ok)
	}
	if _, ok := OrganizationPrincipalFromContext(context.Background()); ok {
		t.Error("a request without a principal has one")
	}
}

func TestOrganizationPrincipalRefusal(t *testing.T) {
	err := error(&OrganizationPrincipalRefusal{ClientID: "ci-bot", Reason: "no principal"})
	if err.Error() != "no principal" {
		t.Errorf("Error = %q", err.Error())
	}
}

func TestOrganizationPrincipalCallRefusal(t *testing.T) {
	err := fmt.Errorf("step 2: %w", &OrganizationPrincipalCallRefusal{Tool: "core_auth_login", Reason: "needs a person", Kind: OrganizationPrincipalCallNeedsPerson})
	var refusal *OrganizationPrincipalCallRefusal
	if !errors.As(err, &refusal) || refusal.Kind != "needs-person" || refusal.Tool != "core_auth_login" {
		t.Fatalf("errors.As = %+v", refusal)
	}
	if refusal.Error() != "needs a person" {
		t.Errorf("Error = %q", refusal.Error())
	}
	if OrganizationPrincipalCallOutsideToolset != "outside-toolset" {
		t.Errorf("OrganizationPrincipalCallOutsideToolset = %q", OrganizationPrincipalCallOutsideToolset)
	}
}
