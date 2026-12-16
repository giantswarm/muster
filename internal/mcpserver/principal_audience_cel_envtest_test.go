package mcpserver

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	kubernetesclient "github.com/giantswarm/muster/v5/internal/client/kubernetes"
	musterv1alpha1 "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"
)

// TestPrincipalAudienceCELEnvtest applies MCPServers to a real kube-apiserver
// with the generated CRD: principalAudience is admitted on a streamable-http
// server, and only without a person's sign-in, token or grants other than
// grantApp's, which needs principalAudience.
// api.ValidatePrincipalAudience is the same rule for filesystem mode
// (TestValidatePrincipalAudience).
//
// Requires envtest binaries: run via `make test-envtest`, which resolves
// KUBEBUILDER_ASSETS with setup-envtest. Skipped otherwise.
func TestPrincipalAudienceCELEnvtest(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS not set; run via `make test-envtest`")
	}

	testEnv := &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "helm", "muster", "crds")},
		ErrorIfCRDPathMissing: true,
	}
	cfg, err := testEnv.Start()
	require.NoError(t, err, "start envtest")
	t.Cleanup(func() {
		if err := testEnv.Stop(); err != nil {
			t.Errorf("stop envtest: %v", err)
		}
	})
	k8s, err := kubernetesclient.New(cfg)
	require.NoError(t, err)

	const rejection = "principalAudience reaches the server with the organization principal's token or a person's grant of grantApp only"
	tests := []struct {
		name       string
		serverType string
		auth       *musterv1alpha1.MCPServerAuth
		rejected   string
	}{
		{name: "principal-audience", auth: &musterv1alpha1.MCPServerAuth{PrincipalAudience: "beekeeper"}},
		{name: "type-none", auth: &musterv1alpha1.MCPServerAuth{Type: "none", PrincipalAudience: "pro"}},
		{name: "sse", serverType: "sse", auth: &musterv1alpha1.MCPServerAuth{PrincipalAudience: "beekeeper"},
			rejected: "auth.principalAudience is only allowed when type is streamable-http"},
		{name: "a-second-scope", auth: &musterv1alpha1.MCPServerAuth{PrincipalAudience: "beekeeper openid"}, rejected: "spec.auth.principalAudience"},
		{name: "oauth", auth: &musterv1alpha1.MCPServerAuth{Type: "oauth", PrincipalAudience: "beekeeper"}, rejected: rejection},
		{name: "forward-token", auth: &musterv1alpha1.MCPServerAuth{ForwardToken: true, PrincipalAudience: "beekeeper"}, rejected: rejection},
		{name: "token-exchange", auth: &musterv1alpha1.MCPServerAuth{PrincipalAudience: "beekeeper",
			TokenExchange: &musterv1alpha1.TokenExchangeConfig{Enabled: true, DexTokenEndpoint: "https://dex.example.com/token", ConnectorID: "muster"}}, rejected: rejection},
		{name: "required-audiences", auth: &musterv1alpha1.MCPServerAuth{PrincipalAudience: "beekeeper", RequiredAudiences: []string{"k8s"}}, rejected: rejection},
		{name: "grant-app", auth: &musterv1alpha1.MCPServerAuth{PrincipalAudience: "beekeeper", GrantApp: "my-workspaces-app"}},
		{name: "grant-app-alone", auth: &musterv1alpha1.MCPServerAuth{GrantApp: "my-workspaces-app"},
			rejected: "grantApp lets people reach a server for the organization principal with their grant of a provider App, so it needs principalAudience"},
		{name: "grant-app-no-app-name", auth: &musterv1alpha1.MCPServerAuth{PrincipalAudience: "beekeeper", GrantApp: "My_App"}, rejected: "spec.auth.grantApp"},
		{name: "grant-app-forwarding", auth: &musterv1alpha1.MCPServerAuth{PrincipalAudience: "beekeeper", GrantApp: "my-workspaces-app", ForwardToken: true}, rejected: rejection},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			serverType := tt.serverType
			if serverType == "" {
				serverType = "streamable-http"
			}
			server := &musterv1alpha1.MCPServer{
				ObjectMeta: metav1.ObjectMeta{Name: tt.name, Namespace: "default"},
				Spec: musterv1alpha1.MCPServerSpec{
					Type: serverType,
					URL:  "https://beekeeper.example.com/mcp",
					Auth: tt.auth,
				},
			}
			err := k8s.Create(context.Background(), server)
			if tt.rejected == "" {
				require.NoError(t, err)
				return
			}
			require.True(t, apierrors.IsInvalid(err), "want an admission rejection, got %v", err)
			require.ErrorContains(t, err, tt.rejected)
		})
	}
}
