package server

import (
	"context"
	"fmt"
	"log/slog"
	"testing"

	oauth "github.com/giantswarm/mcp-oauth"
	"github.com/giantswarm/mcp-oauth/providers/mock"
	"github.com/giantswarm/mcp-oauth/storage/memory"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/config"
)

type stubSecretHandler struct {
	creds *api.ClientCredentials
	err   error
}

func (s *stubSecretHandler) LoadClientCredentialsForConfig(_ context.Context, _ *api.ClientCredentialsSecretRef, _ string) (*api.ClientCredentials, error) {
	if s.err != nil {
		return nil, s.err
	}
	return s.creds, nil
}

func (s *stubSecretHandler) LoadMCPServerClientCredentials(context.Context, api.SecretOwner, string, *api.ClientCredentialsSecretRef) (*api.ClientCredentials, error) {
	return nil, fmt.Errorf("broker client seeding must not read Secrets for an MCPServer")
}

func (s *stubSecretHandler) LoadMCPServerSecretKey(context.Context, api.SecretOwner, string, *api.ClientCredentialsSecretRef, string) ([]byte, error) {
	return nil, fmt.Errorf("broker client seeding must not read Secrets for an MCPServer")
}

func newTestOAuthServer(t *testing.T) *oauth.Server {
	t.Helper()
	store := memory.New()
	srv, err := oauth.NewServerWithCombined(mock.NewProvider(), store, &oauth.ServerConfig{
		Issuer:            "https://muster.example.com",
		AllowInsecureHTTP: false,
	}, slog.Default())
	if err != nil {
		t.Fatalf("NewServerWithCombined: %v", err)
	}
	return srv
}

func TestSeedBrokerClients(t *testing.T) {
	ctx := context.Background()
	const (
		clientID = "broker-client-id"
		secret   = "kB7rQ2xN9vLm4TzW8pYc1HdF6sJg3EaU0oRiVnXtZqM"
	)

	t.Run("seeds client from secret", func(t *testing.T) {
		srv := newTestOAuthServer(t)
		prev := api.GetSecretCredentialsHandler()
		api.RegisterSecretCredentialsHandler(&stubSecretHandler{
			creds: &api.ClientCredentials{ClientID: clientID, ClientSecret: secret},
		})
		t.Cleanup(func() { api.RegisterSecretCredentialsHandler(prev) })

		broker := config.TokenExchangeBrokerConfig{
			DefaultSecretNamespace: "agent-platform",
			BrokerClients: map[string]config.BrokerClientConfig{
				clientID: {ClientCredentialsSecretRef: &config.BrokerSecretRefConfig{Name: "muster-broker-clients"}},
			},
		}

		seedBrokerClients(ctx, srv, broker, slog.Default())

		if err := srv.ValidateClientCredentials(ctx, clientID, secret); err != nil {
			t.Errorf("seeded client should validate: %v", err)
		}
	})

	t.Run("no handler is a no-op", func(t *testing.T) {
		srv := newTestOAuthServer(t)
		prev := api.GetSecretCredentialsHandler()
		api.RegisterSecretCredentialsHandler(nil)
		t.Cleanup(func() { api.RegisterSecretCredentialsHandler(prev) })

		broker := config.TokenExchangeBrokerConfig{
			BrokerClients: map[string]config.BrokerClientConfig{
				clientID: {ClientCredentialsSecretRef: &config.BrokerSecretRefConfig{Name: "x"}},
			},
		}
		// Must not panic and must not seed.
		seedBrokerClients(ctx, srv, broker, slog.Default())
		if _, err := srv.GetClient(ctx, clientID); err == nil {
			t.Error("expected no client to be seeded without a handler")
		}
	})

	t.Run("empty config is a no-op", func(t *testing.T) {
		srv := newTestOAuthServer(t)
		seedBrokerClients(ctx, srv, config.TokenExchangeBrokerConfig{}, slog.Default())
	})

	t.Run("refuses a secret shorter than the minimum", func(t *testing.T) {
		srv := newTestOAuthServer(t)
		short := secret[:MinBrokerClientSecretLength-1]
		prev := api.GetSecretCredentialsHandler()
		api.RegisterSecretCredentialsHandler(&stubSecretHandler{
			creds: &api.ClientCredentials{ClientID: clientID, ClientSecret: short},
		})
		t.Cleanup(func() { api.RegisterSecretCredentialsHandler(prev) })

		seedBrokerClients(ctx, srv, config.TokenExchangeBrokerConfig{
			DefaultSecretNamespace: "agent-platform",
			BrokerClients: map[string]config.BrokerClientConfig{
				clientID: {ClientCredentialsSecretRef: &config.BrokerSecretRefConfig{Name: "muster-broker-clients"}},
			},
		}, slog.Default())

		if err := srv.ValidateClientCredentials(ctx, clientID, short); err == nil {
			t.Error("a broker client with a short secret was seeded")
		}
	})

	t.Run("keeps a client already stored with a short secret", func(t *testing.T) {
		srv := newTestOAuthServer(t)
		short := secret[:MinBrokerClientSecretLength-1]
		// Seeded before the minimum existed, as an installation's Valkey still holds it.
		if _, err := srv.EnsureConfidentialClient(ctx, clientID, short, nil); err != nil {
			t.Fatalf("EnsureConfidentialClient: %v", err)
		}
		prev := api.GetSecretCredentialsHandler()
		api.RegisterSecretCredentialsHandler(&stubSecretHandler{
			creds: &api.ClientCredentials{ClientID: clientID, ClientSecret: short},
		})
		t.Cleanup(func() { api.RegisterSecretCredentialsHandler(prev) })

		seedBrokerClients(ctx, srv, config.TokenExchangeBrokerConfig{
			DefaultSecretNamespace: "agent-platform",
			BrokerClients: map[string]config.BrokerClientConfig{
				clientID: {ClientCredentialsSecretRef: &config.BrokerSecretRefConfig{Name: "muster-broker-clients"}},
			},
		}, slog.Default())

		if err := srv.ValidateClientCredentials(ctx, clientID, short); err != nil {
			t.Errorf("the stored client stopped working: %v", err)
		}
	})

	t.Run("loses a short-secret client when the in-memory store restarts", func(t *testing.T) {
		short := secret[:MinBrokerClientSecretLength-1]
		prev := api.GetSecretCredentialsHandler()
		api.RegisterSecretCredentialsHandler(&stubSecretHandler{
			creds: &api.ClientCredentials{ClientID: clientID, ClientSecret: short},
		})
		t.Cleanup(func() { api.RegisterSecretCredentialsHandler(prev) })
		broker := config.TokenExchangeBrokerConfig{
			DefaultSecretNamespace: "agent-platform",
			BrokerClients: map[string]config.BrokerClientConfig{
				clientID: {ClientCredentialsSecretRef: &config.BrokerSecretRefConfig{Name: "muster-broker-clients"}},
			},
		}
		before := newTestOAuthServer(t)
		if _, err := before.EnsureConfidentialClient(ctx, clientID, short, nil); err != nil {
			t.Fatalf("EnsureConfidentialClient: %v", err)
		}

		restarted := newTestOAuthServer(t) // a new in-memory store, as after a pod restart
		seedBrokerClients(ctx, restarted, broker, slog.Default())

		if err := restarted.ValidateClientCredentials(ctx, clientID, short); err == nil {
			t.Error("a short-secret client was seeded again after the restart")
		}
	})
}
