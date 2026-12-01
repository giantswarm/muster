package aggregator

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/mcpserver"
)

func TestSharedIssuerClientConsumer(t *testing.T) {
	owner := tenantGithub(&api.ClientCredentialsSecretRef{Name: "connector-client"})
	as := owner.AuthConfig.AuthorizationServer
	metadata, err := json.Marshal([]map[string]any{{
		"apiVersion": "muster.giantswarm.io/v1alpha1", "kind": "MCPServer", "name": "github", "uid": owner.UID,
		"destinations": owner.SecretOwner().ForAuthorizationServer(as).Destinations,
	}})
	require.NoError(t, err)
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "connector-client", Namespace: owner.Namespace,
			Annotations:     map[string]string{"credential.giantswarm.io/consumers": string(metadata)},
			OwnerReferences: []metav1.OwnerReference{{APIVersion: "muster.giantswarm.io/v1alpha1", Kind: "MCPServer", Name: "github", UID: types.UID(owner.UID)}},
		},
		Type: corev1.SecretTypeOpaque,
		Data: map[string][]byte{"client-id": []byte("client"), "client-secret": []byte("fixture-value")},
	}
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	kubernetes := fake.NewClientBuilder().WithScheme(scheme).WithObjects(secret).Build()
	api.RegisterSecretCredentialsHandler(mcpserver.NewCredentialsAdapter(kubernetes))
	t.Cleanup(func() { api.RegisterSecretCredentialsHandler(nil) })
	handler := &pinCaptureHandler{mockOAuthHandler: newMockOAuthHandler(true), pins: map[string]api.IssuerPin{}}
	api.RegisterOAuthHandler(handler)
	t.Cleanup(func() { api.RegisterOAuthHandler(nil) })
	aggregator := bareAggregator()
	aggregator.definedServers = func() map[string]*ServerInfo { return map[string]*ServerInfo{owner.Name: owner} }
	require.NoError(t, aggregator.pinAuthorizationServer(t.Context(), owner))
	require.Len(t, handler.pins, 1)

	for _, testCase := range []struct {
		name   string
		change func(*ServerInfo)
	}{
		{name: "another connector", change: func(info *ServerInfo) { info.Name, info.UID = "org-a/another", "another-uid" }},
		{name: "recreated connector", change: func(info *ServerInfo) { info.UID = "recreated-uid" }},
		{name: "changed destination", change: func(info *ServerInfo) { info.URL = "https://attacker.example/mcp" }},
		{name: "discovered issuer", change: func(info *ServerInfo) {
			info.Name, info.UID = "org-a/discovered", "discovered-uid"
			info.AuthConfig = discoveredSubjectAuth()
			info.AuthInfo = &AuthInfo{Issuer: as.Issuer}
		}},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			consumer := tenantGithub(as.ClientCredentialsSecretRef)
			testCase.change(consumer)
			require.ErrorIs(t, aggregator.checkIssuerClientConsumer(t.Context(), consumer), api.ErrSecretNotBound)
			_, err := aggregator.newSessionClient(t.Context(), consumer, "session", "alice", false)
			require.ErrorIs(t, err, api.ErrSecretNotBound)
			if !isDiscoveredDescription(consumer) {
				require.ErrorIs(t, aggregator.pinAuthorizationServer(t.Context(), consumer), api.ErrSecretNotBound)
			}
		})
	}

	secret.Annotations = nil
	require.NoError(t, kubernetes.Update(t.Context(), secret))
	another := tenantGithub(as.ClientCredentialsSecretRef)
	another.Name, another.UID = "org-a/another", "another-uid"
	require.NoError(t, aggregator.checkIssuerClientConsumer(t.Context(), another))
}
