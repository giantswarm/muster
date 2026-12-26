package aggregator

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"time"

	"k8s.io/client-go/kubernetes"
	ctrlconfig "sigs.k8s.io/controller-runtime/pkg/client/config"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/approval"
	"github.com/giantswarm/muster/v5/internal/config"
	"github.com/giantswarm/muster/v5/internal/credprovider"
	"github.com/giantswarm/muster/v5/pkg/logging"
)

// credentialProviderStopTimeout bounds the drain of in-flight FetchSecret
// calls at shutdown.
const credentialProviderStopTimeout = 5 * time.Second

// newCredentialProvider builds the egress gateway's credential provider from
// the configuration, its bindings on the shared Valkey client when muster
// runs on Valkey. Returns nil when it is disabled.
func (a *AggregatorServer) newCredentialProvider() (*credprovider.Provider, error) {
	cfg := a.config.CredentialProvider
	if !cfg.Enabled {
		return nil, nil
	}
	ttl := credprovider.DefaultBindingTTL
	if cfg.BindingTTL != "" {
		d, err := time.ParseDuration(cfg.BindingTTL)
		if err != nil || d <= 0 {
			return nil, fmt.Errorf("credential provider: bindingTTL %q is not a positive duration", cfg.BindingTTL)
		}
		ttl = d
	}
	var store credprovider.Store = credprovider.NewMemoryStore()
	if a.valkeyClient != nil {
		store = credprovider.NewValkeyStore(a.valkeyClient, a.valkeyKeyPrefix, a.valkeyEncryptor)
	}
	releasable, gitUsers, err := releasableWithProviderApps(cfg.Releasable, cfg.GitUsers, a.config.ProviderApps)
	if err != nil {
		return nil, fmt.Errorf("credential provider: %w", err)
	}
	return credprovider.NewProvider(credprovider.Options{
		Authority:       cfg.Authority,
		GatewayIdentity: cfg.GatewayIdentity,
		Releasable:      releasable,
		GitUsers:        gitUsers,
		ProviderApps:    a.providerApps.names(),
		MusterBearer:    cfg.ActorBearer.Enabled,
		BindingTTL:      ttl,
		Store:           store,
		Grants:          releaseSubjectGrant,
		Senders:         approvalSenderReviewer(a.config.MusterNamespace),

		LocalRunnerIssuer:  a.localRunnerIssuer(),
		LocalRunnerClients: cfg.LocalRunners.Clients,
	})
}

// localRunnerIssuer is the issuer local runners' ID tokens must carry: the
// identity provider muster signs people in with, only Dex's ("" otherwise,
// which NewProvider refuses with local runner clients).
func (a *AggregatorServer) localRunnerIssuer() string {
	if len(a.config.CredentialProvider.LocalRunners.Clients) == 0 {
		return ""
	}
	cfg, ok := a.config.OAuthServer.Config.(config.OAuthServerConfig)
	if !ok || cfg.Provider != "dex" {
		return ""
	}
	return cfg.Dex.IssuerURL
}

// approvalSenderReviewer reviews the senders of approval settings with the
// Kubernetes API as muster's ServiceAccount; nil (every bind carrying a
// sender token refused) without a cluster to ask.
func approvalSenderReviewer(namespace string) credprovider.SenderReviewer {
	cfg, err := ctrlconfig.GetConfig()
	if err != nil {
		logging.Warn("Aggregator", "No Kubernetes API to review senders of approval settings: binds that carry one are refused: %v", err)
		return nil
	}
	client, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		logging.Warn("Aggregator", "No Kubernetes client to review senders of approval settings: binds that carry one are refused: %v", err)
		return nil
	}
	return credprovider.KubernetesSenderReviewer{Client: client, Namespace: namespace}
}

// approvalDeciderReviewer reviews a trusted client's own workload token (the
// portal backend's projected ServiceAccount token, audience muster) for verb
// decide on toolapprovals in muster's namespace; nil (every decision and
// handoff of a trusted client refused) without a cluster to ask.
func approvalDeciderReviewer(namespace string) approval.WorkloadReviewer {
	cfg, err := ctrlconfig.GetConfig()
	if err != nil {
		logging.Warn("Aggregator", "No Kubernetes API to review trusted clients' workloads: inline decisions and sign-in handoffs are refused: %v", err)
		return nil
	}
	client, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		logging.Warn("Aggregator", "No Kubernetes client to review trusted clients' workloads: inline decisions and sign-in handoffs are refused: %v", err)
		return nil
	}
	return deciderReview(credprovider.KubernetesSenderReviewer{Client: client, Namespace: namespace, Verb: credprovider.ApprovalDeciderVerb})
}

// deciderReview adapts a sender review to the approval package's workload
// review: a token that does not pass is approval.ErrWorkloadNotAllowed.
func deciderReview(reviewer credprovider.SenderReviewer) approval.WorkloadReviewer {
	return func(ctx context.Context, token string) (string, error) {
		identity, err := reviewer.Review(ctx, token)
		if errors.Is(err, credprovider.ErrSenderNotAllowed) {
			return "", fmt.Errorf("%w: %w", approval.ErrWorkloadNotAllowed, err)
		}
		return identity, err
	}
}

// releaseSubjectGrant is the provider's GrantSource: the person's grant held
// by the OAuth proxy, refreshed when due.
func releaseSubjectGrant(ctx context.Context, subject, issuer string) *api.OAuthToken {
	handler := api.GetOAuthHandler()
	if handler == nil || !handler.IsEnabled() {
		return nil
	}
	releaser, ok := handler.(api.GrantReleaser)
	if !ok {
		return nil
	}
	return releaser.SubjectGrantForRelease(ctx, subject, issuer)
}

// registerSessionBindingRoutes builds the credential provider and its
// session bindings API: on a listener of its own (startCredentialProvider)
// and, while sessionBindings.onMainPort is on (deprecated), on the
// aggregator's mux too. A disabled provider registers nothing.
func (a *AggregatorServer) registerSessionBindingRoutes(mux *http.ServeMux, authenticate func(http.Handler) http.Handler) error {
	provider, err := a.newCredentialProvider()
	if err != nil || provider == nil {
		return err
	}
	a.sessionBindings = sessionBindingsHandler(provider, authenticate)
	if provider.LocalRunners() {
		// Local runners are people's own machines: they reach muster's
		// public port, as the person, never the session bindings port.
		mux.Handle("POST "+credprovider.LocalRunnerPath, authenticate(http.HandlerFunc(provider.HandleLocalRunnerCredential)))
	}
	if a.config.CredentialProvider.SessionBindings.MainPort() {
		logging.Warn("Aggregator", "The session bindings API is also served on the aggregator's port (credentialProvider.sessionBindings.onMainPort, deprecated): point agent-manager at the session bindings port and turn it off, so a network policy can admit agent-manager alone")
		registerSessionBindingsOn(mux, provider, authenticate)
	}
	a.credProvider = provider
	return nil
}

// sessionBindingsHandler is the session bindings API alone.
func sessionBindingsHandler(provider *credprovider.Provider, authenticate func(http.Handler) http.Handler) http.Handler {
	mux := http.NewServeMux()
	registerSessionBindingsOn(mux, provider, authenticate)
	return mux
}

func registerSessionBindingsOn(mux *http.ServeMux, provider *credprovider.Provider, authenticate func(http.Handler) http.Handler) {
	mux.Handle("PUT "+credprovider.BindingsPath, authenticate(http.HandlerFunc(provider.HandleBind)))
	mux.Handle("DELETE "+credprovider.BindingsPath, authenticate(http.HandlerFunc(provider.HandleUnbind)))
	// Authorized by the approval sender's token alone (no person's bearer):
	// it only removes grant marks.
	mux.Handle("PATCH "+credprovider.GrantsPath, http.HandlerFunc(provider.HandleDropGrants))
}

// sessionBindingsReadTimeout bounds reading a request on the bindings
// listener (headers and the body, at most 256 KiB).
const sessionBindingsReadTimeout = 30 * time.Second

// startSessionBindings starts the session bindings API's own listener.
func (a *AggregatorServer) startSessionBindings() error {
	addr := a.config.CredentialProvider.SessionBindings.Address()
	if addr == "" || a.sessionBindings == nil {
		return nil
	}
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("session bindings: listen on %s: %w", addr, err)
	}
	srv := &http.Server{Handler: a.sessionBindings, ReadHeaderTimeout: sessionBindingsReadTimeout, ReadTimeout: sessionBindingsReadTimeout}
	a.mu.Lock()
	a.bindingsServer, a.bindingsAddr = srv, listener.Addr().String()
	a.mu.Unlock()
	go func() {
		if err := srv.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logging.Error("Aggregator", err, "Session bindings listener stopped")
		}
	}()
	logging.InfoWithAttrs("Aggregator", "Session bindings API listening", slog.String("addr", listener.Addr().String()))
	return nil
}

// startCredentialProvider starts the FetchSecret listener when the provider
// was built. A listener that cannot start is an error: an installation that
// enabled it relies on it for every workspace Session.
func (a *AggregatorServer) startCredentialProvider(ctx context.Context) error {
	cfg := a.config.CredentialProvider
	if !cfg.Enabled {
		return nil
	}
	if a.credProvider == nil {
		return fmt.Errorf("credential provider: needs the OAuth server (aggregator.oauth.server.enabled), whose identity the session binding endpoints authenticate")
	}
	if err := a.startSessionBindings(); err != nil {
		return err
	}
	srv, err := credprovider.Listen(ctx, cfg.ListenAddress, credprovider.TLSFiles{
		ServerCredBundle: cfg.ServerCredBundle,
		ClientCAFile:     cfg.ClientCAFile,
	}, a.credProvider)
	if err != nil {
		return err
	}
	a.mu.Lock()
	a.credProviderServer = srv
	a.mu.Unlock()
	logging.InfoWithAttrs("Aggregator", "Credential provider listening",
		slog.String("addr", srv.Addr()),
		slog.String("gateway", a.credProvider.GatewayIdentity()))
	return nil
}

// stopCredentialProvider drains and stops the FetchSecret and session
// bindings listeners.
func (a *AggregatorServer) stopCredentialProvider(ctx context.Context) {
	a.mu.Lock()
	srv := a.credProviderServer
	a.credProviderServer = nil
	bindings := a.bindingsServer
	a.bindingsServer = nil
	a.mu.Unlock()
	if bindings != nil {
		shutdownCtx, cancel := context.WithTimeout(ctx, credentialProviderStopTimeout)
		_ = bindings.Shutdown(shutdownCtx)
		cancel()
	}
	if srv == nil {
		return
	}
	stopCtx, cancel := context.WithTimeout(ctx, credentialProviderStopTimeout)
	defer cancel()
	srv.Stop(stopCtx)
}
