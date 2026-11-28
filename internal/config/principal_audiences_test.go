package config

import (
	"strings"
	"testing"
)

func TestNormalizeServerURL(t *testing.T) {
	tests := []struct {
		raw, want string
		fails     bool
	}{
		{raw: "https://forge.example.com/mcp", want: "https://forge.example.com/mcp"},
		{raw: "HTTPS://Forge.Example.COM/mcp", want: "https://forge.example.com/mcp"},
		{raw: "https://forge.example.com:443/mcp", want: "https://forge.example.com/mcp"},
		{raw: "http://127.0.0.1:80/mcp", want: "http://127.0.0.1/mcp"},
		{raw: "https://forge.example.com:8443/mcp", want: "https://forge.example.com:8443/mcp"},
		{raw: "http://forge.example.com:443/mcp", want: "http://forge.example.com:443/mcp"},
		{raw: "https://forge.example.com/mcp/", want: "https://forge.example.com/mcp"},
		{raw: "https://forge.example.com/", want: "https://forge.example.com"},
		{raw: "https://forge.example.com", want: "https://forge.example.com"},
		{raw: "https://forge.example.com/MCP", want: "https://forge.example.com/MCP"},
		{raw: "https://forge.example.com/a%2Fb", want: "https://forge.example.com/a%2Fb"},
		{raw: "https://[::1]:443/mcp", want: "https://[::1]/mcp"},
		{raw: "http://[::1]:8080/mcp", want: "http://[::1]:8080/mcp"},
		{raw: "https://forge.example.com/mcp?org=bumblebee", fails: true},
		{raw: "https://forge.example.com/mcp?", fails: true},
		{raw: "https://forge.example.com/mcp#tools", fails: true},
		{raw: "https://forge.example.com/mcp#", fails: true},
		{raw: "https://forge.example.com@attacker.example.com/mcp", fails: true},
		{raw: "https://user:pass@forge.example.com/mcp", fails: true},
		{raw: "ftp://forge.example.com/mcp", fails: true},
		{raw: "forge.example.com/mcp", fails: true},
		{raw: "/mcp", fails: true},
		{raw: "https:///mcp", fails: true},
		{raw: "https://:443/mcp", fails: true},
		{raw: "mailto:forge@example.com", fails: true},
		{raw: "", fails: true},
	}
	for _, tt := range tests {
		t.Run(tt.raw, func(t *testing.T) {
			got, err := normalizeServerURL(tt.raw)
			if tt.fails {
				if err == nil {
					t.Fatalf("normalizeServerURL(%q) = %q, want an error", tt.raw, got)
				}
				return
			}
			if err != nil || got != tt.want {
				t.Fatalf("normalizeServerURL(%q) = %q, %v; want %q", tt.raw, got, err, tt.want)
			}
		})
	}
}

func TestPrincipalAudienceListed(t *testing.T) {
	audiences := []PrincipalAudienceConfig{
		{Audience: "forge-pro", URLs: []string{"https://forge.example.com/mcp/", "https://forge-eu.example.com/mcp"}},
		{Audience: "beekeeper", URLs: []string{"https://beekeeper.example.com/mcp"}},
	}
	tests := []struct {
		audience, url string
		listed        bool
	}{
		{audience: "forge-pro", url: "https://forge.example.com/mcp", listed: true},
		{audience: "forge-pro", url: "https://FORGE.example.com:443/mcp/", listed: true},
		{audience: "forge-pro", url: "https://forge-eu.example.com/mcp", listed: true},
		{audience: "beekeeper", url: "https://beekeeper.example.com/mcp", listed: true},
		{audience: "forge-pro", url: "https://attacker.example.com/mcp"},
		{audience: "forge-pro", url: "https://beekeeper.example.com/mcp"},
		{audience: "beekeeper", url: "https://forge.example.com/mcp"},
		{audience: "forge-pro", url: "https://forge.example.com/mcp/other"},
		{audience: "forge-pro", url: "https://forge.example.com"},
		{audience: "forge-pro", url: "http://forge.example.com/mcp"},
		{audience: "forge-pro", url: "https://forge.example.com:8443/mcp"},
		{audience: "forge-pro", url: "https://forge.example.com/mcp?redirect=https://attacker.example.com"},
		{audience: "forge-pro", url: "https://forge.example.com@attacker.example.com/mcp"},
		{audience: "forge-pro", url: "https://forge.example.com.attacker.example.com/mcp"},
		{audience: "forge-devctl", url: "https://forge.example.com/mcp"},
		{audience: "", url: "https://forge.example.com/mcp"},
	}
	for _, tt := range tests {
		if got := PrincipalAudienceListed(audiences, tt.audience, tt.url); got != tt.listed {
			t.Errorf("PrincipalAudienceListed(%q, %q) = %t, want %t", tt.audience, tt.url, got, tt.listed)
		}
	}
	if PrincipalAudienceListed(nil, "forge-pro", "https://forge.example.com/mcp") {
		t.Error("an empty list lists nothing")
	}
}

func TestValidatePrincipalAudiences(t *testing.T) {
	principals := []OrganizationPrincipalConfig{{Organization: "bumblebee", Namespace: "org-bumblebee", ClientID: "bumblebee-principal", Toolset: []string{"preset:none"}}}
	entry := func(audience string, urls ...string) PrincipalAudienceConfig {
		return PrincipalAudienceConfig{Audience: audience, URLs: urls}
	}
	tests := map[string]struct {
		audiences  []PrincipalAudienceConfig
		principals []OrganizationPrincipalConfig
		want       string
	}{
		"none": {},
		"three": {audiences: []PrincipalAudienceConfig{
			entry("forge-pro", "https://forge.example.com/mcp"),
			entry("forge-devctl", "https://forge.example.com/devctl/mcp"),
			entry("beekeeper", "https://beekeeper.example.com/mcp", "https://beekeeper-eu.example.com/mcp"),
		}},
		"http on a loopback host":   {audiences: []PrincipalAudienceConfig{entry("beekeeper", "http://127.0.0.1:8080/mcp", "http://localhost/mcp", "http://[::1]:8080/mcp")}},
		"without principals":        {audiences: []PrincipalAudienceConfig{entry("beekeeper", "https://beekeeper.example.com/mcp")}, principals: []OrganizationPrincipalConfig{}, want: "need organizationPrincipals"},
		"no audience":               {audiences: []PrincipalAudienceConfig{entry("", "https://beekeeper.example.com/mcp")}, want: "principalAudiences[0]: audience is required"},
		"an audience of two scopes": {audiences: []PrincipalAudienceConfig{entry("beekeeper openid", "https://beekeeper.example.com/mcp")}, want: "is no Dex client ID"},
		"an audience twice": {audiences: []PrincipalAudienceConfig{
			entry("beekeeper", "https://beekeeper.example.com/mcp"),
			entry("beekeeper", "https://beekeeper-eu.example.com/mcp"),
		}, want: "principalAudiences beekeeper: audience is listed twice"},
		"muster's own client":   {audiences: []PrincipalAudienceConfig{entry("muster", "https://muster.example.com/mcp")}, want: "muster's own Dex client"},
		"a principal's client":  {audiences: []PrincipalAudienceConfig{entry("bumblebee-principal", "https://beekeeper.example.com/mcp")}, want: "the client of the principal of organization bumblebee"},
		"no URL":                {audiences: []PrincipalAudienceConfig{entry("beekeeper")}, want: "principalAudiences beekeeper: urls is required"},
		"http elsewhere":        {audiences: []PrincipalAudienceConfig{entry("beekeeper", "http://beekeeper.example.com/mcp")}, want: "is not an https URL"},
		"a relative URL":        {audiences: []PrincipalAudienceConfig{entry("beekeeper", "beekeeper.example.com/mcp")}, want: "is not an absolute http(s) URL"},
		"a query":               {audiences: []PrincipalAudienceConfig{entry("beekeeper", "https://beekeeper.example.com/mcp?org=bumblebee")}, want: "has a query or a fragment"},
		"a fragment":            {audiences: []PrincipalAudienceConfig{entry("beekeeper", "https://beekeeper.example.com/mcp#x")}, want: "has a query or a fragment"},
		"user info":             {audiences: []PrincipalAudienceConfig{entry("beekeeper", "https://beekeeper.example.com@attacker.example.com/mcp")}, want: "has user info"},
		"a URL twice, normally": {audiences: []PrincipalAudienceConfig{entry("beekeeper", "https://beekeeper.example.com/mcp", "https://BEEKEEPER.example.com:443/mcp/")}, want: "is listed twice"},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			ps := principals
			if tt.principals != nil {
				ps = tt.principals
			}
			err := ValidatePrincipalAudiences(tt.audiences, ps, "muster")
			if tt.want == "" {
				if err != nil {
					t.Fatalf("ValidatePrincipalAudiences: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("ValidatePrincipalAudiences = %v, want %q", err, tt.want)
			}
		})
	}
}
