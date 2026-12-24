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

// TestIDJAGExchangeCELEnvtest applies MCPServers to a real kube-apiserver with
// the generated CRD: idJAG takes a dexTokenEndpoint only with the connector and
// client credentials of the exchange. api.ValidateIDJAG is the same rule for
// filesystem mode (TestValidateIDJAG).
//
// Requires envtest binaries: run via `make test-envtest`, which resolves
// KUBEBUILDER_ASSETS with setup-envtest. Skipped otherwise.
func TestIDJAGExchangeCELEnvtest(t *testing.T) {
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

	const endpoint, rejection = "https://dex.example.com/token", "dexTokenEndpoint needs connectorId and clientCredentialsSecretRef"
	credentials := &musterv1alpha1.ClientCredentialsSecretRef{Name: "dex"}
	idJAG := &musterv1alpha1.IDJAGConfig{}

	tests := []struct {
		name     string
		exchange musterv1alpha1.TokenExchangeConfig
		rejected bool
	}{
		{name: "own-dex-client", exchange: musterv1alpha1.TokenExchangeConfig{}},
		{name: "own-dex-client-connector", exchange: musterv1alpha1.TokenExchangeConfig{ConnectorID: "local"}},
		{name: "exchange-first", exchange: musterv1alpha1.TokenExchangeConfig{DexTokenEndpoint: endpoint, ExpectedIssuer: "https://issuer.example.com", ConnectorID: "self", ClientCredentialsSecretRef: credentials}},
		{name: "exchange-without-connector", exchange: musterv1alpha1.TokenExchangeConfig{DexTokenEndpoint: endpoint, ClientCredentialsSecretRef: credentials}, rejected: true},
		{name: "exchange-without-credentials", exchange: musterv1alpha1.TokenExchangeConfig{DexTokenEndpoint: endpoint, ConnectorID: "self"}, rejected: true},
		{name: "credentials-without-endpoint", exchange: musterv1alpha1.TokenExchangeConfig{ConnectorID: "self", ClientCredentialsSecretRef: credentials}, rejected: true},
		{name: "expected-issuer-without-endpoint", exchange: musterv1alpha1.TokenExchangeConfig{ExpectedIssuer: "https://issuer.example.com"}, rejected: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.exchange.Enabled, tt.exchange.IDJAG = true, idJAG
			server := &musterv1alpha1.MCPServer{
				ObjectMeta: metav1.ObjectMeta{Name: tt.name, Namespace: "default"},
				Spec: musterv1alpha1.MCPServerSpec{
					Type: "streamable-http",
					URL:  "https://backend.example.com/mcp",
					Auth: &musterv1alpha1.MCPServerAuth{Type: "oauth", TokenExchange: &tt.exchange},
				},
			}
			err := k8s.Create(context.Background(), server)
			if !tt.rejected {
				require.NoError(t, err)
				return
			}
			require.True(t, apierrors.IsInvalid(err), "want an admission rejection, got %v", err)
			require.ErrorContains(t, err, rejection)
		})
	}
}
