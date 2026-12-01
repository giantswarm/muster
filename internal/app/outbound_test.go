package app

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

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
			assert.ElementsMatch(t, []string{apiService, "169.254.169.254:443"}, proxy.Tunnels(), "the proxy was asked for both internal addresses")
		})
	}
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
