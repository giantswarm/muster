package config

import (
	"slices"
	"strings"
	"testing"
)

func TestNormalizeServerURL(t *testing.T) {
	tests := []struct {
		raw, want string
		fails     bool
	}{
		{raw: "https://pro.example.com/mcp", want: "https://pro.example.com/mcp"},
		{raw: "HTTPS://Pro.Example.COM/mcp", want: "https://pro.example.com/mcp"},
		{raw: "https://pro.example.com:443/mcp", want: "https://pro.example.com/mcp"},
		{raw: "http://127.0.0.1:80/mcp", want: "http://127.0.0.1/mcp"},
		{raw: "https://pro.example.com:8443/mcp", want: "https://pro.example.com:8443/mcp"},
		{raw: "http://pro.example.com:443/mcp", want: "http://pro.example.com:443/mcp"},
		{raw: "https://pro.example.com/mcp/", want: "https://pro.example.com/mcp"},
		{raw: "https://pro.example.com/", want: "https://pro.example.com"},
		{raw: "https://pro.example.com", want: "https://pro.example.com"},
		{raw: "https://pro.example.com/MCP", want: "https://pro.example.com/MCP"},
		{raw: "https://pro.example.com/a%2Fb", want: "https://pro.example.com/a%2Fb"},
		{raw: "https://[::1]:443/mcp", want: "https://[::1]/mcp"},
		{raw: "http://[::1]:8080/mcp", want: "http://[::1]:8080/mcp"},
		{raw: "https://pro.example.com/mcp?org=bumblebee", fails: true},
		{raw: "https://pro.example.com/mcp?", fails: true},
		{raw: "https://pro.example.com/mcp#tools", fails: true},
		{raw: "https://pro.example.com/mcp#", fails: true},
		{raw: "https://pro.example.com@attacker.example.com/mcp", fails: true},
		{raw: "https://user:pass@pro.example.com/mcp", fails: true},
		{raw: "ftp://pro.example.com/mcp", fails: true},
		{raw: "pro.example.com/mcp", fails: true},
		{raw: "/mcp", fails: true},
		{raw: "https:///mcp", fails: true},
		{raw: "https://:443/mcp", fails: true},
		{raw: "mailto:pro@example.com", fails: true},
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
		{Audience: "pro", URLs: []string{"https://pro.example.com/mcp/", "https://pro-eu.example.com/mcp"}},
		{Audience: "beekeeper", URLs: []string{"https://beekeeper.example.com/mcp"}},
	}
	tests := []struct {
		audience, url string
		listed        bool
	}{
		{audience: "pro", url: "https://pro.example.com/mcp", listed: true},
		{audience: "pro", url: "https://PRO.example.com:443/mcp/", listed: true},
		{audience: "pro", url: "https://pro-eu.example.com/mcp", listed: true},
		{audience: "beekeeper", url: "https://beekeeper.example.com/mcp", listed: true},
		{audience: "pro", url: "https://attacker.example.com/mcp"},
		{audience: "pro", url: "https://beekeeper.example.com/mcp"},
		{audience: "beekeeper", url: "https://pro.example.com/mcp"},
		{audience: "pro", url: "https://pro.example.com/mcp/other"},
		{audience: "pro", url: "https://pro.example.com"},
		{audience: "pro", url: "http://pro.example.com/mcp"},
		{audience: "pro", url: "https://pro.example.com:8443/mcp"},
		{audience: "pro", url: "https://pro.example.com/mcp?redirect=https://attacker.example.com"},
		{audience: "pro", url: "https://pro.example.com@attacker.example.com/mcp"},
		{audience: "pro", url: "https://pro.example.com.attacker.example.com/mcp"},
		{audience: "devctl", url: "https://pro.example.com/mcp"},
		{audience: "", url: "https://pro.example.com/mcp"},
	}
	for _, tt := range tests {
		if got := PrincipalAudienceListed(audiences, tt.audience, tt.url); got != tt.listed {
			t.Errorf("PrincipalAudienceListed(%q, %q) = %t, want %t", tt.audience, tt.url, got, tt.listed)
		}
	}
	if PrincipalAudienceListed(nil, "pro", "https://pro.example.com/mcp") {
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
			entry("pro", "https://pro.example.com/mcp"),
			entry("devctl", "https://devctl.example.com/mcp"),
			entry("beekeeper", "https://beekeeper.example.com/mcp", "https://beekeeper-eu.example.com/mcp"),
		}},
		"http on a loopback host":   {audiences: []PrincipalAudienceConfig{entry("beekeeper", "http://127.0.0.1:8080/mcp", "http://localhost/mcp", "http://[::1]:8080/mcp")}},
		"http on a cluster Service": {audiences: []PrincipalAudienceConfig{entry("agent-manager", "http://agent-manager.agent-platform.svc.cluster.local:8080/mcp", "http://agent-manager.agent-platform.svc:8080/mcp")}},
		"http on another host":      {audiences: []PrincipalAudienceConfig{entry("pro", "http://pro.pro.svc.example.com/mcp")}, want: "is not an https URL"},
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
			err := ValidatePrincipalAudiences(tt.audiences, ps, "muster", nil)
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

// Plain http is accepted for a Service's cluster DNS name in exactly its two
// forms, and for no host that only looks like one.
func TestValidatePrincipalAudienceURLClusterService(t *testing.T) {
	accepted := []string{
		"http://agent-manager.agent-platform.svc.cluster.local:8080/mcp",
		"http://agent-manager.agent-platform.svc:8080/mcp",
		"http://pro.pro.svc/mcp",
		"HTTP://Pro.Pro.SVC.Cluster.Local/mcp",
		"http://p1.org-a.svc.cluster.local/mcp",
	}
	for _, raw := range accepted {
		if err := validatePrincipalAudienceURL(raw, nil); err != nil {
			t.Errorf("validatePrincipalAudienceURL(%q) = %v, want nil", raw, err)
		}
	}
	refused := []string{
		"http://pro.svc/mcp",                       // no namespace
		"http://pro.svc.cluster.local/mcp",         // no namespace
		"http://pod.pro.pro.svc.cluster.local/mcp", // a name below the Service
		"http://pro.pro.svc.cluster.local./mcp",    // a trailing dot
		"http://pro.pro.svc.cluster.local.attacker.example.com/mcp",
		"http://pro.pro.svc.example.com/mcp",
		"http://pro.pro.svc.cluster.example/mcp", // another cluster domain
		"http://pro.pro/mcp",                     // the search path decides
		"http://pro/mcp",
		"http://1pro.pro.svc/mcp", // a Service name starts with a letter
		"http://pro_a.pro.svc/mcp",
		"http://pro.-pro.svc/mcp",
		"http://.pro.svc/mcp",
		"http://10.96.0.10/mcp", // a ClusterIP
		"http://svc/mcp",
	}
	for _, raw := range refused {
		err := validatePrincipalAudienceURL(raw, nil)
		if err == nil || !strings.Contains(err.Error(), "is not an https URL") {
			t.Errorf("validatePrincipalAudienceURL(%q) = %v, want the https refusal", raw, err)
		}
	}
}

// Plain http is accepted for a host of outbound.privateHosts, the
// installation's private destinations of organizations, and for no other.
func TestValidatePrincipalAudienceURLPrivateHost(t *testing.T) {
	privateHosts := []string{"tools.internal.example.com"}
	for _, raw := range []string{"http://Tools.Internal.Example.com:8080/mcp", "http://tools.internal.example.com./mcp"} {
		if err := validatePrincipalAudienceURL(raw, privateHosts); err != nil {
			t.Errorf("listed private host %q: %v, want nil", raw, err)
		}
	}
	if err := validatePrincipalAudienceURL("http://other.internal.example.com/mcp", privateHosts); err == nil {
		t.Error("unlisted host over plain http accepted")
	}
}

// The guard of organization destinations reaches over plain http exactly the
// Service hosts that validation accepts over plain http without
// outbound.privateHosts: each once, lower-case. https, loopback, a private
// host and a URL that does not validate are none of them.
func TestPrincipalAudienceServiceHosts(t *testing.T) {
	audiences := []PrincipalAudienceConfig{
		{Audience: "beekeeper", URLs: []string{
			"http://beekeeper.tools.svc.cluster.local:8080/mcp",
			"HTTP://BeeKeeper.Tools.SVC.Cluster.Local/other",
			"http://pro.pro.svc/mcp",
			"https://secure.tools.svc.cluster.local/mcp",
			"http://localhost:8080/mcp",
			"http://mcp.internal.example.com/mcp",
			"http://query.tools.svc/mcp?org=bumblebee",
			"http://pod.pro.pro.svc.cluster.local/mcp",
		}},
		{Audience: "pro", URLs: []string{"http://pro.pro.svc/mcp", "https://pro.example.com/mcp"}},
	}
	got := PrincipalAudienceServiceHosts(audiences)
	want := []string{"beekeeper.tools.svc.cluster.local", "pro.pro.svc"}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Errorf("PrincipalAudienceServiceHosts() = %v, want %v", got, want)
	}
	// Without outbound.privateHosts, validation takes plain http for a
	// loopback host or a Service only.
	loopback := []string{"localhost", "127.0.0.1", "::1"}
	for _, entry := range audiences {
		for _, raw := range entry.URLs {
			scheme, host, err := urlHost(raw)
			service := err == nil && scheme == "http" && !slices.Contains(loopback, host) && validatePrincipalAudienceURL(raw, nil) == nil
			if listed := slices.Contains(got, host); listed != service {
				t.Errorf("%q: host listed %t, want %t", raw, listed, service)
			}
		}
	}
	if got := PrincipalAudienceServiceHosts(nil); len(got) != 0 {
		t.Errorf("PrincipalAudienceServiceHosts(nil) = %v, want none", got)
	}
}
