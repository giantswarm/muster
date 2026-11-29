package runs

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	authv1 "k8s.io/api/authorization/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/giantswarm/muster/v5/internal/api"
)

func TestRunToolAuthorization(t *testing.T) {
	h := newHarness(t)
	p := runToolProvider(h, false)
	for _, tc := range []struct{ tool, verb, run string }{
		{api.ProcedureRunStart, "create", ""}, {api.ProcedureRunCancel, "patch", "example"},
		{api.ProcedureRunSignal, "patch", "example"}, {api.ProcedureRunGet, "get", "example"}, {api.ProcedureRunList, "list", ""},
	} {
		t.Run(tc.tool, func(t *testing.T) {
			reviewed := false
			p.caller = func(context.Context) (client.Client, string) {
				return interceptor.NewClient(h.client, interceptor.Funcs{Create: func(_ context.Context, _ client.WithWatch, obj client.Object, _ ...client.CreateOption) error {
					a := obj.(*authv1.SelfSubjectAccessReview).Spec.ResourceAttributes
					require.Equal(t, &authv1.ResourceAttributes{Verb: tc.verb, Group: "muster.giantswarm.io", Resource: "procedureruns", Namespace: "org-b", Name: tc.run}, a)
					reviewed = true
					return nil
				}}), ""
			}
			_, err := p.ExecuteTool(h.ctx, tc.tool, map[string]any{"namespace": "org-b", "run": tc.run})
			require.ErrorContains(t, err, "permission denied")
			require.True(t, reviewed)
		})
	}
	p.caller = func(context.Context) (client.Client, string) { return nil, "no session token" }
	_, err := p.ExecuteTool(h.ctx, api.ProcedureRunList, nil)
	require.ErrorContains(t, err, "no session token")
	// muster calling as itself lists the runs of its own namespace, and
	// does nothing else without a session.
	ctx := api.WithMusterCaller(h.ctx)
	_, err = p.ExecuteTool(ctx, api.ProcedureRunList, nil)
	require.NoError(t, err)
	_, err = p.ExecuteTool(ctx, api.ProcedureRunList, map[string]any{"namespace": "org-b"})
	require.ErrorContains(t, err, "no session token")
	_, err = p.ExecuteTool(ctx, api.ProcedureRunGet, map[string]any{"run": "example"})
	require.ErrorContains(t, err, "no session token")
}

func TestRunToolOrganization(t *testing.T) {
	h := newHarness(t)
	p := runToolProvider(h, false)
	registry := registerPrincipals(t)
	registry.p.Namespace = "org-a"
	registry.p.Issuer = "https://issuer.example"
	ctx := api.WithOrganizationPrincipal(h.ctx, registry.p)
	r, err := p.ExecuteTool(ctx, api.ProcedureRunStart, map[string]any{"procedure": "work", "subject": "board/a"})
	require.NoError(t, err)
	name := r.StructuredContent.(map[string]any)["run"]
	for _, tool := range []string{api.ProcedureRunGet, api.ProcedureRunList, api.ProcedureRunCancel} {
		_, err = p.ExecuteTool(ctx, tool, map[string]any{"run": name, "reason": "withdrawn"})
		require.NoError(t, err)
	}
	for _, tool := range []string{api.ProcedureRunStart, api.ProcedureRunCancel, api.ProcedureRunGet, api.ProcedureRunList} {
		_, err = p.ExecuteTool(ctx, tool, map[string]any{"namespace": "org-b", "run": name})
		require.ErrorContains(t, err, "principal may not")
	}
	_, err = p.ExecuteTool(ctx, api.ProcedureRunSignal, map[string]any{"run": name})
	require.ErrorContains(t, err, "patch permission")
	registry.p.Issuer = "https://different.example"
	_, err = p.ExecuteTool(ctx, api.ProcedureRunList, nil)
	require.ErrorContains(t, err, "principal may not")
}

func TestRunToolArguments(t *testing.T) {
	h := newHarness(t)
	p := runToolProvider(h, true)
	h.createRun("r", "work", "board/a")
	for _, test := range []struct {
		tool    string
		args    map[string]any
		message string
	}{
		{"unknown", nil, "unknown run tool"},
		{api.ProcedureRunList, map[string]any{"namespace": 1}, "namespace"},
		{api.ProcedureRunList, map[string]any{"namespace": "*"}, "invalid namespace"},
		{api.ProcedureRunStart, nil, "procedure"},
		{api.ProcedureRunStart, map[string]any{"procedure": "no/path", "subject": "a"}, "invalid procedure"},
		{api.ProcedureRunStart, map[string]any{"procedure": "work"}, "subject"},
		{api.ProcedureRunStart, map[string]any{"procedure": "work", "subject": "a", "args": "x"}, "JSON object"},
		{api.ProcedureRunCancel, map[string]any{"run": "r"}, "reason"},
		{api.ProcedureRunSignal, map[string]any{"run": "r"}, "name"},
		{api.ProcedureRunSignal, map[string]any{"run": "r", "name": "ok"}, "requires a value"},
		{api.ProcedureRunGet, nil, "run"},
		{api.ProcedureRunGet, map[string]any{"run": "missing"}, "not found"},
		{api.ProcedureRunList, map[string]any{"procedure": "work", "workflow": "other"}, "disagree"},
		{api.ProcedureRunList, map[string]any{"workflow": "work", "subjects": []any{"board/missing"}}, "waiting for subjects"},
		{api.ProcedureRunList, map[string]any{"subjects": "board/a"}, "array"},
		{api.ProcedureRunList, map[string]any{"subjects": []any{nil}}, "non-empty strings"},
	} {
		_, err := p.ExecuteTool(h.ctx, test.tool, test.args)
		require.ErrorContains(t, err, test.message)
	}
	for range 2 {
		_, err := p.ExecuteTool(h.ctx, api.ProcedureRunCancel, map[string]any{"run": "r", "reason": "withdrawn"})
		require.NoError(t, err)
	}
	_, err := p.ExecuteTool(h.ctx, api.ProcedureRunCancel, map[string]any{"run": "r", "reason": "another reason"})
	require.ErrorContains(t, err, "already requested")
	tools := p.GetTools()
	require.Len(t, tools, 5)
	for _, tool := range tools {
		read := tool.Name == api.ProcedureRunGet || tool.Name == api.ProcedureRunList
		require.Equal(t, read, *tool.Annotations.ReadOnlyHint)
		require.Contains(t, api.InputSchemaFromArgs(tool.Args).Properties, "namespace")
	}
}

func TestConcurrentRunTools(t *testing.T) {
	h := newHarness(t)
	p := runToolProvider(h, true)
	const writers = 4
	results := make(chan bool, writers)
	errs := make(chan error, writers)
	for range writers {
		go func() {
			r, err := p.ExecuteTool(h.ctx, api.ProcedureRunStart, map[string]any{"procedure": "work", "subject": "a"})
			if err == nil {
				results <- r.StructuredContent.(map[string]any)["created"].(bool)
			}
			errs <- err
		}()
	}
	for range writers {
		require.NoError(t, <-errs)
	}
	close(results)
	n := 0
	for created := range results {
		if created {
			n++
		}
	}
	require.Equal(t, 1, n)
	for i := range writers {
		go func() {
			_, err := p.ExecuteTool(h.ctx, api.ProcedureRunSignal, map[string]any{"run": "work-a-1", "name": fmt.Sprintf("s%d", i), "value": i})
			errs <- err
		}()
	}
	for range writers {
		require.NoError(t, <-errs)
	}
	st := h.get("work-a-1").Status
	require.JSONEq(t, `{"s0":0,"s1":1,"s2":2,"s3":3}`, string(st.Signals.Raw))
	require.Len(t, st.PendingHistory, writers)
}
