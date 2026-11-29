package runs

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/giantswarm/muster/v5/internal/api"
	v1 "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"
)

// Two organizations watching the same source with the same arguments each
// get an Observation in their own namespace, polled in that namespace as
// their own principal: one organization's answer never reaches the other's
// runs, and a new term restores the Observations of every namespace it
// drives, and only those.
func TestObservationsStayInTheirOrganizationsNamespace(t *testing.T) {
	h := newHarness(t)
	orgs := []string{"org-a", "org-b"}
	for _, org := range orgs {
		h.tools.setPrincipal(orgPrincipal(org))
		h.tools.serveIn(org, "fixture.check", true, text(`{"status":"seen by `+org+`"}`))
		h.applyProcedureIn(org, "job", 1, specD)
		h.createRunIn(org, "job", "job", "one")
		h.reconcileIn(org, "job")
	}
	h.drain()
	byNamespace := map[string]v1.Observation{}
	for _, o := range h.observations() {
		byNamespace[o.Namespace] = o
	}
	require.Len(t, byNamespace, len(orgs), "one Observation per namespace for the same source and arguments")
	for _, org := range orgs {
		calls := h.tools.requestsIn(org, "fixture.check")
		require.Len(t, calls, 1, org)
		require.Equal(t, "client:"+org+"-principal", calls[0].as, "%s reads as its own principal", org)
		wait := h.getIn(org, "job").Status.Wait
		require.NotNil(t, wait, org)
		require.Equal(t, byNamespace[org].Name, wait.Ref, "%s's run links its own namespace's Observation", org)
		require.Equal(t, 1, byNamespace[org].Status.Readers, org)
	}
	require.Empty(t, h.tools.requestsIn("", "fixture.check"), "no read falls back to muster's namespace")

	orphan := func(namespace string) *v1.Observation {
		return &v1.Observation{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "obs-orphan", Labels: map[string]string{observerLabel: "true"}}}
	}
	require.NoError(t, h.client.Create(h.ctx, orphan("org-a")))
	require.NoError(t, h.client.Create(h.ctx, orphan("org-c")))
	h.c.forgetAll()
	h.restart()
	require.NoError(t, h.c.sources.restore(h.ctx))
	for _, org := range orgs {
		h.reconcileIn(org, "job")
	}
	h.drain()
	left := map[string][]string{}
	for _, o := range h.observations() {
		left[o.Namespace] = append(left[o.Namespace], o.Name)
	}
	require.Equal(t, []string{byNamespace["org-a"].Name}, left["org-a"], "the orphan of a driven namespace is removed")
	require.Equal(t, []string{byNamespace["org-b"].Name}, left["org-b"])
	require.Equal(t, []string{"obs-orphan"}, left["org-c"], "a namespace without a principal is not driven")
}

// A failed ActAs is recorded on the Observation the principal's successful
// reads use, so a run keeps reading the same Observation through an outage.
func TestObservationKeepsItsKeyWhenActAsFails(t *testing.T) {
	h := newHarness(t)
	p := orgPrincipal("org-a")
	h.tools.setPrincipal(p)
	h.tools.serveIn("org-a", "fixture.check", true, text(`{"status":"running"}`))
	h.applyProcedureIn("org-a", "job", 1, specD)
	h.createRunIn("org-a", "job", "job", "one")
	h.reconcileIn("org-a", "job")
	ref := h.getIn("org-a", "job").Status.Wait.Ref
	require.NotEmpty(t, ref)

	previous := api.GetOrganizationPrincipals()
	t.Cleanup(func() { api.RegisterOrganizationPrincipals(previous) })
	api.RegisterOrganizationPrincipals(&testPrincipals{p: p, err: errors.New("dex refused the client")})
	h.tools.actAsHook = func(ctx context.Context, namespace string, _ int) (context.Context, api.OrganizationPrincipal, error) {
		return (APITools{}).ActAs(ctx, namespace)
	}
	h.c.forgetAll()
	h.restart()
	h.reconcileIn("org-a", "job")
	wait := h.getIn("org-a", "job").Status.Wait
	require.Equal(t, ref, wait.Ref, "the failure stays on the principal's Observation")
	require.NotNil(t, wait.UnobservedSince, "the wait shows the failed read")
	require.Len(t, h.tools.requestsIn("org-a", "fixture.check"), 1, "nothing is read without the principal")
}
