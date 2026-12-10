package mcpserver

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/services"
)

// stubIDJAGResolver answers every resolution with a fixed outcome.
type stubIDJAGResolver struct {
	resolved *api.IDJAGConfig
	err      error
	keys     []string
}

func (r *stubIDJAGResolver) ResolveIDJAG(_ context.Context, serverKey, _ string, _ *api.IDJAGConfig) (*api.IDJAGConfig, error) {
	r.keys = append(r.keys, serverKey)
	return r.resolved, r.err
}

func registerIDJAGResolver(t *testing.T, resolver api.IDJAGResolver) {
	t.Helper()
	previous := api.GetIDJAGResolver()
	api.RegisterIDJAGResolver(resolver)
	t.Cleanup(func() { api.RegisterIDJAGResolver(previous) })
}

func idJAGDefinition(url string) *api.MCPServer {
	return &api.MCPServer{
		Name:      "remote-id-jag",
		Namespace: "agent-platform",
		Type:      api.MCPServerTypeStreamableHTTP,
		URL:       url + "/mcp",
		Auth: &api.MCPServerAuth{
			Type:          "oauth",
			TokenExchange: &api.TokenExchangeConfig{Enabled: true, IDJAG: &api.IDJAGConfig{}},
		},
	}
}

// TestIDJAGProbeResolvesFromResourceMetadata: the token endpoint probe of an
// ID-JAG server resolves its issuer and resource as a caller's exchange does.
// Metadata that cannot supply them fails the server without a retry; metadata
// that does not answer is retried like a token endpoint that does not.
func TestIDJAGProbeResolvesFromResourceMetadata(t *testing.T) {
	resolved := &api.IDJAGConfig{Issuer: "https://backend.example.test", Resource: "https://backend.example.test/mcp"}
	tests := []struct {
		name       string
		resolver   *stubIDJAGResolver
		wantProbe  bool
		wantReason api.TokenExchangeFailureClass
		wantRetry  bool
	}{
		{name: "resolved", resolver: &stubIDJAGResolver{resolved: resolved}, wantProbe: true},
		{name: "metadata contradicts the pin", resolver: &stubIDJAGResolver{err: &api.IDJAGMetadataError{Err: errors.New("issuer is not listed")}}, wantReason: api.TokenExchangeFailureMetadata},
		{name: "metadata does not answer", resolver: &stubIDJAGResolver{err: &api.TokenEndpointUnavailableError{Endpoint: "https://backend.example.test/mcp", Err: errEndpointTimeout}}, wantReason: api.TokenExchangeFailureEndpoint, wantRetry: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			withBackoff(t, time.Second, time.Second)
			recordEvents(t)
			prober := registerProber(t)
			prober.answerWith(errProbeRejectedSubjectToken)
			registerIDJAGResolver(t, tt.resolver)

			backend := startHTTPStatusServer(t, http.StatusUnauthorized)
			svc, err := NewService(idJAGDefinition(backend.URL))
			require.NoError(t, err)
			t.Cleanup(func() { _ = svc.Stop(context.Background()) })
			require.True(t, api.IsAuthRequiredError(svc.Start(t.Context())))

			svc.RecordTokenExchangeOutcome(errEndpointTimeout)
			err = svc.Start(t.Context())
			require.Equal(t, []string{svc.GetName()}, tt.resolver.keys)

			if tt.wantProbe {
				require.True(t, api.IsAuthRequiredError(err), "%v", err)
				assert.Equal(t, services.StateAwaitingSession, svc.GetState())
				probes := prober.probes()
				require.Len(t, probes, 1)
				assert.Equal(t, resolved, probes[0].IDJAG, "the probe uses the resolved issuer and resource")
				assert.Equal(t, &api.IDJAGConfig{}, svc.definition.Auth.TokenExchange.IDJAG, "the definition is never changed")
				return
			}
			require.Error(t, err)
			assert.Empty(t, prober.probes(), "nothing is probed without an issuer and resource")
			assert.Equal(t, services.StateFailed, svc.GetState())
			assert.Equal(t, string(tt.wantReason), svc.GetServiceData()[api.ServiceDataFailureReason])
			assert.Equal(t, tt.wantRetry, svc.GetNextRetryAfter() != nil)
			assert.Equal(t, tt.wantRetry, svc.isTokenEndpointProbeDue())
		})
	}
}
