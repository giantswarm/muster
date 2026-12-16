package musterevents

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	clocktesting "k8s.io/utils/clock/testing"

	"github.com/giantswarm/muster/v5/internal/api"
)

// fakeTools is the caller's tools: list_issues (read-only), whose answer a
// test sets, and close_issue (not read-only).
type fakeTools struct {
	api.MetaToolsDataProvider
	answer *mcp.CallToolResult
	err    error
	calls  []map[string]any
}

func (f *fakeTools) ListToolsForContext(context.Context) []mcp.Tool {
	readOnly := mcp.NewTool("x_pro_list_issues", mcp.WithReadOnlyHintAnnotation(true))
	write := mcp.NewTool("x_pro_close_issue", mcp.WithReadOnlyHintAnnotation(false))
	return []mcp.Tool{readOnly, write, mcp.NewTool("x_pro_no_hint")}
}

func (f *fakeTools) CallToolInternal(_ context.Context, _ string, args map[string]any) (*mcp.CallToolResult, error) {
	f.calls = append(f.calls, args)
	return f.answer, f.err
}

// issues answers the issues as JSON text, each {"id", "title"}.
func (f *fakeTools) issues(pairs ...string) {
	var items []map[string]string
	for i := 0; i+1 < len(pairs); i += 2 {
		items = append(items, map[string]string{"id": pairs[i], "title": pairs[i+1]})
	}
	raw, _ := json.Marshal(map[string]any{"issues": items})
	f.answer, f.err = mcp.NewToolResultText(string(raw)), nil
}

func withTools(t *testing.T) *fakeTools {
	t.Helper()
	f := &fakeTools{}
	saved := api.GetMetaToolsDataProvider()
	api.RegisterMetaToolsDataProvider(f)
	t.Cleanup(func() { api.RegisterMetaToolsDataProvider(saved) })
	return f
}

var issueArgs = map[string]any{"tool": "x_pro_list_issues", "arguments": map[string]any{"board": "b1"}, "items": ".issues", "key": ".id"}

func pollTool(t *testing.T, args map[string]any, cursor *string) *api.MCPEventPollResult {
	t.Helper()
	res, err := pollToolErr(args, cursor, 0)
	require.NoError(t, err)
	require.NotNil(t, res.Cursor)
	return res
}

func pollToolErr(args map[string]any, cursor *string, maxEvents int) (*api.MCPEventPollResult, error) {
	req := api.MCPEventPollRequest{Name: ToolChangedEventName, Arguments: args, Cursor: cursor}
	if maxEvents > 0 {
		req.MaxEvents = &maxEvents
	}
	return toolChangedSource{clock: clocktesting.NewFakeClock(t0), metrics: newMetrics()}.PollEvents(context.Background(), req)
}

// keys are the keys of a poll's items.
func keys(t *testing.T, res *api.MCPEventPollResult) []string {
	t.Helper()
	out := []string{}
	for _, o := range res.Events {
		var d toolChangedData
		require.NoError(t, json.Unmarshal(o.Data, &d))
		assert.Equal(t, shortHash(d.Key, d.Version), o.EventID)
		out = append(out, d.Key)
	}
	return out
}

func TestToolChangedFiresForNewAndChangedItems(t *testing.T) {
	tools := withTools(t)
	tools.issues("1", "first", "2", "second")
	first := pollTool(t, issueArgs, nil)
	assert.Equal(t, []string{"1", "2"}, keys(t, first), "the first poll fires for every item there is")
	assert.Equal(t, int64(time.Minute/time.Millisecond), *first.NextPollMs)
	assert.Equal(t, map[string]any{"board": "b1"}, tools.calls[0], "the tool is called with the subscription's arguments")
	var data toolChangedData
	require.NoError(t, json.Unmarshal(first.Events[0].Data, &data))
	assert.Equal(t, map[string]any{"id": "1", "title": "first"}, data.Item)
	assert.Equal(t, "2026-12-07T06:30:00Z", first.Events[0].Timestamp)

	same := pollTool(t, issueArgs, first.Cursor)
	assert.Empty(t, same.Events, "an unchanged answer fires nothing")

	tools.issues("1", "first, edited", "2", "second", "3", "third")
	changed := pollTool(t, issueArgs, same.Cursor)
	assert.Equal(t, []string{"1", "3"}, keys(t, changed), "a changed version and a new key fire")

	tools.issues("3", "third")
	gone := pollTool(t, issueArgs, changed.Cursor)
	assert.Empty(t, gone.Events, "items that disappear fire nothing")
	tools.issues("2", "second", "3", "third")
	back := pollTool(t, issueArgs, gone.Cursor)
	assert.Equal(t, []string{"2"}, keys(t, back), "an item that comes back is new again")
}

type savedSignInTools struct {
	api.MetaToolsDataProvider
	moved              bool
	platformChallenges int
}

func (*savedSignInTools) ListToolsForContext(context.Context) []mcp.Tool {
	return []mcp.Tool{mcp.NewTool("core_auth_login", mcp.WithReadOnlyHintAnnotation(true))}
}

func (s *savedSignInTools) CallToolInternal(ctx context.Context, _ string, args map[string]any) (*mcp.CallToolResult, error) {
	if args["server"] != "slack" {
		return mcp.NewToolResultError("unexpected server"), nil
	}
	if s.moved {
		if api.UsesExactMCPServerKeys(ctx) {
			return mcp.NewToolResultError("Server 'slack' not found"), nil
		}
		s.platformChallenges++
	}
	return mcp.NewToolResultText(`{"items":[{"id":"slack"}]}`), nil
}

func TestToolChangedKeepsSavedServerKeysAfterAMove(t *testing.T) {
	tools := &savedSignInTools{}
	saved := api.GetMetaToolsDataProvider()
	api.RegisterMetaToolsDataProvider(tools)
	t.Cleanup(func() { api.RegisterMetaToolsDataProvider(saved) })
	args := map[string]any{
		"tool": "core_auth_login", "arguments": map[string]any{"server": "slack"},
		"items": ".items", "key": ".id",
	}
	first := pollTool(t, args, nil)
	assert.Equal(t, []string{"slack"}, keys(t, first))

	tools.moved = true
	_, err := pollToolErr(args, first.Cursor, 0)
	require.ErrorContains(t, err, "Server 'slack' not found")
	assert.Zero(t, tools.platformChallenges)
}

func TestToolChangedPagesAndSkipsWhatExists(t *testing.T) {
	tools := withTools(t)
	tools.issues("1", "a", "2", "b", "3", "c")
	quiet := map[string]any{"tool": "x_pro_list_issues", "items": ".issues", "key": ".id", "version": ".title", "includeExisting": false, "interval": "10s"}
	first := pollTool(t, quiet, nil)
	assert.Empty(t, first.Events, "includeExisting false fires nothing for what exists")
	assert.Equal(t, int64(10_000), *first.NextPollMs)

	tools.issues("1", "A", "2", "B", "3", "C", "4", "d")
	page, err := pollToolErr(quiet, first.Cursor, 2)
	require.NoError(t, err)
	assert.Equal(t, []string{"1", "2"}, keys(t, page))
	assert.True(t, page.HasMore)
	var data toolChangedData
	require.NoError(t, json.Unmarshal(page.Events[1].Data, &data))
	assert.Equal(t, "B", data.Version, "the version is what the version expression yields")
	rest := pollTool(t, quiet, page.Cursor)
	assert.Equal(t, []string{"3", "4"}, keys(t, rest), "the next page has the rest")
	assert.False(t, rest.HasMore)
}

func TestToolChangedRefusesWhatItCannotPoll(t *testing.T) {
	tools := withTools(t)
	tools.issues("1", "a")
	other := pollTool(t, map[string]any{"tool": "x_pro_list_issues", "items": ".issues", "key": ".title"}, nil)
	bad := "not a cursor"
	for name, c := range map[string]struct {
		args   map[string]any
		cursor *string
		says   string
	}{
		"tool not visible": {args: map[string]any{"tool": "x_hidden", "key": ".id"}, says: "not one you can call"},
		"not read-only":    {args: map[string]any{"tool": "x_pro_close_issue", "key": ".id"}, says: "readOnlyHint"},
		"no hint":          {args: map[string]any{"tool": "x_pro_no_hint", "key": ".id"}, says: "readOnlyHint"},
		"no tool":          {args: map[string]any{"key": ".id"}, says: "tool is required"},
		"no key":           {args: map[string]any{"tool": "x_pro_list_issues"}, says: "key is required"},
		"bad jq":           {args: map[string]any{"tool": "x_pro_list_issues", "key": ".id |"}, says: "no jq expression"},
		"bad interval":     {args: map[string]any{"tool": "x_pro_list_issues", "key": ".id", "interval": "often"}, says: "no duration"},
		"short interval":   {args: map[string]any{"tool": "x_pro_list_issues", "key": ".id", "interval": "1s"}, says: "minimum"},
		"unknown argument": {args: map[string]any{"tool": "x_pro_list_issues", "key": ".id", "every": "1m"}, says: "unknown field"},
		"garbage cursor":   {args: issueArgs, cursor: &bad, says: "invalid cursor"},
		"another's cursor": {args: issueArgs, cursor: other.Cursor, says: "other tool, arguments"},
	} {
		_, err := pollToolErr(c.args, c.cursor, 0)
		e, ok := api.AsMCPEventError(err)
		require.True(t, ok, "%s: %v", name, err)
		assert.Equal(t, mcp.INVALID_PARAMS, e.Code, name)
		assert.Contains(t, e.Message, c.says, name)
	}
}

// gate refuses every call outside the toolset it names.
type gate struct{ allowed string }

func (g gate) RefuseOutsideToolset(_ context.Context, name string, _ map[string]any) error {
	if name != g.allowed {
		return fmt.Errorf("%s is outside the toolset", name)
	}
	return nil
}

func TestToolChangedStaysInTheRequestsToolset(t *testing.T) {
	tools := withTools(t)
	tools.issues("1", "a")
	saved := api.GetToolsetGate()
	t.Cleanup(func() { api.RegisterToolsetGate(saved) })

	api.RegisterToolsetGate(gate{allowed: "x_pro_list_issues"})
	assert.Len(t, pollTool(t, issueArgs, nil).Events, 1)
	api.RegisterToolsetGate(gate{allowed: "x_other"})
	_, err := pollToolErr(issueArgs, nil, 0)
	e, ok := api.AsMCPEventError(err)
	require.True(t, ok, "%v", err)
	assert.Equal(t, mcp.INVALID_PARAMS, e.Code)
	assert.Contains(t, e.Message, "outside the toolset")
}

func TestToolChangedFailsWithoutAnEmptyAnswer(t *testing.T) {
	tools := withTools(t)
	tools.issues("1", "a")
	first := pollTool(t, issueArgs, nil)
	for name, set := range map[string]func(){
		"call fails":      func() { tools.answer, tools.err = nil, errors.New("connection refused") },
		"tool error":      func() { tools.answer, tools.err = mcp.NewToolResultError("rate limited"), nil },
		"no answer":       func() { tools.answer, tools.err = nil, nil },
		"items not array": func() { tools.answer, tools.err = mcp.NewToolResultText(`{"issues": {"id": 1}}`), nil },
		"key not string":  func() { tools.answer, tools.err = mcp.NewToolResultText(`{"issues": [{"id": {"n": 1}}]}`), nil },
	} {
		set()
		_, err := pollToolErr(issueArgs, first.Cursor, 0)
		require.Error(t, err, name)
		e, ok := api.AsMCPEventError(err)
		assert.False(t, ok && e.Code == mcp.INVALID_PARAMS, "%s is retried, not a refused subscription: %v", name, err)
	}
	tools.answer, tools.err = nil, &api.OrganizationPrincipalCallRefusal{Tool: "x_pro_list_issues", Reason: "outside the toolset"}
	_, err := pollToolErr(issueArgs, first.Cursor, 0)
	e, ok := api.AsMCPEventError(err)
	require.True(t, ok)
	assert.Equal(t, api.MCPEventsForbidden, e.Code, "a principal's refused call is Forbidden")
}

func TestToolChangedReadsStructuredContentAndScalarKeys(t *testing.T) {
	tools := withTools(t)
	tools.answer = &mcp.CallToolResult{StructuredContent: map[string]any{"items": []any{map[string]any{"n": 7}, map[string]any{"n": 7}, map[string]any{"n": true}}}}
	res := pollTool(t, map[string]any{"tool": "x_pro_list_issues", "items": ".items", "key": ".n"}, nil)
	assert.Equal(t, []string{"7", "true"}, keys(t, res), "a number or boolean key is its JSON; a repeated key counts once")

	tools.answer = &mcp.CallToolResult{Content: []mcp.Content{mcp.NewTextContent(`[1]`), mcp.NewTextContent("plain")}}
	both := pollTool(t, map[string]any{"tool": "x_pro_list_issues", "key": "tostring"}, nil)
	assert.Equal(t, []string{"[1]", "plain"}, keys(t, both), "several contents are an array of them")
}

func TestToolChangedCursorIsCapped(t *testing.T) {
	tools := withTools(t)
	var b strings.Builder
	b.WriteString(`{"issues": [`)
	for i := 0; i < 30000; i++ {
		if i > 0 {
			b.WriteString(",")
		}
		fmt.Fprintf(&b, `{"id": "%d-%x"}`, i, i*7919*104729)
	}
	b.WriteString("]}")
	tools.answer = mcp.NewToolResultText(b.String())
	// Without includeExisting the first snapshot holds every item at once.
	all := map[string]any{"tool": "x_pro_list_issues", "items": ".issues", "key": ".id", "includeExisting": false}
	_, err := pollToolErr(all, nil, 0)
	e, ok := api.AsMCPEventError(err)
	require.True(t, ok, "%v", err)
	assert.Equal(t, api.MCPEventsResourceExhausted, e.Code)
	assert.Contains(t, e.Message, "256 KiB")
}

func TestToolChangedCursorRoundTrip(t *testing.T) {
	versions := map[string]string{"a": "1", "b": "2"}
	cursor, err := encodeCursor(snapshot{Subscription: "s1", Versions: versions})
	require.NoError(t, err)
	got, err := decodeCursor(cursor, "s1")
	require.NoError(t, err)
	assert.Equal(t, versions, got)
	empty, err := encodeCursor(snapshot{Subscription: "s1"})
	require.NoError(t, err)
	none, err := decodeCursor(empty, "s1")
	require.NoError(t, err)
	assert.Empty(t, none)
	_, err = decodeCursor(cursor, "s2")
	assert.Error(t, err)
	_, err = decodeCursor(strings.Repeat("A", MaxToolChangedCursorBytes+1), "s1")
	assert.Error(t, err)
	_, err = decodeCursor("AAAA", "s1")
	assert.Error(t, err)
}

func TestToolChangedIsListed(t *testing.T) {
	types, err := toolChangedSource{}.ListEventTypes(context.Background())
	require.NoError(t, err)
	require.Len(t, types, 1)
	assert.Equal(t, ToolChangedEventName, types[0].Name)
	assert.True(t, json.Valid(types[0].InputSchema))
	assert.True(t, json.Valid(types[0].PayloadSchema))
	assert.Nil(t, toolChangedSource{}.WatchEvents(context.Background(), ToolChangedEventName, nil))
}

func TestRegisterServesBothTypes(t *testing.T) {
	Register(Options{})
	t.Cleanup(func() {
		api.RegisterMCPEventSource(ScheduleEventName, nil)
		api.RegisterMCPEventSource(ToolChangedEventName, nil)
	})
	var names []string
	for _, s := range api.MCPEventSources() {
		types, _ := s.ListEventTypes(context.Background())
		for _, et := range types {
			names = append(names, et.Name)
		}
	}
	assert.Subset(t, names, []string{ScheduleEventName, ToolChangedEventName})
}
