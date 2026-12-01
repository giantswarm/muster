package aggregator

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/muster/v5/internal/api"
)

func TestWorkflowRunIdentityNamesTheCallerAndGivesTheirContextBack(t *testing.T) {
	a := &AggregatorServer{}

	subject, session := a.CallerOf(context.Background())
	assert.Empty(t, subject)
	assert.Empty(t, session, "no person, no session")

	person := api.WithSessionID(api.WithSubject(context.Background(), "alice"), "family-1")
	subject, session = a.CallerOf(person)
	assert.Equal(t, "alice", subject)
	assert.Equal(t, "family-1", session)

	// Without muster's own sign-in there is no login to hold the person to:
	// subject and session are what the run acts as.
	ctx, err := a.ContextFor(context.Background(), "alice", "family-1")
	require.NoError(t, err)
	assert.Equal(t, "alice", api.GetSubjectFromContext(ctx))
	assert.Equal(t, "family-1", api.GetSessionIDFromContext(ctx))
}
