package api

import (
	"context"
	"errors"
	"fmt"
	"testing"
)

// mustersOwnNamespace sees every server for a person and knows muster's own
// namespace for muster itself.
type mustersOwnNamespace struct{ seesEverything }

func (mustersOwnNamespace) MusterVisibility() ServerVisibility {
	return ServersOfNamespacesVisible("muster", []string{"muster"})
}

func TestCallerVisibilityOfMusterItself(t *testing.T) {
	t.Cleanup(func() { RegisterMCPServerVisibility(nil) })
	muster := WithMusterCaller(context.Background())
	if IsMusterCaller(context.Background()) || !IsMusterCaller(muster) {
		t.Fatal("WithMusterCaller does not mark the context")
	}
	sees := func(t *testing.T, view ServerVisibility, want map[string]bool) {
		t.Helper()
		for key, w := range want {
			if got := view.Sees(key); got != w {
				t.Errorf("Sees(%q) = %t, want %t", key, got, w)
			}
		}
	}

	t.Run("without a visibility handler muster sees every server, as everyone does", func(t *testing.T) {
		RegisterMCPServerVisibility(nil)
		sees(t, CallerVisibility(muster), map[string]bool{"beekeeper": true, "org-a/beekeeper": true})
	})
	t.Run("muster sees its own namespace and no other", func(t *testing.T) {
		RegisterMCPServerVisibility(mustersOwnNamespace{})
		sees(t, CallerVisibility(muster), map[string]bool{"beekeeper": true, "muster/beekeeper": true, "org-a/beekeeper": false})
		sees(t, CallerVisibility(context.Background()), map[string]bool{"org-a/beekeeper": true})
	})
	t.Run("a handler that can't tell fails closed", func(t *testing.T) {
		RegisterMCPServerVisibility(seesEverything{})
		view := CallerVisibility(muster)
		sees(t, view, map[string]bool{"beekeeper": false})
		if view.Reason == "" {
			t.Error("the view does not say why muster sees no server")
		}
	})
	t.Run("an organization principal's view wins", func(t *testing.T) {
		RegisterMCPServerVisibility(mustersOwnNamespace{})
		p := OrganizationPrincipal{Organization: "org-a", Namespace: "org-a", ClientID: "org-a-principal", Issuer: "https://dex.example.com", MusterNamespace: "muster"}
		sees(t, CallerVisibility(WithOrganizationPrincipal(muster, p)), map[string]bool{"org-a/beekeeper": true, "beekeeper": false})
	})
}

func TestNotVisible(t *testing.T) {
	if NotVisible(nil) != nil {
		t.Error("NotVisible(nil) is not nil")
	}
	cause := &CallerAuthenticationError{Message: "sign in again"}
	err := NotVisible(fmt.Errorf("tool not found: x_a_b. %w", cause))
	if err.Error() != "tool not found: x_a_b. sign in again" {
		t.Errorf("text changed: %q", err.Error())
	}
	if !errors.Is(err, ErrNotVisible) {
		t.Error("errors.Is(err, ErrNotVisible) = false")
	}
	var auth *CallerAuthenticationError
	if !errors.As(err, &auth) || auth != cause {
		t.Error("the cause is no longer in the chain")
	}
	if errors.Is(errors.New("tool not found: x_a_b"), ErrNotVisible) {
		t.Error("an unmarked error counts as not visible")
	}
}
