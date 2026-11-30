package runs

import (
	"context"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/yaml"

	"github.com/giantswarm/muster/v5/internal/api"
	v1 "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"
)

// The fake tools' organization namespaces and principals, and the harness's
// helpers for objects outside muster's namespace.

func (f *fakeTools) setPrincipal(p api.OrganizationPrincipal) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.principals[p.Namespace] = p
}

func (f *fakeTools) serveIn(namespace, ref string, readOnly bool, fn answerFunc) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.scoped[namespace] == nil {
		f.scoped[namespace] = map[string]bool{}
		f.scopedAnswer[namespace] = map[string]answerFunc{}
	}
	f.scoped[namespace][ref] = readOnly
	f.scopedAnswer[namespace][ref] = fn
}

func (f *fakeTools) Resolve(_ context.Context, namespace, server, tool string) (api.ServerTool, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	ref := server + "." + tool
	if tools, hasScoped := f.scoped[namespace]; hasScoped {
		ro, ok := tools[ref]
		if !ok {
			return api.ServerTool{}, false
		}
		exposed := "x_" + namespace + "_" + server + "_" + tool
		f.exposedToNS[exposed] = [2]string{namespace, ref}
		return api.ServerTool{Exposed: exposed, ReadOnly: ro, DestructiveHint: f.destructive[ref], IdempotentHint: f.idempotent[ref]}, true
	}
	if _, hasPrincipal := f.principals[namespace]; hasPrincipal && namespace != ns {
		// An organization namespace with a fake principal never falls back
		// to muster's un-namespaced fixture tools unless explicitly served.
		return api.ServerTool{}, false
	}
	ro, ok := f.readOnly[ref]
	if !ok {
		return api.ServerTool{}, false
	}
	return api.ServerTool{Exposed: "x_" + server + "_" + tool, ReadOnly: ro, DestructiveHint: f.destructive[ref], IdempotentHint: f.idempotent[ref]}, true
}

func (f *fakeTools) Principal(namespace string) (string, bool) {
	f.mu.Lock()
	p, ok := f.principals[namespace]
	fallback := f.principal
	f.mu.Unlock()
	if ok {
		return p.Subject(), true
	}
	if subject, ok := (APITools{}).Principal(namespace); ok {
		return subject, true
	}
	return fallback, false
}

func (f *fakeTools) ActAs(ctx context.Context, namespace string) (context.Context, api.OrganizationPrincipal, error) {
	f.mu.Lock()
	f.actAsCalls[namespace]++
	n := f.actAsCalls[namespace]
	hook := f.actAsHook
	p, ok := f.principals[namespace]
	f.mu.Unlock()
	if hook != nil {
		return hook(ctx, namespace, n)
	}
	if ok {
		return api.WithOrganizationPrincipal(ctx, p), p, nil
	}
	return (APITools{}).ActAs(ctx, namespace)
}

func (f *fakeTools) requestsIn(namespace, ref string) []toolCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []toolCall
	for _, c := range f.calls {
		if c.namespace == namespace && c.ref == ref {
			out = append(out, c)
		}
	}
	return out
}

func (f *fakeTools) callsIn(namespace string) []toolCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []toolCall
	for _, c := range f.calls {
		if c.namespace == namespace {
			out = append(out, c)
		}
	}
	return out
}

func (f *fakeTools) actAsCount(namespace string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.actAsCalls[namespace]
}

func orgPrincipal(org string) api.OrganizationPrincipal {
	return api.OrganizationPrincipal{
		Organization:    org,
		Namespace:       org,
		ClientID:        org + "-principal",
		Issuer:          "https://dex.example.com",
		Toolset:         []string{"server:" + org + "/notes"},
		MusterNamespace: ns,
	}
}

func (h *harness) applyProcedureIn(namespace, name string, generation int64, src string) *v1.Procedure {
	h.t.Helper()
	var spec v1.ProcedureSpec
	require.NoError(h.t, yaml.Unmarshal([]byte(src), &spec))
	proc := &v1.Procedure{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name, UID: types.UID("uid-" + namespace + "-" + name), Generation: generation},
		Spec:       spec,
	}
	require.NoError(h.t, h.client.Create(h.ctx, proc))
	require.NoError(h.t, h.c.ReconcileProcedure(h.ctx, types.NamespacedName{Namespace: namespace, Name: name}))
	require.NoError(h.t, h.client.Get(h.ctx, types.NamespacedName{Namespace: namespace, Name: name}, proc))
	require.Equal(h.t, generation, proc.Status.CurrentRevision, "procedure %s/%s failed to accept: %+v", namespace, name, proc.Status.Conditions)
	return proc
}

func (h *harness) createRunIn(namespace, name, procedure, subject string) *v1.ProcedureRun {
	h.t.Helper()
	run := &v1.ProcedureRun{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name, UID: types.UID("uid-" + namespace + "-" + name)},
		Spec:       v1.ProcedureRunSpec{Procedure: procedure, Subject: subject},
	}
	require.NoError(h.t, h.client.Create(h.ctx, run))
	return run
}

func (h *harness) reconcileIn(namespace, name string) Requeue {
	h.t.Helper()
	k := types.NamespacedName{Namespace: namespace, Name: name}
	for range 10 {
		req, err := h.c.ReconcileRun(h.ctx, k)
		require.NoError(h.t, err)
		if req != RequeueNow {
			return req
		}
	}
	h.t.Fatalf("run %s/%s keeps asking to be reconciled at once", namespace, name)
	return RequeueNone
}

func (h *harness) getIn(namespace, name string) *v1.ProcedureRun {
	h.t.Helper()
	run := &v1.ProcedureRun{}
	require.NoError(h.t, h.client.Get(h.ctx, types.NamespacedName{Namespace: namespace, Name: name}, run))
	return run
}
