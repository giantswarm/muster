// Package egress chooses the HTTP transport of each outbound call muster
// makes on behalf of an MCPServer.
//
// Who chose the destination decides the transport:
//
//   - A server outside muster's namespace (an organization's connector) and
//     everything that follows from it -- its endpoint, the protected resource
//     metadata, its authorization server's metadata, registration, token and
//     revocation endpoints -- goes through
//     mcp-oauth's guarded outbound transport (github.com/giantswarm/mcp-oauth/outbound):
//     internal addresses are refused after name resolution, the configured
//     proxy is used, and only public https is sent unless the installation
//     lists a private host. A host listed for every guarded namespace
//     (Options.PrivateHosts) holds for all of them; a host listed for some
//     namespaces (Options.NamespacePrivateHosts) holds for their servers
//     only. Each distinct set of private hosts has its own guarded
//     transport, and a server gets the one of its namespace (For).
//   - A server in muster's namespace, filesystem mode, and the operator's own
//     endpoints (Dex, token exchange, broker targets) use the process transport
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
	"slices"
	"strings"
	"sync"

	"github.com/giantswarm/mcp-oauth/outbound"
)

// Options configures the guarded transports of organization destinations.
type Options struct {
	// PrivateHosts are the installation's exceptions for the servers of
	// every guarded namespace: hostnames of organization destinations that
	// may resolve to RFC 1918 and RFC 4193 addresses and may be reached over
	// plain http. Loopback, link-local and unspecified addresses stay
	// refused.
	PrivateHosts []string

	// NamespacePrivateHosts are, by namespace, the exceptions for the
	// servers of that namespace only, besides PrivateHosts.
	NamespacePrivateHosts map[string][]string

	// RootCAs verifies destination certificates; nil uses the system pool.
	RootCAs *x509.CertPool

	// InterceptingProxyCA is the PEM-encoded CA of a TLS-intercepting proxy.
	// Such a proxy decrypts the traffic and sees every credential muster
	// sends through it.
	InterceptingProxyCA []byte
}

// Transports holds the transports of one muster process.
type Transports struct {
	// guarded is the guarded transport of PrivateHosts.
	guarded http.RoundTripper
	// byNamespace holds the guarded transport of each namespace whose
	// private hosts are more than PrivateHosts.
	byNamespace map[string]http.RoundTripper
}

// New builds the transports for opts: one guarded transport for each
// distinct set of private hosts, so namespaces with the same hosts share
// one. The guarded transports read HTTPS_PROXY, HTTP_PROXY and NO_PROXY now.
func New(opts Options) (*Transports, error) {
	built := map[string]http.RoundTripper{}
	build := func(lists ...[]string) (http.RoundTripper, error) {
		hosts := hostSet(lists...)
		key := strings.Join(hosts, " ")
		if rt, ok := built[key]; ok {
			return rt, nil
		}
		rt, err := outbound.NewTransport(outbound.Options{
			PrivateHosts:        hosts,
			RootCAs:             opts.RootCAs,
			InterceptingProxyCA: opts.InterceptingProxyCA,
		})
		if err != nil {
			return nil, fmt.Errorf("outbound transport: %w", err)
		}
		// Traced once here: every request on a guarded transport is a client
		// span, and For and Clients still get one value per set of hosts.
		traced := Traced(rt)
		built[key] = traced
		return traced, nil
	}

	guarded, err := build(opts.PrivateHosts)
	if err != nil {
		return nil, err
	}
	t := &Transports{guarded: guarded}
	for namespace, hosts := range opts.NamespacePrivateHosts {
		// The empty namespace is the destinations no namespace chose
		// (Organization): they keep PrivateHosts.
		if namespace == "" {
			return nil, errors.New("outbound transport: private hosts for an empty namespace")
		}
		rt, err := build(opts.PrivateHosts, hosts)
		if err != nil {
			return nil, err
		}
		if rt == guarded {
			continue
		}
		if t.byNamespace == nil {
			t.byNamespace = map[string]http.RoundTripper{}
		}
		t.byNamespace[namespace] = rt
	}
	return t, nil
}

// hostSet returns the distinct hosts of lists in the form the guard matches
// them: lower-case, without one trailing dot, sorted.
func hostSet(lists ...[]string) []string {
	var hosts []string
	for _, list := range lists {
		for _, host := range list {
			if key := strings.TrimSuffix(strings.ToLower(host), "."); key != "" {
				hosts = append(hosts, key)
			}
		}
	}
	slices.Sort(hosts)
	return slices.Compact(hosts)
}

// guardedFor returns the guarded transport of the servers of namespace: the
// one built for the namespace's private hosts, else that of PrivateHosts.
func (t *Transports) guardedFor(namespace string) http.RoundTripper {
	if rt, ok := t.byNamespace[namespace]; ok {
		return rt
	}
	return t.guarded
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

// notConfigured refuses an organization destination when no guarded
// transport is registered: it is never sent on the process transport.
var notConfigured = Traced(refusing{err: errors.New("muster has no guarded outbound transport for organization destinations")})

// guarded returns the guarded transport of the registered Transports for the
// servers of namespace; "" is the destinations no namespace chose, which get
// the private hosts of every namespace. Without registered Transports it is
// notConfigured.
func guarded(namespace string) http.RoundTripper {
	t := registered()
	if t == nil {
		return notConfigured
	}
	return t.guardedFor(namespace)
}

// transportOf returns the transport the destinations chosen in namespace get
// now: Platform for muster's namespace (""), the namespace's guarded
// transport otherwise.
func transportOf(namespace string) http.RoundTripper {
	if namespace == "" {
		return Platform
	}
	return guarded(namespace)
}

// For returns the transport of a destination chosen in namespace: Platform
// for muster's namespace (""), and for any other namespace the guarded
// transport of its private hosts, those listed for every namespace and those
// listed for it, read at each request. A namespace with no hosts of its own
// gets the guarded transport of the hosts listed for every namespace, never
// Platform. api.ServerTransport and api.IssuerTransport read the namespace
// from the server or issuer key.
func For(namespace string) http.RoundTripper {
	if namespace == "" {
		return Platform
	}
	return guardedTransport{namespace: namespace}
}

// Organization is the guarded transport of the private hosts listed for
// every namespace, read at each request, for the destinations that no
// namespace chose (icons, fetched without one). Without registered
// Transports it refuses every request.
var Organization http.RoundTripper = guardedTransport{}

// guardedTransport is the guarded transport of a namespace, read at each
// request: clients built before Register use the registered Transports.
type guardedTransport struct{ namespace string }

func (g guardedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return guarded(g.namespace).RoundTrip(req)
}

// Clients keeps one value, such as an OAuth client and the metadata it
// caches, for each transport that the namespaces get, made on first use. A
// client that caches what it fetched must not answer a namespace whose
// transport could not have fetched it: namespaces with the same private
// hosts share one value, and no other namespace does.
type Clients[T any] struct {
	newValue func(http.RoundTripper) T
	mu       sync.Mutex
	values   map[http.RoundTripper]T
}

// NewClients returns Clients whose values newValue makes on the transport
// they serve.
func NewClients[T any](newValue func(http.RoundTripper) T) *Clients[T] {
	return &Clients[T]{newValue: newValue, values: map[http.RoundTripper]T{}}
}

// For returns the value of the transport that the destinations chosen in
// namespace get now (For): Platform's for muster's namespace (""). The value
// holds that transport itself, so a later Register gets new values.
func (c *Clients[T]) For(namespace string) T {
	rt := transportOf(namespace)
	c.mu.Lock()
	defer c.mu.Unlock()
	if value, ok := c.values[rt]; ok {
		return value
	}
	value := c.newValue(rt)
	c.values[rt] = value
	return value
}

// Platform is the transport of the destinations the operator chose: the
// process transport, read at each request (--extra-ca-file replaces it at
// start), with the cross-origin redirect rule applied.
var Platform = Traced(platformTransport{})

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
