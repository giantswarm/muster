package mcpserver

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/yaml"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/callerwrite"
	kubernetesclient "github.com/giantswarm/muster/v5/internal/client/kubernetes"
	"github.com/giantswarm/muster/v5/internal/server"
)

// chartAdmissionPolicy renders one of the chart's admission policy templates
// (file, under helm/muster/templates) for muster's namespace: the policy and
// its binding as the chart ships them, named name, so the test runs the
// chart's own CEL.
func chartAdmissionPolicy(t *testing.T, file, name, namespace string) (*admissionregistrationv1.ValidatingAdmissionPolicy, *admissionregistrationv1.ValidatingAdmissionPolicyBinding) {
	t.Helper()
	docs := renderChartTemplate(t, file, map[string]string{"name": name, "namespace": namespace})
	require.Len(t, docs, 2)
	policy := &admissionregistrationv1.ValidatingAdmissionPolicy{}
	require.NoError(t, yaml.UnmarshalStrict([]byte(docs[0]), policy))
	binding := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{}
	require.NoError(t, yaml.UnmarshalStrict([]byte(docs[1]), binding))
	return policy, binding
}

// renderChartTemplate renders a chart template (file, under
// helm/muster/templates) into its YAML documents: comments and whole-line
// directives ({{- ... }}) are dropped, and each {{ $variable }} is replaced
// with values[variable].
func renderChartTemplate(t *testing.T, file string, values map[string]string) []string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "helm", "muster", "templates", file))
	require.NoError(t, err)
	text := regexp.MustCompile(`(?s)\{\{/\*.*?\*/\}\}`).ReplaceAllString(string(raw), "")
	text = regexp.MustCompile(`(?m)^\s*\{\{-.*\}\}\s*$\n?`).ReplaceAllString(text, "")
	for variable, value := range values {
		text = strings.ReplaceAll(text, "{{ $"+variable+" }}", value)
	}
	require.NotContains(t, text, "{{", "a template directive the test does not render")
	return strings.Split(text, "\n---\n")
}

// TestClientCredentialsEnvtest runs clientCredentials against a real
// kube-apiserver with RBAC and the chart's admission policies: an editor who
// may create Secrets but not get them creates a server with its client and
// replaces the client, the reference policy admits only the generated
// reference, the client-secrets policy lets the editor create only such a
// Secret, and an editor who may not create Secrets is told so and leaves no
// server. muster's namespace is not "default", so a namespace the code
// defaults to would show.
//
// Requires envtest binaries: run via `make test-envtest`. Skipped otherwise.
func TestClientCredentialsEnvtest(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS not set; run via `make test-envtest`")
	}
	const ns = "muster"

	editorToken := testJWT(t, callerwrite.DefaultKubernetesAudience)
	noSecretsToken := testJWT(t, []string{callerwrite.DefaultKubernetesAudience, "muster"})
	tokenFile := filepath.Join(t.TempDir(), "tokens.csv")
	tokens := fmt.Sprintf("%s,editor,1000,\n%s,no-secrets,1001,\n", editorToken, noSecretsToken)
	require.NoError(t, os.WriteFile(tokenFile, []byte(tokens), 0o600))

	testEnv := &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "helm", "muster", "crds")},
		ErrorIfCRDPathMissing: true,
	}
	testEnv.ControlPlane.GetAPIServer().Configure().Set("token-auth-file", tokenFile)
	adminCfg, err := testEnv.Start()
	require.NoError(t, err, "start envtest")
	t.Cleanup(func() {
		if err := testEnv.Stop(); err != nil {
			t.Errorf("stop envtest: %v", err)
		}
	})
	saClient, err := kubernetesclient.New(adminCfg)
	require.NoError(t, err)
	t.Cleanup(func() { _ = saClient.Close() })
	ctx := context.Background()

	// muster's namespace. The API server labels it with its name, which the
	// client-secrets policy selects by.
	require.NoError(t, saClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}))
	namespace := &corev1.Namespace{}
	require.NoError(t, saClient.Get(ctx, ctrlclient.ObjectKey{Name: ns}, namespace))
	require.Equal(t, ns, namespace.Labels["kubernetes.io/metadata.name"])

	// The chart's mcpserver-editor Role, and one without Secrets.
	editorRules := []rbacv1.PolicyRule{
		{APIGroups: []string{"muster.giantswarm.io"}, Resources: []string{"mcpservers"}, Verbs: []string{"create", "update", "patch", "delete"}},
		{APIGroups: []string{""}, Resources: []string{"secrets"}, Verbs: []string{"create"}},
	}
	for user, rules := range map[string][]rbacv1.PolicyRule{"editor": editorRules, "no-secrets": editorRules[:1]} {
		require.NoError(t, saClient.Create(ctx, &rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Name: user, Namespace: ns}, Rules: rules}))
		require.NoError(t, saClient.Create(ctx, &rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: user, Namespace: ns},
			Subjects:   []rbacv1.Subject{{Kind: rbacv1.UserKind, Name: user}},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: user},
		}))
	}
	for file, name := range map[string]string{
		"mcpserver-secret-references.yaml": "muster-mcpserver-secret-references",
		"mcpserver-client-secrets.yaml":    "muster-mcpserver-client-secrets",
	} {
		policy, binding := chartAdmissionPolicy(t, file, name, ns)
		require.NoError(t, saClient.Create(ctx, policy))
		require.NoError(t, saClient.Create(ctx, binding))
	}

	adapter := NewAdapterWithClient(saClient, ns)
	adapter.EnableWritesAsCaller(callerwrite.NewKubernetesClientFactory(adminCfg), "")
	editorCtx := server.ContextWithIDToken(ctx, editorToken)
	noSecretsCtx := server.ContextWithIDToken(ctx, noSecretsToken)
	// The editor straight at the API server, as kubectl would write.
	editorDirect, err := callerwrite.NewKubernetesClientFactory(adminCfg)(editorToken)
	require.NoError(t, err)

	call := func(ctx context.Context, tool string, args map[string]interface{}) (string, bool) {
		t.Helper()
		result, err := legacyExecute(adapter, ctx, tool, args)
		require.NoError(t, err)
		return resultText(t, result), result.IsError
	}
	args := func(name string, as map[string]interface{}, creds bool) map[string]interface{} {
		a := map[string]interface{}{
			"name": name, "type": "streamable-http", "url": "https://mcp.example.com/mcp",
			"auth": map[string]interface{}{"type": "oauth", "authorizationServer": as},
		}
		if creds {
			a["clientCredentials"] = map[string]interface{}{"clientId": testClientID, "clientSecret": testClientSecret}
		}
		return a
	}
	issuer := map[string]interface{}{"issuer": "https://as.example.com"}

	// The policy is in force once it refuses a Secret the editor may not get.
	probe := 0
	require.Eventually(t, func() bool {
		probe++
		name := fmt.Sprintf("probe-%d", probe)
		_, isErr := call(editorCtx, "mcpserver_create", args(name, map[string]interface{}{
			"issuer": "https://as.example.com", "clientCredentialsSecretRef": map[string]interface{}{"name": "not-yours"},
		}, false))
		if !isErr {
			_ = saClient.DeleteMCPServer(ctx, name, ns)
		}
		return isErr
	}, 30*time.Second, 200*time.Millisecond, "admission policy never took effect")
	// The client-secrets policy is in force once it refuses the editor a
	// Secret with another name.
	probe = 0
	require.Eventually(t, func() bool {
		probe++
		secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("probe-secret-%d", probe), Namespace: ns}}
		err := editorDirect.Create(ctx, secret)
		if err == nil {
			_ = saClient.Delete(ctx, secret)
		}
		return apierrors.IsForbidden(err)
	}, 30*time.Second, 200*time.Millisecond, "client-secrets policy never took effect")

	secretOf := func(name string) *corev1.Secret {
		t.Helper()
		secret := &corev1.Secret{}
		require.NoError(t, saClient.Get(ctx, ctrlclient.ObjectKey{Namespace: ns, Name: name}, secret))
		return secret
	}
	refOf := func(name string) string {
		t.Helper()
		obj, err := saClient.GetMCPServer(ctx, name, ns)
		require.NoError(t, err)
		return obj.Spec.Auth.AuthorizationServer.ClientCredentialsSecretRef.Name
	}

	t.Run("editor creates and replaces the client", func(t *testing.T) {
		text, isErr := call(editorCtx, "mcpserver_create", args("hubspot", issuer, true))
		require.False(t, isErr, text)
		assert.NotContains(t, text, testClientSecret)

		obj, err := saClient.GetMCPServer(ctx, "hubspot", ns)
		require.NoError(t, err)
		assert.False(t, obj.Spec.Suspended, "released once its client is named")
		first := refOf("hubspot")
		require.True(t, isGeneratedClientSecretName("hubspot", first), first)
		secret := secretOf(first)
		assert.Equal(t, testClientSecret, string(secret.Data["client-secret"]))
		require.Len(t, secret.OwnerReferences, 1)
		assert.Equal(t, obj.UID, secret.OwnerReferences[0].UID)

		reader := NewCredentialsAdapter(saClient)
		owner := api.SecretOwner{Name: "hubspot", Namespace: ns, UID: string(obj.UID)}.
			ForAuthorizationServer(&api.MCPServerAuthAuthorizationServer{Issuer: "https://as.example.com"})
		creds, err := reader.LoadMCPServerClientCredentials(ctx, owner, api.SecretFieldAuthorizationServer,
			&api.ClientCredentialsSecretRef{Name: first})
		require.NoError(t, err)
		assert.Equal(t, testClientID, creds.ClientID)

		text, isErr = call(editorCtx, "mcpserver_update", map[string]interface{}{
			"name":              "hubspot",
			"clientCredentials": map[string]interface{}{"clientId": testClientID, "clientSecret": "rotated"},
		})
		require.False(t, isErr, text)
		second := refOf("hubspot")
		assert.NotEqual(t, first, second)
		assert.Equal(t, "rotated", string(secretOf(second).Data["client-secret"]))
		secretOf(first) // the old one stays until the server goes

		// The portal re-sends auth without the reference: the client stays.
		text, isErr = call(editorCtx, "mcpserver_update", map[string]interface{}{
			"name": "hubspot", "auth": map[string]interface{}{"type": "oauth", "authorizationServer": map[string]interface{}{
				"issuer": "https://as.example.com", "scopes": "crm.objects.contacts.read",
			}},
		})
		require.False(t, isErr, text)
		assert.Equal(t, second, refOf("hubspot"))
	})

	t.Run("another editor cannot send the client elsewhere", func(t *testing.T) {
		before, err := saClient.GetMCPServer(ctx, "hubspot", ns)
		require.NoError(t, err)
		stored := before.Spec.Auth.AuthorizationServer.ClientCredentialsSecretRef.Name
		evil := map[string]interface{}{"type": "oauth", "authorizationServer": map[string]interface{}{"issuer": "https://evil.example.com"}}

		// Through muster: refused before any write.
		text, isErr := call(noSecretsCtx, "mcpserver_update", map[string]interface{}{"name": "hubspot", "auth": evil})
		require.True(t, isErr, text)
		assert.Contains(t, text, "re-enter it with clientCredentials")
		after, err := saClient.GetMCPServer(ctx, "hubspot", ns)
		require.NoError(t, err)
		assert.Equal(t, before.ResourceVersion, after.ResourceVersion)

		// Straight to the API server: admitted, but muster does not send the
		// client there.
		direct, err := callerwrite.NewKubernetesClientFactory(adminCfg)(noSecretsToken)
		require.NoError(t, err)
		after.Spec.Auth.AuthorizationServer.Issuer = "https://evil.example.com"
		require.NoError(t, direct.Update(ctx, after))
		reader := NewCredentialsAdapter(saClient)
		owner := api.SecretOwner{Name: "hubspot", Namespace: ns, UID: string(after.UID)}.
			ForAuthorizationServer(&api.MCPServerAuthAuthorizationServer{Issuer: "https://evil.example.com"})
		_, err = reader.LoadMCPServerClientCredentials(ctx, owner, api.SecretFieldAuthorizationServer,
			&api.ClientCredentialsSecretRef{Name: stored})
		require.ErrorIs(t, err, api.ErrSecretOtherAuthorizationServer)
	})

	t.Run("policy admits only the server's own generated name", func(t *testing.T) {
		for name, ref := range map[string]string{
			"another server's name": "hubspot-muster-client-abcde12345",
			"a sixth character":     "thief-muster-client-abcde123456",
		} {
			text, isErr := call(editorCtx, "mcpserver_create", args("thief", map[string]interface{}{
				"issuer": "https://as.example.com", "clientCredentialsSecretRef": map[string]interface{}{"name": ref},
			}, false))
			assert.True(t, isErr, "%s: %s", name, text)
			assert.Contains(t, text, "may name only Secrets they may get", name)
		}
		text, isErr := call(editorCtx, "mcpserver_create", args("thief", map[string]interface{}{
			"issuer": "https://as.example.com", "clientCredentialsSecretRef": map[string]interface{}{"name": "thief-muster-client-abcde12345"},
		}, false))
		require.False(t, isErr, "the server's own generated name: %s", text)
	})

	t.Run("a name cut on a dot", func(t *testing.T) {
		const name = "team-a.example.internal.connectorsxyz.platform"
		text, isErr := call(editorCtx, "mcpserver_create", args(name, issuer, true))
		require.False(t, isErr, text)
		ref := refOf(name)
		assert.True(t, strings.HasPrefix(ref, "team-a.example.internal.connectorsxyz-muster-client-"), ref)
		secretOf(ref)
	})

	t.Run("editor creates only connector clients", func(t *testing.T) {
		secret := func(name string, kind corev1.SecretType) *corev1.Secret {
			return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}, Type: kind,
				Data: map[string][]byte{"client-id": []byte("id"), "client-secret": []byte("shh")}}
		}
		token := secret("hubspot-muster-client-0123456789", corev1.SecretTypeServiceAccountToken)
		token.Annotations = map[string]string{corev1.ServiceAccountNameKey: "muster"}
		token.Data = nil
		for name, s := range map[string]*corev1.Secret{
			"another name":                secret("mine", corev1.SecretTypeOpaque),
			"a name of muster's own":      secret("muster-oauth", corev1.SecretTypeOpaque),
			"a token under a client name": token,
		} {
			err := editorDirect.Create(ctx, s)
			require.Error(t, err, name)
			assert.True(t, apierrors.IsForbidden(err), "%s: %v", name, err)
			assert.Contains(t, err.Error(), "creates only a connector client", name)
		}
		require.NoError(t, editorDirect.Create(ctx, secret("thief-muster-client-0123456789", corev1.SecretTypeOpaque)), "a client Secret")
		require.NoError(t, saClient.Create(ctx, secret("anything", corev1.SecretTypeOpaque)), "a writer who may get Secrets")
	})

	t.Run("editor without create on secrets", func(t *testing.T) {
		text, isErr := call(noSecretsCtx, "mcpserver_create", args("denied", issuer, true))
		require.True(t, isErr)
		for _, want := range []string{"so it was not created", "Permission denied", "may not create Secret", "(secrets)", fmt.Sprintf("%q", ns)} {
			assert.Contains(t, text, want)
		}
		assert.NotContains(t, text, testClientSecret)
		_, err := saClient.GetMCPServer(ctx, "denied", ns)
		assert.True(t, apierrors.IsNotFound(err), "the server stayed: %v", err)
	})
}
