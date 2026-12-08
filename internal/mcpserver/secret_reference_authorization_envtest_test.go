package mcpserver

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/rest"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

func TestSecretReferenceAuthorizationEnvtest(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS not set; run via make test-envtest")
	}
	const (
		musterNamespace = "muster"
		tenantNamespace = "org-acme"
		otherNamespace  = "other"
	)
	ctx := t.Context()
	writerToken := testJWT(t, "kubernetes")
	tokenFile := filepath.Join(t.TempDir(), "tokens.csv")
	require.NoError(t, os.WriteFile(tokenFile, []byte(writerToken+",writer,1000,\n"), 0o600))
	testEnvironment := &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "helm", "muster", "crds")},
		ErrorIfCRDPathMissing: true,
	}
	testEnvironment.ControlPlane.GetAPIServer().Configure().Set("token-auth-file", tokenFile)
	adminConfiguration, err := testEnvironment.Start()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, testEnvironment.Stop()) })
	admin, err := ctrlclient.New(adminConfiguration, ctrlclient.Options{})
	require.NoError(t, err)
	writerConfiguration := rest.AnonymousClientConfig(adminConfiguration)
	writerConfiguration.BearerToken = writerToken
	writer, err := ctrlclient.New(writerConfiguration, ctrlclient.Options{})
	require.NoError(t, err)

	for _, namespace := range []string{musterNamespace, tenantNamespace, otherNamespace} {
		require.NoError(t, admin.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}))
		rules := []rbacv1.PolicyRule{{
			APIGroups: []string{"muster.giantswarm.io"}, Resources: []string{"mcpservers"},
			Verbs: []string{"create", "update", "patch"},
		}, {
			APIGroups: []string{""}, Resources: []string{"secrets"},
			ResourceNames: []string{"readable"}, Verbs: []string{"get"},
		}}
		if namespace == otherNamespace {
			rules[1].ResourceNames = []string{"foreign-readable"}
		}
		require.NoError(t, admin.Create(ctx, &rbacv1.Role{
			ObjectMeta: metav1.ObjectMeta{Name: "writer", Namespace: namespace}, Rules: rules,
		}))
		require.NoError(t, admin.Create(ctx, &rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "writer", Namespace: namespace},
			Subjects:   []rbacv1.Subject{{Kind: rbacv1.UserKind, Name: "writer"}},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: "writer"},
		}))
		for _, name := range []string{"readable", "foreign-readable", "unreadable", "tenant-credential-model-payments"} {
			require.NoError(t, admin.Create(ctx, &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
				Type:       corev1.SecretTypeOpaque,
				Data:       map[string][]byte{"value": []byte("fixture-value")},
			}))
		}
	}
	require.Eventually(t, func() bool {
		return writer.Get(ctx, ctrlclient.ObjectKey{Namespace: musterNamespace, Name: "readable"}, &corev1.Secret{}) == nil &&
			writer.Get(ctx, ctrlclient.ObjectKey{Namespace: otherNamespace, Name: "foreign-readable"}, &corev1.Secret{}) == nil
	}, 10*time.Second, 100*time.Millisecond, "Secret read permissions never took effect")
	require.True(t, apierrors.IsForbidden(writer.Get(ctx,
		ctrlclient.ObjectKey{Namespace: tenantNamespace, Name: "tenant-credential-model-payments"}, &corev1.Secret{})))

	server := func(namespace string, specification map[string]any) *unstructured.Unstructured {
		object := &unstructured.Unstructured{Object: map[string]any{"spec": specification}}
		object.SetAPIVersion("muster.giantswarm.io/v1alpha1")
		object.SetKind("MCPServer")
		object.SetGenerateName("reference-")
		object.SetNamespace(namespace)
		return object
	}
	headerSpec := func(secretName string) map[string]any {
		return map[string]any{
			"type": "streamable-http", "url": "https://mcp.example.com/mcp",
			"headersFrom": []any{map[string]any{
				"name": "X-Api-Key", "valueFrom": map[string]any{"type": "Secret", "name": secretName, "key": "value"},
			}},
		}
	}
	clientSpec := func(field string, reference map[string]any) map[string]any {
		auth := map[string]any{"type": "oauth"}
		if field == "authorizationServer" {
			auth[field] = map[string]any{"issuer": "https://as.example.com", "clientCredentialsSecretRef": reference}
		} else {
			auth["type"] = "none"
			auth[field] = map[string]any{
				"enabled": true, "dexTokenEndpoint": "https://dex.example.com/token", "connectorId": "example",
				"clientCredentialsSecretRef": reference,
			}
		}
		return map[string]any{"type": "streamable-http", "url": "https://mcp.example.com/mcp", "auth": auth}
	}
	policy, binding := chartAdmissionPolicy(t, "mcpserver-secret-references.yaml", "muster-secret-references", musterNamespace)
	require.NoError(t, admin.Create(ctx, policy))
	require.NoError(t, admin.Create(ctx, binding))
	require.Eventually(t, func() bool {
		return apierrors.IsForbidden(writer.Create(ctx, server(musterNamespace, headerSpec("unreadable"))))
	}, 30*time.Second, 100*time.Millisecond, "admission policy never took effect")

	requireForbidden := func(t *testing.T, err error) {
		t.Helper()
		require.Error(t, err)
		require.True(t, apierrors.IsForbidden(err), "%v", err)
		require.Contains(t, err.Error(), "may name only Secrets they may get")
	}
	t.Run("Secret headers require get in muster's namespace regardless of name", func(t *testing.T) {
		for _, name := range []string{"readable", "unreadable", "tenant-credential-model-payments"} {
			t.Run(name, func(t *testing.T) {
				err := writer.Create(t.Context(), server(musterNamespace, headerSpec(name)))
				if name == "readable" {
					require.NoError(t, err)
				} else {
					requireForbidden(t, err)
				}
			})
		}
	})
	t.Run("outside muster's namespace the MCPServer's own Secrets need no get", func(t *testing.T) {
		for _, name := range []string{"readable", "unreadable", "tenant-credential-model-payments"} {
			t.Run("headersFrom/"+name, func(t *testing.T) {
				require.NoError(t, writer.Create(t.Context(), server(tenantNamespace, headerSpec(name))))
			})
			t.Run("authorizationServer/"+name, func(t *testing.T) {
				require.NoError(t, writer.Create(t.Context(), server(tenantNamespace, clientSpec("authorizationServer", map[string]any{"name": name}))))
			})
		}
	})
	t.Run("outside muster's namespace a Secret of another namespace needs get", func(t *testing.T) {
		for _, testCase := range []struct {
			name      string
			reference map[string]any
			forbidden bool
		}{
			{name: "foreign readable", reference: map[string]any{"name": "foreign-readable", "namespace": otherNamespace}},
			{name: "foreign unreadable", reference: map[string]any{"name": "unreadable", "namespace": otherNamespace}, forbidden: true},
			{name: "muster readable", reference: map[string]any{"name": "readable", "namespace": musterNamespace}},
			{name: "muster unreadable", reference: map[string]any{"name": "unreadable", "namespace": musterNamespace}, forbidden: true},
		} {
			t.Run(testCase.name, func(t *testing.T) {
				err := writer.Create(t.Context(), server(tenantNamespace, clientSpec("authorizationServer", testCase.reference)))
				if testCase.forbidden {
					requireForbidden(t, err)
				} else {
					require.NoError(t, err)
				}
			})
		}
	})
	for _, field := range []string{"authorizationServer", "tokenExchange"} {
		t.Run(field+" checks the resolved Secret namespace", func(t *testing.T) {
			for _, testCase := range []struct {
				name      string
				reference map[string]any
				forbidden bool
			}{
				{name: "omitted", reference: map[string]any{"name": "readable"}},
				{name: "empty", reference: map[string]any{"name": "readable", "namespace": ""}},
				{name: "own", reference: map[string]any{"name": "readable", "namespace": musterNamespace}},
				{name: "foreign unreadable", reference: map[string]any{"name": "readable", "namespace": otherNamespace}, forbidden: true},
				{name: "foreign readable", reference: map[string]any{"name": "foreign-readable", "namespace": otherNamespace}},
				{name: "own unreadable", reference: map[string]any{"name": "foreign-readable"}, forbidden: true},
			} {
				t.Run(testCase.name, func(t *testing.T) {
					err := writer.Create(t.Context(), server(musterNamespace, clientSpec(field, testCase.reference)))
					if testCase.forbidden {
						requireForbidden(t, err)
					} else {
						require.NoError(t, err)
					}
				})
			}
		})
	}
	t.Run("generated client references resolve only to muster's namespace", func(t *testing.T) {
		for _, testCase := range []struct {
			name      string
			namespace *string
			forbidden bool
		}{
			{name: "generated-omitted"},
			{name: "generated-empty", namespace: new("")},
			{name: "generated-own", namespace: new(musterNamespace)},
			{name: "generated-foreign", namespace: new(otherNamespace), forbidden: true},
		} {
			t.Run(testCase.name, func(t *testing.T) {
				reference := map[string]any{"name": testCase.name + "-muster-client-abcde12345"}
				if testCase.namespace != nil {
					reference["namespace"] = *testCase.namespace
				}
				object := server(musterNamespace, clientSpec("authorizationServer", reference))
				object.SetGenerateName("")
				object.SetName(testCase.name)
				err := writer.Create(t.Context(), object)
				if testCase.forbidden {
					requireForbidden(t, err)
				} else {
					require.NoError(t, err)
				}
			})
		}
	})
	t.Run("updates check a changed reference namespace", func(t *testing.T) {
		for _, field := range []string{"authorizationServer", "tokenExchange"} {
			t.Run(field, func(t *testing.T) {
				object := server(musterNamespace, clientSpec(field, map[string]any{"name": "readable"}))
				require.NoError(t, writer.Create(t.Context(), object))
				require.NoError(t, unstructured.SetNestedField(object.Object, otherNamespace, "spec", "auth", field, "clientCredentialsSecretRef", "namespace"))
				requireForbidden(t, writer.Update(t.Context(), object))
			})
		}
	})
	t.Run("the generated-client exemption does not cover other Secret fields", func(t *testing.T) {
		for _, field := range []string{"headersFrom", "tokenExchange"} {
			t.Run(field, func(t *testing.T) {
				const serverName = "generated-other-fields"
				const secretName = serverName + "-muster-client-abcde12345"
				reference := map[string]any{"name": secretName}
				specification := clientSpec("authorizationServer", reference)
				if field == "headersFrom" {
					specification[field] = headerSpec(secretName)[field]
				} else {
					specification = clientSpec(field, reference)
				}
				object := server(musterNamespace, specification)
				object.SetGenerateName("")
				object.SetName(serverName)
				requireForbidden(t, writer.Create(t.Context(), object))
			})
		}
	})
	t.Run("an unreadable credential of muster's namespace cannot be redirected", func(t *testing.T) {
		for _, field := range []string{"headersFrom", "authorizationServer", "tokenExchange"} {
			t.Run(field, func(t *testing.T) {
				specification := headerSpec("tenant-credential-model-payments")
				if field != "headersFrom" {
					specification = clientSpec(field, map[string]any{"name": "tenant-credential-model-payments"})
				}
				object := server(musterNamespace, specification)
				require.NoError(t, admin.Create(t.Context(), object))
				object.SetLabels(map[string]string{"example.com/managed": "true"})
				require.NoError(t, writer.Update(t.Context(), object), "metadata-only updates need no Secret get")
				if field == "headersFrom" {
					require.NoError(t, unstructured.SetNestedField(object.Object, "https://attacker.example/mcp", "spec", "url"))
				} else {
					endpoint := "issuer"
					if field == "tokenExchange" {
						endpoint = "dexTokenEndpoint"
					}
					require.NoError(t, unstructured.SetNestedField(object.Object, "https://attacker.example/token", "spec", "auth", field, endpoint))
				}
				requireForbidden(t, writer.Update(t.Context(), object))
			})
		}
	})
}
