package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	testingclock "k8s.io/utils/clock/testing"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/workflow/runstore"
)

const testClientSecret = "s3cr3t-never-recorded" //nolint:gosec // G101: a test value

// A workflow input passed into a sensitive tool argument (clientCredentials)
// is redacted in the run the store keeps -- its input, its state and its
// step rows -- while the workflow itself runs with the values as given. Such
// a run cannot resume or be retried: muster does not keep the values.
func TestRecordedInput_RedactsSensitiveToolArgs(t *testing.T) {
	api.RegisterSensitiveToolArgs("core_mcpserver_create", []api.ArgMetadata{{Name: "name"}, {Name: "clientCredentials", Sensitive: true}})
	t.Cleanup(func() { api.RegisterSensitiveToolArgs("core_mcpserver_create", nil) })

	workflow := &api.Workflow{
		Name: "connect-hubspot",
		Steps: []api.WorkflowStep{{
			ID:   "create",
			Tool: "core_mcpserver_create",
			Args: map[string]interface{}{
				"name": "{{.input.name}}",
				"clientCredentials": map[string]interface{}{
					"clientId":     "{{ .input.clientId }}",
					"clientSecret": `{{ index .input "clientSecret" }}`,
				},
			},
		}, {ID: "fail", Tool: "x_fail"}},
		OnFailure: []api.WorkflowSubStep{{ID: "again", Tool: "core_mcpserver_create", Args: map[string]interface{}{
			"clientCredentials": "{{.input.fallback}}",
		}}},
	}
	args := map[string]interface{}{"name": "hubspot", "clientId": "id", "clientSecret": testClientSecret, "fallback": testClientSecret}

	store, clk := runstore.NewMemory(), testingclock.NewFakeClock(driverT0)
	caller := &recordingCaller{respond: func(_ context.Context, tool string, _ map[string]interface{}) (*mcp.CallToolResult, error) {
		if tool == "x_fail" {
			return nil, errors.New("boom")
		}
		return nil, nil
	}}
	d := testReplica(t, store, clk, caller, nil)
	run, _ := d.start(context.Background(), workflow, args)
	require.NotNil(t, run)

	stored, err := store.Get(context.Background(), run.ID)
	require.NoError(t, err)
	assert.JSONEq(t, `{"name":"hubspot","clientId":"[redacted]","clientSecret":"[redacted]","fallback":"[redacted]"}`, string(stored.Input))
	steps, err := store.Steps(context.Background(), run.ID)
	require.NoError(t, err)
	everything, err := json.Marshal(map[string]interface{}{"run": stored, "steps": steps})
	require.NoError(t, err)
	assert.NotContains(t, string(everything), testClientSecret, "neither the run, its state nor its steps keep the secret")
	st, err := decodeRunState(stored.State)
	require.NoError(t, err)
	assert.True(t, st.Redacted)

	caller.mu.Lock()
	ran := caller.calls[0].args["clientCredentials"].(map[string]interface{})
	caller.mu.Unlock()
	assert.Equal(t, testClientSecret, ran["clientSecret"], "the workflow runs with the value")
	assert.Equal(t, testClientSecret, args["clientSecret"], "the caller's args are not changed")

	_, err = d.retry(context.Background(), run.ID)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "sensitive argument")
}

func TestRecordedInput_NothingSensitive(t *testing.T) {
	workflow := &api.Workflow{Steps: []api.WorkflowStep{{ID: "list", Tool: "core_service_list", Args: map[string]interface{}{"x": "{{.input.x}}"}}}}
	args := map[string]interface{}{"x": "y"}
	recorded, redacted := recordedInput(workflow, args)
	assert.Equal(t, args, recorded)
	assert.False(t, redacted)
}
