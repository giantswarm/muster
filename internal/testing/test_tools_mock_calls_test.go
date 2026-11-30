package testing

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/testing/mock"
)

const mockCallsInstance = "mock-calls"

// mockCallsFixture is a test tools handler over one instance with one
// recording HTTP mock, "fixture", and an MCP client connected to it the way
// muster's would be.
type mockCallsFixture struct {
	h       *TestToolsHandler
	manager *musterInstanceManager
	srv     *mock.HTTPServer
	caller  *client.Client
}

func newMockCallsFixture(t *testing.T) *mockCallsFixture {
	t.Helper()
	return newMockCallsFixtureAt(t, time.Time{})
}

func newMockCallsFixtureAt(t *testing.T, start time.Time) *mockCallsFixture {
	t.Helper()
	cfg := filepath.Join(t.TempDir(), "fixture.yaml")
	require.NoError(t, os.WriteFile(cfg, []byte(`tools:
  - name: open
    description: opens a pull request
    responses:
      - response: {number: 7}
  - name: check
    description: reads a status
    responses:
      - response: {status: running}
`), 0o600))
	srv, err := mock.NewHTTPServerFromConfig(cfg, mock.HTTPTransportStreamableHTTP, false)
	require.NoError(t, err)
	manager := &musterInstanceManager{
		logger:          NewSilentLogger(false, false),
		mockHTTPServers: map[string]map[string]*mock.HTTPServer{mockCallsInstance: {"fixture": srv}},
	}
	srv.SetClock(manager.scenarioClockFor(mockCallsInstance, start).Now)
	_, err = srv.Start(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { _ = srv.Stop(context.Background()) })

	caller, err := client.NewStreamableHttpClient(srv.Endpoint())
	require.NoError(t, err)
	t.Cleanup(func() { _ = caller.Close() })
	require.NoError(t, caller.Start(t.Context()))
	_, err = caller.Initialize(t.Context(), mcp.InitializeRequest{})
	require.NoError(t, err)

	instance := &MusterInstance{ID: mockCallsInstance, ClockStart: start, ExpectedMCPServers: []string{"fixture", "stdio-mock"}}
	h := NewTestToolsHandler(manager, instance, false, NewSilentLogger(false, false))
	return &mockCallsFixture{h: h, manager: manager, srv: srv, caller: caller}
}

// call calls tool on the fake with arguments and, when key is not "", the
// idempotency key in _meta.
func (f *mockCallsFixture) call(t *testing.T, tool, key string, arguments map[string]any) *mcp.CallToolResult {
	t.Helper()
	request := mcp.CallToolRequest{Params: mcp.CallToolParams{Name: tool, Arguments: arguments}}
	if key != "" {
		request.Params.Meta = mcp.NewMetaFromMap(map[string]any{api.IdempotencyKeyRequestMetaKey: key})
	}
	result, err := f.caller.CallTool(t.Context(), request)
	require.NoError(t, err)
	return result
}

func (f *mockCallsFixture) tool(t *testing.T, name string, args map[string]interface{}) map[string]interface{} {
	t.Helper()
	result, err := f.h.HandleTestTool(t.Context(), name, args)
	require.NoError(t, err)
	report, ok := result.(map[string]interface{})
	require.True(t, ok, "a %s answer is an object", name)
	return report
}

// jsonPathOf resolves a json_path in a test tool's answer the way a scenario's
// expectation does.
func jsonPathOf(t *testing.T, report map[string]interface{}, jsonPath string) interface{} {
	t.Helper()
	value, ok := (&testRunner{}).resolveJSONPath(report, jsonPath)
	require.True(t, ok, "json_path %q resolves", jsonPath)
	return value
}

func TestGetMockCallsAnswersWhatTheFakeRecorded(t *testing.T) {
	f := newMockCallsFixture(t)
	f.call(t, "open", "run-1/open/1", map[string]any{"title": "fix: x"})
	f.call(t, "open", "run-1/open/1", map[string]any{"title": "fix: x"})
	f.manager.scenarioClockFor(mockCallsInstance, time.Time{}).setOffset(time.Hour)
	f.call(t, "open", "run-2/open/1", map[string]any{"title": "fix: y"})
	f.call(t, "check", "", nil)

	report := f.tool(t, TestToolGetMockCalls, map[string]interface{}{"server": "fixture"})
	assert.Equal(t, true, report[api.FieldSuccess])
	assert.Equal(t, "tools/call", report["method"], "tools/call by default")
	assert.Equal(t, 4, jsonPathOf(t, report, "count"))
	assert.Equal(t, 2, jsonPathOf(t, report, "max_per_key"))
	assert.Equal(t, map[string]interface{}{"run-1/open/1": 2, "run-2/open/1": 1}, jsonPathOf(t, report, "keys"))
	assert.Equal(t, "fix: x", jsonPathOf(t, report, "calls.0.arguments.title"))
	assert.Equal(t, "run-1/open/1", jsonPathOf(t, report, "calls.1.key"))
	assert.Equal(t, "ok", jsonPathOf(t, report, "calls.1.answered"))
	assert.Equal(t, "", jsonPathOf(t, report, "calls.3.key"))
	assert.Equal(t, map[string]interface{}{}, jsonPathOf(t, report, "calls.3.arguments"))
	assert.Equal(t, "", jsonPathOf(t, report, "calls.3.principal"))

	at, err := time.Parse(time.RFC3339Nano, jsonPathOf(t, report, "calls.2.at").(string))
	require.NoError(t, err)
	assert.True(t, at.After(time.Now().Add(59*time.Minute)), "at is on the scenario clock, an hour on: %s", at)

	byTool := f.tool(t, TestToolGetMockCalls, map[string]interface{}{"server": "fixture", "tool": "open"})
	assert.Equal(t, 3, byTool["count"])
	byKey := f.tool(t, TestToolGetMockCalls, map[string]interface{}{"server": "fixture", "key": "run-1/open/1"})
	assert.Equal(t, 2, byKey["count"])
	assert.Equal(t, 2, byKey["max_per_key"])

	every := f.tool(t, TestToolGetMockCalls, map[string]interface{}{"server": "fixture", "method": "*"})
	assert.Equal(t, len(f.srv.Calls()), every["count"])
	assert.Greater(t, every["count"], 4, "the handshake is recorded too")
	listed := f.tool(t, TestToolGetMockCalls, map[string]interface{}{"server": "fixture", "method": "tools/list"})
	assert.Equal(t, 0, listed["count"])
	assert.NotContains(t, jsonPathOf(t, every, "calls.0"), "tool", "only a tools/call names a tool")
}

func TestGetMockCallsRefusesWhatItCannotRead(t *testing.T) {
	f := newMockCallsFixture(t)
	for _, tc := range []struct {
		args map[string]interface{}
		want string
	}{
		{map[string]interface{}{}, "server argument is required"},
		{map[string]interface{}{"server": "stdio-mock"}, "a stdio mock runs as a subprocess of muster serve and records nothing"},
		{map[string]interface{}{"server": "elsewhere"}, "mock server elsewhere not found"},
		{map[string]interface{}{"server": "fixture", "method": 3}, "method must be a string"},
		{map[string]interface{}{"server": "fixture", "tool": ""}, "tool must not be empty"},
	} {
		_, err := f.h.HandleTestTool(t.Context(), TestToolGetMockCalls, tc.args)
		require.ErrorContains(t, err, tc.want, "%v", tc.args)
	}
}

func TestSetAndClearMockToolFault(t *testing.T) {
	f := newMockCallsFixture(t)
	answer := f.tool(t, TestToolSetMockToolFault, map[string]interface{}{
		"server": "fixture", "tool": "open", "fault": "refusal", "times": 1, "message": "conflict: exists",
	})
	assert.Equal(t, "refusal", answer["fault"])
	assert.Equal(t, 1, answer["times"])
	assert.Equal(t, false, answer["until_cleared"])
	assert.Contains(t, answer[api.FieldMessage], "the next 1 call(s) of tool 'open'")

	result := f.call(t, "open", "k", nil)
	assert.True(t, result.IsError)
	assert.Equal(t, "conflict: exists", result.Content[0].(mcp.TextContent).Text)
	assert.False(t, f.call(t, "open", "k", nil).IsError, "the fault's one call is spent")

	answer = f.tool(t, TestToolSetMockToolFault, map[string]interface{}{"server": "fixture", "fault": "bug"})
	assert.Equal(t, true, answer["until_cleared"])
	assert.Equal(t, "", answer["tool"])
	assert.Contains(t, answer[api.FieldMessage], "every call until cleared of every tool")
	_, err := f.caller.CallTool(t.Context(), mcp.CallToolRequest{Params: mcp.CallToolParams{Name: "check"}})
	require.ErrorContains(t, err, "internal error")

	cleared := f.tool(t, TestToolClearMockToolFaults, map[string]interface{}{"server": "fixture"})
	assert.Equal(t, 2, cleared["cleared"], "the spent refusal and the bug")
	assert.Equal(t, 0, cleared["released"])
	assert.False(t, f.call(t, "check", "", nil).IsError)

	report := f.tool(t, TestToolGetMockCalls, map[string]interface{}{"server": "fixture"})
	assert.Equal(t, "refusal", jsonPathOf(t, report, "calls.0.answered"))
	assert.Equal(t, "ok", jsonPathOf(t, report, "calls.1.answered"))
	assert.Equal(t, "bug", jsonPathOf(t, report, "calls.2.answered"))
	assert.Equal(t, "ok", jsonPathOf(t, report, "calls.3.answered"))

	for _, tc := range []struct {
		args map[string]interface{}
		want string
	}{
		{map[string]interface{}{"fault": "bug"}, "server argument is required"},
		{map[string]interface{}{"server": "fixture"}, "fault argument is required"},
		{map[string]interface{}{"server": "fixture", "fault": "flaky"}, `unknown fault "flaky"`},
		{map[string]interface{}{"server": "fixture", "fault": "hang", "times": 0}, "times must be a positive integer"},
		{map[string]interface{}{"server": "fixture", "fault": "hang", "times": "2"}, "times must be a positive integer"},
		{map[string]interface{}{"server": "fixture", "fault": "hang", "tool": "opne"}, `serves no tool "opne"`},
		{map[string]interface{}{"server": "fixture", "fault": "hang", "message": 1}, "message must be a string"},
		{map[string]interface{}{"server": "stdio-mock", "fault": "hang"}, "records nothing"},
	} {
		_, err := f.h.HandleTestTool(t.Context(), TestToolSetMockToolFault, tc.args)
		require.ErrorContains(t, err, tc.want, "%v", tc.args)
	}
	_, err = f.h.HandleTestTool(t.Context(), TestToolClearMockToolFaults, map[string]interface{}{})
	require.ErrorContains(t, err, "server argument is required")
	_, err = f.h.HandleTestTool(t.Context(), TestToolClearMockToolFaults, map[string]interface{}{"server": "elsewhere"})
	require.ErrorContains(t, err, "not found")
}

func TestSetMockToolResponses(t *testing.T) {
	f := newMockCallsFixture(t)
	answer := f.tool(t, TestToolSetMockToolResponses, map[string]interface{}{
		"server": "fixture",
		"tool":   "check",
		"responses": []interface{}{
			map[string]interface{}{"condition": map[string]interface{}{"handle": "late"}, "response": map[string]interface{}{"status": "running"}},
			map[string]interface{}{"response": map[string]interface{}{"status": "done"}, "meta": map[string]interface{}{"nextPollMs": 1800000}},
		},
	})
	assert.Equal(t, 2, answer["responses"])

	result := f.call(t, "check", "", map[string]any{"handle": "early"})
	assert.Contains(t, result.Content[0].(mcp.TextContent).Text, "done")
	require.NotNil(t, result.Meta)
	assert.EqualValues(t, 1800000, result.Meta.AdditionalFields["nextPollMs"])
	assert.Contains(t, f.call(t, "check", "", map[string]any{"handle": "late"}).Content[0].(mcp.TextContent).Text, "running")

	for _, tc := range []struct {
		args map[string]interface{}
		want string
	}{
		{map[string]interface{}{"tool": "check"}, "server argument is required"},
		{map[string]interface{}{"server": "fixture"}, "tool argument is required"},
		{map[string]interface{}{"server": "fixture", "tool": "check"}, "responses argument is required"},
		{map[string]interface{}{"server": "fixture", "tool": "check", "responses": []interface{}{}}, "responses argument is required"},
		{map[string]interface{}{"server": "fixture", "tool": "check", "responses": []interface{}{"done"}}, "responses[0] must be an object"},
		{map[string]interface{}{"server": "fixture", "tool": "check", "responses": []interface{}{map[string]interface{}{"respone": 1}}}, "unknown key(s) respone"},
		{map[string]interface{}{"server": "fixture", "tool": "check", "responses": []interface{}{map[string]interface{}{"meta": 1}}}, "responses[0].meta must be an object"},
		{map[string]interface{}{"server": "fixture", "tool": "chek", "responses": []interface{}{map[string]interface{}{"response": 1}}}, `serves no tool "chek"`},
	} {
		_, err := f.h.HandleTestTool(t.Context(), TestToolSetMockToolResponses, tc.args)
		require.ErrorContains(t, err, tc.want, "%v", tc.args)
	}
}

// TestExtractToolConfigsReadsResponseMeta: the protected mocks' tools are
// read from mcp_servers by hand; a response's meta is read with the rest.
func TestExtractToolConfigsReadsResponseMeta(t *testing.T) {
	tools := (&musterInstanceManager{}).extractToolConfigs(map[string]interface{}{
		"tools": []interface{}{map[string]interface{}{
			"name": "check",
			"responses": []interface{}{
				map[string]interface{}{"response": "running", "meta": map[string]interface{}{"nextPollMs": 60000}, "delay": "1s", "error": "", "condition": map[string]interface{}{"a": 1}},
				"not a response",
			},
		}},
	})
	require.Len(t, tools, 1)
	require.Len(t, tools[0].Responses, 1)
	response := tools[0].Responses[0]
	assert.Equal(t, map[string]interface{}{"nextPollMs": 60000}, response.Meta)
	assert.Equal(t, "running", response.Response)
	assert.Equal(t, "1s", response.Delay)
	assert.Equal(t, map[string]interface{}{"a": 1}, response.Condition)
}

func TestScenarioClockFollowsTheOffsetAndGoesWithTheMocks(t *testing.T) {
	m := &musterInstanceManager{logger: NewSilentLogger(false, false)}
	c := m.scenarioClockFor("i", time.Time{})
	assert.Same(t, c, m.scenarioClockFor("i", time.Time{}))
	c.setOffset(2 * time.Hour)
	assert.True(t, c.Now().After(time.Now().Add(119*time.Minute)))

	m.stopMockHTTPServers(context.Background(), "i", nil)
	assert.NotSame(t, c, m.scenarioClockFor("i", time.Time{}), "a destroyed instance's clock is gone")
}

func TestRestartInstanceCrashMustBeABoolean(t *testing.T) {
	h := NewTestToolsHandler(&musterInstanceManager{}, &MusterInstance{ID: "i"}, false, NewSilentLogger(false, false))
	_, err := h.HandleTestTool(t.Context(), TestToolRestartInstance, map[string]interface{}{"crash": "yes"})
	require.ErrorContains(t, err, "crash must be a boolean")
}
