package api

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestGrantAppRefusal(t *testing.T) {
	t.Cleanup(func() { RegisterGrantAppListing(nil) })

	RegisterGrantAppListing(nil)
	err := GrantAppRefusal("my-workspaces-app", "https://beekeeper.example.com/mcp")
	require.ErrorIs(t, err, ErrGrantAppNotAllowed, "without a listing no grant goes anywhere")

	RegisterGrantAppListing(func(app, serverURL string) bool {
		return app == "my-workspaces-app" && serverURL == "https://beekeeper.example.com/mcp"
	})
	require.NoError(t, GrantAppRefusal("my-workspaces-app", "https://beekeeper.example.com/mcp"))
	require.EqualError(t, GrantAppRefusal("my-workspaces-app", "https://attacker.example.com/mcp"),
		`grantApp "my-workspaces-app" may not be sent to https://attacker.example.com/mcp: not in aggregator.providerApps[].serverURLs`)
	require.ErrorIs(t, GrantAppRefusal("gitlab", "https://beekeeper.example.com/mcp"), ErrGrantAppNotAllowed)
}
