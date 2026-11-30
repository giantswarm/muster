package runs

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/durable/call"
	"github.com/giantswarm/muster/v5/internal/durable/history"
	musterv1alpha1 "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"
)

func TestAnswerOf(t *testing.T) {
	structured := mcp.NewToolResultStructured(map[string]any{"status": "done", "n": 1}, "done")
	for name, tc := range map[string]struct {
		res  *mcp.CallToolResult
		want map[string]any
	}{
		"no result":          {nil, nil},
		"no content":         {&mcp.CallToolResult{}, nil},
		"structured content": {structured, map[string]any{"status": "done", "n": float64(1)}},
		"a JSON object":      {mcp.NewToolResultText(`{"handle":"task-1"}`), map[string]any{"handle": "task-1"}},
		"plain text":         {mcp.NewToolResultText("posted"), map[string]any{"text": "posted"}},
		"a JSON array":       {mcp.NewToolResultText(`[1,2]`), map[string]any{"text": "[1,2]"}},
		"non-object structure": {&mcp.CallToolResult{StructuredContent: []int{1}, Content: []mcp.Content{&mcp.TextContent{Text: "x"}}},
			map[string]any{"text": "x"}},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, answerOf(tc.res))
		})
	}
}

func TestPollInterval(t *testing.T) {
	withMeta := func(v any) *mcp.CallToolResult {
		res := mcp.NewToolResultText("{}")
		res.Meta = mcp.NewMetaFromMap(map[string]any{MetaNextPollMs: v})
		return res
	}
	for name, tc := range map[string]struct {
		res  *mcp.CallToolResult
		want time.Duration
	}{
		"no result":       {nil, DefaultPollInterval},
		"no meta":         {mcp.NewToolResultText("{}"), DefaultPollInterval},
		"float":           {withMeta(float64(1800000)), 30 * time.Minute},
		"int":             {withMeta(5000), 5 * time.Second},
		"int64":           {withMeta(int64(2000)), 2 * time.Second},
		"int32":           {withMeta(int32(3000)), 3 * time.Second},
		"float32":         {withMeta(float32(4000)), 4 * time.Second},
		"json number":     {withMeta(json.Number("60000")), time.Minute},
		"bad json number": {withMeta(json.Number("soon")), DefaultPollInterval},
		"a string":        {withMeta("60000"), DefaultPollInterval},
		"zero":            {withMeta(0), DefaultPollInterval},
		"too often":       {withMeta(1), MinPollInterval},
		"forever":         {withMeta(1e300), time.Duration(1<<63 - 1)},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, pollInterval(tc.res))
		})
	}
}

func TestMessageOf(t *testing.T) {
	assert.Equal(t, "503", messageOf(call.Result{Err: errors.New("503")}))
	assert.Equal(t, "not allowed", messageOf(call.Result{Answer: mcp.NewToolResultError("not allowed")}))
	assert.Empty(t, messageOf(call.Result{Answer: mcp.NewToolResultText("fine")}))
}

func TestWakeTime(t *testing.T) {
	next, deadline := t0.Add(30*time.Minute), t0.Add(10*time.Minute)
	assert.Equal(t, deadline, wakeTime(t0, next, deadline), "the deadline comes first")
	assert.Equal(t, next, wakeTime(t0, next, t0.Add(time.Hour)))
	assert.Equal(t, next, wakeTime(t0, next, t0.Add(-time.Minute)), "a passed deadline doesn't make it due at once")
}

type stubResolver map[string]api.ServerTool

func (s stubResolver) ResolveServerTool(namespace, server, tool string) (api.ServerTool, bool) {
	key := server + "." + tool
	if namespace != "" {
		key = namespace + "/" + key
	}
	t, ok := s[key]
	if ok && t.SessionAuth {
		return t, false
	}
	return t, ok
}

type stubAggregator struct {
	api.AggregatorHandler
	called string
	// asMuster is whether the last call was marked as muster calling as itself.
	asMuster bool
	// err, when set, is the error every call returns.
	err error
}

func (s *stubAggregator) CallToolInternal(ctx context.Context, name string, _ map[string]any) (*mcp.CallToolResult, error) {
	s.called = name
	s.asMuster = api.IsMusterCaller(ctx)
	if s.err != nil {
		return nil, s.err
	}
	return mcp.NewToolResultText("ok"), nil
}

func TestAPITools(t *testing.T) {
	previousResolver, previousAggregator, previousPrincipals := api.GetServerToolResolver(), api.GetAggregator(), api.GetOrganizationPrincipals()
	t.Cleanup(func() {
		api.RegisterServerToolResolver(previousResolver)
		api.RegisterAggregator(previousAggregator)
		api.RegisterOrganizationPrincipals(previousPrincipals)
	})
	tools := APITools{}
	yes, no := true, false
	api.RegisterServerToolResolver(nil)
	api.RegisterAggregator(nil)
	api.RegisterOrganizationPrincipals(nil)
	_, ok := tools.Resolve(t.Context(), ns, "fixture", "check")
	assert.False(t, ok, "nothing resolves without an aggregator")
	_, err := tools.CallTool(t.Context(), "x_fixture_check", nil)
	assert.Equal(t, call.Transient, call.Classify(nil, err), "a call before the aggregator is up is retried")
	subject, hasPrincipal := tools.Principal("org-a")
	assert.False(t, hasPrincipal)
	assert.Empty(t, subject)
	_, _, err = tools.ActAs(t.Context(), "org-a")
	assert.ErrorContains(t, err, "unavailable")

	api.RegisterServerToolResolver(stubResolver{
		ns + "/fixture.check": {Exposed: "x_fixture_check", ReadOnly: true, DestructiveHint: &no, IdempotentHint: &yes},
		ns + "/signin.op":     {Exposed: "x_signin_op", SessionAuth: true},
		"org-a/notes.add":     {Exposed: "x_org-a_notes_add", ReadOnly: false},
		"org-a/signin.add":    {Exposed: "x_org-a_signin_add", SessionAuth: true},
	})
	agg := &stubAggregator{}
	api.RegisterAggregator(agg)
	tool, ok := tools.Resolve(t.Context(), ns, "fixture", "check")
	assert.True(t, ok)
	assert.True(t, tool.ReadOnly)
	assert.False(t, tool.IsDestructive(), "the tool's annotations come along")
	assert.True(t, tool.IsIdempotent())
	assert.Equal(t, "x_fixture_check", tool.Exposed)
	_, ok = tools.Resolve(t.Context(), ns, "fixture", "missing")
	assert.False(t, ok)
	_, ok = tools.Resolve(t.Context(), ns, "signin", "op")
	assert.False(t, ok, "muster itself does not resolve session-auth servers")
	res, err := tools.CallTool(t.Context(), tool.Exposed, nil)
	require.NoError(t, err)
	assert.False(t, res.IsError)
	assert.Equal(t, "x_fixture_check", agg.called)
	assert.True(t, agg.asMuster, "muster calls as itself")
	subject, hasPrincipal = tools.Principal(ns)
	assert.False(t, hasPrincipal)
	assert.Empty(t, subject)

	orgAPrincipal := api.OrganizationPrincipal{Organization: "org-a", Namespace: "org-a", ClientID: "org-a-principal", MusterNamespace: ns}
	ph := &testPrincipals{p: orgAPrincipal}
	api.RegisterOrganizationPrincipals(ph)

	subject, hasPrincipal = tools.Principal("org-a")
	assert.True(t, hasPrincipal)
	assert.Equal(t, "client:org-a-principal", subject)
	subject, hasPrincipal = tools.Principal("org-b")
	assert.False(t, hasPrincipal)
	assert.Empty(t, subject)

	tool, ok = tools.Resolve(t.Context(), "org-a", "notes", "add")
	assert.True(t, ok)
	assert.False(t, tool.ReadOnly)
	assert.Equal(t, "x_org-a_notes_add", tool.Exposed)
	// A session-auth server in an organization namespace resolves, not
	// read-only, so a live call reaches CallToolInternal's needs-person refusal.
	tool, ok = tools.Resolve(t.Context(), "org-a", "signin", "add")
	assert.True(t, ok)
	assert.False(t, tool.ReadOnly)
	assert.Equal(t, "x_org-a_signin_add", tool.Exposed)

	asCtx, gotPrincipal, err := tools.ActAs(t.Context(), "org-a")
	require.NoError(t, err)
	assert.Equal(t, orgAPrincipal, gotPrincipal)
	fromCtx, ok := api.OrganizationPrincipalFromContext(asCtx)
	assert.True(t, ok)
	assert.Equal(t, orgAPrincipal, fromCtx)

	ph.err = api.ErrOrganizationPrincipalUnavailable
	_, _, err = tools.ActAs(t.Context(), "org-a")
	assert.ErrorIs(t, err, api.ErrOrganizationPrincipalUnavailable)

	ph.err = nil
	ph.p.Namespace = "org-b"
	_, _, err = tools.ActAs(t.Context(), "org-a")
	assert.ErrorContains(t, err, "namespace")

	// A call acting as the organization principal is the principal's, not
	// muster's own.
	_, err = tools.CallTool(asCtx, tool.Exposed, nil)
	require.NoError(t, err)
	assert.False(t, agg.asMuster, "a principal's call is not muster calling as itself")

	// A tool whose server muster may not see is refused, not retried.
	agg.err = api.NotVisible(errors.New("tool not found: x_fixture_check"))
	res, err = tools.CallTool(t.Context(), tool.Exposed, nil)
	assert.Nil(t, res)
	assert.ErrorIs(t, err, api.ErrNotVisible)
	assert.ErrorContains(t, err, "tool not found: x_fixture_check")
	assert.Equal(t, call.Refusal, call.Classify(res, err))
	// Any other failure keeps its error and its class.
	agg.err = errors.New("connection refused")
	_, err = tools.CallTool(t.Context(), tool.Exposed, nil)
	assert.Equal(t, call.Transient, call.Classify(nil, err))
}

// A session-auth server that serves the organization principal resolves as
// the principal lists it, looked up with the context ActAs returns; anything
// else about a session-auth server resolves as before: not read-only in a
// namespace with a principal, unresolved without one.
func TestAPIToolsResolveAsThePrincipalListsIt(t *testing.T) {
	previousResolver, previousPrincipals := api.GetServerToolResolver(), api.GetOrganizationPrincipals()
	t.Cleanup(func() {
		api.RegisterServerToolResolver(previousResolver)
		api.RegisterOrganizationPrincipals(previousPrincipals)
	})
	yes := true
	ph := &testPrincipals{p: orgPrincipal("org-a")}
	api.RegisterOrganizationPrincipals(ph)
	shared := stubResolver{
		"org-a/pro.list_issues": {Exposed: "x_org-a_pro_list_issues", SessionAuth: true},
		"org-a/pro.close_issue": {Exposed: "x_org-a_pro_close_issue", SessionAuth: true},
		"org-a/pro.gone":        {Exposed: "x_org-a_pro_gone", SessionAuth: true},
		"org-b/pro.list_issues": {Exposed: "x_org-b_pro_list_issues", SessionAuth: true},
	}
	lister := &principalLister{stubResolver: shared, listed: map[string]api.ServerTool{
		"org-a/pro.list_issues": {Exposed: "x_org-a_pro_list_issues", ReadOnly: true, IdempotentHint: &yes, SessionAuth: true},
		"org-a/pro.close_issue": {Exposed: "x_org-a_pro_close_issue", SessionAuth: true},
	}}
	api.RegisterServerToolResolver(lister)
	tools := APITools{}
	notReadOnly := func(exposed string) api.ServerTool { return api.ServerTool{Exposed: exposed, SessionAuth: true} }

	tool, ok := tools.Resolve(t.Context(), "org-a", "pro", "list_issues")
	require.True(t, ok)
	assert.True(t, tool.ReadOnly, "the principal's listing says read-only")
	assert.True(t, tool.IsIdempotent(), "the listing's other annotations come along")
	assert.Equal(t, "x_org-a_pro_list_issues", tool.Exposed)
	assert.Equal(t, []string{"client:org-a-principal"}, lister.lookups(), "looked up as the principal")

	tool, ok = tools.Resolve(t.Context(), "org-a", "pro", "close_issue")
	require.True(t, ok)
	assert.Equal(t, notReadOnly("x_org-a_pro_close_issue"), tool, "the principal's listing says not read-only")

	tool, ok = tools.Resolve(t.Context(), "org-a", "pro", "gone")
	require.True(t, ok, "a tool the listing lacks still reaches CallToolInternal")
	assert.Equal(t, notReadOnly("x_org-a_pro_gone"), tool)

	_, ok = tools.Resolve(t.Context(), "org-b", "pro", "list_issues")
	assert.False(t, ok, "a namespace without a principal resolves no session-auth server")

	ph.err = errors.New("dex refused")
	before := len(lister.lookups())
	tool, ok = tools.Resolve(t.Context(), "org-a", "pro", "list_issues")
	require.True(t, ok)
	assert.Equal(t, notReadOnly("x_org-a_pro_list_issues"), tool, "a principal that cannot act lists nothing read-only")
	assert.Len(t, lister.lookups(), before, "nothing is looked up without the principal's context")
	ph.err = nil

	api.RegisterServerToolResolver(shared)
	tool, ok = tools.Resolve(t.Context(), "org-a", "pro", "list_issues")
	require.True(t, ok)
	assert.Equal(t, notReadOnly("x_org-a_pro_list_issues"), tool, "a resolver that lists no principal's tools resolves as before")
}

func TestHistoryRevisionsKeepTheSpec(t *testing.T) {
	var spec musterv1alpha1.ProcedureSpec
	require.NoError(t, yaml.Unmarshal([]byte(specD), &spec))
	store := HistoryRevisions{Store: history.NewMemory()}
	ctx := t.Context()
	r := StoredRevision{Namespace: ns, Procedure: "p", ProcedureUID: "uid-p", Generation: 3, Spec: spec, At: t0}
	require.NoError(t, store.Put(ctx, r))

	got, ok, err := store.Get(ctx, "uid-p", 3)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, r, got)
	_, ok, err = store.Get(ctx, "uid-p", 4)
	require.NoError(t, err)
	assert.False(t, ok)

	assert.Error(t, store.Put(ctx, StoredRevision{ProcedureUID: "uid-p", Generation: 0, Spec: spec, At: t0}),
		"the store's own checks apply")
}

func TestNewNeedsItsCollaborators(t *testing.T) {
	h := newHarness(t)
	full := h.c.cfg
	for name, change := range map[string]func(*Config){
		"client":    func(c *Config) { c.Client = nil },
		"namespace": func(c *Config) { c.Namespace = "" },
		"history":   func(c *Config) { c.History = nil },
		"revisions": func(c *Config) { c.Revisions = nil },
		"tools":     func(c *Config) { c.Tools = nil },
		"fence":     func(c *Config) { c.Fence = nil },
	} {
		t.Run(name, func(t *testing.T) {
			cfg := full
			change(&cfg)
			_, err := New(cfg)
			assert.ErrorContains(t, err, "needs")
		})
	}
	c, err := New(Config{Client: full.Client, Namespace: ns, History: full.History, Revisions: full.Revisions, Tools: full.Tools, Fence: full.Fence})
	require.NoError(t, err, "the clock, meter and hooks are optional")
	defer c.cfg.Track(TrackRun)()
	c.cfg.BusyProbe("x", nil)()
	assert.WithinDuration(t, time.Now(), c.now(), time.Minute, "the process's own clock by default")
}
