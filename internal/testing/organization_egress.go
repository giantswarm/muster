package testing

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/giantswarm/muster/v5/internal/testing/mock"
)

// muster sends every call for an MCPServer outside its namespace through its
// guarded outbound transport, which refuses loopback whatever the
// installation lists. The organizations' mocks listen on loopback, so the
// harness reaches them the way an installation reaches a private
// destination: under a listed private address (mock.OrganizationHost) behind
// an HTTP proxy, here one CONNECT proxy of the harness that tunnels
// mock.OrganizationHost:<port> to 127.0.0.1:<port> and refuses every other
// target. The guard itself still decides as in production.

// organizationProxyFile names, next to an instance's configuration, the
// proxy URL its muster serve gets as HTTP_PROXY and HTTPS_PROXY.
const organizationProxyFile = "organization-proxy"

var (
	organizationProxyOnce sync.Once
	organizationProxyURL  string
	errOrganizationProxy  error
)

// usesOrganizationServers reports whether the scenario defines an MCPServer
// in an organization's namespace.
func usesOrganizationServers(config *MusterPreConfiguration) bool {
	if config == nil {
		return false
	}
	for _, server := range config.MCPServers {
		if server.Namespace != "" {
			return true
		}
	}
	return false
}

// organizationEndpoint is the endpoint muster gets for a mock: an
// organization's under mock.OrganizationHost, the others unchanged.
func organizationEndpoint(server MCPServerConfig, endpoint string) string {
	if server.Namespace == "" {
		return endpoint
	}
	u, err := url.Parse(endpoint)
	if err != nil {
		return endpoint
	}
	u.Host = net.JoinHostPort(mock.OrganizationHost, u.Port())
	return u.String()
}

// applyOrganizationEgress lists mock.OrganizationHost as the installation's
// private host and records the harness proxy for the instance.
func applyOrganizationEgress(mainConfig map[string]interface{}, musterConfigPath string) error {
	proxyURL, err := organizationProxy()
	if err != nil {
		return err
	}
	mainConfig["outbound"] = map[string]interface{}{"privateHosts": []string{mock.OrganizationHost}}
	return os.WriteFile(filepath.Join(musterConfigPath, organizationProxyFile), []byte(proxyURL), 0o600)
}

// organizationEgressEnv is the proxy environment of an instance whose
// scenario has organizations' servers, nothing otherwise. Loopback
// destinations never go through it.
func organizationEgressEnv(musterConfigPath string) []string {
	proxyURL, err := os.ReadFile(filepath.Join(musterConfigPath, organizationProxyFile)) //nolint:gosec
	if err != nil {
		return nil
	}
	// Both spellings: the lowercase ones win, and an inherited one would
	// send the calls past the harness's proxy. Appended last, they override
	// what the child inherited.
	proxy := string(proxyURL)
	return []string{
		"HTTP_PROXY=" + proxy, "HTTPS_PROXY=" + proxy, "NO_PROXY=",
		"http_proxy=" + proxy, "https_proxy=" + proxy, "no_proxy=",
	}
}

// organizationProxy starts the harness's CONNECT proxy once and returns its
// URL.
func organizationProxy() (string, error) {
	organizationProxyOnce.Do(func() {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			errOrganizationProxy = fmt.Errorf("organization proxy: %w", err)
			return
		}
		organizationProxyURL = "http://" + listener.Addr().String()
		go func() {
			for {
				conn, err := listener.Accept()
				if err != nil {
					return
				}
				go tunnelOrganization(conn)
			}
		}()
	})
	return organizationProxyURL, errOrganizationProxy
}

// tunnelOrganization serves one CONNECT to mock.OrganizationHost:<port> by
// connecting it to 127.0.0.1:<port>.
func tunnelOrganization(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	reader := bufio.NewReader(conn)
	req, err := http.ReadRequest(reader)
	if err != nil || req.Method != http.MethodConnect {
		_, _ = io.WriteString(conn, "HTTP/1.1 405 Method Not Allowed\r\n\r\n")
		return
	}
	host, port, err := net.SplitHostPort(req.Host)
	if err != nil || host != mock.OrganizationHost || strings.TrimSpace(port) == "" {
		_, _ = io.WriteString(conn, "HTTP/1.1 403 Forbidden\r\n\r\n")
		return
	}
	backend, err := net.Dial("tcp", net.JoinHostPort("127.0.0.1", port))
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
