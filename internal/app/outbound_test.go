package app

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"testing"

	"github.com/giantswarm/mcp-oauth/outbound"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/giantswarm/muster/v5/internal/config"
	"github.com/giantswarm/muster/v5/internal/egress"
	"github.com/giantswarm/muster/v5/internal/egress/egresstest"
)

// The start-up self-test asks the proxy for tunnels to internal addresses
// (the Kubernetes API Service and the cloud metadata address) and reports
// what the proxy did as muster.outbound.proxy_check{result}.
func TestCheckOutboundProxy_ReportsWhatTheProxyDoesWithInternalAddresses(t *testing.T) {
	const apiService = "10.96.0.1:443"
	listening := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(listening.Close)
	closed, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	closedAddr := closed.Addr().String()
	require.NoError(t, closed.Close())

	tests := []struct {
		name string
		// tunnel, when set, is where the proxy connects a CONNECT for the
		// Kubernetes API Service; otherwise it refuses it with 403.
		tunnel string
		want   string
	}{
		{name: "a proxy that refuses every internal address", want: "blocks"},
		{name: "a proxy that opens a tunnel to the API Service", tunnel: listening.Listener.Addr().String(), want: "permissive"},
		{name: "a proxy that tries the address and answers 502", tunnel: closedAddr, want: "unverified"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reader := meterReader(t)
			proxy, _ := egresstest.Route(t)
			t.Setenv("KUBERNETES_SERVICE_HOST", "10.96.0.1")
			t.Setenv("KUBERNETES_SERVICE_PORT", "443")
			if tt.tunnel != "" {
				proxy.Tunnel(apiService, tt.tunnel)
			}

			checkOutboundProxy(context.Background())

			assert.Equal(t, map[string]int64{"blocks": 0, "permissive": 0, "unverified": 0, tt.want: 1}, proxyCheckSeries(t, reader))
			assert.ElementsMatch(t, []string{apiService, loopbackOfProxy(t), "169.254.169.254:443"}, proxy.Tunnels(), "the proxy was asked for every internal address")
		})
	}
}

// HTTP_PROXY carries the guarded transport's http destinations, so a
// permissive HTTP_PROXY next to a blocking HTTPS_PROXY is reported.
func TestCheckOutboundProxy_ReportsAPermissiveHTTPProxyNextToABlockingHTTPSProxy(t *testing.T) {
	reader := meterReader(t)
	egresstest.Route(t)
	t.Setenv("HTTP_PROXY", "http://"+permissiveProxy(t))
	t.Setenv("http_proxy", "")

	checkOutboundProxy(context.Background())

	assert.Equal(t, map[string]int64{"blocks": 0, "permissive": 1, "unverified": 0}, proxyCheckSeries(t, reader))
}

// An https proxy is verified with the process's trust, where --extra-ca-file
// puts a private CA.
func TestCheckOutboundProxy_TrustsAnHTTPSProxyByTheProcessTrust(t *testing.T) {
	reader := meterReader(t)
	proxy := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	t.Cleanup(proxy.Close)
	process := http.DefaultTransport
	http.DefaultTransport = proxy.Client().Transport
	t.Cleanup(func() { http.DefaultTransport = process })
	for _, name := range []string{"HTTP_PROXY", "http_proxy", "https_proxy"} {
		t.Setenv(name, "")
	}
	t.Setenv("HTTPS_PROXY", proxy.URL)

	checkOutboundProxy(context.Background())

	assert.Equal(t, map[string]int64{"blocks": 1, "permissive": 0, "unverified": 0}, proxyCheckSeries(t, reader))
}

func TestCheckOutboundProxy_ReportsNothingWithoutAProxy(t *testing.T) {
	reader := meterReader(t)
	for _, name := range []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy"} {
		t.Setenv(name, "")
	}

	checkOutboundProxy(context.Background())

	assert.Empty(t, proxyCheckSeries(t, reader))
}

func meterReader(t *testing.T) *sdkmetric.ManualReader {
	t.Helper()
	reader := sdkmetric.NewManualReader()
	previous := otel.GetMeterProvider()
	otel.SetMeterProvider(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)))
	t.Cleanup(func() { otel.SetMeterProvider(previous) })
	return reader
}

func proxyCheckSeries(t *testing.T, reader *sdkmetric.ManualReader) map[string]int64 {
	t.Helper()
	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(context.Background(), &rm))
	got := map[string]int64{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != "muster.outbound.proxy_check" {
				continue
			}
			gauge, ok := m.Data.(metricdata.Gauge[int64])
			require.True(t, ok, "muster.outbound.proxy_check is an int64 gauge, got %T", m.Data)
			for _, dp := range gauge.DataPoints {
				result, _ := dp.Attributes.Value(attribute.Key("result"))
				got[result.AsString()] = dp.Value
			}
		}
	}
	return got
}

// loopbackOfProxy is loopback on the port of the test's HTTPS_PROXY.
func loopbackOfProxy(t *testing.T) string {
	t.Helper()
	u, err := url.Parse(os.Getenv("HTTPS_PROXY"))
	require.NoError(t, err)
	return net.JoinHostPort("127.0.0.1", u.Port())
}

// permissiveProxy answers 200 to every CONNECT and returns its address.
func permissiveProxy(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = conn.Close() }()
				if _, err := http.ReadRequest(bufio.NewReader(conn)); err == nil {
					_, _ = io.WriteString(conn, "HTTP/1.1 200 Connection Established\r\n\r\n")
				}
			}()
		}
	}()
	return listener.Addr().String()
}

// muster builds the guarded transports from outbound.privateHosts at start:
// a host listed for public-agents is reached by the servers of public-agents
// and refused for an organization's, and an entry that does not validate
// stops the start.
func TestRegisterOutbound_PrivateHostsOfANamespace(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(srv.Close)
	// The test proxy reaches srv at a private address; muster's own
	// transports replace the registration egresstest made.
	_, urls := egresstest.Route(t, srv)
	routed, err := url.Parse(urls[0])
	require.NoError(t, err)

	require.NoError(t, registerOutbound("", config.OutboundConfig{PrivateHosts: []config.PrivateHost{
		{Host: routed.Hostname(), Namespaces: []string{"public-agents"}},
	}}))
	get := func(namespace string) error {
		resp, err := egress.NewClient(egress.For(namespace)).Get(urls[0])
		if err == nil {
			_ = resp.Body.Close()
		}
		return err
	}
	require.NoError(t, get("public-agents"))
	require.ErrorIs(t, get("org-a"), outbound.ErrRefusedDestination)

	require.ErrorContains(t, registerOutbound("", config.OutboundConfig{PrivateHosts: []config.PrivateHost{
		{Host: "mcp.internal.example.com:8080"},
	}}), "outbound.privateHosts")
}
