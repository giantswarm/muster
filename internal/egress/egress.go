// Package egress chooses the HTTP transport of each outbound call muster
// makes on behalf of an MCPServer.
//
// Who chose the destination decides the transport:
//
//   - A server outside muster's namespace (an organization's connector) and
//     everything that follows from it -- its endpoint, the protected resource
//     metadata, its authorization server's metadata, registration, token and
//     revocation endpoints, its token exchange endpoint -- goes through
//     mcp-oauth's guarded outbound transport (github.com/giantswarm/mcp-oauth/outbound):
//     internal addresses are refused after name resolution, the configured
//     proxy is used, and only public https is sent unless the installation
//     lists a private host (Options.PrivateHosts).
//   - A server in muster's namespace, filesystem mode, and the operator's own
//     endpoints (Dex, broker targets) use the process transport
//     (http.DefaultTransport, which carries --extra-ca-file and the proxy
//     environment). The operator wrote them, so they may be private.
//
// Both drop every credential on a redirect to another origin: net/http keeps
// custom headers such as X-API-Key on every redirect, and a transport wrapper
// below the client (the SigV4 signer) would sign the redirected request again.
package egress

import (
	"crypto/x509"
	"errors"
	"fmt"
	"net/http"
	"sync"

	"github.com/giantswarm/mcp-oauth/outbound"
)

// Options configures the guarded transport of organization destinations.
type Options struct {
	// MusterNamespace is muster's own namespace: a server outside it is an
	// organization's (api.MCPServerKey).
	MusterNamespace string

	// PrivateHosts are the installation's exceptions: hostnames of
	// organization destinations that may resolve to RFC 1918 and RFC 4193
	// addresses and may be reached over plain http. Loopback, link-local and
	// unspecified addresses stay refused.
	PrivateHosts []string

	// RootCAs verifies destination certificates; nil uses the system pool.
	RootCAs *x509.CertPool

	// InterceptingProxyCA is the PEM-encoded CA of a TLS-intercepting proxy.
	// Such a proxy decrypts the traffic and sees every credential muster
	// sends through it.
	InterceptingProxyCA []byte
}

// Transports holds the transports of one muster process.
type Transports struct {
	musterNamespace string
	guarded         http.RoundTripper
}

// New builds the transports for opts. The guarded transport reads
// HTTPS_PROXY, HTTP_PROXY and NO_PROXY now.
func New(opts Options) (*Transports, error) {
	guarded, err := outbound.NewTransport(outbound.Options{
		PrivateHosts:        opts.PrivateHosts,
		RootCAs:             opts.RootCAs,
		InterceptingProxyCA: opts.InterceptingProxyCA,
	})
	if err != nil {
		return nil, fmt.Errorf("outbound transport: %w", err)
	}
	return &Transports{musterNamespace: opts.MusterNamespace, guarded: guarded}, nil
}

var (
	mu      sync.RWMutex
	current *Transports
)

// Register makes t the process's transports; nil unregisters them.
func Register(t *Transports) {
	mu.Lock()
	defer mu.Unlock()
	current = t
}

func registered() *Transports {
	mu.RLock()
	defer mu.RUnlock()
	return current
}

// errNotConfigured refuses an organization destination when no guarded
// transport is registered: it is never sent on the process transport.
var errNotConfigured = errors.New("muster has no guarded outbound transport for organization destinations")

// For returns Organization for a destination an organization chose,
// Platform otherwise. api.ServerTransport and api.IssuerTransport tell them
// apart by the server or issuer key.
func For(organization bool) http.RoundTripper {
	if organization {
		return Organization
	}
	return Platform
}

// ForNamespace returns the transport for an MCPServer of namespace:
// Organization outside muster's namespace (the rule of api.MCPServerKey),
// Platform in it and in filesystem mode (no namespace). Without registered
// Transports muster's namespace is unknown, and Organization refuses.
func ForNamespace(namespace string) http.RoundTripper {
	if namespace == "" {
		return Platform
	}
	if t := registered(); t != nil && namespace == t.musterNamespace {
		return Platform
	}
	return Organization
}

// Organization is the guarded transport of the registered Transports, read at
// each request, for the destinations of organizations and those nobody on the
// platform chose (icons). Without registered Transports it refuses every
// request.
var Organization http.RoundTripper = organizationTransport{}

type organizationTransport struct{}

func (organizationTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	t := registered()
	if t == nil {
		return refusing{err: errNotConfigured}.RoundTrip(req)
	}
	return t.guarded.RoundTrip(req)
}

// Platform is the transport of the destinations the operator chose: the
// process transport, read at each request (--extra-ca-file replaces it at
// start), with the cross-origin redirect rule applied.
var Platform http.RoundTripper = platformTransport{}

type platformTransport struct{}

// RoundTrip drops every credential of a request that a redirect chain
// carried to another origin, and refuses one that would resend its body
// there (outbound.CheckRedirect). It runs below every wrapper that adds a
// credential, so a header the SigV4 signer or a bearer wrapper added to the
// redirected request goes too.
func (platformTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Response != nil {
		redirected := req.Clone(req.Context())
		if err := outbound.CheckRedirect(redirected, nil); err != nil {
			if req.Body != nil {
				_ = req.Body.Close()
			}
			return nil, err
		}
		req = redirected
	}
	return http.DefaultTransport.RoundTrip(req)
}

// NewClient returns a client on rt with outbound.CheckRedirect as its
// redirect policy and no timeout: a timeout would also cut the long-lived
// GET of a streamable HTTP listener. A nil rt is Platform.
func NewClient(rt http.RoundTripper) *http.Client {
	if rt == nil {
		rt = Platform
	}
	return &http.Client{Transport: rt, CheckRedirect: outbound.CheckRedirect}
}

// refusing fails every request; it stands in for a transport that cannot be
// built, so the request is never sent on another one.
type refusing struct{ err error }

func (r refusing) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Body != nil {
		_ = req.Body.Close()
	}
	return nil, r.err
}
