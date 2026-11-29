package call

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/durable/leader"
)

// scripted answers each request with the next of its answers and records the
// key and the other caller metadata each request carried.
type scripted struct {
	answers []answer
	keys    []any
	others  []any
	// onCall runs before each answer.
	onCall func(n int)
}

type answer struct {
	res *mcp.CallToolResult
	err error
}

func (s *scripted) CallTool(ctx context.Context, tool string, args map[string]any) (*mcp.CallToolResult, error) {
	meta := api.CallerMeta(ctx)
	s.keys = append(s.keys, meta[MetaKey])
	s.others = append(s.others, meta["example.com/other"])
	n := len(s.keys)
	if s.onCall != nil {
		s.onCall(n)
	}
	a := s.answers[min(n, len(s.answers))-1]
	return a.res, a.err
}

// fence is a leader.Fence that is open until closed.
type fence struct{ err error }

func (f *fence) Check() error { return f.err }

var _ leader.Fence = (*fence)(nil)

var (
	ok          = answer{res: mcp.NewToolResultText(`{"handle":"task-1"}`)}
	refused     = answer{res: mcp.NewToolResultError("not allowed")}
	unavailable = answer{err: errors.New("request failed with status 503: overloaded")}
)

func caller(tool Tool, f leader.Fence) *Caller {
	return &Caller{Tool: tool, Fence: f, Pause: func(int) time.Duration { return 0 }}
}

func TestKey(t *testing.T) {
	assert.Equal(t, "uid-1/STARTING/2/start", Key("uid-1", "STARTING", 2, "start"))
}

func TestClassify(t *testing.T) {
	outsideToolset := &api.OrganizationPrincipalCallRefusal{
		Tool: "x_org-a_deploy_deploy", Reason: "outside the toolset", Kind: api.OrganizationPrincipalCallOutsideToolset,
	}
	needsPerson := &api.OrganizationPrincipalCallRefusal{
		Tool: "x_org-a_notes_add", Reason: "needs a person", Kind: api.OrganizationPrincipalCallNeedsPerson,
	}
	dexDown := fmt.Errorf("act as org-a: %w", api.ErrOrganizationPrincipalUnavailable)
	actAsRefusal := Refuse(errors.New("organizationPrincipals org-a names no clientSecret"))
	hidden := fmt.Errorf("call: %w", api.NotVisible(errors.New("tool not found: x_org-b_notes_add")))

	for name, tc := range map[string]struct {
		res  *mcp.CallToolResult
		err  error
		want Class
	}{
		"answer":              {res: ok.res, want: OK},
		"no content":          {want: OK},
		"isError":             {res: refused.res, want: Refusal},
		"outside toolset":     {err: outsideToolset, want: Refusal},
		"needs person":        {err: needsPerson, want: Refusal},
		"permanent ActAs":     {err: actAsRefusal, want: Refusal},
		"server not visible":  {err: hidden, want: Refusal},
		"unknown method":      {err: fmt.Errorf("call: %w", mcp.ErrMethodNotFound), want: Bug},
		"invalid params":      {err: fmt.Errorf("call: %w", mcp.ErrInvalidParams), want: Bug},
		"internal error":      {err: mcp.ErrInternalError, want: Bug},
		"HTTP 503":            {err: unavailable.err, want: Transient},
		"Dex unavailable":     {err: dexDown, want: Transient},
		"timeout":             {err: context.DeadlineExceeded, want: Transient},
		"interrupted request": {err: mcp.ErrRequestInterrupted, want: Transient},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, Classify(tc.res, tc.err))
		})
	}
	assert.Nil(t, Refuse(nil))
	assert.True(t, IsRefusal(outsideToolset))
	assert.True(t, IsRefusal(actAsRefusal))
	assert.True(t, IsRefusal(hidden))
	assert.False(t, IsRefusal(dexDown))
	assert.False(t, IsRefusal(nil))
	assert.EqualError(t, actAsRefusal, "organizationPrincipals org-a names no clientSecret")
	assert.ErrorIs(t, actAsRefusal, errors.Unwrap(actAsRefusal))
}

func TestTransientFailuresAreRetriedWithTheSameKey(t *testing.T) {
	tool := &scripted{answers: []answer{unavailable, unavailable, ok}}
	ctx, err := api.WithCallerMeta(context.Background(), map[string]any{"example.com/other": "kept"})
	require.NoError(t, err)

	res, err := caller(tool, &fence{}).Call(ctx, Request{Tool: "fixture.mark", Key: "uid/STARTING/1/mark"})
	require.NoError(t, err)
	assert.Equal(t, OK, res.Class)
	assert.Equal(t, 3, res.Tries)
	assert.NoError(t, res.Err)
	assert.Equal(t, ok.res, res.Answer)
	assert.Equal(t, []any{"uid/STARTING/1/mark", "uid/STARTING/1/mark", "uid/STARTING/1/mark"}, tool.keys)
	assert.Equal(t, []any{"kept", "kept", "kept"}, tool.others, "other caller metadata is relayed too")
	assert.Nil(t, api.CallerMeta(ctx)[MetaKey], "the caller's context is not changed")
}

func TestRefusalsAndBugsAreNotRetried(t *testing.T) {
	principalRefusal := &api.OrganizationPrincipalCallRefusal{
		Tool: "x_org-a_deploy_deploy", Reason: "outside the toolset", Kind: api.OrganizationPrincipalCallOutsideToolset,
	}
	for name, tc := range map[string]struct {
		ans  answer
		want Class
	}{
		"refusal":           {ans: refused, want: Refusal},
		"principal refusal": {ans: answer{err: principalRefusal}, want: Refusal},
		"actAs refusal":     {ans: answer{err: Refuse(errors.New("no clientSecret"))}, want: Refusal},
		"hidden server":     {ans: answer{err: api.NotVisible(errors.New("tool not found: t"))}, want: Refusal},
		"bug":               {ans: answer{err: mcp.ErrInvalidParams}, want: Bug},
	} {
		t.Run(name, func(t *testing.T) {
			tool := &scripted{answers: []answer{tc.ans, ok}}
			res, err := caller(tool, &fence{}).Call(context.Background(), Request{Tool: "t", Key: "k"})
			require.NoError(t, err)
			assert.Equal(t, tc.want, res.Class)
			assert.Equal(t, 1, res.Tries)
			assert.Len(t, tool.keys, 1)
		})
	}
}

func TestACallThatKeepsFailingGivesUpAfterItsTries(t *testing.T) {
	tool := &scripted{answers: []answer{unavailable}}
	c := caller(tool, &fence{})
	c.Tries = 3
	res, err := c.Call(context.Background(), Request{Tool: "t", Key: "k"})
	require.NoError(t, err)
	assert.Equal(t, Transient, res.Class)
	assert.Equal(t, 3, res.Tries)
	assert.ErrorContains(t, res.Err, "503")
}

func TestAClosedFenceMakesNoRequest(t *testing.T) {
	tool := &scripted{answers: []answer{ok}}
	_, err := caller(tool, &fence{err: leader.ErrFenced}).Call(context.Background(), Request{Tool: "t", Key: "k"})
	require.ErrorIs(t, err, ErrFenced)
	require.ErrorIs(t, err, leader.ErrFenced)
	assert.Empty(t, tool.keys)
}

func TestAFenceThatClosesBetweenRetriesEndsTheCall(t *testing.T) {
	f := &fence{}
	tool := &scripted{answers: []answer{unavailable, ok}, onCall: func(int) { f.err = leader.ErrNotLeader }}
	res, err := caller(tool, f).Call(context.Background(), Request{Tool: "t", Key: "k"})
	require.NoError(t, err, "a request was made, so the result says how it ended")
	assert.Equal(t, Transient, res.Class)
	assert.Equal(t, 1, res.Tries)
	assert.Len(t, tool.keys, 1)
}

func TestAnEndedContextEndsTheCall(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := caller(&scripted{answers: []answer{ok}}, &fence{}).Call(ctx, Request{Tool: "t", Key: "k"})
	require.ErrorIs(t, err, ErrFenced)

	ctx, cancel = context.WithCancel(context.Background())
	tool := &scripted{answers: []answer{unavailable}, onCall: func(int) { cancel() }}
	c := &Caller{Tool: tool, Fence: &fence{}, Pause: func(int) time.Duration { return time.Hour }}
	res, err := c.Call(ctx, Request{Tool: "t", Key: "k"})
	require.NoError(t, err)
	assert.Equal(t, Transient, res.Class)
	assert.Equal(t, 1, res.Tries)
}

func TestACallNeedsAKey(t *testing.T) {
	_, err := caller(&scripted{answers: []answer{ok}}, &fence{}).Call(context.Background(), Request{Tool: "t"})
	assert.ErrorContains(t, err, "needs a key")
}

func TestDefaultPauseDoublesUpToACap(t *testing.T) {
	assert.Equal(t, 100*time.Millisecond, defaultPause(1))
	assert.Equal(t, 200*time.Millisecond, defaultPause(2))
	assert.Equal(t, 1600*time.Millisecond, defaultPause(5))
	assert.Equal(t, 1600*time.Millisecond, defaultPause(9))
}

func TestTheDefaultsApply(t *testing.T) {
	tool := &scripted{answers: []answer{ok}}
	res, err := (&Caller{Tool: tool, Fence: &fence{}}).Call(context.Background(), Request{Tool: "t", Key: "k"})
	require.NoError(t, err)
	assert.Equal(t, OK, res.Class)
}
