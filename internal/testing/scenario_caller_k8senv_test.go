//go:build !windows && k8senv

package testing

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/giantswarm/muster/v5/internal/config"
	"github.com/giantswarm/muster/v5/internal/server"
)

func TestScenarioCallerK8senv(t *testing.T) {
	if reason := kubernetesModeUnavailableReason(); reason != "" {
		t.Skip(reason)
	}
	m := newK8senvTestManager(t)
	const id, port = "scenario-caller-test", 20400
	const resource = "http://localhost:20400"
	dir := t.TempDir()
	ctx := t.Context()
	pre := &MusterPreConfiguration{Mode: ModeKubernetes}
	require.NoError(t, m.startKubernetes(ctx, id, dir, pre, m.logger))
	t.Cleanup(func() { m.stopKubernetes(id, m.logger) })
	token, err := m.defaultClientBearer(ctx, id, port, nil)
	require.NoError(t, err)
	ik := m.kubernetesFor(id)
	subject := "system:serviceaccount:" + ik.namespace + ":" + scenarioCallerName

	checkCallerClaims(t, token, subject, m.controlPlane.issuer.url, resource)
	checkCallerRole(t, m.controlPlane.client, ik.namespace)

	cfg := rest.AnonymousClientConfig(m.controlPlane.config)
	anon, err := discovery.NewDiscoveryClientForConfig(cfg)
	require.NoError(t, err)
	_, err = anon.RESTClient().Get().AbsPath(serviceAccountJWKSPath).DoRaw(ctx)
	require.True(t, apierrors.IsUnauthorized(err))
	// The issuer serves only discovery and the public keys.
	for path, status := range map[string]int{serviceAccountJWKSPath: http.StatusOK, "/api/v1/namespaces": http.StatusNotFound} {
		resp, err := m.controlPlane.issuer.server.Client().Get(m.controlPlane.issuer.url + path)
		require.NoError(t, err)
		require.Equal(t, status, resp.StatusCode)
		_, err = io.Copy(io.Discard, resp.Body)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
	}

	require.NoError(t, m.generateConfigFilesWithMocks(dir, pre, port, nil, id, m.logger))
	data, err := os.ReadFile(filepath.Join(dir, "muster", "config.yaml"))
	require.NoError(t, err)
	var rendered config.MusterConfig
	require.NoError(t, yaml.Unmarshal(data, &rendered))
	require.Equal(t, kubernetesAPIAudience, rendered.WritesAsCaller.KubernetesAudience)
	oauth := rendered.Aggregator.OAuth.Server
	require.True(t, oauth.Enabled)
	require.Equal(t, []string{resource}, oauth.TrustedAudiences)
	oauth.ExtraCAFile = filepath.Join(dir, "muster", "mock-oauth-ca.pem")

	// Exercise both verifiers. The kubeconfig goes through the instance's
	// ordinary TCP relay; SelfSubjectReview reports who Kubernetes saw.
	cfg.Host = "https://" + ik.proxy.addr()
	called := false
	mcp := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		idToken, ok := server.GetIDTokenFromContext(r.Context())
		require.True(t, ok && token == idToken, "middleware must pass the caller's original token")
		cfg.BearerToken = idToken
		caller, err := client.New(cfg, client.Options{Scheme: m.controlPlane.client.Scheme()})
		require.NoError(t, err)
		review := &authenticationv1.SelfSubjectReview{}
		require.NoError(t, caller.Create(r.Context(), review))
		require.Equal(t, subject, review.Status.UserInfo.Username)
		w.WriteHeader(http.StatusNoContent)
	})
	srv, err := server.NewOAuthHTTPServer(oauth, mcp, false)
	require.NoError(t, err)
	t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/mcp", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	mux := srv.CreateMux()
	mux.ServeHTTP(rec, req)
	require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())
	require.True(t, called)

	// A valid signature and an API audience alone do not grant a muster session.
	var sa corev1.ServiceAccount
	require.NoError(t, m.controlPlane.client.Get(ctx, client.ObjectKey{Namespace: ik.namespace, Name: scenarioCallerName}, &sa))
	apiOnly := &authenticationv1.TokenRequest{Spec: authenticationv1.TokenRequestSpec{Audiences: []string{kubernetesAPIAudience}}}
	require.NoError(t, m.controlPlane.client.SubResource("token").Create(ctx, &sa, apiOnly))
	req.Header.Set("Authorization", "Bearer "+apiOnly.Status.Token)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	require.Equal(t, http.StatusUnauthorized, rec.Code)
}

func checkCallerClaims(t *testing.T, token, subject, issuer, audience string) {
	t.Helper()
	// Inspect only the signed header and required claims; never log the bearer.
	parts := strings.Split(token, ".")
	require.Len(t, parts, 3)
	header, err := base64.RawURLEncoding.DecodeString(parts[0])
	require.NoError(t, err)
	var fields map[string]any
	require.NoError(t, json.Unmarshal(header, &fields))
	require.NotEmpty(t, fields["kid"])
	require.Equal(t, "ES256", fields["alg"])
	require.NotContains(t, fields, "typ")
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	require.NoError(t, err)
	var claims map[string]any
	require.NoError(t, json.Unmarshal(payload, &claims))
	require.Equal(t, subject, claims["sub"])
	require.Equal(t, issuer, claims["iss"])
	require.ElementsMatch(t, []any{audience, kubernetesAPIAudience}, claims["aud"])
	require.NotEmpty(t, claims["exp"])
	require.NotContains(t, claims, "email")
}

func checkCallerRole(t *testing.T, kube client.Client, namespace string) {
	t.Helper()
	var role rbacv1.Role
	key := client.ObjectKey{Namespace: namespace, Name: scenarioCallerName}
	require.NoError(t, kube.Get(t.Context(), key, &role))
	require.Equal(t, []rbacv1.PolicyRule{{APIGroups: []string{"muster.giantswarm.io"}, Resources: []string{"procedureruns"}, Verbs: []string{"create", "get", "list", "patch"}}}, role.Rules)
	var binding rbacv1.RoleBinding
	require.NoError(t, kube.Get(t.Context(), key, &binding))
	require.Equal(t, rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: role.Name}, binding.RoleRef)
	require.Equal(t, []rbacv1.Subject{{Kind: "ServiceAccount", Namespace: namespace, Name: scenarioCallerName}}, binding.Subjects)
}

func TestScenarioCallerExplicitMockK8senv(t *testing.T) {
	if reason := kubernetesModeUnavailableReason(); reason != "" {
		t.Skip(reason)
	}
	m := newK8senvTestManager(t)
	const id = "scenario-caller-explicit-mock"
	ctx := t.Context()
	pre := &MusterPreConfiguration{Mode: ModeKubernetes, MockOAuthServers: []MockOAuthServerConfig{{
		Name: "mock-dex", ClientID: "muster", ClientSecret: "unused", UseAsMusterOAuthServer: true,
	}}}
	servers, err := m.startMockOAuthServers(ctx, id, pre, m.logger)
	require.NoError(t, err)
	t.Cleanup(func() { m.stopMockOAuthServers(context.Background(), id, m.logger) })
	require.NoError(t, m.startKubernetes(ctx, id, t.TempDir(), pre, m.logger))
	t.Cleanup(func() { m.stopKubernetes(id, m.logger) })
	bearer, err := m.defaultClientBearer(ctx, id, 20401, servers)
	require.NoError(t, err)
	require.NotEmpty(t, bearer)
	cfg := rest.AnonymousClientConfig(m.controlPlane.config)
	cfg.Host = "https://" + m.kubernetesFor(id).proxy.addr()
	cfg.BearerToken = bearer
	c, err := client.New(cfg, client.Options{Scheme: m.controlPlane.client.Scheme()})
	require.NoError(t, err)
	err = c.Create(ctx, &authenticationv1.SelfSubjectReview{})
	require.True(t, apierrors.IsUnauthorized(err), "Kubernetes must reject the mock issuer's bearer: %v", err)
}
