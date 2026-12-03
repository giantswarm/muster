package workflow

import (
	"context"
	"errors"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/workflow/runstore"
)

// principals acts as the principal of namespace "org-a" and of no other.
type principals struct {
	api.OrganizationPrincipalHandler
}

func (principals) ActAs(ctx context.Context, namespace string) (context.Context, error) {
	if namespace != "org-a" {
		return nil, errors.New("no organization principal is configured for namespace " + namespace)
	}
	return api.WithOrganizationPrincipal(ctx, api.OrganizationPrincipal{Namespace: namespace, ClientID: "org-a"}), nil
}

// identity knows the person of session "s1" only.
type identity struct{}

func (identity) CallerOf(ctx context.Context) (string, string) {
	return api.GetSubjectFromContext(ctx), api.GetSessionIDFromContext(ctx)
}

func (identity) ContextFor(ctx context.Context, subject, sessionID string) (context.Context, error) {
	if sessionID != "s1" {
		return nil, errors.New("their muster session holds no live sign-in any more")
	}
	return api.WithSessionID(api.WithSubject(ctx, subject), sessionID), nil
}

// catalogue lists tools with annotations.
type catalogue struct {
	api.MetaToolsDataProvider
	tools []mcp.Tool
}

func (c catalogue) ListToolsForContext(context.Context) []mcp.Tool { return c.tools }

func TestActAsTheStarterOfARun(t *testing.T) {
	ctx := context.Background()

	_, err := actAs(ctx, runstore.Starter{Kind: runstore.StarterPrincipal, Subject: "client:org-a", Namespace: "org-a"})
	require.ErrorContains(t, err, "this muster has no organization principals")

	api.RegisterOrganizationPrincipals(principals{})
	t.Cleanup(func() { api.RegisterOrganizationPrincipals(nil) })
	asPrincipal, err := actAs(ctx, runstore.Starter{Kind: runstore.StarterPrincipal, Subject: "client:org-a", Namespace: "org-a"})
	require.NoError(t, err)
	p, ok := api.OrganizationPrincipalFromContext(asPrincipal)
	require.True(t, ok)
	assert.Equal(t, "org-a", p.Namespace)
	_, err = actAs(ctx, runstore.Starter{Kind: runstore.StarterPrincipal, Subject: "client:org-b", Namespace: "org-b"})
	require.ErrorContains(t, err, "cannot act as client:org-b, who started the run")

	asPerson, err := actAs(ctx, runstore.Starter{Kind: runstore.StarterPerson, Subject: "alice", SessionID: "s9"})
	require.NoError(t, err, "without sign-in, subject and session are all muster knows")
	assert.Equal(t, "alice", api.GetSubjectFromContext(asPerson))
	assert.Equal(t, "s9", api.GetSessionIDFromContext(asPerson))

	api.RegisterWorkflowRunIdentity(identity{})
	t.Cleanup(func() { api.RegisterWorkflowRunIdentity(nil) })
	_, err = actAs(ctx, runstore.Starter{Kind: runstore.StarterPerson, Subject: "alice", SessionID: "s9"})
	require.ErrorContains(t, err, "cannot act as alice, who started the run: their muster session holds no live sign-in any more")
	asPerson, err = actAs(ctx, runstore.Starter{Kind: runstore.StarterPerson, Subject: "alice", SessionID: "s1"})
	require.NoError(t, err)
	assert.Equal(t, "s1", api.GetSessionIDFromContext(asPerson))

	same, err := actAs(ctx, runstore.Starter{})
	require.NoError(t, err)
	assert.Equal(t, ctx, same, "nobody known started it: nobody to act as")
}

func TestStarterOfACaller(t *testing.T) {
	assert.Equal(t, runstore.Starter{}, starterOf(context.Background()))

	person := api.WithSessionID(api.WithSubject(context.Background(), "alice"), "s1")
	assert.Equal(t, runstore.Starter{Kind: runstore.StarterPerson, Subject: "alice", SessionID: "s1"}, starterOf(person))

	principal := api.WithOrganizationPrincipal(context.Background(), api.OrganizationPrincipal{Namespace: "org-a", ClientID: "org-a"})
	assert.Equal(t, runstore.Starter{Kind: runstore.StarterPrincipal, Subject: "client:org-a", Namespace: "org-a"}, starterOf(principal))

	api.RegisterWorkflowRunIdentity(identity{})
	t.Cleanup(func() { api.RegisterWorkflowRunIdentity(nil) })
	assert.Equal(t, "alice", starterOf(person).Subject, "the identity names the caller")
}

func TestToolHintsAreReadFromTheCallersCatalogue(t *testing.T) {
	assert.Nil(t, toolHints(context.Background()), "no aggregator, no hints")

	yes, no := true, false
	api.RegisterMetaToolsDataProvider(catalogue{tools: []mcp.Tool{
		{Name: "x_read", Annotations: mcp.ToolAnnotation{ReadOnlyHint: &yes}},
		{Name: "x_put", Annotations: mcp.ToolAnnotation{ReadOnlyHint: &no, IdempotentHint: &yes}},
		{Name: "x_post", Annotations: mcp.ToolAnnotation{ReadOnlyHint: &no}},
	}})
	t.Cleanup(func() { api.RegisterMetaToolsDataProvider(nil) })
	hints := toolHints(context.Background())
	assert.Equal(t, map[string]bool{"x_read": true, "x_put": true, "x_post": false}, hints)

	step := api.WorkflowStep{ID: "fan", ForEach: &api.WorkflowForEach{Items: "{{ .input.items }}", Steps: []api.WorkflowSubStep{
		{ID: "get", Tool: "x_read", Condition: &api.WorkflowCondition{Tool: "x_put"}},
	}}}
	assert.Empty(t, interrupted(hints, step), "every tool of the step is safe to repeat")
	step.ForEach.Steps = append(step.ForEach.Steps, api.WorkflowSubStep{ID: "post", Tool: "x_post"})
	assert.Contains(t, interrupted(hints, step), "step fan was interrupted")
	assert.Contains(t, interrupted(hints, step), "x_post")
}
