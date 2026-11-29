package testing

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestReadManifestsSkipsEmptyDocuments(t *testing.T) {
	docs, err := readManifests(strings.NewReader("a: 1\n---\n# only a comment\n---\nb: 2\n"))
	require.NoError(t, err)
	require.Len(t, docs, 2)
	require.Equal(t, int64(2), docs[1]["b"])
	_, err = readManifests(strings.NewReader("a: [\n"))
	require.Error(t, err)
	docs, err = readManifests(strings.NewReader(""))
	require.NoError(t, err)
	require.Empty(t, docs)
}

func TestScenarioFileStaysInInternalTesting(t *testing.T) {
	f, err := openScenarioFile("fixtures/harness/configmaps.yaml")
	require.NoError(t, err)
	require.NoError(t, f.Close())
	for _, bad := range []string{"", "/etc/passwd", "../../go.mod", "fixtures/../../x"} {
		_, err := openScenarioFile(bad)
		require.Error(t, err, bad)
	}
}

func TestObjectNamespace(t *testing.T) {
	require.Equal(t, "", objectNamespace(false, "step", "manifest", "instance"), "a cluster-scoped kind has none")
	require.Equal(t, "step", objectNamespace(true, "step", "manifest", "instance"))
	require.Equal(t, "manifest", objectNamespace(true, "", "manifest", "instance"))
	require.Equal(t, "instance", objectNamespace(true, "", "", "instance"))
}

func TestCRResultKeepsEveryField(t *testing.T) {
	result := crResult(map[string]interface{}{
		"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": map[string]interface{}{"name": "c", "namespace": "ns", "labels": map[string]interface{}{"a": "b"}},
		"data":     map[string]interface{}{"x": "1"},
	}, "Read")
	require.Equal(t, map[string]interface{}{"x": "1"}, result["data"], "a ConfigMap's data is there")
	require.Equal(t, "ConfigMap", result["kind"])
	require.Equal(t, "c", result["name"])
	require.Equal(t, "ns", result["namespace"])
	require.Equal(t, map[string]interface{}{}, result["status"])
	require.Equal(t, true, result["success"])
}

func TestObjectToolsCheckTheirArguments(t *testing.T) {
	ctx := context.Background()
	bare := &TestToolsHandler{logger: NewSilentLogger(false, false)}
	for _, tool := range []string{TestToolApply, TestToolListCRs, TestToolDeleteCR} {
		require.True(t, IsTestTool(tool))
		_, err := bare.HandleTestTool(ctx, tool, map[string]interface{}{})
		require.ErrorContains(t, err, "not available", tool)
	}
	m := newStorageTestManager(t)
	h := NewTestToolsHandler(m, &MusterInstance{ID: "fs"}, false, m.logger)
	_, err := h.HandleTestTool(ctx, TestToolApply, map[string]interface{}{})
	require.ErrorContains(t, err, "exactly one of manifest")
	_, err = h.HandleTestTool(ctx, TestToolApply, map[string]interface{}{"file": "x.yaml", "manifest": map[string]interface{}{}})
	require.ErrorContains(t, err, "exactly one of manifest")
	_, err = h.HandleTestTool(ctx, TestToolApply, map[string]interface{}{"file": 3})
	require.ErrorContains(t, err, "file")
	_, err = h.HandleTestTool(ctx, TestToolApply, map[string]interface{}{"manifest": map[string]interface{}{"kind": "ConfigMap"}})
	require.ErrorContains(t, err, "declare pre_configuration.mode: kubernetes")
	_, err = h.HandleTestTool(ctx, TestToolListCRs, map[string]interface{}{})
	require.ErrorContains(t, err, "kind argument is required")
	_, err = h.HandleTestTool(ctx, TestToolListCRs, map[string]interface{}{"kind": "ConfigMap", "labels": "x"})
	require.ErrorContains(t, err, "labels must be an object")
	_, err = h.HandleTestTool(ctx, TestToolListCRs, map[string]interface{}{"kind": "ConfigMap"})
	require.ErrorContains(t, err, "declare pre_configuration.mode: kubernetes")
	_, err = h.HandleTestTool(ctx, TestToolDeleteCR, map[string]interface{}{"kind": "ConfigMap"})
	require.ErrorContains(t, err, "name argument is required")
	_, err = h.HandleTestTool(ctx, TestToolDeleteCR, map[string]interface{}{"name": "x"})
	require.ErrorContains(t, err, "kind argument is required")
	_, err = h.HandleTestTool(ctx, TestToolDeleteCR, map[string]interface{}{"kind": "ConfigMap", "name": "x"})
	require.ErrorContains(t, err, "declare pre_configuration.mode: kubernetes")
	_, err = h.HandleTestTool(ctx, TestToolGetCR, map[string]interface{}{"name": "x", "namespace": 1})
	require.ErrorContains(t, err, "namespace")
	_, err = h.HandleTestTool(ctx, TestToolPatchCR, map[string]interface{}{"name": "x"})
	require.ErrorContains(t, err, "patch argument")
}

func TestResourcesNeedKubernetesMode(t *testing.T) {
	base := "name: x\ncategory: behavioral\nconcept: workflow\npre_configuration:\n"
	resources := "  resources:\n    - manifest: {apiVersion: v1, kind: ConfigMap, metadata: {name: c}}\n"
	steps := "steps:\n  - id: s\n    tool: core_service_list\n    expected: {success: true}\n"
	_, err := loadScenarioText(t, base+resources+steps)
	require.ErrorContains(t, err, "resources needs mode: kubernetes")
	_, err = loadScenarioText(t, base+"  mode: kubernetes\n"+resources+steps)
	require.NoError(t, err)
}

func TestObjectKindsUseDiscoveryNames(t *testing.T) {
	resource := metav1.APIResource{Kind: "PersonRecord", Name: "people", SingularName: "person"}
	index := indexObjectKinds([]*metav1.APIResourceList{
		{GroupVersion: "one.test/v1", APIResources: []metav1.APIResource{resource}},
		{GroupVersion: "two.test/v1", APIResources: []metav1.APIResource{resource}},
	})
	for _, name := range []string{"personrecord", "people", "person"} {
		require.True(t, index[name].Empty(), "qualify ambiguous name %s", name)
		require.Equal(t, "PersonRecord", index[name+".one.test"].Kind)
		require.Equal(t, "two.test", index[name+".two.test"].Group)
	}
}
