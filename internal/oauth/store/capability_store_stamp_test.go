package store

import (
	"context"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The stamp changes with every write to the session's entries, made by this
// store or by another one over the same Valkey (another replica), and with
// nothing else.
func TestValkeyCapabilityStore_StampFollowsEveryWriteOfTheSession(t *testing.T) {
	ctx := context.Background()
	s, srv := newValkeyCapabilityStoreForTest(t, time.Hour)
	replica := newValkeyCapabilityStoreOn(t, srv, time.Hour)
	stamp := func() [32]byte {
		t.Helper()
		v, err := s.Stamp(ctx, "s1")
		require.NoError(t, err)
		return v
	}
	listed := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	caps := func(tools ...string) *Capabilities {
		c := &Capabilities{ListedAt: listed}
		for _, name := range tools {
			c.Tools = append(c.Tools, mcp.Tool{Name: name})
		}
		return c
	}

	empty := stamp()
	require.NoError(t, s.Set(ctx, "s1", "github", caps("list_repos")))
	signedIn := stamp()
	assert.NotEqual(t, empty, signedIn, "a sign-in")
	assert.Equal(t, signedIn, stamp(), "no write")

	require.NoError(t, s.Set(ctx, "s2", "github", caps("create_repo")))
	assert.Equal(t, signedIn, stamp(), "another session's write")

	require.NoError(t, replica.Set(ctx, "s1", "github", caps("list_repos", "create_repo")))
	relisted := stamp()
	assert.NotEqual(t, signedIn, relisted, "a re-listing on another replica")

	listed = listed.Add(time.Minute)
	require.NoError(t, replica.Set(ctx, "s1", "github", caps("list_repos", "create_repo")))
	assert.NotEqual(t, relisted, stamp(), "the same tools listed again later")

	require.NoError(t, replica.Set(ctx, "s1", "gitlab", caps("list_projects")))
	two := stamp()
	require.NoError(t, replica.DeleteEntry(ctx, "s1", "gitlab"))
	assert.NotEqual(t, two, stamp(), "a sign-out")

	require.NoError(t, replica.Delete(ctx, "s1"))
	assert.Equal(t, empty, stamp(), "the session's end")
}
