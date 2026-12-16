package config

import (
	"strings"
	"testing"
)

func TestProviderAppServerURLListed(t *testing.T) {
	apps := []ProviderAppConfig{
		{Name: "my-workspaces-app", Issuer: "https://github.com/apps/my-workspaces-app", ServerURLs: []string{"https://beekeeper.example.com/mcp/", "https://pro.example.com/mcp"}},
		{Name: "gitlab", Issuer: "https://gitlab.example.com"},
	}
	tests := []struct {
		app, url string
		listed   bool
	}{
		{app: "my-workspaces-app", url: "https://beekeeper.example.com/mcp", listed: true},
		{app: "my-workspaces-app", url: "https://BEEKEEPER.example.com:443/mcp/", listed: true},
		{app: "my-workspaces-app", url: "https://pro.example.com/mcp", listed: true},
		{app: "my-workspaces-app", url: "https://attacker.example.com/mcp"},
		{app: "my-workspaces-app", url: "https://beekeeper.example.com/mcp/other"},
		{app: "my-workspaces-app", url: "http://beekeeper.example.com/mcp"},
		{app: "my-workspaces-app", url: "https://beekeeper.example.com/mcp?redirect=https://attacker.example.com"},
		{app: "my-workspaces-app", url: "https://beekeeper.example.com@attacker.example.com/mcp"},
		{app: "gitlab", url: "https://beekeeper.example.com/mcp"},
		{app: "github", url: "https://beekeeper.example.com/mcp"},
		{app: "", url: "https://beekeeper.example.com/mcp"},
	}
	for _, tt := range tests {
		if got := ProviderAppServerURLListed(apps, tt.app, tt.url); got != tt.listed {
			t.Errorf("ProviderAppServerURLListed(%q, %q) = %t, want %t", tt.app, tt.url, got, tt.listed)
		}
	}
	if ProviderAppServerURLListed(nil, "my-workspaces-app", "https://beekeeper.example.com/mcp") {
		t.Error("no Apps list nothing")
	}
}

func TestValidateProviderAppServerURLs(t *testing.T) {
	app := func(urls ...string) []ProviderAppConfig {
		return []ProviderAppConfig{{Name: "my-workspaces-app", Issuer: "https://github.com/apps/my-workspaces-app", ServerURLs: urls}}
	}
	tests := map[string]struct {
		apps         []ProviderAppConfig
		privateHosts []string
		want         string
	}{
		"no Apps":                   {},
		"no serverURLs":             {apps: app()},
		"https":                     {apps: app("https://beekeeper.example.com/mcp", "https://pro.example.com/mcp")},
		"http on a loopback host":   {apps: app("http://127.0.0.1:8080/mcp", "http://localhost/mcp")},
		"http on a cluster Service": {apps: app("http://beekeeper.org-bumblebee.svc.cluster.local:8080/mcp")},
		"http on a private host":    {apps: app("http://beekeeper.internal/mcp"), privateHosts: []string{"beekeeper.internal"}},
		"http elsewhere":            {apps: app("http://beekeeper.example.com/mcp"), want: "providerApps my-workspaces-app: serverURLs: \"http://beekeeper.example.com/mcp\" is not an https URL"},
		"a query":                   {apps: app("https://beekeeper.example.com/mcp?org=bumblebee"), want: "has a query or a fragment"},
		"user info":                 {apps: app("https://beekeeper.example.com@attacker.example.com/mcp"), want: "has user info"},
		"a relative URL":            {apps: app("beekeeper.example.com/mcp"), want: "is not an absolute http(s) URL"},
		"a URL twice, normally":     {apps: app("https://beekeeper.example.com/mcp", "https://BEEKEEPER.example.com:443/mcp/"), want: "is listed twice"},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			err := ValidateProviderAppServerURLs(tt.apps, tt.privateHosts)
			if tt.want == "" {
				if err != nil {
					t.Fatalf("ValidateProviderAppServerURLs: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("ValidateProviderAppServerURLs = %v, want an error containing %q", err, tt.want)
			}
		})
	}
}
