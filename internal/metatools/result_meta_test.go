package metatools

import (
	"encoding/json"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
)

func TestProvider_HandleCallTool_ResultMeta(t *testing.T) {
	for _, testCase := range []struct {
		name    string
		meta    *mcp.Meta
		isError bool
	}{
		{name: "absent metadata"},
		{name: "empty metadata", meta: &mcp.Meta{}},
		{name: "poll interval", meta: mcp.NewMetaFromMap(map[string]any{"nextPollMs": 1500})},
		{name: "error result", meta: mcp.NewMetaFromMap(map[string]any{"nextPollMs": 1500}), isError: true},
		{name: "progress token", meta: &mcp.Meta{ProgressToken: "backend-progress"}},
		{name: "dispatch collision", meta: mcp.NewMetaFromMap(map[string]any{MetaKeyDispatchedTool: "backend-value", "com.example/quota": 7})},
		{name: "legacy dispatch collision", meta: mcp.NewMetaFromMap(map[string]any{legacyMetaKeyDispatchedTool: "backend-value"})},
		{name: "backend server identity", meta: mcp.NewMetaFromMap(map[string]any{mcp.MetaKeyServerInfo: map[string]any{"name": "backend", "version": "test"}})},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			backend := mcp.NewToolResultText("pending")
			backend.Meta, backend.IsError = testCase.meta, testCase.isError
			before, err := json.Marshal(backend.Meta)
			require.NoError(t, err)
			cleanup := registerMockHandler(&mockMetaToolsHandler{callToolResult: backend})
			t.Cleanup(cleanup)

			result, err := NewProvider().ExecuteTool(t.Context(), "call_tool", map[string]any{"name": "x_backend_poll"})
			require.NoError(t, err)
			require.Equal(t, backend.IsError, result.IsError)
			var expected map[string]any
			require.NoError(t, json.Unmarshal(before, &expected))
			if expected == nil {
				expected = make(map[string]any)
			}
			delete(expected, legacyMetaKeyDispatchedTool)
			delete(expected, mcp.MetaKeyServerInfo)
			expected[MetaKeyDispatchedTool] = DispatchedTool{Name: "x_backend_poll"}
			actual, err := json.Marshal(result.Meta)
			require.NoError(t, err)
			want, err := json.Marshal(expected)
			require.NoError(t, err)
			require.JSONEq(t, string(want), string(actual))

			var envelope struct {
				Meta json.RawMessage `json:"_meta"`
			}
			require.NoError(t, json.Unmarshal([]byte(result.Content[0].(string)), &envelope))
			if backend.Meta == nil {
				require.Empty(t, envelope.Meta)
			} else {
				require.JSONEq(t, string(before), string(envelope.Meta))
			}
			after, err := json.Marshal(backend.Meta)
			require.NoError(t, err)
			require.JSONEq(t, string(before), string(after))
			result.Meta["caller-only"] = true
			if backend.Meta != nil {
				require.NotContains(t, backend.Meta.AdditionalFields, "caller-only")
			}
		})
	}
}
