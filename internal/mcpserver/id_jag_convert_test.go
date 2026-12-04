package mcpserver

import (
	"testing"

	"github.com/stretchr/testify/require"

	musterv1alpha1 "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"
)

func TestIDJAGConfigurationRoundTrip(t *testing.T) {
	source := &musterv1alpha1.MCPServerAuth{Type: "oauth", TokenExchange: &musterv1alpha1.TokenExchangeConfig{Enabled: true, IDJAG: &musterv1alpha1.IDJAGConfig{Issuer: "https://backend.test/", Resource: "https://backend.test/mcp", ClientID: "muster"}}}
	converted := convertCRDAuthToAPI(source)
	require.Equal(t, "https://backend.test/", converted.TokenExchange.IDJAG.Issuer)
	require.Equal(t, source, convertAPIAuthToCRD(converted))
	copy := source.DeepCopy()
	copy.TokenExchange.IDJAG.Issuer = "https://another.test"
	require.Equal(t, "https://backend.test/", source.TokenExchange.IDJAG.Issuer)
}
