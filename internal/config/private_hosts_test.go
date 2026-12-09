package config

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

// loadOutbound reads the outbound section as muster does at start: the YAML
// of LoadConfig, then the validation of registerOutbound.
func loadOutbound(t *testing.T, raw string) (OutboundConfig, error) {
	t.Helper()
	var cfg MusterConfig
	if err := yaml.Unmarshal([]byte(raw), &cfg); err != nil {
		return OutboundConfig{}, err
	}
	return cfg.Outbound, cfg.Outbound.Validate()
}

// A plain hostname holds for every guarded namespace, an entry with
// namespaces for those namespaces only.
func TestPrivateHostsFromYAML(t *testing.T) {
	outbound, err := loadOutbound(t, `
outbound:
  privateHosts:
    - mcp.internal.example.com
    - host: pagerduty.tools.svc
      namespaces: [public-agents]
    - host: Kyverno.Tools.svc.
      namespaces: [public-agents, org-a]
    - 10.0.0.7
    - fd00::7
    - legacy_tools.corp.example
`)
	require.NoError(t, err)

	assert.Equal(t, []string{"mcp.internal.example.com", "10.0.0.7", "fd00::7", "legacy_tools.corp.example"}, outbound.PlainPrivateHosts())
	assert.Equal(t, map[string][]string{
		"public-agents": {"pagerduty.tools.svc", "Kyverno.Tools.svc."},
		"org-a":         {"Kyverno.Tools.svc."},
	}, outbound.NamespacePrivateHosts())
}

// muster refuses to start on an entry that would not mean what it says: an
// object without namespaces would otherwise open its host to every
// namespace.
func TestPrivateHostsRefused(t *testing.T) {
	cases := map[string]string{
		"an object without namespaces":     "- host: pagerduty.tools.svc",
		"an object with empty namespaces":  "- {host: pagerduty.tools.svc, namespaces: []}",
		"an object with another key":       "- {host: pagerduty.tools.svc, namespaces: [public-agents], port: 8080}",
		"a namespace that is no DNS label": "- {host: pagerduty.tools.svc, namespaces: [Public_Agents]}",
		"an empty namespace":               "- {host: pagerduty.tools.svc, namespaces: ['']}",
		"an object without host":           "- {namespaces: [public-agents]}",
		"a host with a port":               "- mcp.internal.example.com:8080",
		"a wildcard host":                  "- '*.internal.example.com'",
		"a URL":                            "- http://mcp.internal.example.com",
		"a bracketed IPv6 address":         "- '[fd00::7]'",
		"an empty label":                   "- mcp..example.com",
		"a list as entry":                  "- [mcp.internal.example.com]",
	}
	for name, entry := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := loadOutbound(t, "outbound:\n  privateHosts:\n    "+entry+"\n")
			require.ErrorContains(t, err, "outbound.privateHosts")
		})
	}
}

// A saved configuration (core_config_save) reads back with the same
// meaning, and the configuration core_config_get shows keeps each entry in
// its form: a plain entry stays plain rather than becoming an object without
// namespaces, which muster refuses.
func TestPrivateHostsKeepTheirForm(t *testing.T) {
	want := OutboundConfig{PrivateHosts: []PrivateHost{
		{Host: "mcp.internal.example.com"},
		{Host: "pagerduty.tools.svc", Namespaces: []string{"public-agents"}},
	}}
	data, err := yaml.Marshal(MusterConfig{Outbound: want})
	require.NoError(t, err)

	got, err := loadOutbound(t, string(data))
	require.NoError(t, err)
	assert.Equal(t, want, got)

	shown, err := json.Marshal(want.PrivateHosts)
	require.NoError(t, err)
	assert.JSONEq(t, `["mcp.internal.example.com", {"host": "pagerduty.tools.svc", "namespaces": ["public-agents"]}]`, string(shown))
}
