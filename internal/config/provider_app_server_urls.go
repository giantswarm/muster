package config

import "fmt"

// ProviderAppServerURLListed reports whether apps let muster send a person's
// grant of the App named app to the MCP server at serverURL: the App lists
// serverURL in its serverURLs, the two compared normalised
// (normalizeServerURL), as principalAudiences compares them. An App apps does
// not name lists nothing.
func ProviderAppServerURLListed(apps []ProviderAppConfig, app, serverURL string) bool {
	if app == "" {
		return false
	}
	for _, entry := range apps {
		if entry.Name == app {
			return urlListed(entry.ServerURLs, serverURL)
		}
	}
	return false
}

// ValidateProviderAppServerURLs checks aggregator.providerApps[].serverURLs as
// ValidatePrincipalAudiences checks principalAudiences[].urls: each an
// absolute https URL (http for a loopback host, a Service's cluster DNS name
// or a host privateHosts lists), with no user info, query or fragment, and
// listed once per App.
func ValidateProviderAppServerURLs(apps []ProviderAppConfig, privateHosts []string) error {
	for _, app := range apps {
		if err := validateServerURLs(app.ServerURLs, privateHosts); err != nil {
			return fmt.Errorf("providerApps %s: serverURLs: %w", app.Name, err)
		}
	}
	return nil
}
