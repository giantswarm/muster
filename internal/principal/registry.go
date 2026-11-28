package principal

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net/http"
	"net/url"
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
	// Issuer is muster's Dex issuer, whose keys sign the principals' tokens
	// and whose token endpoint issues them.
	Issuer string
	// MusterNamespace is muster's own namespace.
	MusterNamespace string
	// RootCAs verifies Dex's TLS certificate; nil uses the system roots.
	RootCAs *x509.CertPool
	// HTTPClient reaches Dex: its discovery, keys and token endpoints, with
	// no guard against private addresses. Nil builds one with RootCAs for
	// discovery and token, and fetches the keys under mcp-oauth's guard, which
	// lets only Dex's own host resolve to a private address.
	HTTPClient *http.Client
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

	httpClient *http.Client
	jwks       *oidc.JWKSClient
	now        func() time.Time

	// discovered caches Dex's discovery document.
	discoveredMu sync.Mutex
	discovered   *dexEndpoints

	// tokens holds, per client, the token muster acts as the principal with.
	tokensMu sync.Mutex
	tokens   map[string]*heldToken
}

// New returns the registry of the configured principals. It fails on a
// toolset that does not parse, so a broken binding stops muster at start.
func New(opts Options) (*Registry, error) {
	issuer := strings.TrimSuffix(opts.Issuer, "/")
	if issuer == "" {
		return nil, fmt.Errorf("organization principals: muster's Dex issuer is not set")
	}
	u, err := url.Parse(issuer)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("organization principals: issuer %q is not a URL", opts.Issuer)
	}
	jwksOptions := oidc.JWKSClientOptions{
		RootCAs:             opts.RootCAs,
		AllowPrivateIPHosts: []string{u.Hostname()},
		HTTPClient:          opts.HTTPClient,
	}
	httpClient := opts.HTTPClient
	if httpClient == nil {
		transport := http.DefaultTransport.(*http.Transport).Clone()
		if opts.RootCAs != nil {
			transport.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: opts.RootCAs}
		}
		httpClient = &http.Client{Transport: transport, Timeout: dexRequestTimeout}
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	r := &Registry{
		issuer:      issuer,
		byClient:    make(map[string]api.OrganizationPrincipal, len(opts.Principals)),
		byNamespace: make(map[string]api.OrganizationPrincipal, len(opts.Principals)),
		secrets:     make(map[string]config.OrganizationPrincipalSecretRef),
		httpClient:  httpClient,
		// muster's Dex usually resolves to an in-cluster address: its host,
		// and only its host, may be private (as for forwarded ID tokens).
		jwks:   oidc.NewJWKSClientWithOptions(jwksOptions),
		now:    now,
		tokens: make(map[string]*heldToken),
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

// PrincipalOf implements api.OrganizationPrincipalHandler.
func (r *Registry) PrincipalOf(namespace string) (api.OrganizationPrincipal, bool) {
	p, ok := r.byNamespace[namespace]
	return p, ok
}
