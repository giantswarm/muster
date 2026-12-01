package aggregator

import (
	"context"
	"fmt"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/server"
)

// A workflow run acts as whoever started it. A run that ends inside the
// workflow_<name> call runs in the caller's own context; a run another
// replica resumes, or this one after a restart, gets the person's context
// back from their session here. An organization principal's run gets its
// context from the principal's own credentials (api.OrganizationPrincipalHandler).

var _ api.WorkflowRunIdentity = (*AggregatorServer)(nil)

// CallerOf implements api.WorkflowRunIdentity: the subject and the session
// muster serves the caller of ctx as.
func (a *AggregatorServer) CallerOf(ctx context.Context) (subject, sessionID string) {
	subject = getUserSubjectFromContext(ctx)
	if subject == "" {
		return "", ""
	}
	return subject, getSessionIDFromContext(ctx)
}

// ContextFor implements api.WorkflowRunIdentity. When muster signs people
// in, the session must still hold a live login -- refreshed when it
// expired, as for an agent acting for the person; a session is one person's
// login, so its token is theirs -- and its ID token goes with the run's
// calls, as with the person's own. Without sign-in, subject and session are
// all muster knows of the person.
func (a *AggregatorServer) ContextFor(ctx context.Context, subject, sessionID string) (context.Context, error) {
	ctx = api.WithSessionID(api.WithSubject(ctx, subject), sessionID)
	oh := api.GetOAuthHandler()
	issuer := a.getMusterIssuer()
	if oh == nil || !oh.IsEnabled() || issuer == "" {
		return ctx, nil
	}
	token := a.pinnedLoginIDToken(ctx, oh, sessionID, issuer)
	if token == nil {
		return nil, fmt.Errorf("their muster session holds no live sign-in any more: sign in again, then retry the run")
	}
	return server.ContextWithIDToken(ctx, token.IDToken), nil
}
