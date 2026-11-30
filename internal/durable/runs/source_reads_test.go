package runs

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/durable/engine"
	"github.com/giantswarm/muster/v5/internal/durable/triggers"
	v1 "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"
)

type testPrincipals struct {
	api.OrganizationPrincipalHandler
	p   api.OrganizationPrincipal
	err error
}

func (h *testPrincipals) ActAs(ctx context.Context, _ string) (context.Context, error) {
	return api.WithOrganizationPrincipal(ctx, h.p), h.err
}
func (h *testPrincipals) PrincipalOf(ns string) (api.OrganizationPrincipal, bool) {
	return h.p, h.p.Namespace == ns
}
func registerPrincipals(t *testing.T) *testPrincipals {
	h := &testPrincipals{p: api.OrganizationPrincipal{ClientID: "robot", Namespace: ns, MusterNamespace: ns, Toolset: []string{"server:fixture"}}}
	old := api.GetOrganizationPrincipals()
	api.RegisterOrganizationPrincipals(h)
	t.Cleanup(func() { api.RegisterOrganizationPrincipals(old) })
	return h
}

func TestWaitAndTriggerShareAnOrganizationRead(t *testing.T) {
	h := newHarness(t)
	p := registerPrincipals(t)
	src := triggers.Source{Namespace: ns, Tool: "fixture.check", Arguments: map[string]any{"board": "items"}}
	h.tools.answer("fixture.check", text(`{"items":[{"id":"one","v":"A"}]}`))
	trigger := &v1.Trigger{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "board", Generation: 1}, Spec: v1.TriggerSpec{
		Procedure: "item", Subject: "item.id", Source: v1.TriggerSource{Tool: src.Tool, Items: "result.items", Key: "item.id", Version: "item.v"},
	}}
	trigger.Spec.Source.Args = &apiextensionsv1.JSON{Raw: []byte(`{"board":"items"}`)}
	require.NoError(t, h.client.Create(t.Context(), trigger))
	_, err := h.c.triggers.Reconcile(t.Context(), key("board"))
	require.NoError(t, err)
	action := engine.Action{Tool: src.Tool, Args: src.Arguments, Deadline: t0.Add(time.Hour)}
	reading, err := h.c.read(t.Context(), ns, action, action.Deadline, false)
	require.NoError(t, err)
	require.Contains(t, reading.Result, "items")
	require.Equal(t, 1, h.tools.count(src.Tool))
	require.EqualValues(t, 1, h.points("muster.trigger.polls")[""])
	require.EqualValues(t, 1, h.points("muster.trigger.runs_started")[""])
	h.clock.Step(time.Minute)
	_, err = h.c.read(t.Context(), ns, action, action.Deadline, false)
	require.NoError(t, err)
	_, err = h.c.triggers.Reconcile(t.Context(), key("board"))
	require.NoError(t, err)
	require.Equal(t, 2, h.tools.count(src.Tool), "one source poll for both readers per interval")
	h.clock.Step(time.Second)
	action.Deadline = h.clock.Now()
	_, err = h.c.read(t.Context(), ns, action, action.Deadline, false)
	require.NoError(t, err)
	require.Equal(t, 3, h.tools.count(src.Tool), "a deadline requires a fresh answer")
	p.err = errors.New("Dex unavailable")
	_, err = h.c.sources.Observe(t.Context(), src)
	require.ErrorContains(t, err, "Dex unavailable")
	p.err = nil
	p.p.Namespace = "another"
	_, err = h.c.sources.Observe(t.Context(), src)
	require.ErrorContains(t, err, "namespace")
	require.Equal(t, 3, h.tools.count(src.Tool))
}

// A run's shared sources, its named observations and a wait's own observe,
// read as the namespace's principal; the follow of its task and the answer
// to its question read as muster, which started them.
func TestSharedSourcesReadAsThePrincipal(t *testing.T) {
	h := newHarness(t)
	registerPrincipals(t)
	h.fixture("work", "followed-task")
	h.fixture("default", "file-actions")
	h.fixture("ci", "historical-wait")
	h.serve("pro.get_issue_details", true, text(`{"status":"Up Next"}`))
	h.serve("beekeeper.offer_task", false, text(`{"handle":"task-1"}`))
	h.serve("beekeeper.task", true, text(`{"handle":"task-1","state":"Running","ended":false}`))
	h.serve("klaus.create_decision", false, text(`{"decision":"d-1"}`))
	h.serve("klaus.decision", true, text(`{"state":"open"}`))
	h.serve("fixture.ci", true, text(`{"status":"running"}`))
	for name, procedure := range map[string]string{"work-1": "work", "weekly": "default", "ci-1": "ci"} {
		h.createRun(name, procedure, "fixture/item")
		h.reconcile(name)
	}
	// The history names the reader of each answer, including private task
	// follows that muster made in the same namespace.
	for _, tc := range []struct{ run, tool, principal string }{
		{"work-1", "pro.get_issue_details", "client:robot"},
		{"work-1", "beekeeper.task", ""},
		{"ci-1", "fixture.ci", "client:robot"},
	} {
		rows, err := h.memory.List(h.ctx, "uid-"+tc.run)
		require.NoError(t, err)
		found := false
		for _, row := range rows {
			if row.Kind == "observed" && row.Tool == tc.tool {
				require.Equal(t, tc.principal, row.Principal)
				found = true
			}
		}
		require.True(t, found, tc.tool)
	}
	for ref, as := range map[string]string{
		"pro.get_issue_details": "client:robot", "fixture.ci": "client:robot",
		"beekeeper.task": "", "klaus.decision": "",
	} {
		calls := h.tools.requests(ref)
		require.NotEmpty(t, calls, ref)
		for _, c := range calls {
			require.Equal(t, as, c.as, ref)
		}
	}
}

func TestSourceHintFenceAndKeyedGapCall(t *testing.T) {
	h := newHarness(t)
	registerPrincipals(t)
	src := triggers.Source{Namespace: ns, Tool: "fixture.notify"}
	_, err := h.c.sources.Observe(t.Context(), src)
	require.ErrorContains(t, err, "readOnlyHint")
	require.Zero(t, h.tools.total())
	err = h.c.sources.Notify(t.Context(), ns, "fixture.notify", map[string]any{"cursor": "c1"}, "trigger/gap/1/0")
	require.NoError(t, err)
	require.Equal(t, "trigger/gap/1/0", h.tools.requests("fixture.notify")[0].key)
	src.Tool = "fixture.check"
	h.fence.set(errors.New("lost leadership"))
	_, err = h.c.sources.Observe(t.Context(), src)
	require.ErrorContains(t, err, "lost leadership")
	err = h.c.sources.Notify(t.Context(), ns, "fixture.notify", nil, "key")
	require.Error(t, err)
	require.Equal(t, 1, h.tools.total())
}

type eventHandler struct {
	api.AggregatorHandler
	seen   string
	result map[string]any
	err    error
}

func (h *eventHandler) PollEvents(ctx context.Context, server, name string, _ map[string]any, cursor string) (map[string]any, error) {
	p, _ := api.OrganizationPrincipalFromContext(ctx)
	h.seen = p.Subject() + "/" + server + "/" + name + "/" + cursor
	return h.result, h.err
}
func TestEventReadUsesNativePollAsPrincipal(t *testing.T) {
	h := newHarness(t)
	registerPrincipals(t)
	agg := &eventHandler{result: map[string]any{"nextPollMs": float64(3000), "hasMore": true}}
	old := api.GetAggregator()
	api.RegisterAggregator(agg)
	t.Cleanup(func() { api.RegisterAggregator(old) })
	r, err := h.c.sources.Observe(t.Context(), triggers.Source{Namespace: ns, Server: "mail", Event: "received", Cursor: "c1"})
	require.NoError(t, err)
	require.True(t, r.More)
	require.Equal(t, 3*time.Second, r.Interval)
	require.Equal(t, "client:robot/mail/received/c1", agg.seen)
	h.clock.Step(3 * time.Second)
	agg.result["_meta"] = map[string]any{MetaNextPollMs: 7000}
	src := triggers.Source{Namespace: ns, Server: "mail", Event: "received", Cursor: "c1"}
	r, err = h.c.sources.Observe(t.Context(), src)
	require.NoError(t, err)
	require.Equal(t, 7*time.Second, r.Interval)
	h.clock.Step(r.Interval)
	agg.err = errors.New("events unavailable")
	r, err = h.c.sources.Observe(t.Context(), src)
	require.ErrorIs(t, err, agg.err)
	require.Equal(t, 7*time.Second, r.Interval, "a failing source keeps the pace it last asked for")
	require.Zero(t, h.tools.total())
}

// Guard that tool errors are observations of failure, never successful empty lists.
func TestSourceToolError(t *testing.T) {
	h := newHarness(t)
	registerPrincipals(t)
	h.tools.answer("fixture.check", func(int, map[string]any) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultError("board offline"), nil
	})
	_, err := h.c.sources.Observe(t.Context(), triggers.Source{Namespace: ns, Tool: "fixture.check"})
	require.EqualError(t, err, "fixture.check: board offline")
}
