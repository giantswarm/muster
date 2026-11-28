package mock

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/muster/v5/internal/api"
)

// recorderTools is the configuration of the recording tests' plain mock: a
// tool whose response carries a `_meta` rendered from the call's arguments.
const recorderTools = `tools:
  - name: open
    description: opens a pull request
    responses:
      - response: {number: 7}
        meta: {nextPollMs: 120000, subject: "{{ .title }}"}
  - name: check
    description: reads a status
    responses:
      - response: {status: running}
`

// fixedNow is the scenario clock of the recording tests.
var fixedNow = time.Date(2026, 11, 23, 9, 0, 0, 0, time.UTC)

func startRecordingMock(t *testing.T, transport HTTPTransportType) *HTTPServer {
	t.Helper()
	cfg := filepath.Join(t.TempDir(), "fixture.yaml")
	require.NoError(t, os.WriteFile(cfg, []byte(recorderTools), 0o600))
	srv, err := NewHTTPServerFromConfig(cfg, transport, false)
	require.NoError(t, err)
	srv.SetClock(func() time.Time { return fixedNow })
	ctx := context.Background()
	_, err = srv.Start(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = srv.Stop(ctx) })
	readyCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	require.NoError(t, srv.WaitForReady(readyCtx))
	return srv
}

// unsignedJWT is a JWT-shaped bearer whose payload names sub; the recorder
// reads it without checking a signature.
func unsignedJWT(sub string) string {
	enc := base64.RawURLEncoding.EncodeToString
	return enc([]byte(`{"alg":"none"}`)) + "." + enc([]byte(fmt.Sprintf(`{"sub":%q}`, sub))) + ".sig"
}

// toolCallBody is a tools/call of tool with arguments and an idempotency key
// in its _meta ("" for none).
func toolCallBody(id int, tool, arguments, key string) string {
	meta := `"traceparent":"00-abc-def-01"`
	if key != "" {
		meta += fmt.Sprintf(`,%q:%q`, api.IdempotencyKeyRequestMetaKey, key)
	}
	return fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":%q,"arguments":%s,"_meta":{%s}}}`, id, tool, arguments, meta)
}

// initializedSession opens a session on the mock and returns its id.
func initializedSession(t *testing.T, srv *HTTPServer) string {
	t.Helper()
	status, session, _ := mcpPost(t, srv.Endpoint(), initializeBody, "", "")
	require.Equal(t, http.StatusOK, status)
	require.NotEmpty(t, session)
	return session
}

// TestHTTPServerRecordsEveryMessage: every JSON-RPC message with a method is
// recorded in order -- requests and notifications alike -- with the
// tools/call's tool, arguments, idempotency key and whole _meta, the
// bearer's unverified sub, the scenario clock's time and how it was answered.
// A response the client sends the server and a session's DELETE carry no
// method and are not recorded.
func TestHTTPServerRecordsEveryMessage(t *testing.T) {
	srv := startRecordingMock(t, HTTPTransportStreamableHTTP)
	endpoint := srv.Endpoint()
	session := initializedSession(t, srv)

	status, _, _ := mcpPost(t, endpoint, `{"jsonrpc":"2.0","method":"notifications/initialized"}`, "", session)
	require.Equal(t, http.StatusAccepted, status)
	status, _, _ = mcpPost(t, endpoint, `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`, "", session)
	require.Equal(t, http.StatusOK, status)
	status, _, body := mcpPost(t, endpoint, toolCallBody(3, "open", `{"title":"fix: x"}`, "run-1/open/1"), unsignedJWT("org-principal"), session)
	require.Equal(t, http.StatusOK, status)
	require.Contains(t, body, `"nextPollMs":120000`, "the response's meta is the result's _meta")
	require.Contains(t, body, `"subject":"fix: x"`, "meta is rendered with the call's arguments")
	_, _, _ = mcpPost(t, endpoint, `{"jsonrpc":"2.0","id":99,"result":{}}`, "", session)
	terminate, err := http.NewRequest(http.MethodDelete, endpoint, nil)
	require.NoError(t, err)
	terminate.Header.Set("Mcp-Session-Id", session)
	resp, err := freshConnections.Do(terminate)
	require.NoError(t, err)
	_ = resp.Body.Close()

	calls := srv.Calls()
	methods := make([]string, 0, len(calls))
	for i, call := range calls {
		methods = append(methods, call.Method)
		assert.Equal(t, i+1, call.Seq)
		assert.Equal(t, fixedNow, call.At, "stamped on the scenario clock")
		assert.Equal(t, AnsweredOK, call.Answered)
	}
	require.Equal(t, []string{"initialize", "notifications/initialized", "tools/list", "tools/call"}, methods)

	call := calls[3]
	assert.Equal(t, "open", call.Tool)
	assert.Equal(t, map[string]interface{}{"title": "fix: x"}, call.Arguments)
	assert.Equal(t, "run-1/open/1", call.Key)
	assert.Equal(t, map[string]interface{}{"traceparent": "00-abc-def-01", api.IdempotencyKeyRequestMetaKey: "run-1/open/1"}, call.Meta)
	assert.Equal(t, "org-principal", call.Principal)
	assert.Empty(t, calls[2].Principal, "an anonymous request has no principal")
	assert.Empty(t, calls[2].Tool, "only a tools/call names a tool")
}

// TestHTTPServerRecordKeepsAcrossStopAndRedeploy: the record is the
// scenario's, so a stopped and started or redeployed mock still has the
// calls of its earlier life, numbered on.
func TestHTTPServerRecordKeepsAcrossStopAndRedeploy(t *testing.T) {
	srv := startRecordingMock(t, HTTPTransportStreamableHTTP)
	ctx := context.Background()
	initializedSession(t, srv)
	port := srv.Port()
	require.NoError(t, srv.Stop(ctx))
	require.NoError(t, srv.StartOnPort(ctx, port))
	initializedSession(t, srv)
	require.NoError(t, srv.Redeploy(ToolSetChange{}))
	initializedSession(t, srv)

	calls := srv.Calls()
	require.Len(t, calls, 3)
	assert.Equal(t, 3, calls[2].Seq)
}

// TestToolFaultTransient: the next two calls of the tool fail at the
// transport with 503 and Retry-After: 1, the third is answered; all three
// are recorded with how they were answered.
func TestToolFaultTransient(t *testing.T) {
	srv := startRecordingMock(t, HTTPTransportStreamableHTTP)
	session := initializedSession(t, srv)
	require.NoError(t, srv.SetToolFault("open", FaultTransient, 2, ""))

	for i, want := range []int{http.StatusServiceUnavailable, http.StatusServiceUnavailable, http.StatusOK} {
		req, err := http.NewRequest(http.MethodPost, srv.Endpoint(), strings.NewReader(toolCallBody(10+i, "open", `{"title":"t"}`, "run-1/open/1")))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("Mcp-Session-Id", session)
		resp, err := freshConnections.Do(req)
		require.NoError(t, err)
		_ = resp.Body.Close()
		require.Equal(t, want, resp.StatusCode, "call %d", i+1)
		if want == http.StatusServiceUnavailable {
			assert.Equal(t, "1", resp.Header.Get("Retry-After"))
		}
	}
	assert.Equal(t, []string{"transient", "transient", "ok"}, answers(srv.Calls(), "open"))
}

// TestToolFaultRefusalAndBug: a refusal is a tool result with isError and
// the message, a bug a JSON-RPC internal error; a tool's own fault comes
// before the server-wide one, which answers every other tool.
func TestToolFaultRefusalAndBug(t *testing.T) {
	srv := startRecordingMock(t, HTTPTransportStreamableHTTP)
	session := initializedSession(t, srv)
	require.NoError(t, srv.SetToolFault("", FaultBug, 0, "the edge broke"))
	require.NoError(t, srv.SetToolFault("open", FaultRefusal, 1, "conflict: exists"))

	_, _, body := mcpPost(t, srv.Endpoint(), toolCallBody(2, "open", `{}`, ""), "", session)
	assert.Contains(t, body, `"isError":true`)
	assert.Contains(t, body, "conflict: exists")

	_, _, body = mcpPost(t, srv.Endpoint(), toolCallBody(3, "open", `{}`, ""), "", session)
	assert.Contains(t, body, `"code":-32603`, "the refusal's one call is spent; the server-wide bug answers")
	assert.Contains(t, body, "the edge broke")

	_, _, body = mcpPost(t, srv.Endpoint(), toolCallBody(4, "check", `{}`, ""), "", session)
	assert.Contains(t, body, `"code":-32603`)

	cleared, released := srv.ClearToolFaults("")
	assert.Equal(t, 2, cleared)
	assert.Zero(t, released)
	_, _, body = mcpPost(t, srv.Endpoint(), toolCallBody(5, "check", `{}`, ""), "", session)
	assert.Contains(t, body, "running")
	assert.Equal(t, []string{"refusal", "bug"}, answers(srv.Calls(), "open"))
	assert.Equal(t, []string{"bug", "ok"}, answers(srv.Calls(), "check"))
}

// TestToolFaultHangEndsWhenTheCallerGivesUp: a hung call gets no answer;
// when its caller's request ends the server lets go of it.
func TestToolFaultHangEndsWhenTheCallerGivesUp(t *testing.T) {
	srv := startRecordingMock(t, HTTPTransportStreamableHTTP)
	session := initializedSession(t, srv)
	require.NoError(t, srv.SetToolFault("open", FaultHang, 0, ""))

	ctx, cancel := context.WithCancel(context.Background())
	done := postInBackground(ctx, srv.Endpoint(), session, toolCallBody(2, "open", `{}`, "k"))
	waitHeld(t, srv, 1)
	cancel()
	require.ErrorIs(t, <-done, context.Canceled)
	waitHeld(t, srv, 0)
	assert.Equal(t, []string{"hang"}, answers(srv.Calls(), "open"))
}

// TestToolFaultHangEndsWhenCleared: clearing the fault lets the held call
// through to the tool's response.
func TestToolFaultHangEndsWhenCleared(t *testing.T) {
	srv := startRecordingMock(t, HTTPTransportStreamableHTTP)
	session := initializedSession(t, srv)
	require.NoError(t, srv.SetToolFault("open", FaultHang, 1, ""))

	done := postInBackground(context.Background(), srv.Endpoint(), session, toolCallBody(2, "open", `{"title":"t"}`, "k"))
	waitHeld(t, srv, 1)
	cleared, released := srv.ClearToolFaults("open")
	assert.Equal(t, 1, cleared, "a fault that answered its last call is cleared too")
	assert.Equal(t, 1, released)
	require.NoError(t, <-done)
	assert.Equal(t, []string{"hang"}, answers(srv.Calls(), "open"), "the call was held: answered names the fault")
}

func TestSetToolFaultNeedsAServedTool(t *testing.T) {
	srv := startRecordingMock(t, HTTPTransportStreamableHTTP)
	require.ErrorContains(t, srv.SetToolFault("opne", FaultBug, 0, ""), `serves no tool "opne"`)
}

// TestSetToolResponsesReplacesAnswersAcrossRedeploy: the next call answers
// from the new responses, conditions included, and a redeploy keeps them.
func TestSetToolResponsesReplacesAnswersAcrossRedeploy(t *testing.T) {
	srv := startRecordingMock(t, HTTPTransportStreamableHTTP)
	require.NoError(t, srv.SetToolResponses("check", []ToolResponse{
		{Condition: map[string]interface{}{"handle": "late"}, Response: map[string]interface{}{"status": "running"}},
		{Response: map[string]interface{}{"status": "done"}, Meta: map[string]interface{}{"nextPollMs": 60000}},
	}))
	session := initializedSession(t, srv)
	_, _, body := mcpPost(t, srv.Endpoint(), toolCallBody(2, "check", `{"handle":"early"}`, ""), "", session)
	assert.Contains(t, body, "done")
	assert.Contains(t, body, `"nextPollMs":60000`)

	require.NoError(t, srv.Redeploy(ToolSetChange{}))
	session = initializedSession(t, srv)
	_, _, body = mcpPost(t, srv.Endpoint(), toolCallBody(3, "check", `{"handle":"late"}`, ""), "", session)
	assert.Contains(t, body, "running", "a redeploy keeps the replaced responses")

	require.ErrorContains(t, srv.SetToolResponses("chek", nil), `serves no tool "chek"`)
}

// TestProtectedMCPServerRecordsBehindAuth: a request answered 401 never
// reached the backend and is not recorded; an authenticated call names the
// subject the authorization server issued the opaque token to.
func TestProtectedMCPServerRecordsBehindAuth(t *testing.T) {
	srv, oauthServer := startProtectedMock(t, false)
	srv.SetClock(func() time.Time { return fixedNow })
	code := oauthServer.GenerateAuthCodeWithSubject("client", "http://localhost/cb", "openid", "state", "", "", "alice", "")
	token, err := oauthServer.SimulateCallback(code)
	require.NoError(t, err)

	status, _, _ := mcpPost(t, srv.Endpoint(), initializeBody, "", "")
	require.Equal(t, http.StatusUnauthorized, status)
	require.Empty(t, srv.Calls())

	status, session, _ := mcpPost(t, srv.Endpoint(), initializeBody, token.AccessToken, "")
	require.Equal(t, http.StatusOK, status)
	require.NoError(t, srv.SetToolFault("op", FaultRefusal, 1, "forbidden"))
	_, _, body := mcpPost(t, srv.Endpoint(), toolCallBody(2, "op", `{}`, "k-1"), token.AccessToken, session)
	assert.Contains(t, body, "forbidden")

	require.NoError(t, srv.SetToolResponses("op", []ToolResponse{{Response: map[string]interface{}{"status": "changed"}}}))
	_, _, body = mcpPost(t, srv.Endpoint(), toolCallBody(3, "op", `{}`, "k-2"), token.AccessToken, session)
	assert.Contains(t, body, "changed")

	calls := srv.Calls()
	require.Len(t, calls, 3)
	for _, call := range calls {
		assert.Equal(t, "alice", call.Principal)
		assert.Equal(t, fixedNow, call.At)
	}
	assert.Equal(t, []string{"refusal", "ok"}, answers(calls, "op"))
	assert.Equal(t, "k-1", calls[1].Key)
	cleared, released := srv.ClearToolFaults("op")
	assert.Equal(t, 1, cleared, "the spent refusal")
	assert.Zero(t, released)
	require.ErrorContains(t, srv.SetToolFault("nope", FaultBug, 0, ""), `serves no tool "nope"`)
	require.ErrorContains(t, srv.SetToolResponses("nope", nil), `serves no tool "nope"`)
}

// answers lists how each recorded call of tool was answered, in order.
func answers(calls []RecordedCall, tool string) []string {
	var out []string
	for _, call := range calls {
		if call.Tool == tool {
			out = append(out, call.Answered)
		}
	}
	return out
}

// postInBackground posts body on session and reports the outcome on the
// returned channel: nil for a 200, else the error.
func postInBackground(ctx context.Context, endpoint, session, body string) <-chan error {
	done := make(chan error, 1)
	go func() {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(body))
		if err != nil {
			done <- err
			return
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("Mcp-Session-Id", session)
		resp, err := freshConnections.Do(req)
		if err != nil {
			done <- err
			return
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			done <- fmt.Errorf("status %d", resp.StatusCode)
			return
		}
		done <- nil
	}()
	return done
}

// waitHeld waits until the server's hang faults hold n calls.
func waitHeld(t *testing.T, srv *HTTPServer, n int) {
	t.Helper()
	require.Eventually(t, func() bool {
		srv.recorder.faults.mu.Lock()
		defer srv.recorder.faults.mu.Unlock()
		held := 0
		for _, fault := range srv.recorder.faults.byTool {
			held += fault.held
		}
		return held == n
	}, 5*time.Second, 5*time.Millisecond, "calls held by a hang")
}

// TestRecorderNamesTheReplicaOfEachRequest: with a resolver the recorder
// asks it for the replica of each request's remote address.
func TestRecorderNamesTheReplicaOfEachRequest(t *testing.T) {
	srv := startRecordingMock(t, HTTPTransportStreamableHTTP)
	session := initializedSession(t, srv)
	var asked []string
	srv.SetReplicaResolver(func(remoteAddr string) string {
		asked = append(asked, remoteAddr)
		return "replica-1"
	})
	status, _, _ := mcpPost(t, srv.Endpoint(), toolCallBody(2, "check", `{}`, ""), "", session)
	require.Equal(t, http.StatusOK, status)
	calls := srv.Calls()
	require.Empty(t, calls[0].Replica, "no resolver, no replica")
	require.Equal(t, "replica-1", calls[len(calls)-1].Replica)
	require.Len(t, asked, 1)
	_, _, err := net.SplitHostPort(asked[0])
	require.NoError(t, err, "the resolver gets the request's remote address, got %q", asked[0])
}
