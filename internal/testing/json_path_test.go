package testing

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestJSONPathSelectsFirstMatchingArrayElement(t *testing.T) {
	obj := map[string]interface{}{
		"conditions": []interface{}{
			nil, "unstructured", map[string]interface{}{"type": "Starting"},
			map[string]interface{}{"type": "Ready", "status": "True"},
			map[string]interface{}{"type": "Ready", "status": "False"},
		},
		"literal=key": true,
	}
	for _, tc := range []struct {
		path  string
		want  interface{}
		found bool
	}{
		{"conditions.type=Ready.status", "True", true},
		{"conditions.4.status", "False", true},
		{"literal=key", true, true},
		{"conditions.type=Missing", nil, false},
		{"conditions.noField=", nil, false},
		{"conditions.9", nil, false},
		{"conditions.-1", nil, false},
	} {
		t.Run(tc.path, func(t *testing.T) {
			got, found := (&testRunner{}).resolveJSONPath(obj, tc.path)
			require.Equal(t, tc.found, found)
			require.Equal(t, tc.want, got)
		})
	}
}

func TestExpectedJSONTemplatesAreLocalToTheStepExecution(t *testing.T) {
	context := NewScenarioContext()
	context.StoreResult("read", map[string]interface{}{"version": "1234"})
	values := map[string]interface{}{"metadata.resourceVersion": "{{ .read.version }}"}
	step := TestStep{Expected: TestExpectation{JSONPath: values}}
	resolved, err := NewTemplateProcessor(context).resolveStep(step)
	require.NoError(t, err)
	require.Equal(t, "1234", resolved.Expected.JSONPath["metadata.resourceVersion"])
	require.Equal(t, "{{ .read.version }}", step.Expected.JSONPath["metadata.resourceVersion"])
}
