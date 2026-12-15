package api

import (
	"errors"
	"fmt"
	"sync"
)

// ErrGrantAppNotAllowed is the class of a server whose spec.auth.grantApp
// muster may not send to its URL (GrantAppRefusal): muster reads no person's
// grant for it, connects no person to it, and the server is Failed with the
// refusal.
var ErrGrantAppNotAllowed = errors.New("not in aggregator.providerApps[].serverURLs")

// GrantAppNotAllowed is the refusal of a server whose grantApp muster may not
// send to serverURL: no configured provider App of that name lists the URL.
func GrantAppNotAllowed(app, serverURL string) error {
	return fmt.Errorf("grantApp %q may not be sent to %s: %w", app, serverURL, ErrGrantAppNotAllowed)
}

// GrantAppListed reports whether the provider App named app lists serverURL
// in its serverURLs (aggregator.providerApps[].serverURLs), compared
// normalised as principal audiences' URLs are.
type GrantAppListed func(app, serverURL string) bool

var (
	grantAppListingMu sync.RWMutex
	grantAppListing   GrantAppListed
)

// RegisterGrantAppListing registers the provider Apps' serverURLs; nil
// removes them. Without a listing no person's grant goes to any server.
func RegisterGrantAppListing(listed GrantAppListed) {
	grantAppListingMu.Lock()
	defer grantAppListingMu.Unlock()
	grantAppListing = listed
}

// GrantAppRefusal returns why muster may not send a person's grant of the
// provider App app to the MCP server at serverURL, and nil when the App lists
// serverURL in its serverURLs. Whoever writes MCPServers in an organization's
// namespace chooses an MCPServer's grantApp and URL; the platform chooses the
// list, so a writer cannot direct people's grants to a URL of their own. An
// App muster does not keep lists nothing. The refusal wraps
// ErrGrantAppNotAllowed.
func GrantAppRefusal(app, serverURL string) error {
	grantAppListingMu.RLock()
	listed := grantAppListing
	grantAppListingMu.RUnlock()
	if listed == nil || !listed(app, serverURL) {
		return GrantAppNotAllowed(app, serverURL)
	}
	return nil
}
