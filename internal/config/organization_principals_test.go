package config

import (
	"slices"
	"strings"
	"testing"
)

func TestValidateOrganizationPrincipals(t *testing.T) {
	valid := func() OrganizationPrincipalConfig {
		return OrganizationPrincipalConfig{
			Organization: "bumblebee",
			Namespace:    "org-bumblebee",
			ClientID:     "bumblebee-principal",
			Toolset:      []string{"server:beekeeper"},
			ClientSecret: &OrganizationPrincipalSecretRef{Name: "bumblebee-principal"},
		}
	}
	tests := map[string]struct {
		principals []OrganizationPrincipalConfig
		provider   string
		issuer     string
		want       string
	}{
		"none":                     {},
		"one":                      {principals: []OrganizationPrincipalConfig{valid()}},
		"another provider":         {principals: []OrganizationPrincipalConfig{valid()}, provider: "google", want: `need the "dex" provider`},
		"no Dex issuer":            {principals: []OrganizationPrincipalConfig{valid()}, issuer: "-", want: "need dex.issuerUrl"},
		"organization not a label": {principals: []OrganizationPrincipalConfig{func() OrganizationPrincipalConfig { p := valid(); p.Organization = "Bumble_Bee"; return p }()}, want: "lower-case DNS label"},
		"namespace not a name":     {principals: []OrganizationPrincipalConfig{func() OrganizationPrincipalConfig { p := valid(); p.Namespace = ""; return p }()}, want: "must be a namespace name"},
		"no client":                {principals: []OrganizationPrincipalConfig{func() OrganizationPrincipalConfig { p := valid(); p.ClientID = ""; return p }()}, want: "clientId is required"},
		"muster's own client":      {principals: []OrganizationPrincipalConfig{func() OrganizationPrincipalConfig { p := valid(); p.ClientID = "muster"; return p }()}, want: "muster's own Dex client"},
		"no toolset":               {principals: []OrganizationPrincipalConfig{func() OrganizationPrincipalConfig { p := valid(); p.Toolset = nil; return p }()}, want: "toolset is required"},
		"secret without a name": {principals: []OrganizationPrincipalConfig{func() OrganizationPrincipalConfig {
			p := valid()
			p.ClientSecret = &OrganizationPrincipalSecretRef{}
			return p
		}()}, want: "clientSecret.name is required"},
		"organization twice": {principals: []OrganizationPrincipalConfig{valid(), func() OrganizationPrincipalConfig {
			p := valid()
			p.Namespace, p.ClientID = "org-other", "other"
			return p
		}()}, want: `organization "bumblebee" is bound twice`},
		"namespace twice": {principals: []OrganizationPrincipalConfig{valid(), func() OrganizationPrincipalConfig {
			p := valid()
			p.Organization, p.ClientID = "other", "other"
			return p
		}()}, want: "already the namespace of organization bumblebee"},
		"client twice": {principals: []OrganizationPrincipalConfig{valid(), func() OrganizationPrincipalConfig {
			p := valid()
			p.Organization, p.Namespace = "other", "org-other"
			return p
		}()}, want: "already the principal of organization bumblebee"},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			issuer := "https://dex.example.com"
			if tt.issuer == "-" {
				issuer = ""
			}
			err := ValidateOrganizationPrincipals(tt.principals, tt.provider, issuer, "muster")
			if tt.want == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("error = %v, want it to contain %q", err, tt.want)
			}
		})
	}
}

// TestOrganizationNamespaces: the namespaces muster serves for its
// organization principals are theirs besides muster's own, sorted, each once.
func TestOrganizationNamespaces(t *testing.T) {
	principals := []OrganizationPrincipalConfig{
		{Organization: "wasp", Namespace: "org-wasp"},
		{Organization: "muster", Namespace: "agent-platform"},
		{Organization: "bumblebee", Namespace: "org-bumblebee"},
		{Organization: "again", Namespace: "org-wasp"},
		{Organization: "unbound"},
	}
	got := OrganizationNamespaces(principals, "agent-platform")
	if want := []string{"org-bumblebee", "org-wasp"}; !slices.Equal(got, want) {
		t.Errorf("OrganizationNamespaces = %v, want %v", got, want)
	}
	if got := OrganizationNamespaces(nil, "agent-platform"); len(got) != 0 {
		t.Errorf("OrganizationNamespaces without principals = %v, want none", got)
	}
}
