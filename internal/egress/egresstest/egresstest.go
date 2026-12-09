// Package egresstest lets a test reach plain-http test servers through the
// guarded transport of organization destinations.
//
// The guard refuses loopback for every host, so a test server on 127.0.0.1
// can never be an allowed organization destination by itself. Route gives
// each server a listed private address (10.255.0.N, port kept) and
// registers egress Transports built by the production constructor behind a
// CONNECT proxy on loopback: the configured proxy is the only address the
// guard reaches unchecked, and the proxy connects each tunnel for a listed
// address to its test server. Everything else the guard decides as in
// production.
package egresstest

import (
	"bufio"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"

	"github.com/giantswarm/muster/v5/internal/egress"
)

// Proxy is the CONNECT proxy of Route.
type Proxy struct {
	t      testing.TB
	mu     sync.Mutex
	routes map[string]string
	// next counts the addresses handed out.
	next int
	// hosts are listed for every namespace, scoped for some namespaces
	// only.
	hosts   []string
	scoped  map[string][]string
	tunnels []string
}

// Tunnels returns the targets of every CONNECT the proxy received, in
// order: what the guard let through.
func (p *Proxy) Tunnels() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.tunnels...)
}

// Tunnel makes the proxy open a CONNECT tunnel for target (host:port) to the
// address to, as a proxy that lets the target through does. The proxy answers
// 502 when to cannot be reached. A target without a tunnel or a route is
// refused with 403.
func (p *Proxy) Tunnel(target, to string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.routes[target] = to
}

var (
	activeMu sync.Mutex
	active   *Proxy
)

// Route registers egress Transports whose guarded transport reaches each
// plain-http server under the URL returned for it, with the server's
// address listed as a private host for every namespace. It sets HTTP_PROXY
// and HTTPS_PROXY for the test, so the test cannot run in parallel; the
// registration and the proxy end with the test. A later call in the same
// test adds its servers to the same proxy.
func Route(t testing.TB, servers ...*httptest.Server) (*Proxy, []string) {
	t.Helper()
	return route(t, nil, servers...)
}

// RouteFor routes servers as Route does, with each server's address listed
// as a private host for the servers of namespaces only.
func RouteFor(t testing.TB, namespaces []string, servers ...*httptest.Server) (*Proxy, []string) {
	t.Helper()
	if len(namespaces) == 0 {
		t.Fatalf("RouteFor needs namespaces; Route lists a host for every namespace")
	}
	return route(t, namespaces, servers...)
}

func route(t testing.TB, namespaces []string, servers ...*httptest.Server) (*Proxy, []string) {
	t.Helper()
	activeMu.Lock()
	defer activeMu.Unlock()
	if active == nil || active.t != t {
		active = start(t)
	}
	proxy := active

	var urls []string
	proxy.mu.Lock()
	for _, srv := range servers {
		u, err := url.Parse(srv.URL)
		if err != nil {
			proxy.mu.Unlock()
			t.Fatalf("test server URL %q: %v", srv.URL, err)
		}
		if u.Scheme != "http" {
			proxy.mu.Unlock()
			t.Fatalf("egresstest routes plain-http servers only, not %s", srv.URL)
		}
		proxy.next++
		host := fmt.Sprintf("10.255.0.%d", proxy.next)
		listed := net.JoinHostPort(host, u.Port())
		proxy.routes[listed] = u.Host
		if len(namespaces) == 0 {
			proxy.hosts = append(proxy.hosts, host)
		}
		for _, namespace := range namespaces {
			proxy.scoped[namespace] = append(proxy.scoped[namespace], host)
		}
		urls = append(urls, "http://"+listed)
	}
	opts := egress.Options{
		PrivateHosts:          append([]string(nil), proxy.hosts...),
		NamespacePrivateHosts: maps.Clone(proxy.scoped),
	}
	proxy.mu.Unlock()

	transports, err := egress.New(opts)
	if err != nil {
		t.Fatalf("egress transports: %v", err)
	}
	egress.Register(transports)
	return proxy, urls
}

// Serve routes srv (Route) and points srv.URL at its routed URL, for a test
// whose server is reached as an organization's destination by its URL.
func Serve(t testing.TB, srv *httptest.Server) *httptest.Server {
	t.Helper()
	_, urls := Route(t, srv)
	srv.URL = urls[0]
	return srv
}

// start starts the proxy of a test and points the proxy environment at it.
func start(t testing.TB) *Proxy {
	proxy := &Proxy{t: t, routes: make(map[string]string), scoped: make(map[string][]string)}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("proxy listener: %v", err)
	}
	go proxy.serve(listener)
	proxyURL := "http://" + listener.Addr().String()
	for _, name := range []string{"HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy"} {
		t.Setenv(name, proxyURL)
	}
	for _, name := range []string{"NO_PROXY", "no_proxy"} {
		t.Setenv(name, "")
	}
	t.Cleanup(func() {
		_ = listener.Close()
		egress.Register(nil)
		activeMu.Lock()
		if active == proxy {
			active = nil
		}
		activeMu.Unlock()
	})
	return proxy
}

func (p *Proxy) serve(listener net.Listener) {
	for {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		go p.tunnel(conn)
	}
}

func (p *Proxy) tunnel(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	reader := bufio.NewReader(conn)
	req, err := http.ReadRequest(reader)
	if err != nil || req.Method != http.MethodConnect {
		_, _ = io.WriteString(conn, "HTTP/1.1 405 Method Not Allowed\r\n\r\n")
		return
	}
	p.mu.Lock()
	p.tunnels = append(p.tunnels, req.Host)
	target, ok := p.routes[req.Host]
	p.mu.Unlock()
	if !ok {
		_, _ = io.WriteString(conn, "HTTP/1.1 403 Forbidden\r\n\r\n")
		return
	}
	backend, err := net.Dial("tcp", target)
	if err != nil {
		_, _ = io.WriteString(conn, "HTTP/1.1 502 Bad Gateway\r\n\r\n")
		return
	}
	defer func() { _ = backend.Close() }()
	if _, err := io.WriteString(conn, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		return
	}
	done := make(chan struct{}, 2)
	go func() { _, _ = io.Copy(backend, reader); done <- struct{}{} }()
	go func() { _, _ = io.Copy(conn, backend); done <- struct{}{} }()
	<-done
}
