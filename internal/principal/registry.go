package principal

import (
	"crypto/x509"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/giantswarm/mcp-oauth/providers/oidc"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/config"
	"github.com/giantswarm/muster/v5/internal/toolset"
)

// Options configures the organization principals.
type Options struct {
	// Principals are the configured organization principals, validated
	// (config.ValidateOrganizationPrincipals).
	Principals []config.OrganizationPrincipalConfig
	// Audiences bound where a principal's token for a tool server may go
	// (aggregator.oauth.server.principalAudiences), validated
	// (config.ValidatePrincipalAudiences). Without any, muster obtains no
	// principal's token for a tool server.
	Audiences []config.PrincipalAudienceConfig
	// Dex provides the issuer and address policy used for forwarded ID tokens.
	Dex config.DexConfig
	// MusterNamespace is muster's own namespace.
	MusterNamespace string
	// RootCAs verifies Dex's TLS certificate; nil uses the system roots.
	RootCAs *x509.CertPool
	// Now is the clock tokens are renewed by; nil uses time.Now.
	Now func() time.Time
}

// Registry holds the organization principals of the installation and
// implements api.OrganizationPrincipalHandler.
type Registry struct {
	issuer      string
	byClient    map[string]api.OrganizationPrincipal
	byNamespace map[string]api.OrganizationPrincipal
	secrets     map[string]config.OrganizationPrincipalSecretRef
	audiences   []config.PrincipalAudienceConfig

	httpClient *http.Client
	jwks       *oidc.JWKSClient
	now        func() time.Time

	// Discovery uses the configured issuer identifier verbatim, as Dex does.
	discoveryIssuer string
	discovery       *oidc.DiscoveryClient

	// tokens holds, per client and audience, the tokens muster obtained as
	// the principal: its own (ActAs) and those for tool servers (TokenFor).
	tokensMu sync.Mutex
	tokens   map[heldKey]*heldToken
}

// New returns the registry of the configured principals. It fails on a
// toolset that does not parse, so a broken binding stops muster at start.
func New(opts Options) (*Registry, error) {
	issuer := strings.TrimSuffix(opts.Dex.IssuerURL, "/")
	if issuer == "" {
		return nil, fmt.Errorf("organization principals: muster's Dex issuer is not set")
	}
	u, err := url.Parse(issuer)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("organization principals: issuer %q is not a URL", opts.Dex.IssuerURL)
	}
	// Use the Dex provider's client for the configured issuer's discovery and
	// token endpoints. Forwarded ID tokens use the JWKS client's dial guard.
	httpClient := oidc.NewDefaultDialHTTPClient(dexRequestTimeout, opts.RootCAs)
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	r := &Registry{
		issuer:          issuer,
		byClient:        make(map[string]api.OrganizationPrincipal, len(opts.Principals)),
		byNamespace:     make(map[string]api.OrganizationPrincipal, len(opts.Principals)),
		secrets:         make(map[string]config.OrganizationPrincipalSecretRef),
		audiences:       opts.Audiences,
		httpClient:      httpClient,
		discoveryIssuer: opts.Dex.IssuerURL,
		discovery:       oidc.NewDiscoveryClient(httpClient, 0, nil),
		jwks: oidc.NewJWKSClientWithOptions(oidc.JWKSClientOptions{
			RootCAs:             opts.RootCAs,
			AllowPrivateIP:      opts.Dex.AllowsPrivateIPJWKS(),
			AllowPrivateIPHosts: []string{u.Hostname()},
		}),
		now:    now,
		tokens: make(map[heldKey]*heldToken),
	}
	for _, c := range opts.Principals {
		ts, err := toolset.ParseInline(c.Toolset)
		if err != nil {
			return nil, fmt.Errorf("organizationPrincipals %s: %w", c.Organization, err)
		}
		p := api.OrganizationPrincipal{
			Organization:    c.Organization,
			Namespace:       c.Namespace,
			ClientID:        c.ClientID,
			Issuer:          issuer,
			Toolset:         ts.Raw,
			MusterNamespace: opts.MusterNamespace,
		}
		r.byClient[c.ClientID] = p
		r.byNamespace[c.Namespace] = p
		if c.ClientSecret != nil {
			r.secrets[c.Namespace] = *c.ClientSecret
		}
	}
	return r, nil
}

// Register registers the registry as the api's organization principal
// handler.
func (r *Registry) Register() {
	api.RegisterOrganizationPrincipals(r)
}

// AudienceRefusal implements api.OrganizationPrincipalHandler.
func (r *Registry) AudienceRefusal(audience, serverURL string) error {
	if config.PrincipalAudienceListed(r.audiences, audience, serverURL) {
		return nil
	}
	return api.PrincipalAudienceNotAllowed(audience, serverURL)
}

// PrincipalOf implements api.OrganizationPrincipalHandler.
func (r *Registry) PrincipalOf(namespace string) (api.OrganizationPrincipal, bool) {
	p, ok := r.byNamespace[namespace]
	return p, ok
}

// Namespaces implements api.OrganizationPrincipalHandler.
func (r *Registry) Namespaces() []string {
	return slices.Sorted(maps.Keys(r.byNamespace))
}
