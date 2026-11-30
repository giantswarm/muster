package runs

import (
	"context"
	"fmt"
	"sync"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/durable/admission"
	"github.com/giantswarm/muster/v5/internal/durable/triggers"
	v1 "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"
)

// A server that requires per-session auth and serves the organization
// principal (spec.auth.principalAudience) lists no shared tools: its tools,
// and their readOnlyHint, are known only to the principal's own session. A
// Trigger reading such a server takes the hint from that listing.

const principalOrg = "org-a"

// principalLister is a server tool resolver as the aggregator answers: muster
// lists no shared tools for a server requiring per-session auth (stubResolver
// answers SessionAuth), and a server that serves the organization principal
// lists its tools, with their annotations, to that principal (listed, keyed
// "<namespace>/<server>.<tool>"). It records who each principal lookup was
// made as.
type principalLister struct {
	stubResolver
	listed map[string]api.ServerTool

	mu sync.Mutex
	as []string
}

func (l *principalLister) ResolvePrincipalServerTool(ctx context.Context, server, tool string) (api.ServerTool, bool) {
	p, ok := api.OrganizationPrincipalFromContext(ctx)
	l.mu.Lock()
	l.as = append(l.as, p.Subject())
	l.mu.Unlock()
	if !ok {
		return api.ServerTool{}, false
	}
	t, ok := l.listed[p.Namespace+"/"+server+"."+tool]
	return t, ok
}

func (l *principalLister) lookups() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.as...)
}

// principalBoard is the aggregator a board read reaches: it answers one item
// and records each call as "<principal> <exposed tool>".
type principalBoard struct {
	api.AggregatorHandler

	mu    sync.Mutex
	calls []string
}

func (b *principalBoard) CallToolInternal(ctx context.Context, name string, _ map[string]any) (*mcp.CallToolResult, error) {
	p, _ := api.OrganizationPrincipalFromContext(ctx)
	b.mu.Lock()
	b.calls = append(b.calls, p.Subject()+" "+name)
	b.mu.Unlock()
	return mcp.NewToolResultText(`{"items":[{"id":"i1","v":"1"}]}`), nil
}

func (b *principalBoard) made() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string(nil), b.calls...)
}

const listIssues = "x_" + principalOrg + "_pro_list_issues"

// principalSourceHarness runs the controller on the production Tools over a
// session-auth server pro in principalOrg, whose principal lists listed, with
// trusted as the dry run's trusted servers and a Procedure item of mode.
func principalSourceHarness(t *testing.T, listed map[string]api.ServerTool, trusted []string, mode string) (*harness, *principalLister, *principalBoard) {
	t.Helper()
	resolver, agg, principals := api.GetServerToolResolver(), api.GetAggregator(), api.GetOrganizationPrincipals()
	t.Cleanup(func() {
		api.RegisterServerToolResolver(resolver)
		api.RegisterAggregator(agg)
		api.RegisterOrganizationPrincipals(principals)
	})
	api.RegisterOrganizationPrincipals(&testPrincipals{p: orgPrincipal(principalOrg)})
	lister := &principalLister{
		stubResolver: stubResolver{principalOrg + "/pro.list_issues": {Exposed: listIssues, SessionAuth: true}},
		listed:       listed,
	}
	api.RegisterServerToolResolver(lister)
	board := &principalBoard{}
	api.RegisterAggregator(board)

	h := newHarness(t)
	h.trustedServers = trusted
	h.restart()
	h.c.cfg.Tools = APITools{}
	h.applyProcedureIn(principalOrg, "item", 1, "mode: "+mode+"\nstart: DONE\nstates: {DONE: {transitions: [{end: done}]}}\n")
	return h, lister, board
}

// pollBoard creates a Trigger of principalOrg reading pro.list_issues and
// reconciles it once.
func (h *harness) pollBoard(name string) v1.Trigger {
	h.t.Helper()
	nn := types.NamespacedName{Namespace: principalOrg, Name: name}
	tr := &v1.Trigger{
		ObjectMeta: metav1.ObjectMeta{Namespace: nn.Namespace, Name: nn.Name, Generation: 1},
		Spec: v1.TriggerSpec{
			Procedure: "item", Subject: "item.id",
			Source: v1.TriggerSource{Tool: "pro.list_issues", Items: "result.items", Key: "item.id", Version: "item.v"},
		},
	}
	require.NoError(h.t, h.client.Create(h.ctx, tr))
	require.NoError(h.t, h.c.reconcileTrigger(h.ctx, item{kindTrigger, nn}))
	var got v1.Trigger
	require.NoError(h.t, h.client.Get(h.ctx, nn, &got))
	return got
}

func TestASourceOnAPrincipalServerTakesItsHintFromThePrincipalsListing(t *testing.T) {
	readOnly := map[string]api.ServerTool{principalOrg + "/pro.list_issues": {Exposed: listIssues, ReadOnly: true, SessionAuth: true}}
	for name, tc := range map[string]struct {
		trusted []string
		mode    string
	}{
		"live":            {nil, "live"},
		"trusted dry run": {[]string{"pro"}, "dryRun"},
	} {
		t.Run(name, func(t *testing.T) {
			h, lister, board := principalSourceHarness(t, readOnly, tc.trusted, tc.mode)
			got := h.pollBoard("board")
			if got.Status.Condition != nil {
				assert.NotEqual(t, triggers.ConditionSourceRefused, got.Status.Condition.Type, got.Status.Condition.Reason)
			}
			assert.Equal(t, []string{"client:org-a-principal " + listIssues}, board.made(), "the board is read once, as the principal")
			assert.Contains(t, lister.lookups(), "client:org-a-principal", "the hint is the principal's listing's")
			var started v1.ProcedureRunList
			require.NoError(t, h.client.List(h.ctx, &started))
			assert.Len(t, started.Items, 1, "the item starts its run")
		})
	}
}

func TestASourceOnAPrincipalServerIsRefusedUnlessItsListingSaysReadOnly(t *testing.T) {
	for name, tc := range map[string]struct {
		listed  map[string]api.ServerTool
		trusted []string
		mode    string
		message string
	}{
		"listed not read-only": {
			listed: map[string]api.ServerTool{principalOrg + "/pro.list_issues": {Exposed: listIssues, SessionAuth: true}},
			mode:   "live", message: "pro.list_issues: readOnlyHint is false",
		},
		"not listed to the principal": {
			listed: map[string]api.ServerTool{},
			mode:   "live", message: "pro.list_issues: readOnlyHint is false",
		},
		"read-only on an untrusted server in a dry run": {
			listed: map[string]api.ServerTool{principalOrg + "/pro.list_issues": {Exposed: listIssues, ReadOnly: true, SessionAuth: true}},
			mode:   "dryRun", message: "server pro is not in procedures.dryRun.trustedServers",
		},
	} {
		t.Run(name, func(t *testing.T) {
			h, _, board := principalSourceHarness(t, tc.listed, tc.trusted, tc.mode)
			got := h.pollBoard("board")
			require.NotNil(t, got.Status.Condition)
			assert.Equal(t, triggers.ConditionSourceRefused, got.Status.Condition.Type)
			assert.Contains(t, got.Status.Condition.Reason, tc.message)
			assert.Empty(t, board.made(), "a refused source is never read")
		})
	}
}

// A run's named observation and a wait's own observe read the same way.
const (
	specNamedBoard = `
mode: %s
start: WAIT
escalate: ESCALATED
observe:
  issues:
    tool: pro.list_issues
    args: {board: "roadmap"}
states:
  WAIT:
    steps:
      - id: w
        waitUntil: "size(issues.items) == 1"
        deadline: 10m
        atDeadline: escalate
    transitions: [{end: done}]
  ESCALATED:
    transitions: [{end: escalated}]
`
	specWaitBoard = `
mode: %s
start: WAIT
escalate: ESCALATED
states:
  WAIT:
    steps:
      - id: ready
        observe: pro.list_issues
        args: {board: "roadmap"}
        waitUntil: "size(ready.items) == 1"
        deadline: 10m
        atDeadline: escalate
    transitions: [{end: done}]
  ESCALATED:
    transitions: [{end: escalated}]
`
)

func TestARunReadsAPrincipalServerAsThePrincipalListsIt(t *testing.T) {
	readOnly := map[string]api.ServerTool{principalOrg + "/pro.list_issues": {Exposed: listIssues, ReadOnly: true, SessionAuth: true}}
	notReadOnly := map[string]api.ServerTool{principalOrg + "/pro.list_issues": {Exposed: listIssues, SessionAuth: true}}
	for name, tc := range map[string]struct {
		spec    string
		listed  map[string]api.ServerTool
		trusted []string
		mode    string
		reason  string // the SourceRefused reason, "" when the read is made
	}{
		"named observe, read-only, live":              {specNamedBoard, readOnly, nil, "live", ""},
		"named observe, read-only, trusted dry run":   {specNamedBoard, readOnly, []string{"pro"}, "dryRun", ""},
		"named observe, read-only, untrusted dry run": {specNamedBoard, readOnly, nil, "dryRun", triggers.ReasonHintNotTrusted},
		"named observe, not read-only":                {specNamedBoard, notReadOnly, []string{"pro"}, "live", triggers.ReasonNotReadOnly},
		"wait observe, read-only, live":               {specWaitBoard, readOnly, nil, "live", ""},
		"wait observe, read-only, trusted dry run":    {specWaitBoard, readOnly, []string{"pro"}, "dryRun", ""},
		"wait observe, read-only, untrusted dry run":  {specWaitBoard, readOnly, nil, "dryRun", triggers.ReasonHintNotTrusted},
		"wait observe, not read-only":                 {specWaitBoard, notReadOnly, []string{"pro"}, "live", triggers.ReasonNotReadOnly},
	} {
		t.Run(name, func(t *testing.T) {
			h, _, board := principalSourceHarness(t, tc.listed, tc.trusted, tc.mode)
			h.applyProcedureIn(principalOrg, "board", 1, fmt.Sprintf(tc.spec, tc.mode))
			h.createRunIn(principalOrg, "board-1", "board", "roadmap")
			h.reconcileIn(principalOrg, "board-1")
			run := h.getIn(principalOrg, "board-1")
			cond := meta.FindStatusCondition(run.Status.Conditions, ConditionSourceRefused)
			if tc.reason != "" {
				require.NotNil(t, cond, "the read is refused")
				assert.Equal(t, tc.reason, cond.Reason)
				assert.Empty(t, board.made(), "a refused source is never read")
				assert.False(t, run.Status.Ended)
				return
			}
			assert.Nil(t, cond, "the read is made")
			assert.Equal(t, []string{"client:org-a-principal " + listIssues}, board.made(), "read once, as the principal")
			assert.True(t, run.Status.Ended)
			assert.Equal(t, "done", run.Status.Outcome)
		})
	}
}

// A Queue gate reads through the same path as a run's named observations.
func TestAQueueGateReadsAPrincipalServerAsThePrincipalListsIt(t *testing.T) {
	readOnly := map[string]api.ServerTool{principalOrg + "/pro.list_issues": {Exposed: listIssues, ReadOnly: true, SessionAuth: true}}
	notReadOnly := map[string]api.ServerTool{principalOrg + "/pro.list_issues": {Exposed: listIssues, SessionAuth: true}}
	for name, tc := range map[string]struct {
		listed  map[string]api.ServerTool
		trusted []string
		dryOnly bool
		read    bool
	}{
		"read-only, live queue":             {readOnly, nil, false, true},
		"read-only, trusted dry queue":      {readOnly, []string{"pro"}, true, true},
		"read-only, untrusted dry queue":    {readOnly, nil, true, false},
		"not read-only, live queue":         {notReadOnly, nil, false, false},
		"not read-only, trusted dry queue":  {notReadOnly, []string{"pro"}, true, false},
		"not listed to the principal, live": {map[string]api.ServerTool{}, nil, false, false},
	} {
		t.Run(name, func(t *testing.T) {
			h, _, board := principalSourceHarness(t, tc.listed, tc.trusted, "live")
			src := admission.Source{Tool: "pro.list_issues", Arguments: "{}"}
			queue := item{kindQueue, types.NamespacedName{Namespace: principalOrg, Name: "gated"}}
			want := map[admission.Source]bool{src: true}
			h.c.gateReadings(queue, want, tc.dryOnly)
			h.c.pollGate(h.ctx, sourceItem(principalOrg, src))
			got := h.c.gateReadings(queue, want, tc.dryOnly)
			if !tc.read {
				assert.NotContains(t, got, src, "the gate has no reading")
				assert.Empty(t, board.made(), "a refused gate source is never read")
				return
			}
			assert.Contains(t, got, src, "the gate has its reading")
			assert.Equal(t, []string{"client:org-a-principal " + listIssues}, board.made(), "read once, as the principal")
		})
	}
}
