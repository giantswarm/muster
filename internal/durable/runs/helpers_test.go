package runs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/utils/clock"
	clocktesting "k8s.io/utils/clock/testing"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/yaml"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/durable/call"
	"github.com/giantswarm/muster/v5/internal/durable/history"
	musterv1alpha1 "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"
)

const ns = "muster"

var t0 = time.Date(2026, 11, 23, 9, 0, 0, 0, time.UTC)

// toolCall is one request a fake tool got.
type toolCall struct {
	namespace string
	exposed   string
	ref       string
	args      map[string]any
	key       any
	at        time.Time
	// as is the organization principal the call was made as; empty for
	// muster itself.
	as string
}

// answerFunc answers the nth request (from 1) of a tool.
type answerFunc func(n int, args map[string]any) (*mcp.CallToolResult, error)

// fakeTools serves fixture.mark, fixture.start, fixture.check (read-only)
// and fixture.notify, records every request and answers it with the tool's
// answer function. Tests can also register per-namespace tools and fake
// organization principals behind runs.Tools without global state.
type fakeTools struct {
	clock clock.PassiveClock

	mu           sync.Mutex
	readOnly     map[string]bool
	answers      map[string]answerFunc
	scoped       map[string]map[string]bool
	scopedAnswer map[string]map[string]answerFunc
	exposedToNS  map[string][2]string // exposed -> [namespace, ref]
	principals   map[string]api.OrganizationPrincipal
	actAsHook    func(ctx context.Context, namespace string, n int) (context.Context, api.OrganizationPrincipal, error)
	actAsCalls   map[string]int
	calls        []toolCall
	principal    string
	// onCall, when set, runs before each answer.
	onCall func(ref string)
	// called, when set, is sent each tool's ref after it answered.
	called chan string
}

func text(s string) answerFunc {
	return func(int, map[string]any) (*mcp.CallToolResult, error) { return mcp.NewToolResultText(s), nil }
}

func newFakeTools(clk clock.PassiveClock) *fakeTools {
	return &fakeTools{
		clock:     clk,
		principal: "muster",
		readOnly:  map[string]bool{"fixture.mark": false, "fixture.start": false, "fixture.check": true, "fixture.notify": false},
		answers: map[string]answerFunc{
			"fixture.mark":   text(`{"marked":true}`),
			"fixture.start":  text(`{"handle":"task-1"}`),
			"fixture.check":  text(`{"status":"running"}`),
			"fixture.notify": text(`{"posted":true}`),
		},
		scoped:       map[string]map[string]bool{},
		scopedAnswer: map[string]map[string]answerFunc{},
		exposedToNS:  map[string][2]string{},
		principals:   map[string]api.OrganizationPrincipal{},
		actAsCalls:   map[string]int{},
	}
}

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

func (f *fakeTools) Resolve(server, tool string) (string, bool, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	ro, ok := f.readOnly[server+"."+tool]
	return "x_" + server + "_" + tool, ro, ok
}

func (f *fakeTools) ResolveInNamespace(namespace, server, tool string) (string, bool, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	ref := server + "." + tool
	if tools, hasScoped := f.scoped[namespace]; hasScoped {
		ro, ok := tools[ref]
		if !ok {
			return "", false, false
		}
		exposed := "x_" + namespace + "_" + server + "_" + tool
		f.exposedToNS[exposed] = [2]string{namespace, ref}
		return exposed, ro, true
	}
	if _, hasPrincipal := f.principals[namespace]; hasPrincipal && namespace != ns {
		// An organization namespace with a fake principal never falls back
		// to muster's un-namespaced fixture tools unless explicitly served.
		return "", false, false
	}
	ro, ok := f.readOnly[ref]
	return "x_" + server + "_" + tool, ro, ok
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

func (f *fakeTools) CallTool(ctx context.Context, exposed string, args map[string]any) (*mcp.CallToolResult, error) {
	f.mu.Lock()
	var (
		callNS string
		ref    string
		answer answerFunc
	)
	if meta, ok := f.exposedToNS[exposed]; ok {
		callNS, ref = meta[0], meta[1]
		answer = f.scopedAnswer[callNS][ref]
	} else {
		ref = strings.Replace(strings.TrimPrefix(exposed, "x_"), "_", ".", 1)
		answer = f.answers[ref]
	}
	as := ""
	if p, ok := api.OrganizationPrincipalFromContext(ctx); ok {
		as = p.Subject()
	}
	f.calls = append(f.calls, toolCall{namespace: callNS, exposed: exposed, ref: ref, args: args, key: api.CallerMeta(ctx)[call.MetaKey], at: f.clock.Now(), as: as})
	n := 0
	for _, c := range f.calls {
		if c.namespace == callNS && c.ref == ref {
			n++
		}
	}
	onCall, called := f.onCall, f.called
	f.mu.Unlock()
	if onCall != nil {
		onCall(ref)
	}
	if answer == nil {
		return nil, fmt.Errorf("unknown tool %s", ref)
	}
	res, err := answer(n, args)
	if called != nil {
		called <- ref
	}
	return res, err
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

func (f *fakeTools) answer(ref string, a answerFunc) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.answers[ref] = a
}

// requests returns the requests made to the tool.
func (f *fakeTools) requests(ref string) []toolCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []toolCall
	for _, c := range f.calls {
		if c.ref == ref {
			out = append(out, c)
		}
	}
	return out
}

func (f *fakeTools) count(ref string) int { return len(f.requests(ref)) }

func (f *fakeTools) total() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

// fence is a leader.Fence that is open until closed.
type fence struct {
	mu  sync.Mutex
	err error
}

func (f *fence) Check() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.err
}

func (f *fence) set(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.err = err
}

// flakyHistory fails every append while failing is set.
type flakyHistory struct {
	history.Store
	mu      sync.Mutex
	failing bool
}

func (f *flakyHistory) Append(ctx context.Context, entries ...history.Entry) error {
	f.mu.Lock()
	failing := f.failing
	f.mu.Unlock()
	if failing {
		return errors.New("the database is away")
	}
	return f.Store.Append(ctx, entries...)
}

func (f *flakyHistory) fail(failing bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failing = failing
}

// harness is a controller over a fake API server, an in-memory history and
// fake tools, on a fake clock that starts at t0.
type harness struct {
	t       *testing.T
	ctx     context.Context
	client  ctrlclient.WithWatch
	clock   *clocktesting.FakeClock
	memory  *history.Memory
	history *flakyHistory
	tools   *fakeTools
	fence   *fence
	reader  *sdkmetric.ManualReader
	c       *Controller

	mu      sync.Mutex
	tracked map[string]int
}

func testScheme() *runtime.Scheme {
	scheme := runtime.NewScheme()
	utilruntime.Must(musterv1alpha1.AddToScheme(scheme))
	return scheme
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	clk := clocktesting.NewFakeClock(t0)
	memory := history.NewMemory()
	h := &harness{
		t:   t,
		ctx: t.Context(),
		client: fake.NewClientBuilder().WithScheme(testScheme()).
			WithIndex(&musterv1alpha1.ProcedureRun{}, musterv1alpha1.ProcedureRunProcedureField, func(o ctrlclient.Object) []string {
				return []string{o.(*musterv1alpha1.ProcedureRun).Spec.Procedure}
			}).
			WithStatusSubresource(&musterv1alpha1.Procedure{}, &musterv1alpha1.ProcedureRun{}, &musterv1alpha1.Trigger{}, &musterv1alpha1.Queue{}, &musterv1alpha1.Observation{}).Build(),
		clock:   clk,
		memory:  memory,
		history: &flakyHistory{Store: memory},
		tools:   newFakeTools(clk),
		fence:   &fence{},
		tracked: map[string]int{},
	}
	h.restart()
	return h
}

// restart replaces the controller with a new one over the same objects,
// history and tools, as a restarted process or a new leader would be.
func (h *harness) restart() {
	h.t.Helper()
	h.reader = sdkmetric.NewManualReader()
	c, err := New(Config{
		Client: h.client, Namespace: ns, History: h.history, Revisions: HistoryRevisions{Store: h.memory},
		Tools: h.tools, Fence: h.fence, Clock: h.clock,
		Meter: sdkmetric.NewMeterProvider(sdkmetric.WithReader(h.reader)).Meter("test"),
		Track: func(kind string) func() {
			h.mu.Lock()
			h.tracked[kind]++
			h.mu.Unlock()
			return func() {}
		},
	})
	require.NoError(h.t, err)
	c.callPause = func(int) time.Duration { return 0 }
	h.c = c
}

// intercept makes the controller reach the API server through funcs.
func (h *harness) intercept(funcs interceptor.Funcs) {
	h.c.cfg.Client = interceptor.NewClient(h.client, funcs)
}

func key(name string) types.NamespacedName { return types.NamespacedName{Namespace: ns, Name: name} }

// applyProcedure creates or updates the Procedure at generation and
// reconciles it.
func (h *harness) applyProcedure(name string, generation int64, src string) *musterv1alpha1.Procedure {
	h.t.Helper()
	var spec musterv1alpha1.ProcedureSpec
	require.NoError(h.t, yaml.Unmarshal([]byte(src), &spec))
	proc := &musterv1alpha1.Procedure{}
	err := h.client.Get(h.ctx, key(name), proc)
	switch {
	case apierrors.IsNotFound(err):
		proc = &musterv1alpha1.Procedure{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name, UID: types.UID("uid-" + name), Generation: generation},
			Spec:       spec,
		}
		require.NoError(h.t, h.client.Create(h.ctx, proc))
	default:
		require.NoError(h.t, err)
		proc.Spec, proc.Generation = spec, generation
		require.NoError(h.t, h.client.Update(h.ctx, proc))
	}
	require.NoError(h.t, h.c.ReconcileProcedure(h.ctx, key(name)))
	return h.procedure(name)
}

func (h *harness) procedure(name string) *musterv1alpha1.Procedure {
	h.t.Helper()
	proc := &musterv1alpha1.Procedure{}
	require.NoError(h.t, h.client.Get(h.ctx, key(name), proc))
	return proc
}

func (h *harness) createRun(name, procedure, subject string) {
	h.t.Helper()
	require.NoError(h.t, h.client.Create(h.ctx, &musterv1alpha1.ProcedureRun{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name, UID: types.UID("uid-" + name)},
		Spec:       musterv1alpha1.ProcedureRunSpec{Procedure: procedure, Subject: subject},
	}))
}

func (h *harness) get(name string) *musterv1alpha1.ProcedureRun {
	h.t.Helper()
	run := &musterv1alpha1.ProcedureRun{}
	require.NoError(h.t, h.client.Get(h.ctx, key(name), run))
	return run
}

// reconcile reconciles the run until it wants nothing at once.
func (h *harness) reconcile(name string) Requeue {
	h.t.Helper()
	for range 10 {
		req, err := h.c.ReconcileRun(h.ctx, key(name))
		require.NoError(h.t, err)
		if req != RequeueNow {
			return req
		}
	}
	h.t.Fatalf("run %s keeps asking to be reconciled at once", name)
	return RequeueNone
}

// drain reconciles everything queued, as Run's workers would, and returns
// the runs it reconciled.
func (h *harness) drain() []string {
	h.t.Helper()
	q := h.c.queue.Load().q
	var woke []string
	for q.Len() > 0 {
		it, _ := q.Get()
		q.Done(it)
		switch it.kind {
		case kindRun:
			woke = append(woke, it.key.Name)
			h.reconcile(it.key.Name)
		case kindTrigger:
			require.NoError(h.t, h.c.reconcileTrigger(h.ctx, it))
		case kindObservation:
			require.NoError(h.t, h.c.sources.reconcile(h.ctx, it.key))
		case kindProcedure:
			require.NoError(h.t, h.c.ReconcileProcedure(h.ctx, it.key))
		}
	}
	return woke
}

// rows returns the run's history as kind:state:step, checking that its
// sequence has no gaps.
func (h *harness) rows(name string) string {
	h.t.Helper()
	entries, err := h.memory.List(h.ctx, "uid-"+name)
	require.NoError(h.t, err)
	var out []string
	for i, e := range entries {
		require.Equal(h.t, int64(i+1), e.Seq, "the history of %s has a gap", name)
		out = append(out, fmt.Sprintf("%s:%s:%s", e.Kind, e.State, e.Step))
	}
	return strings.Join(out, ",")
}

func (h *harness) trackedCount(kind string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.tracked[kind]
}

func results(t *testing.T, run *musterv1alpha1.ProcedureRun) map[string]any {
	t.Helper()
	out := map[string]any{}
	if run.Status.Results != nil {
		require.NoError(t, json.Unmarshal(run.Status.Results.Raw, &out))
	}
	return out
}
