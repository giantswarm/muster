package config

import (
	"fmt"
	"regexp"
	"slices"
)

// OrganizationPrincipalConfig binds an organization's principal: the Dex
// client its triggers and runs act as, the one namespace whose MCP servers it
// sees and the toolset that bounds every call it makes.
type OrganizationPrincipalConfig struct {
	// Organization is the organization's name. Required, unique.
	Organization string `yaml:"organization"`

	// Namespace is the organization's namespace: the principal sees the MCP
	// servers of this namespace and of no other. Required, unique.
	Namespace string `yaml:"namespace"`

	// ClientID is the confidential Dex client of the organization, with the
	// client_credentials grant. muster accepts that client's own ID token
	// (sub naming the client, aud naming it) as the principal. Required,
	// unique, and not muster's own Dex client.
	ClientID string `yaml:"clientId"`

	// Toolset is the selector list (preset:, server:, workflow:, tool:) bound
	// to every request of the principal and every call made as it, workflow
	// steps included. Required: muster's core tools are bounded by it too.
	Toolset []string `yaml:"toolset"`

	// ClientSecret names the Secret, in muster's own namespace, that holds
	// the client's ID and secret. muster reads it to obtain the principal's
	// tokens at Dex when it acts as the principal itself (a trigger or a
	// run), with the ServiceAccount's read of its own namespace's Secrets; no
	// MCPServer may reference it (the chart protects it). Optional: without
	// it, muster accepts the principal's own tokens but cannot act as it.
	ClientSecret *OrganizationPrincipalSecretRef `yaml:"clientSecret,omitempty"`
}

// OrganizationPrincipalSecretRef names the Secret of an organization
// principal's client. It is always read in muster's own namespace, never in
// the organization's.
type OrganizationPrincipalSecretRef struct {
	// Name is the Secret's name. Required.
	Name string `yaml:"name"`
	// ClientIDKey defaults to "client-id".
	ClientIDKey string `yaml:"clientIdKey,omitempty"`
	// ClientSecretKey defaults to "client-secret".
	ClientSecretKey string `yaml:"clientSecretKey,omitempty"`
}

// OrganizationNamespaces returns the namespaces of principals besides
// musterNamespace, sorted, each once. muster serves the MCPServer objects of
// each whatever the namespace selectors say, since an organization's principal
// calls the servers of its namespace, and reads its Workflow objects.
func OrganizationNamespaces(principals []OrganizationPrincipalConfig, musterNamespace string) []string {
	var namespaces []string
	for _, p := range principals {
		if p.Namespace != "" && p.Namespace != musterNamespace {
			namespaces = append(namespaces, p.Namespace)
		}
	}
	slices.Sort(namespaces)
	return slices.Compact(namespaces)
}

// kubernetesName is a DNS-1123 label: a namespace name, an organization name.
var kubernetesName = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)

// ValidateOrganizationPrincipals checks the organization principals: each
// names its organization, namespace, client and toolset; no organization,
// namespace or client is bound twice; no principal is muster's own Dex
// client (musterClientID), whose tokens are people's; and they need muster's
// Dex (dexIssuer), whose keys sign the principals' tokens.
func ValidateOrganizationPrincipals(principals []OrganizationPrincipalConfig, provider, dexIssuer, musterClientID string) error {
	if len(principals) == 0 {
		return nil
	}
	if provider != "" && provider != DefaultOAuthServerProvider {
		return fmt.Errorf("organizationPrincipals: need the %q provider, not %q", DefaultOAuthServerProvider, provider)
	}
	if dexIssuer == "" {
		return fmt.Errorf("organizationPrincipals: need dex.issuerUrl, the issuer of the principals' tokens")
	}
	organizations := make(map[string]bool, len(principals))
	namespaces := make(map[string]string, len(principals))
	clients := make(map[string]string, len(principals))
	for i, p := range principals {
		if !kubernetesName.MatchString(p.Organization) {
			return fmt.Errorf("organizationPrincipals[%d]: organization %q must be a lower-case DNS label", i, p.Organization)
		}
		if organizations[p.Organization] {
			return fmt.Errorf("organizationPrincipals[%d]: organization %q is bound twice", i, p.Organization)
		}
		organizations[p.Organization] = true
		if !kubernetesName.MatchString(p.Namespace) {
			return fmt.Errorf("organizationPrincipals %s: namespace %q must be a namespace name", p.Organization, p.Namespace)
		}
		if other, ok := namespaces[p.Namespace]; ok {
			return fmt.Errorf("organizationPrincipals %s: namespace %s is already the namespace of organization %s", p.Organization, p.Namespace, other)
		}
		namespaces[p.Namespace] = p.Organization
		if p.ClientID == "" {
			return fmt.Errorf("organizationPrincipals %s: clientId is required", p.Organization)
		}
		if p.ClientID == musterClientID {
			return fmt.Errorf("organizationPrincipals %s: clientId %q is muster's own Dex client, whose tokens are people's", p.Organization, p.ClientID)
		}
		if other, ok := clients[p.ClientID]; ok {
			return fmt.Errorf("organizationPrincipals %s: clientId %q is already the principal of organization %s", p.Organization, p.ClientID, other)
		}
		clients[p.ClientID] = p.Organization
		if len(p.Toolset) == 0 {
			return fmt.Errorf("organizationPrincipals %s: toolset is required; use [\"preset:none\"] for a principal without tools", p.Organization)
		}
		if p.ClientSecret != nil && p.ClientSecret.Name == "" {
			return fmt.Errorf("organizationPrincipals %s: clientSecret.name is required", p.Organization)
		}
	}
	return nil
}
