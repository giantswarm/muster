package config

import (
	"fmt"
	"net"
	"net/url"
	"slices"
	"strings"

	"github.com/giantswarm/mcp-oauth/providers/dex"
	"k8s.io/apimachinery/pkg/util/validation"
)

// PrincipalAudienceConfig lets muster send an organization principal's token
// for one audience (an MCPServer's spec.auth.principalAudience) to the listed
// MCP server URLs, and to no other. The platform sets it in muster's
// configuration, which no one who writes MCPServers in an organization's
// namespace can change: without it, such a writer could have muster obtain
// the principal's token for any audience Dex trusts the principal for and send
// it to a URL of their choice.
type PrincipalAudienceConfig struct {
	// Audience is a tool server's client ID at muster's Dex. Required,
	// unique, and neither muster's own Dex client nor a principal's.
	Audience string `yaml:"audience"`

	// URLs are the MCP server URLs (spec.url) the principal's token for
	// Audience may be sent to: absolute https URLs (http only for a loopback
	// host, a Service's cluster DNS name or a host outbound.privateHosts
	// lists for every namespace), with no user info, query or fragment. A
	// server's URL matches one when the two are equal normalised
	// (normalizeServerURL). Required.
	URLs []string `yaml:"urls"`
}

// PrincipalAudienceListed reports whether audiences let muster send an
// organization principal's token for audience to the MCP server at
// serverURL: an entry for audience lists serverURL, the two compared
// normalised (normalizeServerURL). A server URL that does not normalise, one
// with a query for example, is listed nowhere.
func PrincipalAudienceListed(audiences []PrincipalAudienceConfig, audience, serverURL string) bool {
	if audience == "" {
		return false
	}
	for _, entry := range audiences {
		if entry.Audience == audience && urlListed(entry.URLs, serverURL) {
			return true
		}
	}
	return false
}

// urlListed reports whether urls lists serverURL, the two compared
// normalised (normalizeServerURL). A server URL that does not normalise, one
// with a query for example, is listed nowhere.
func urlListed(urls []string, serverURL string) bool {
	server, err := normalizeServerURL(serverURL)
	if err != nil {
		return false
	}
	for _, listed := range urls {
		if normalized, err := normalizeServerURL(listed); err == nil && normalized == server {
			return true
		}
	}
	return false
}

// validateServerURLs checks a list of MCP server URLs a credential may be
// sent to: each valid (validatePrincipalAudienceURL) and listed once,
// compared normalised.
func validateServerURLs(urls []string, privateHosts []string) error {
	seen := make(map[string]bool, len(urls))
	for _, raw := range urls {
		if err := validatePrincipalAudienceURL(raw, privateHosts); err != nil {
			return err
		}
		normalized, _ := normalizeServerURL(raw)
		if seen[normalized] {
			return fmt.Errorf("%q is listed twice", raw)
		}
		seen[normalized] = true
	}
	return nil
}

// normalizeServerURL returns raw in the form principalAudiences compares URLs
// in: scheme and host lower-case, no default port (80 for http, 443 for
// https), and the path without a trailing slash. It fails on a URL that is not
// absolute http(s), or that carries user info, a query or a fragment.
func normalizeServerURL(raw string) (string, error) {
	if strings.ContainsAny(raw, "?#") {
		return "", fmt.Errorf("%q has a query or a fragment", raw)
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", err
	}
	scheme := strings.ToLower(u.Scheme)
	host := strings.ToLower(u.Hostname())
	if (scheme != "https" && scheme != "http") || host == "" || u.Opaque != "" {
		return "", fmt.Errorf("%q is not an absolute http(s) URL", raw)
	}
	if u.User != nil {
		return "", fmt.Errorf("%q has user info", raw)
	}
	port := u.Port()
	if (scheme == "https" && port == "443") || (scheme == "http" && port == "80") {
		port = ""
	}
	switch {
	case port != "":
		host = net.JoinHostPort(host, port)
	case strings.Contains(host, ":"):
		host = "[" + host + "]" // an IPv6 address
	}
	return scheme + "://" + host + strings.TrimSuffix(u.EscapedPath(), "/"), nil
}

// validatePrincipalAudienceURL checks a listed URL: it normalises, and it is
// https, or http for a host whose traffic stays on the node or in the cluster:
// a loopback host, as muster's own baseUrl may be in development, a
// Kubernetes Service's cluster DNS name (isClusterServiceHost), as the
// platform's own tool servers are reached in the cluster, which the guard of
// organization destinations then reaches over plain http
// (PrincipalAudienceServiceHosts), or a host the installation lists as a
// private destination of every guarded namespace (a plain entry of
// outbound.privateHosts), which may be reached over plain http. An entry
// scoped to namespaces does not count.
func validatePrincipalAudienceURL(raw string, privateHosts []string) error {
	scheme, host, err := urlHost(raw)
	if err != nil {
		return err
	}
	if scheme == "https" {
		return nil
	}
	switch host {
	case "localhost", "127.0.0.1", "::1":
		return nil
	}
	if isClusterServiceHost(host) {
		return nil
	}
	for _, listed := range privateHosts {
		if strings.EqualFold(strings.TrimSuffix(listed, "."), strings.TrimSuffix(host, ".")) {
			return nil
		}
	}
	return fmt.Errorf("%q is not an https URL (http is allowed for localhost, 127.0.0.1, ::1, a Service's <name>.<namespace>.svc or <name>.<namespace>.svc.cluster.local and a host that outbound.privateHosts lists for every namespace only)", raw)
}

// PrincipalAudienceServiceHosts returns the hosts of the URLs of audiences
// that are plain http to a Service's cluster DNS name (isClusterServiceHost),
// which validatePrincipalAudienceURL accepts without outbound.privateHosts:
// lower-case, sorted, each once. The guard of organization destinations must
// reach them over plain http from the organization principals' namespaces,
// or a principal's connection to such a server is refused. An https URL, a
// loopback host, a host that only outbound.privateHosts lets validate and a
// URL that does not validate are not among them.
func PrincipalAudienceServiceHosts(audiences []PrincipalAudienceConfig) []string {
	var hosts []string
	for _, entry := range audiences {
		for _, raw := range entry.URLs {
			if scheme, host, err := urlHost(raw); err == nil && scheme == "http" && isClusterServiceHost(host) {
				hosts = append(hosts, host)
			}
		}
	}
	slices.Sort(hosts)
	return slices.Compact(hosts)
}

// urlHost returns the lower-case scheme and host of raw, a URL that
// normalises (normalizeServerURL).
func urlHost(raw string) (scheme, host string, err error) {
	if _, err := normalizeServerURL(raw); err != nil {
		return "", "", err
	}
	u, _ := url.Parse(raw)
	return strings.ToLower(u.Scheme), strings.ToLower(u.Hostname()), nil
}

// isClusterServiceHost reports whether host, lower-case, is a Kubernetes
// Service's DNS name in the cluster: <name>.<namespace>.svc or
// <name>.<namespace>.svc.cluster.local, the name a DNS-1035 and the namespace a
// DNS-1123 label. Nothing else is: no shorter or longer name, no other cluster
// domain, no IP address, no trailing dot.
func isClusterServiceHost(host string) bool {
	rest, ok := strings.CutSuffix(host, ".svc.cluster.local")
	if !ok {
		rest, ok = strings.CutSuffix(host, ".svc")
	}
	if !ok {
		return false
	}
	name, namespace, ok := strings.Cut(rest, ".")
	if !ok || strings.Contains(namespace, ".") {
		return false
	}
	return len(validation.IsDNS1035Label(name)) == 0 && len(validation.IsDNS1123Label(namespace)) == 0
}

// ValidatePrincipalAudiences checks aggregator.oauth.server.principalAudiences:
// each entry names a Dex client ID, once, that is neither muster's own Dex
// client (musterClientID), whose tokens are people's, nor a principal's client,
// whose token the principal already gets for itself; and it lists at least one
// URL, each valid (validatePrincipalAudienceURL) and listed once. The entries
// bound where organization principals' tokens go, so they need principals.
func ValidatePrincipalAudiences(audiences []PrincipalAudienceConfig, principals []OrganizationPrincipalConfig, musterClientID string, privateHosts []string) error {
	if len(audiences) == 0 {
		return nil
	}
	if len(principals) == 0 {
		return fmt.Errorf("principalAudiences: need organizationPrincipals, whose tokens they let muster send")
	}
	principalOf := make(map[string]string, len(principals))
	for _, p := range principals {
		principalOf[p.ClientID] = p.Organization
	}
	seen := make(map[string]bool, len(audiences))
	for i, entry := range audiences {
		if entry.Audience == "" {
			return fmt.Errorf("principalAudiences[%d]: audience is required", i)
		}
		if err := dex.ValidateAudience(entry.Audience); err != nil {
			return fmt.Errorf("principalAudiences %s: audience is no Dex client ID: %w", entry.Audience, err)
		}
		if seen[entry.Audience] {
			return fmt.Errorf("principalAudiences %s: audience is listed twice", entry.Audience)
		}
		seen[entry.Audience] = true
		if entry.Audience == musterClientID {
			return fmt.Errorf("principalAudiences %s: audience is muster's own Dex client, whose tokens are people's", entry.Audience)
		}
		if organization, ok := principalOf[entry.Audience]; ok {
			return fmt.Errorf("principalAudiences %s: audience is the client of the principal of organization %s", entry.Audience, organization)
		}
		if len(entry.URLs) == 0 {
			return fmt.Errorf("principalAudiences %s: urls is required", entry.Audience)
		}
		if err := validateServerURLs(entry.URLs, privateHosts); err != nil {
			return fmt.Errorf("principalAudiences %s: %w", entry.Audience, err)
		}
	}
	return nil
}
