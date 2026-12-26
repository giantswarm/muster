package credprovider

import (
	"context"
	"encoding/base64"
	"fmt"
	"log/slog"
	"net/url"
	"slices"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/pkg/logging"
	"github.com/giantswarm/muster/v5/pkg/proto/credproviderpb"
)

const (
	// DefaultAuthority is the credential URI authority muster answers.
	DefaultAuthority = "muster.giantswarm.io"
	// DefaultBindingTTL is the platform's default Session idle TTL.
	DefaultBindingTTL = 14 * 24 * time.Hour

	// useGit answers Basic credentials for git over HTTPS.
	useGit = "git"
	// useAPI answers the bare token for a Bearer API call.
	useAPI = "api"

	// DefaultGitUser is the user name GitHub takes with a token as password,
	// answered for a provider without a GitUsers entry.
	DefaultGitUser = "x-access-token"

	// actorSPIFFEPrefix is the form of every Substrate actor identity.
	actorSPIFFEPrefix = "spiffe://substrate-actor.local/actor/"

	logSubsystem = "CredentialProvider"
)

// GrantSource returns the person's current grant from the issuer, refreshed
// when due, or nil when they hold none.
type GrantSource func(ctx context.Context, subject, issuer string) *api.OAuthToken

// Provider answers FetchSecret from the Session bindings.
type Provider struct {
	credproviderpb.UnimplementedCredentialProviderServer

	authority  string
	gateway    string
	releasable map[string]string
	// gitUsers is the git user name per releasable provider.
	gitUsers map[string]string
	// apps are the releasable providers core_auth_login app=<name> grants.
	apps map[string]bool
	// musterBearer lets a binding list MusterProvider.
	musterBearer bool
	ttl          time.Duration
	store        Store
	grants       GrantSource
	// senders reviews the sender of a bind that carries approval settings;
	// nil refuses every such bind.
	senders SenderReviewer
	// localIssuer and localClients admit local runners: ID tokens of that
	// issuer issued to one of those clients (azp).
	localIssuer  string
	localClients []string
}

// Options configure a Provider.
type Options struct {
	// Authority is the credential URI authority (DefaultAuthority if empty).
	Authority string
	// GatewayIdentity is the only caller SPIFFE id answered.
	GatewayIdentity string
	// Releasable maps provider instance to grant issuer.
	Releasable map[string]string
	// GitUsers maps a releasable provider instance to the user name sent
	// with its token for git (DefaultGitUser without an entry). GitLab
	// takes an OAuth access token only as oauth2.
	GitUsers map[string]string
	// ProviderApps names the releasable providers that are muster's provider
	// Apps. The refusal for lack of the person's grant names the call that
	// starts their sign-in only for these; another releasable provider is
	// granted by signing in to the MCPServer that files grants under its
	// issuer.
	ProviderApps []string
	// MusterBearer lets a binding list MusterProvider, for an actor that
	// calls muster itself with its actor JWT (ActorBearer).
	MusterBearer bool
	// BindingTTL is the binding lifetime without use (DefaultBindingTTL if 0).
	BindingTTL time.Duration
	Store      Store
	Grants     GrantSource
	// Senders reviews a bind's ApprovalSenderHeader token; nil refuses
	// every bind that carries one.
	Senders SenderReviewer
	// LocalRunnerIssuer is the issuer of the ID tokens local runners sign in
	// with, muster's identity provider. Required with LocalRunnerClients.
	LocalRunnerIssuer string
	// LocalRunnerClients are the clients local runners sign in through
	// (their ID tokens' azp). None turns local runners off.
	LocalRunnerClients []string
}

// NewProvider returns a Provider, or an error for an incomplete configuration.
func NewProvider(o Options) (*Provider, error) {
	if o.GatewayIdentity == "" {
		return nil, fmt.Errorf("credential provider: gatewayIdentity is required")
	}
	if err := validateSPIFFE(o.GatewayIdentity); err != nil {
		return nil, fmt.Errorf("credential provider: gatewayIdentity: %w", err)
	}
	if len(o.Releasable) == 0 && !o.MusterBearer {
		return nil, fmt.Errorf("credential provider: releasable lists no provider")
	}
	releasable := make(map[string]string, len(o.Releasable))
	for provider, issuer := range o.Releasable {
		if provider == "" || strings.Contains(provider, "/") || issuer == "" {
			return nil, fmt.Errorf("credential provider: releasable entry %q: %q is not a provider name and issuer", provider, issuer)
		}
		if provider == MusterProvider {
			return nil, fmt.Errorf("credential provider: releasable entry %q: the name is reserved for the actor bearer", provider)
		}
		releasable[provider] = strings.TrimSuffix(issuer, "/")
	}
	gitUsers := make(map[string]string, len(o.GitUsers))
	for provider, user := range o.GitUsers {
		if _, ok := releasable[provider]; !ok {
			return nil, fmt.Errorf("credential provider: gitUsers entry %q: the provider is not releasable", provider)
		}
		if user == "" || strings.Contains(user, ":") {
			return nil, fmt.Errorf("credential provider: gitUsers entry %q: %q is not a git user name", provider, user)
		}
		gitUsers[provider] = user
	}
	apps := make(map[string]bool, len(o.ProviderApps))
	for _, app := range o.ProviderApps {
		if _, ok := releasable[app]; !ok {
			return nil, fmt.Errorf("credential provider: provider App %q is not releasable", app)
		}
		apps[app] = true
	}
	for _, client := range o.LocalRunnerClients {
		if client == "" {
			return nil, fmt.Errorf("credential provider: localRunners.clients has an empty entry")
		}
	}
	if len(o.LocalRunnerClients) > 0 && o.LocalRunnerIssuer == "" {
		return nil, fmt.Errorf("credential provider: localRunners needs muster's identity provider issuer")
	}
	if o.Store == nil || o.Grants == nil {
		return nil, fmt.Errorf("credential provider: a binding store and a grant source are required")
	}
	p := &Provider{
		authority:    o.Authority,
		gateway:      o.GatewayIdentity,
		releasable:   releasable,
		gitUsers:     gitUsers,
		apps:         apps,
		musterBearer: o.MusterBearer,
		ttl:          o.BindingTTL,
		store:        o.Store,
		grants:       o.Grants,
		senders:      o.Senders,
		localIssuer:  strings.TrimSuffix(o.LocalRunnerIssuer, "/"),
		localClients: slices.Clone(o.LocalRunnerClients),
	}
	if p.authority == "" {
		p.authority = DefaultAuthority
	}
	if p.ttl <= 0 {
		p.ttl = DefaultBindingTTL
	}
	return p, nil
}

// Store is the binding store, which ActorBearer shares.
func (p *Provider) Store() Store { return p.store }

// BindingTTL is the binding lifetime without use.
func (p *Provider) BindingTTL() time.Duration { return p.ttl }

// GatewayIdentity is the caller SPIFFE id the listener requires.
func (p *Provider) GatewayIdentity() string { return p.gateway }

// FetchSecret implements credproviderpb.CredentialProviderServer.
func (p *Provider) FetchSecret(ctx context.Context, req *credproviderpb.FetchSecretRequest) (*credproviderpb.FetchSecretResponse, error) {
	actor := req.GetActorSpiffeId()
	refuse := func(code codes.Code, reason string, attrs ...slog.Attr) error {
		logging.WarnWithAttrs(logSubsystem, "credential_refused", append([]slog.Attr{
			slog.String("reason", reason),
			slog.String("actor", actor),
			slog.String("uri", req.GetUri()),
		}, attrs...)...)
		return status.Error(code, reason)
	}

	if caller := callerIdentity(ctx); caller != p.gateway {
		return nil, refuse(codes.PermissionDenied, "caller is not the egress gateway", slog.String("caller", caller))
	}
	namespace, provider, use, err := p.parseURI(req.GetUri())
	if err != nil {
		return nil, refuse(codes.InvalidArgument, err.Error())
	}
	issuer, ok := p.releasable[provider]
	if !ok {
		return nil, refuse(codes.PermissionDenied, "provider is not releasable", slog.String("provider", provider))
	}
	atespace, ok := actorAtespace(actor)
	if !ok {
		return nil, refuse(codes.InvalidArgument, "actor is not a Substrate actor SPIFFE id")
	}
	// A namespace-qualified URI comes from an EgressPolicy, which only Agents
	// of its own namespace reference: the actor's atespace is that namespace.
	if namespace != "" && namespace != atespace {
		return nil, refuse(codes.PermissionDenied, "credential namespace is not the actor's", slog.String("namespace", namespace), slog.String("atespace", atespace))
	}

	binding, err := p.store.Get(ctx, actor)
	if err != nil {
		logging.WarnWithAttrs(logSubsystem, "binding_lookup_failed", slog.String("actor", actor), slog.String("error", err.Error()))
		return nil, status.Error(codes.Unavailable, "binding store unavailable")
	}
	if binding == nil {
		return nil, refuse(codes.PermissionDenied, "actor is not bound")
	}
	who := []slog.Attr{slog.String("sub", binding.Subject), slog.String("session", binding.Session), slog.String("provider", provider)}
	if !binding.Allows(provider) {
		return nil, refuse(codes.PermissionDenied, "provider is not in the binding", who...)
	}

	token := p.grants(ctx, binding.Subject, issuer)
	if token == nil || token.AccessToken == "" {
		return nil, refuse(codes.NotFound, p.noGrantReason(provider), who...)
	}
	if err := p.store.Touch(ctx, actor, binding.Agent, p.ttl); err != nil {
		logging.WarnWithAttrs(logSubsystem, "binding_touch_failed", slog.String("actor", actor), slog.String("error", err.Error()))
	}

	secret := token.AccessToken
	if use == useGit {
		user := p.gitUsers[provider]
		if user == "" {
			user = DefaultGitUser
		}
		secret = base64.StdEncoding.EncodeToString([]byte(user + ":" + token.AccessToken))
	}
	logging.InfoWithAttrs(logSubsystem, "credential_released", append(who,
		slog.String("actor", actor),
		slog.String("use", use),
		slog.Time("expiresAt", token.ExpiresAt))...)
	return &credproviderpb.FetchSecretResponse{OpaqueBytes: []byte(secret)}, nil
}

// noGrantReason is the refusal of a provider the person holds no grant for.
// The egress gateway hands it to the actor, so for a provider App it names the
// call that starts the person's sign-in, which muster answers with a URL
// elicitation.
func (p *Provider) noGrantReason(provider string) string {
	if !p.apps[provider] {
		return fmt.Sprintf("the person holds no grant for %s", provider)
	}
	return fmt.Sprintf("the person holds no grant for %s: call muster's core_auth_login tool with app %q, which asks the person to sign in, then retry", provider, provider)
}

// parseURI splits ate-secret://<authority>/[<namespace>/]<provider>/<git|api>.
// kagent compiles an EgressPolicy's credentialProvider with the policy's
// namespace first; the two-segment form, without it, stays accepted. An empty
// namespace means the URI named none.
func (p *Provider) parseURI(raw string) (namespace, provider, use string, err error) {
	invalid := fmt.Errorf("credential URI is not ate-secret://%s/[<namespace>/]<provider>/<git|api>", p.authority)
	u, err := url.Parse(raw)
	if err != nil {
		return "", "", "", fmt.Errorf("credential URI does not parse")
	}
	if u.Scheme != "ate-secret" || u.Host != p.authority || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", "", "", invalid
	}
	parts := strings.Split(strings.TrimPrefix(u.Path, "/"), "/")
	switch len(parts) {
	case 2:
	case 3:
		namespace, parts = parts[0], parts[1:]
		if len(validation.IsDNS1123Label(namespace)) > 0 {
			return "", "", "", invalid
		}
	default:
		return "", "", "", invalid
	}
	if parts[0] == "" || (parts[1] != useGit && parts[1] != useAPI) {
		return "", "", "", invalid
	}
	return namespace, parts[0], parts[1], nil
}

// actorAtespace is the atespace of a Substrate actor identity
// spiffe://substrate-actor.local/actor/<atespace>/<name>.
func actorAtespace(actor string) (string, bool) {
	rest, ok := strings.CutPrefix(actor, actorSPIFFEPrefix)
	if !ok {
		return "", false
	}
	atespace, name, ok := strings.Cut(rest, "/")
	if !ok || atespace == "" || name == "" {
		return "", false
	}
	return atespace, true
}

// validateSPIFFE checks a spiffe://<trust domain>/<path> URI.
func validateSPIFFE(id string) error {
	u, err := url.Parse(id)
	if err != nil || u.Scheme != "spiffe" || u.Host == "" || u.Path == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("%q is not a SPIFFE id", id)
	}
	return nil
}
