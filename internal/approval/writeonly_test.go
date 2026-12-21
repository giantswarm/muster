package approval

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/muster/v5/internal/api"
)

// writeOnlyRequest is a call with a writeOnly password, as the aggregator
// stores it: the exact canonical arguments, and a display with the password
// hidden.
func writeOnlyRequest(t *testing.T, id string) *api.ApprovalRequest {
	t.Helper()
	request := newRequest(t, id, alice, "s1", map[string]any{"name": "web", "password": "hunter2"})
	request.Display = api.ApprovalDisplay{Title: "Deploy", Connector: "apps", ChangesData: true, Setting: "ask", Source: "connector",
		Arguments: []api.ApprovalArgument{
			{Key: "name", Label: "Name", Value: `"web"`, Type: "string"},
			{Key: "password", Label: "Password", Value: "hidden (writeOnly), 9 bytes", Type: "string"},
		},
		Details: `{"name":"web","password":"hidden (writeOnly), 9 bytes"}`}
	return request
}

// The page shows neither the value nor the details of a writeOnly argument;
// the hash of the exact arguments stays.
func TestPage_HidesWriteOnlyArguments(t *testing.T) {
	p := &Page{PublicURL: "https://muster.example.com"}
	request := writeOnlyRequest(t, "req-hidden")
	request.Status = api.ApprovalStatusPending
	w := httptest.NewRecorder()
	p.renderRequest(w, request, &api.ApprovalPageFlow{Identity: alice, Token: "t"})
	body := w.Body.String()
	assert.NotContains(t, body, "hunter2")
	assert.Contains(t, body, "hidden (writeOnly), 9 bytes")
	assert.Contains(t, body, `&#34;web&#34;`, "a value not writeOnly is shown")
	assert.Contains(t, body, request.ArgumentsHash)
}

// The decision API's view (approval_get's too) hides it the same way, and a
// decision on that view's digest is accepted.
func TestDecisionAPI_ViewHidesWriteOnlyArguments(t *testing.T) {
	rig := newDecisionRig(t)
	request := writeOnlyRequest(t, "req-hidden")
	_, err := rig.store.Create(context.Background(), request)
	require.NoError(t, err)

	status, view, _ := rig.view(t, alice, request.ID)
	require.Equal(t, http.StatusOK, status)
	assert.Equal(t, `{"name":"web","password":"hidden (writeOnly), 9 bytes"}`, view.CanonicalArguments)
	assert.Equal(t, "hidden (writeOnly), 9 bytes", view.Arguments[1].Value)
	assert.Equal(t, `"web"`, view.Arguments[0].Value)
	assert.Equal(t, request.ArgumentsHash, view.ArgumentsHash, "the hash is the exact arguments'")

	status, answer := rig.decide(t, alice, request.ID, "approve", view.Digest)
	require.Equal(t, http.StatusOK, status, answer)
	stored, err := rig.store.Get(context.Background(), request.ID)
	require.NoError(t, err)
	assert.Equal(t, `{"name":"web","password":"hunter2"}`, stored.Arguments, "the approval binds the exact values")
}

// A request without hidden values shows its canonical arguments.
func TestShownDetails(t *testing.T) {
	request := newRequest(t, "r", alice, "s1", map[string]any{"pr": 1.0})
	assert.Equal(t, `{"pr":1}`, ShownDetails(request))
}
