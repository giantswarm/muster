package server

import (
	"context"
	"crypto/x509"
	"fmt"
	"log/slog"
	"net"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	oauth "github.com/giantswarm/mcp-oauth"
	"github.com/giantswarm/mcp-oauth/instrumentation"
	"github.com/giantswarm/mcp-oauth/security"
	oauthserver "github.com/giantswarm/mcp-oauth/server"
	"github.com/giantswarm/mcp-oauth/storage"
	"github.com/giantswarm/mcp-oauth/storage/valkey"
	valkeygo "github.com/valkey-io/valkey-go"
	"go.opentelemetry.io/otel"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/config"
	musteroauth "github.com/giantswarm/muster/v5/internal/oauth"
	"github.com/giantswarm/muster/v5/internal/valkeyclient"
)

// oauthTokenLifetimes are the parsed duration settings of the OAuth server
// config. A zero providerTokenRefreshThreshold keeps the mcp-oauth default.
type oauthTokenLifetimes struct {
	refreshTokenTTL               time.Duration
	providerTokenRefreshThreshold time.Duration
}

// parseOAuthTokenLifetimes parses the duration strings of the OAuth server
// config; an empty string keeps the default.
func parseOAuthTokenLifetimes(cfg config.OAuthServerConfig) (oauthTokenLifetimes, error) {
	lifetimes := oauthTokenLifetimes{refreshTokenTTL: DefaultRefreshTokenTTL}
	if cfg.SessionDuration != "" {
		parsed, err := time.ParseDuration(cfg.SessionDuration)
		if err != nil {
			return oauthTokenLifetimes{}, fmt.Errorf("invalid sessionDuration %q: %w", cfg.SessionDuration, err)
		}
		lifetimes.refreshTokenTTL = parsed
	}
	if cfg.ProviderTokenRefreshThreshold != "" {
		parsed, err := time.ParseDuration(cfg.ProviderTokenRefreshThreshold)
		if err != nil {
			return oauthTokenLifetimes{}, fmt.Errorf("invalid providerTokenRefreshThreshold %q: %w", cfg.ProviderTokenRefreshThreshold, err)
		}
		// mcp-oauth counts the threshold in whole seconds and reads 0 as its
		// default, so anything below a second would silently mean 5m.
		if parsed < time.Second {
			return oauthTokenLifetimes{}, fmt.Errorf("invalid providerTokenRefreshThreshold %q: must be at least 1s", cfg.ProviderTokenRefreshThreshold)
		}
		lifetimes.providerTokenRefreshThreshold = parsed
	}
	return lifetimes, nil
}

// newOAuthServerConfig maps the muster OAuth config onto the mcp-oauth Config.
func newOAuthServerConfig(cfg config.OAuthServerConfig, lifetimes oauthTokenLifetimes) *oauthserver.Config {
	if cfg.RegistrationToken != "" {
		slog.Warn("DEPRECATED: registrationToken is set; use initialAccessToken", "replacement", "initialAccessToken")
		if cfg.InitialAccessToken == "" {
			cfg.InitialAccessToken = cfg.RegistrationToken
		}
	}
	result := &oauthserver.Config{
		Issuer:                                 cfg.BaseURL,
		ResourceIdentifier:                     cfg.EffectiveResourceIdentifier(),
		AccessTokenTTL:                         int64(DefaultAccessTokenTTL / time.Second),
		RefreshTokenTTL:                        int64(lifetimes.refreshTokenTTL / time.Second),
		TokenRefreshThreshold:                  int64(lifetimes.providerTokenRefreshThreshold / time.Second),
		AllowRefreshTokenRotation:              true,
		RequirePKCE:                            true,
		AllowPKCEPlain:                         false,
		AllowPublicClientRegistration:          cfg.AllowPublicClientRegistration,
		InitialAccessToken:                     cfg.InitialAccessToken,
		EnableClientManagementEndpoint:         cfg.EnableClientManagementEndpoint,
		MaxClientsPerIP:                        DefaultMaxClientsPerIP,
		EnableClientIDMetadataDocuments:        cfg.EnableCIMD,
		EnableIntrospectionEndpoint:            true,
		EnableRevocationEndpoint:               true,
		EnableUserInfoEndpoint:                 true,
		TrustedPublicRegistrationSchemes:       cfg.TrustedPublicRegistrationSchemes,
		TrustedPublicRegistrationRedirectURIs:  cfg.TrustedPublicRegistrationRedirectURIs,
		AllowPrivateIPClientMetadata:           cfg.AllowPrivateIPClientMetadata,      //nolint:staticcheck // SA1019: compatibility with existing private endpoint configuration
		AllowPrivateIPClientMetadataHosts:      cfg.AllowPrivateIPClientMetadataHosts, //nolint:staticcheck // SA1019: compatibility with existing private endpoint configuration
		AllowPrivateIPRedirectURIs:             cfg.AllowPrivateIPRedirectURIs,        //nolint:staticcheck // SA1019: compatibility with existing private endpoint configuration
		AllowPrivateIPRedirectURIHosts:         cfg.AllowPrivateIPRedirectURIHosts,
		PreRegisteredClientIDMetadataDocuments: preRegisteredClientMetadata(cfg.PreRegisteredClientMetadata),
		RestrictClientMetadata:                 cfg.RestrictClientMetadata,
		ClientMetadataHosts:                    cfg.ClientMetadataHosts,
		TrustedAudiences:                       cfg.TrustedAudiences,
		DefaultChallengeScopes:                 []string{"openid", "profile", "email"},
		AllowPrivateIPJWKS:                     cfg.Dex.AllowsPrivateIPJWKS(), //nolint:staticcheck // SA1019: required for configured forwarded ID tokens
		// Per-client audience allowlist for brokered RFC 8693 token exchange.
		// Only consulted when an Exchanger is registered (see
		// buildOAuthServerOptions); a miss returns invalid_target.
		TokenExchangeClientAudiences: cfg.TokenExchangeBroker.ClientAudiences,
		// A forwarded or trusted-issuer bearer without a refresh-token family
		// keys its session on the principal (iss, sub, azp or aud, the act
		// chain), not the token bytes: a gateway's refreshed on-behalf-of
		// token keeps its session, so its backend connections, capability
		// cache and auth marks survive the refresh. Every request's bearer
		// is still validated, and the session's mirrored ID token is
		// replaced by the current one on each request.
		ForwardedSessionIdentity: oauthserver.ForwardedSessionIdentityPrincipal,
	}
	result.ResourceMetadataByPath = map[string]oauthserver.ProtectedResourceConfig{
		"/mcp": {ResourceIdentifier: result.GetResourceIdentifier(), ScopesSupported: []string{"openid", "profile", "email"}},
	}
	if cfg.AllowedOrigins != "" {
		result.CORS.AllowedOrigins = strings.Split(cfg.AllowedOrigins, ",")
		for i, o := range result.CORS.AllowedOrigins {
			result.CORS.AllowedOrigins[i] = strings.TrimSpace(o)
		}
	}
	// muster is not an IdP: access tokens stay opaque (no JWT mode, no
	// signing key), so no muster-signed token can exist to be forwarded or
	// validated downstream. Dex is the sole SSO authority. The self-issued
	// RFC 8693 exchange requires JWT access tokens and is therefore
	// permanently disabled; the resource allowlist below is defense in depth
	// should mcp-oauth ever relax that requirement.
	result.TokenExchangeAllowedResources = []string{result.GetResourceIdentifier()}
	return result
}

// newOAuthInstrumentation builds the one mcp-oauth instrumentation the OAuth
// server and its token store share. It records through muster's global
// OpenTelemetry meter provider (set up in cmd/serve.go), so the oauth.* and
// storage.operation.* series are served on muster's own metrics endpoint. An
// exporter of mcp-oauth's own would register on the default Prometheus
// registerer, which that endpoint never gathers.
func newOAuthInstrumentation() (*instrumentation.Instrumentation, error) {
	inst, err := instrumentation.New(instrumentation.Config{
		Enabled:        true,
		ServiceName:    "muster",
		ServiceVersion: "1.0.0",
		MeterProvider:  otel.GetMeterProvider(),
	})
	if err != nil {
		return nil, fmt.Errorf("failed to create instrumentation: %w", err)
	}
	return inst, nil
}

// buildOAuthServerOptions assembles the functional options for the mcp-oauth
// server. inst is the pipeline from newOAuthInstrumentation, shared with the
// token store; nil leaves the server uninstrumented.
// The caller runs cleanup if ownership cannot transfer to a constructed server.
func buildOAuthServerOptions(cfg config.OAuthServerConfig, logger *slog.Logger, caPool *x509.CertPool, inst *instrumentation.Instrumentation) ([]oauth.ServerOption, func(), error) {
	opts := []oauth.ServerOption{
		oauth.WithInstrumentation(inst),
		oauth.WithAuditor(security.NewAuditor(logger, true, security.WithPIIRedaction(true))),
	}

	if len(cfg.TrustedIssuers) > 0 {
		issuers := make([]oauthserver.TrustedIssuer, len(cfg.TrustedIssuers))
		for i, iss := range cfg.TrustedIssuers {
			issuers[i] = toTrustedIssuer(iss, caPool)
		}
		opts = append(opts, oauthserver.WithTrustedIssuers(issuers))
	}

	if cfg.TokenExchangeBroker.Enabled() {
		if len(cfg.TrustedIssuers) == 0 {
			return nil, nil, fmt.Errorf("tokenExchangeBroker requires at least one trustedIssuers entry to validate subject tokens")
		}
		// Config loading is lenient YAML: a target missing required keys
		// loads silently, so check the shape here instead of failing on
		// the first exchange request.
		subjectIssuer := defaultSubjectIssuer(cfg)
		for audience, target := range cfg.TokenExchangeBroker.Targets {
			if err := validateBrokerTarget(audience, target, cfg.TrustedIssuers, subjectIssuer); err != nil {
				return nil, nil, err
			}
		}
		opts = append(opts, oauthserver.WithExchanger(musteroauth.NewBrokerExchanger(cfg.TokenExchangeBroker, subjectIssuer)))
		brokerLogger := logger
		if brokerLogger == nil {
			brokerLogger = slog.Default()
		}
		brokerLogger.Info("Brokered RFC 8693 token exchange enabled",
			"targets", len(cfg.TokenExchangeBroker.Targets),
			"brokerClients", len(cfg.TokenExchangeBroker.ClientAudiences))
	}

	if len(cfg.TrustedProxyCIDRs) > 0 {
		cidrs, err := parseCIDRs(cfg.TrustedProxyCIDRs)
		if err != nil {
			return nil, nil, err
		}
		opts = append(opts, oauthserver.WithTrustedProxyCIDRs(cidrs))
	}

	ipLimiter := security.NewRateLimiter(DefaultIPRateLimit, DefaultIPBurst, logger)
	userLimiter := security.NewRateLimiter(DefaultUserRateLimit, DefaultUserBurst, logger)
	securityLimiter := security.NewRateLimiter(DefaultSecurityEventRate, DefaultSecurityEventBurst, logger)
	registrationLimiter := security.NewClientRegistrationRateLimiterWithConfig(DefaultMaxClientsPerIP, security.DefaultRegistrationWindow, security.DefaultMaxRegistrationEntries, logger)
	metadataLimiter := security.NewRateLimiter(DefaultMetadataFetchRate, DefaultMetadataFetchBurst, logger)
	opts = append(opts,
		oauth.WithRateLimiter(ipLimiter),
		oauth.WithUserRateLimiter(userLimiter),
		oauth.WithSecurityEventRateLimiter(securityLimiter),
		oauth.WithClientRegistrationRateLimiter(registrationLimiter),
		oauth.WithMetadataFetchRateLimiter(metadataLimiter),
		// A client secret check is a bcrypt comparison, ~60 ms of CPU: a
		// burst of token exchanges by one broker client would otherwise
		// exhaust muster's CPU quota. Secrets shorter than 32 characters are
		// never cached (mcp-oauth), and seedBrokerClients refuses them.
		oauthserver.WithClientSecretCache(0, 0),
	)
	if cfg.ClientSecretFailureLimit {
		opts = append(opts, oauthserver.WithClientSecretFailureLimit(0, 0))
	}
	cleanup := sync.OnceFunc(func() {
		ipLimiter.Stop()
		userLimiter.Stop()
		securityLimiter.Stop()
		registrationLimiter.Stop()
		metadataLimiter.Stop()
	})
	return opts, cleanup, nil
}

// validateBrokerTarget checks one broker target: a Dex exchange target needs
// its dexTokenEndpoint, a grant target its HTTPS grantIssuer and none of the
// exchange fields, a target cannot be both, and only a grant target names
// subjectIssuers, each of them a trusted issuer. A grant target needs
// subjectIssuers when muster has no default subject issuer.
func validateBrokerTarget(audience string, target config.BrokerTargetConfig, trusted []config.TrustedIssuerConfig, defaultSubjectIssuer string) error {
	if target.IsGrantTarget() && len(target.SubjectIssuers) == 0 && defaultSubjectIssuer == "" {
		return fmt.Errorf("tokenExchangeBroker target %q: a grant target needs subjectIssuers when muster's sign-in is not Dex", audience)
	}
	if len(target.SubjectIssuers) > 0 {
		if !target.IsGrantTarget() {
			return fmt.Errorf("tokenExchangeBroker target %q: subjectIssuers applies to grant targets (grantIssuer) only", audience)
		}
		for _, issuer := range target.SubjectIssuers {
			if !slices.ContainsFunc(trusted, func(t config.TrustedIssuerConfig) bool {
				return strings.TrimSuffix(t.Issuer, "/") == strings.TrimSuffix(issuer, "/")
			}) {
				return fmt.Errorf("tokenExchangeBroker target %q: subjectIssuers entry %q is not a trustedIssuers issuer, so no subject token of it is ever validated", audience, issuer)
			}
		}
	}
	switch {
	case target.GrantIssuer != "" && target.DexTokenEndpoint != "":
		return fmt.Errorf("tokenExchangeBroker target %q sets both grantIssuer and dexTokenEndpoint; a target either releases the person's grant or exchanges at a downstream Dex", audience)
	case target.GrantIssuer != "":
		if !strings.HasPrefix(target.GrantIssuer, "https://") {
			return fmt.Errorf("tokenExchangeBroker target %q: grantIssuer must be an HTTPS issuer URL (got %q)", audience, target.GrantIssuer)
		}
		if target.ConnectorID != "" || target.Scopes != "" || target.ExpectedIssuer != "" || target.ClientCredentialsSecretRef != nil {
			return fmt.Errorf("tokenExchangeBroker target %q releases the person's grant for %s and takes no exchange settings (connectorId, scopes, expectedIssuer, clientCredentialsSecretRef)", audience, target.GrantIssuer)
		}
	case target.DexTokenEndpoint == "":
		return fmt.Errorf("tokenExchangeBroker target %q requires dexTokenEndpoint (downstream Dex token endpoint) or grantIssuer (release the person's grant)", audience)
	}
	return nil
}

// MinBrokerClientSecretLength is the shortest broker client secret muster
// seeds: 32 random bytes in base64 are 43 or 44 characters. A shorter secret
// may be human-chosen, and the OAuth server caches checked secrets by their
// SHA-256 (mcp-oauth never caches one this short either).
const MinBrokerClientSecretLength = 32

// seedBrokerClients ensures each configured confidential broker client exists
// in the OAuth server's store, recreating its record from the same id+secret on
// every startup. mcp-oauth stores a broker client's record (id -> bcrypt secret
// hash) only in its backing store (Valkey); a store wipe leaves the audience
// allowlist in config and the credentials in the holder's secret, but the
// client record gone, so every exchange returns invalid_client. Seeding makes a
// wipe self-heal.
//
// Best-effort: a missing secret handler (non-Kubernetes mode), an unresolvable
// secret or one shorter than MinBrokerClientSecretLength is logged and skipped rather than failing startup -- the broker would
// surface the missing client later, and crashing muster over a transient secret
// read helps no one.
func seedBrokerClients(ctx context.Context, srv *oauth.Server, broker config.TokenExchangeBrokerConfig, logger *slog.Logger) {
	if len(broker.BrokerClients) == 0 {
		return
	}

	handler := api.GetSecretCredentialsHandler()

	for clientID, bc := range broker.BrokerClients {
		var clientSecret string
		switch {
		case bc.ClientSecretFile != "":
			data, err := os.ReadFile(bc.ClientSecretFile)
			if err != nil {
				logger.Warn("Failed to read broker client secret file; skipping seed",
					"client_id", clientID, "file", bc.ClientSecretFile, "error", err)
				continue
			}
			clientSecret = strings.TrimSpace(string(data))
		case bc.ClientCredentialsSecretRef != nil:
			if handler == nil {
				logger.Warn("Cannot seed broker client: no secret credentials handler registered (requires Kubernetes mode)",
					"client_id", clientID)
				continue
			}
			ref := bc.ClientCredentialsSecretRef
			creds, err := handler.LoadClientCredentialsForConfig(ctx, &api.ClientCredentialsSecretRef{
				Name:            ref.Name,
				Namespace:       ref.Namespace,
				ClientIDKey:     ref.ClientIDKey,
				ClientSecretKey: ref.ClientSecretKey,
			}, broker.DefaultSecretNamespace)
			if err != nil {
				logger.Warn("Failed to load broker client credentials; skipping seed",
					"client_id", clientID, "secret", ref.Name, "error", err)
				continue
			}
			// The config map key is authoritative for the client id; warn if the
			// secret carries a different one so a misconfiguration is visible.
			if creds.ClientID != "" && creds.ClientID != clientID {
				logger.Warn("Broker client id in secret differs from config key; using config key",
					"config_client_id", clientID, "secret_client_id", creds.ClientID)
			}
			clientSecret = creds.ClientSecret
		default:
			logger.Warn("Skipping broker client seed: neither clientCredentialsSecretRef nor clientSecretFile set", "client_id", clientID)
			continue
		}
		if clientSecret == "" {
			logger.Warn("Skipping broker client seed: empty client secret", "client_id", clientID)
			continue
		}
		if len(clientSecret) < MinBrokerClientSecretLength {
			logger.Error("Skipping broker client seed: client secret too short; generate one with `openssl rand -base64 32`",
				"client_id", clientID, "length", len(clientSecret), "minimum", MinBrokerClientSecretLength)
			continue
		}

		seeded, err := srv.EnsureConfidentialClient(ctx, clientID, clientSecret, bc.Scopes)
		if err != nil {
			logger.Warn("Failed to seed broker client", "client_id", clientID, "error", err)
			continue
		}
		if seeded {
			logger.Info("Seeded confidential broker client", "client_id", clientID)
		} else {
			logger.Debug("Broker client already present; no seeding needed", "client_id", clientID)
		}
	}
}

// toTrustedIssuer maps a muster trusted-issuer config onto mcp-oauth's type.
// caPool is the operator's extra-CA pool: mcp-oauth's per-issuer permissive
// JWKS client (used when AllowPrivateIPJWKS / AllowPrivateIPJWKSHosts is set)
// verifies the JWKS endpoint's TLS certificate against it. nil keeps system-pool
// verification, so public-hostname issuers are unaffected.
func toTrustedIssuer(iss config.TrustedIssuerConfig, caPool *x509.CertPool) oauthserver.TrustedIssuer {
	return oauthserver.TrustedIssuer{
		Issuer:                  iss.Issuer,
		JwksURL:                 iss.JwksURL,
		AllowedAudiences:        iss.AllowedAudiences,
		AllowedScopes:           iss.AllowedScopes,
		SubjectClaim:            iss.SubjectClaim,
		AllowPrivateIPJWKS:      iss.AllowPrivateIPJWKS, //nolint:staticcheck // SA1019: compatibility with existing private endpoint configuration
		AllowPrivateIPJWKSHosts: iss.AllowPrivateIPJWKSHosts,
		AcceptedTypHeaders:      iss.AcceptedTypHeaders,
		RootCAs:                 caPool,
		Actors:                  actorPolicy(iss.Delegation),
	}
}

// actorPolicy is the act policy of a trusted issuer: the listed actor issuers
// and their subject patterns when delegation is configured, otherwise none,
// which leaves act unchecked and keeps on-behalf-of tokens on the
// token-forwarding path.
func actorPolicy(delegation *config.TrustedIssuerDelegationConfig) *oauthserver.ActorPolicy {
	if delegation == nil {
		return nil
	}
	return &oauthserver.ActorPolicy{Issuers: delegation.ActorIssuers, Subjects: delegation.ActorSubjects}
}

func parseCIDRs(cidrs []string) ([]*net.IPNet, error) {
	result := make([]*net.IPNet, 0, len(cidrs))
	for _, s := range cidrs {
		_, ipnet, err := net.ParseCIDR(s)
		if err != nil {
			return nil, fmt.Errorf("invalid CIDR %q: %w", s, err)
		}
		result = append(result, ipnet)
	}
	return result, nil
}

// newDPoPReplayCache returns a DPoP replay cache and, when Valkey storage is
// configured, the underlying valkeygo.Client. The caller must call Close() on
// the returned client (if non-nil) when the cache is no longer needed.
func newDPoPReplayCache(storageCfg config.OAuthStorageConfig) (oauthserver.DPoPReplayCache, valkeygo.Client, error) {
	if storageCfg.Type == storage.BackendValkey && storageCfg.Valkey.URL != "" {
		client, err := valkeyclient.New(storageCfg.Valkey)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to create Valkey client for DPoP replay cache: %w", err)
		}
		prefix := storageCfg.Valkey.KeyPrefix
		if prefix == "" {
			prefix = "muster:"
		}
		return valkey.NewDPoPReplayCache(client, prefix+"dpop:"), client, nil
	}
	return oauthserver.NewMemoryDPoPReplayCache(), nil, nil
}

// logEnabledOAuthOptions emits operator-facing Info lines confirming which
// security subsystems came up. Call only after the constructor succeeded.
func logEnabledOAuthOptions(logger *slog.Logger) {
	logger.Info("Security audit logging enabled")
	logger.Info("IP-based rate limiting enabled", "rate", DefaultIPRateLimit, "burst", DefaultIPBurst)
	logger.Info("User-based rate limiting enabled", "rate", DefaultUserRateLimit, "burst", DefaultUserBurst)
	logger.Info("Security-event rate limiting enabled", "rate", DefaultSecurityEventRate, "burst", DefaultSecurityEventBurst)
	logger.Info("Client registration rate limiting enabled", "maxClientsPerIP", DefaultMaxClientsPerIP)
	logger.Info("CIMD metadata-fetch rate limiting enabled", "rate", DefaultMetadataFetchRate, "burst", DefaultMetadataFetchBurst)

}

// logDeprecatedPrivateIPSettings warns about each deprecated private-address
// setting in use.
func logDeprecatedPrivateIPSettings(cfg config.OAuthServerConfig, logger *slog.Logger) {
	if cfg.Dex.AllowPrivateIPOIDC { //nolint:staticcheck // SA1019: compatibility with existing private endpoint configuration
		logger.Warn("DEPRECATED: dex.allowPrivateIPOIDC is the former name of dex.allowPrivateIPJWKS; remove it")
	}
	if cfg.Dex.AllowsPrivateIPJWKS() {
		logger.Warn("DEPRECATED: dex.allowPrivateIPJWKS lets the forwarded-token JWKS fetch reach any private, loopback or link-local address; the Dex issuer host may resolve to an RFC 1918 or RFC 4193 address without it, so remove it unless Dex resolves to loopback or link-local")
	}
	if cfg.TokenExchangeBroker.AllowPrivateIP { //nolint:staticcheck // SA1019: compatibility with existing private endpoint configuration
		logger.Warn("DEPRECATED: tokenExchangeBroker.allowPrivateIP only lets a target token endpoint be a private IP literal; name each endpoint by hostname, then remove it")
	}
}

// preRegisteredClientMetadata maps the pinned documents onto mcp-oauth's type.
func preRegisteredClientMetadata(documents []config.ClientMetadataDocument) []oauthserver.ClientMetadata {
	if len(documents) == 0 {
		return nil
	}
	pinned := make([]oauthserver.ClientMetadata, 0, len(documents))
	for _, d := range documents {
		pinned = append(pinned, oauthserver.ClientMetadata{
			ClientID:                d.ClientID,
			ClientName:              d.ClientName,
			ClientURI:               d.ClientURI,
			LogoURI:                 d.LogoURI,
			RedirectURIs:            slices.Clone(d.RedirectURIs),
			GrantTypes:              slices.Clone(d.GrantTypes),
			ResponseTypes:           slices.Clone(d.ResponseTypes),
			TokenEndpointAuthMethod: d.TokenEndpointAuthMethod,
			Scope:                   d.Scope,
			Contacts:                slices.Clone(d.Contacts),
			JWKSURI:                 d.JWKSURI,
		})
	}
	return pinned
}
