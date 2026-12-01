package mcpserver

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/giantswarm/muster/v5/internal/api"
)

const boundCredentialPrefix = "tenant-credential-connector-"

func consumerSecret(t *testing.T, owner api.SecretOwner) *corev1.Secret {
	t.Helper()
	encoded, err := json.Marshal([]credentialConsumer{{
		APIVersion: "muster.giantswarm.io/v1alpha1", Kind: "MCPServer", Name: owner.Name,
		UID: owner.UID, Destinations: owner.Destinations,
	}})
	require.NoError(t, err)
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name: boundCredentialPrefix + owner.Name, Namespace: owner.Namespace,
			Annotations: map[string]string{consumersAnnotation: string(encoded)},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "muster.giantswarm.io/v1alpha1", Kind: "MCPServer", Name: owner.Name, UID: types.UID(owner.UID),
			}},
		},
		Type: corev1.SecretTypeOpaque,
		Data: map[string][]byte{"token": []byte("fixture-credential"), DefaultClientIDKey: []byte("client"), DefaultClientSecretKey: []byte("fixture-credential")},
	}
}

func TestBoundCredentialReads(t *testing.T) {
	owner := api.SecretOwner{Name: "example", Namespace: "org-acme", UID: "consumer-uid"}.ForDestination("https://mcp.example.com/mcp")
	for _, testCase := range []struct {
		name   string
		change func(*corev1.Secret, *api.SecretOwner)
		field  string
	}{
		{name: "missing metadata", change: func(secret *corev1.Secret, _ *api.SecretOwner) { secret.Annotations = nil }},
		{name: "invalid metadata", change: func(secret *corev1.Secret, _ *api.SecretOwner) {
			secret.Annotations[consumersAnnotation] = "{}"
		}},
		{name: "no owner", change: func(secret *corev1.Secret, _ *api.SecretOwner) { secret.OwnerReferences = nil }},
		{name: "wrong owner", change: func(secret *corev1.Secret, _ *api.SecretOwner) { secret.OwnerReferences[0].UID = "different" }},
		{name: "recreated server", change: func(_ *corev1.Secret, owner *api.SecretOwner) { owner.UID = "recreated-uid" }},
		{name: "another connector", change: func(_ *corev1.Secret, owner *api.SecretOwner) { owner.Name = "another" }},
		{name: "another namespace", change: func(_ *corev1.Secret, owner *api.SecretOwner) { owner.Namespace = "another" }},
		{name: "changed destination", change: func(_ *corev1.Secret, owner *api.SecretOwner) {
			owner.Destinations = []string{"https://attacker.example/mcp"}
		}},
		{name: "unresolved destination", change: func(_ *corev1.Secret, owner *api.SecretOwner) { owner.Destinations = nil }},
		{name: "another Secret name", change: func(secret *corev1.Secret, _ *api.SecretOwner) { secret.Name += "-another" }},
		{name: "custom Secret type", change: func(secret *corev1.Secret, _ *api.SecretOwner) { secret.Type = "example.com/custom" }},
		{name: "token exchange", field: api.SecretFieldTokenExchange},
		{name: "wrong consumer metadata", change: func(secret *corev1.Secret, _ *api.SecretOwner) {
			secret.Annotations[consumersAnnotation] = `[{"apiVersion":"example.com/v1","kind":"Model","name":"example","uid":"consumer-uid","destinations":["https://mcp.example.com/mcp"]}]`
		}},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			secret := consumerSecret(t, owner)
			currentOwner := owner
			if testCase.change != nil {
				testCase.change(secret, &currentOwner)
			}
			field := testCase.field
			if field == "" {
				field = api.SecretFieldHeadersFrom
			}
			logs := captureBindingLogs(t)
			adapter := bindingAdapter(t, secret, WithBoundCredentialSecretNamePrefix(boundCredentialPrefix))
			value, err := adapter.LoadMCPServerSecretKey(t.Context(), currentOwner, field,
				&api.ClientCredentialsSecretRef{Name: secret.Name, Namespace: secret.Namespace}, "token")
			require.ErrorIs(t, err, api.ErrSecretNotBound)
			require.Nil(t, value)
			require.Contains(t, logs.String(), "not bound")
			require.NotContains(t, logs.String(), "fixture-credential")
		})
	}
	t.Run("bound metadata is enforced even without a configured prefix", func(t *testing.T) {
		secret := consumerSecret(t, owner)
		adapter := bindingAdapter(t, secret)
		value, err := adapter.LoadMCPServerSecretKey(t.Context(), owner, api.SecretFieldHeadersFrom, &api.ClientCredentialsSecretRef{Name: secret.Name}, "token")
		require.NoError(t, err)
		require.Equal(t, "fixture-credential", string(value))
		owner.UID = "recreated"
		_, err = adapter.LoadMCPServerSecretKey(t.Context(), owner, api.SecretFieldHeadersFrom, &api.ClientCredentialsSecretRef{Name: secret.Name}, "token")
		require.ErrorIs(t, err, api.ErrSecretNotBound)
	})
}

func TestBoundOAuthClientDestinations(t *testing.T) {
	base := api.SecretOwner{Name: "example", Namespace: "org-acme", UID: "consumer-uid"}.ForDestination("https://mcp.example.com/mcp")
	authorizationServer := &api.MCPServerAuthAuthorizationServer{
		Issuer: "https://as.example.com", AuthorizationEndpoint: "https://as.example.com/authorize",
		TokenEndpoint: "https://as.example.com/token", RevocationEndpoint: "https://as.example.com/revoke",
	}
	owner := base.ForAuthorizationServer(authorizationServer)
	secret := consumerSecret(t, owner)
	adapter := bindingAdapter(t, secret, WithBoundCredentialSecretNamePrefix(boundCredentialPrefix))
	reference := &api.ClientCredentialsSecretRef{Name: secret.Name}
	credentials, err := adapter.LoadMCPServerClientCredentials(t.Context(), owner, api.SecretFieldAuthorizationServer, reference)
	require.NoError(t, err)
	require.Equal(t, "client", credentials.ClientID)
	for _, field := range []string{"issuer", "authorize", "token", "revoke", "backend"} {
		t.Run(field, func(t *testing.T) {
			changed := *authorizationServer
			current := base
			switch field {
			case "issuer":
				changed.Issuer = "https://attacker.example"
			case "authorize":
				changed.AuthorizationEndpoint = "https://attacker.example/authorize"
			case "token":
				changed.TokenEndpoint = "https://attacker.example/token"
			case "revoke":
				changed.RevocationEndpoint = "https://attacker.example/revoke"
			case "backend":
				current = base.ForDestination("https://attacker.example/mcp")
			}
			credentials, err := adapter.LoadMCPServerClientCredentials(t.Context(), current.ForAuthorizationServer(&changed), api.SecretFieldAuthorizationServer, reference)
			require.ErrorIs(t, err, api.ErrSecretNotBound)
			require.Nil(t, credentials)
			require.True(t, api.IsSignInRefused(err))
		})
	}
	_, err = adapter.LoadMCPServerClientCredentials(t.Context(), base.ForAuthorizationServer(&api.MCPServerAuthAuthorizationServer{Issuer: authorizationServer.Issuer}), api.SecretFieldAuthorizationServer, reference)
	require.ErrorIs(t, err, api.ErrSecretNotBound, "discovery must not introduce an unconfirmed credential endpoint")
	_, err = adapter.LoadMCPServerClientCredentials(t.Context(), base.ForDestination("").ForAuthorizationServer(authorizationServer), api.SecretFieldAuthorizationServer, reference)
	require.ErrorIs(t, err, api.ErrSecretNotBound, "a client cannot be read before its backend destination is known")
	require.Equal(t, []string{"https://mcp.example.com/mcp"}, base.Destinations)
}

func TestBoundCredentialMCPRequest(t *testing.T) {
	received := make(chan string, 8)
	mcpHandler := server.NewStreamableHTTPServer(newTestMCPServer())
	backend := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		received <- request.Header.Get("Authorization")
		mcpHandler.ServeHTTP(writer, request)
	}))
	t.Cleanup(backend.Close)
	owner := api.SecretOwner{Name: "example", Namespace: "org-acme", UID: "consumer-uid"}.ForDestination(backend.URL + "/mcp")
	secret := consumerSecret(t, owner)
	adapter := bindingAdapter(t, secret, WithBoundCredentialSecretNamePrefix(boundCredentialPrefix))
	registerSecretKeyReader(t, adapter)
	headers, err := ResolveHeaders(t.Context(), owner, nil, []api.MCPServerHeaderFrom{bearerFrom(secret.Name)})
	require.NoError(t, err)
	client := NewStreamableHTTPClientWithHeaders(owner.Destinations[0], headers).WithTransport(backend.Client().Transport)
	t.Cleanup(func() { _ = client.Close() })
	require.NoError(t, client.Initialize(t.Context()))
	require.Equal(t, "fixture-credential", <-received)
	_, err = ResolveHeaders(t.Context(), owner.ForDestination("https://attacker.example/mcp"), nil, []api.MCPServerHeaderFrom{bearerFrom(secret.Name)})
	require.ErrorIs(t, err, api.ErrSecretNotBound)
}
