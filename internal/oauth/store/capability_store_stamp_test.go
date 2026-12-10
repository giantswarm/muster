package store

import (
	"context"
	"strings"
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

// GetAllStamped reads the entries and the stamp of exactly what it read, and
// how long the documents it named stay in the store.
func TestValkeyCapabilityStore_GetAllStamped(t *testing.T) {
	ctx := context.Background()
	s, srv := newValkeyCapabilityStoreForTest(t, time.Hour)

	read, err := s.GetAllStamped(ctx, "s1")
	require.NoError(t, err)
	assert.Empty(t, read.Capabilities)
	assert.Equal(t, NoDocumentExpiry, read.ExpiresIn, "no document named")

	require.NoError(t, s.Set(ctx, "s1", "github", &Capabilities{Tools: []mcp.Tool{{Name: "list_repos"}}}))
	require.NoError(t, s.Set(ctx, "s1", "gitlab", &Capabilities{Tools: []mcp.Tool{{Name: "list_projects"}}}))
	stamp, err := s.Stamp(ctx, "s1")
	require.NoError(t, err)
	read, err = s.GetAllStamped(ctx, "s1")
	require.NoError(t, err)
	assert.Len(t, read.Capabilities, 2)
	assert.Equal(t, stamp, read.Stamp)
	assert.Equal(t, time.Hour, read.ExpiresIn)

	var blobs []string
	for _, key := range srv.Keys() {
		if strings.Contains(key, "capblob:") {
			blobs = append(blobs, key)
		}
	}
	require.Len(t, blobs, 2)
	srv.SetTTL(blobs[0], time.Minute)
	read, err = s.GetAllStamped(ctx, "s1")
	require.NoError(t, err)
	assert.Equal(t, time.Minute, read.ExpiresIn, "the shortest")

	// A document gone from Valkey, though still decoded in this process:
	// its entry is left out, and the rest bound the read.
	srv.Del(blobs[0])
	read, err = s.GetAllStamped(ctx, "s1")
	require.NoError(t, err)
	assert.Equal(t, time.Hour, read.ExpiresIn, "the remaining document")
	assert.Len(t, read.Capabilities, 1)
	assert.Equal(t, stamp, read.Stamp, "the hash still names it")
}
