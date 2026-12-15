package mcpserver

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/yaml"
)

// TestInstallationRulesEnvtest runs the chart's mcpserver-installation-rules
// policy on a real kube-apiserver: for each rule muster applies to an
// MCPServer that depends on the installation, one object it admits and one it
// refuses with that rule's message. The values are those the chart renders
// from: muster's namespace, its protected Secrets, its principal audiences,
// the server URLs of its provider Apps and its MCPServer selector.
// Definitions muster runs, or leaves to its own check, are admitted.
//
// Requires envtest binaries: run via `make test-envtest`. Skipped otherwise.
func TestInstallationRulesEnvtest(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS not set; run via `make test-envtest`")
	}
	const (
		musterNamespace = "muster"
		tenantNamespace = "org-acme"
		policyName      = "muster-installation-rules"
	)
	testEnvironment := &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "helm", "muster", "crds")},
		ErrorIfCRDPathMissing: true,
	}
	configuration, err := testEnvironment.Start()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, testEnvironment.Stop()) })
	admin, err := ctrlclient.New(configuration, ctrlclient.Options{})
	require.NoError(t, err)
	ctx := t.Context()
	for _, namespace := range []string{musterNamespace, tenantNamespace} {
		require.NoError(t, admin.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}))
	}

	docs := renderChartTemplate(t, "admission-mcpserver-installation-rules.yaml", map[string]string{
		"name":               policyName,
		"namespace":          musterNamespace,
		"protectedSecrets":   `'["muster-oauth"]'`,
		"principalAudiences": `'[["pro","https://pro.example.com/mcp/"]]'`,
		"grantApps":          `'[["my-workspaces-app","https://pro.example.com/mcp/"]]'`,
		// muster.mcpServerSelector: {matchExpressions: [{key: muster.giantswarm.io/served, operator: NotIn, values: ["false"]}]}
		// as the chart renders it (helm/muster/tests/mcpserver_installation_rules_test.yaml).
		"servedObject": `'!((has(object.metadata.labels) && "muster.giantswarm.io/served" in object.metadata.labels) && object.metadata.labels["muster.giantswarm.io/served"] in ["false"])'`,
		// The index in the name of a binding of muster.mcpServerNamespaceSelectors;
		// the test applies the policy only.
		"i": "0",
	})
	policy := &admissionregistrationv1.ValidatingAdmissionPolicy{}
	require.NoError(t, yaml.UnmarshalStrict([]byte(docs[0]), policy))
	require.NoError(t, admin.Create(ctx, policy))
	require.NoError(t, admin.Create(ctx, &admissionregistrationv1.ValidatingAdmissionPolicyBinding{
		ObjectMeta: metav1.ObjectMeta{Name: policyName},
		Spec: admissionregistrationv1.ValidatingAdmissionPolicyBindingSpec{
			PolicyName:        policyName,
			ValidationActions: []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny},
		},
	}))

	server := func(namespace string, specification map[string]any) *unstructured.Unstructured {
		object := &unstructured.Unstructured{Object: map[string]any{"spec": specification}}
		object.SetAPIVersion("muster.giantswarm.io/v1alpha1")
		object.SetKind("MCPServer")
		object.SetGenerateName("rule-")
		object.SetNamespace(namespace)
		return object
	}
	remote := func(extra map[string]any) map[string]any {
		specification := map[string]any{"type": "streamable-http", "url": "https://mcp.example.com/mcp"}
		for key, value := range extra {
			specification[key] = value
		}
		return specification
	}
	stdio := map[string]any{"type": "stdio", "command": "mcp-server"}
	require.Eventually(t, func() bool {
		err := admin.Create(ctx, server(musterNamespace, stdio))
		return err != nil
	}, 30*time.Second, 100*time.Millisecond, "admission policy never took effect")

	forwardToken := remote(map[string]any{"auth": map[string]any{"forwardToken": true}})
	pinnedClient := func(namespace string) map[string]any {
		return remote(map[string]any{"auth": map[string]any{
			"type": "oauth",
			"authorizationServer": map[string]any{
				"issuer":                     "https://as.example.com",
				"clientCredentialsSecretRef": map[string]any{"name": "client", "namespace": namespace},
			},
		}})
	}
	protectedHeader := remote(map[string]any{"headersFrom": []any{map[string]any{
		"name": "X-Api-Key", "valueFrom": map[string]any{"type": "Secret", "name": "muster-oauth", "key": "value"},
	}}})
	principal := func(url string) map[string]any {
		return map[string]any{"type": "streamable-http", "url": url, "auth": map[string]any{"principalAudience": "pro"}}
	}
	withGrantApp := func(app string) map[string]any {
		return map[string]any{"type": "streamable-http", "url": "https://Pro.Example.com:443/mcp", "auth": map[string]any{"principalAudience": "pro", "grantApp": app}}
	}

	for _, rule := range []struct {
		name            string
		acceptNamespace string
		accept          map[string]any
		refuseNamespace string
		refuse          map[string]any
		message         string
	}{{
		name:            "stdio is refused in Kubernetes mode",
		acceptNamespace: musterNamespace, accept: remote(nil),
		refuseNamespace: musterNamespace, refuse: stdio,
		message: `type "stdio" is not supported in Kubernetes mode`,
	}, {
		name:            "an identity from muster only in muster's namespace",
		acceptNamespace: musterNamespace, accept: forwardToken,
		refuseNamespace: tenantNamespace, refuse: forwardToken,
		message: "auth.forwardToken is not allowed in namespace org-acme",
	}, {
		name:            "a Secret reference outside muster's namespace stays in the server's namespace",
		acceptNamespace: tenantNamespace, accept: pinnedClient(tenantNamespace),
		refuseNamespace: tenantNamespace, refuse: pinnedClient(musterNamespace),
		message: "auth.authorizationServer.clientCredentialsSecretRef names namespace muster, not the server's namespace org-acme",
	}, {
		name:            "no reference to muster's own Secrets",
		acceptNamespace: tenantNamespace, accept: protectedHeader,
		refuseNamespace: musterNamespace, refuse: protectedHeader,
		message: "muster/muster-oauth is one of muster's own",
	}, {
		name:            "a principal audience only to a listed URL, compared normalised",
		acceptNamespace: tenantNamespace, accept: principal("https://Pro.Example.com:443/mcp"),
		refuseNamespace: tenantNamespace, refuse: principal("https://evil.example.com/mcp"),
		message: "principalAudience pro may not be sent to https://evil.example.com/mcp",
	}, {
		name:            "a grantApp only to a URL the App lists, compared normalised",
		acceptNamespace: tenantNamespace, accept: withGrantApp("my-workspaces-app"),
		refuseNamespace: tenantNamespace, refuse: withGrantApp("gitlab"),
		message: "grantApp gitlab may not be sent to https://Pro.Example.com:443/mcp: not in aggregator.providerApps[].serverURLs",
	}} {
		t.Run(rule.name, func(t *testing.T) {
			require.NoError(t, admin.Create(t.Context(), server(rule.acceptNamespace, rule.accept)))
			err := admin.Create(t.Context(), server(rule.refuseNamespace, rule.refuse))
			require.Error(t, err)
			require.Contains(t, err.Error(), rule.message)
		})
	}

	t.Run("a protected Secret in a disabled token exchange is never read", func(t *testing.T) {
		require.NoError(t, admin.Create(t.Context(), server(musterNamespace, remote(map[string]any{"auth": map[string]any{
			"type": "none",
			"tokenExchange": map[string]any{
				"enabled": false, "dexTokenEndpoint": "https://dex.example.com/token", "connectorId": "example",
				"clientCredentialsSecretRef": map[string]any{"name": "muster-oauth"},
			},
		}}))))
	})
	t.Run("a host muster lower-cases beyond ASCII is left to muster, for a listed audience", func(t *testing.T) {
		for _, url := range []string{"https://Äpi.example.com/mcp", "https://B%C3%9CCHER.example/mcp"} {
			require.NoError(t, admin.Create(t.Context(), server(tenantNamespace, principal(url))), url)
		}
		unlisted := principal("https://Äpi.example.com/mcp")
		unlisted["auth"] = map[string]any{"principalAudience": "missing"}
		err := admin.Create(t.Context(), server(tenantNamespace, unlisted))
		require.Error(t, err)
		require.Contains(t, err.Error(), "principalAudience missing may not be sent to")
	})
	t.Run("an update that takes the server out of muster's selector is admitted", func(t *testing.T) {
		object := server(musterNamespace, remote(nil))
		require.NoError(t, admin.Create(t.Context(), object))
		object.SetLabels(map[string]string{"muster.giantswarm.io/served": "false"})
		object.Object["spec"] = protectedHeader
		require.NoError(t, admin.Update(t.Context(), object))
	})
}
