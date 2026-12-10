package aggregator

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/giantswarm/muster/v5/internal/api"
)

func TestIDJAGRequiresAdvertisedResourceAndIssuer(t *testing.T) {
	for _, mode := range []string{"valid", "second issuer", "wrong issuer", "wrong resource", "missing resource", "missing metadata", "self-consistent wrong resource", "cross-origin", "root fallback", "root slash fallback", "challenge valid", "challenge alias"} {
		t.Run(mode, func(t *testing.T) {
			var backend *httptest.Server
			backend = httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				if request.URL.Path == "/mcp" || mode == "missing metadata" {
					if mode == "challenge valid" || mode == "challenge alias" {
						writer.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer resource_metadata=%q`, backend.URL+"/metadata"))
					}
					writer.WriteHeader(http.StatusUnauthorized)
					return
				}
				if (mode == "root fallback" || mode == "root slash fallback") && request.URL.Path != "/.well-known/oauth-protected-resource" {
					writer.WriteHeader(http.StatusNotFound)
					return
				}
				resource := backend.URL + "/mcp"
				switch mode {
				case "wrong resource", "self-consistent wrong resource", "challenge alias":
					resource += "/other"
				case "cross-origin":
					resource = "https://foreign.test/mcp"
				case "root fallback":
					resource = backend.URL
				case "root slash fallback":
					resource = backend.URL + "/"
				case "missing resource":
					resource = ""
				}
				_, _ = fmt.Fprintf(writer, `{"resource":%q,"authorization_servers":["https://first.test","https://second.test/"]}`, resource)
			}))
			t.Cleanup(backend.Close)
			trustBackend(t, backend)
			issuer := "https://first.test"
			switch mode {
			case "second issuer":
				issuer = "https://second.test/"
			case "wrong issuer":
				issuer += "/"
			}
			info := &ServerInfo{Name: "backend", URL: backend.URL + "/mcp", AuthConfig: &api.MCPServerAuth{TokenExchange: &api.TokenExchangeConfig{IDJAG: &api.IDJAGConfig{Issuer: issuer, Resource: backend.URL + "/mcp"}}}}
			switch mode {
			case "self-consistent wrong resource", "challenge alias":
				info.AuthConfig.TokenExchange.IDJAG.Resource += "/other"
			case "cross-origin":
				info.AuthConfig.TokenExchange.IDJAG.Resource = "https://foreign.test/mcp"
			case "root fallback":
				info.AuthConfig.TokenExchange.IDJAG.Resource = backend.URL
			case "root slash fallback":
				info.AuthConfig.TokenExchange.IDJAG.Resource = backend.URL + "/"
			}
			_, err := resolveIDJAG(t.Context(), info)
			if mode == "valid" || mode == "second issuer" || mode == "root fallback" || mode == "root slash fallback" || mode == "challenge valid" {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
		})
	}
}

// trustBackend sends the platform transport's requests through the TLS test
// server's client, which trusts its certificate.
func trustBackend(t *testing.T, backend *httptest.Server) {
	t.Helper()
	previous := http.DefaultTransport
	http.DefaultTransport = backend.Client().Transport
	t.Cleanup(func() { http.DefaultTransport = previous })
}

func TestResolveIDJAG(t *testing.T) {
	const self = "{self}"
	tests := []struct {
		name                 string
		resource             string
		authorizationServers []string
		pin                  api.IDJAGConfig
		wantIssuer           string
		wantResource         string
		wantErr              string
	}{
		{name: "discovered issuer and resource", resource: self + "/mcp", authorizationServers: []string{self}, wantIssuer: self, wantResource: self + "/mcp"},
		{name: "pinned issuer and resource match", resource: self + "/mcp", authorizationServers: []string{self}, pin: api.IDJAGConfig{Issuer: self, Resource: self + "/mcp"}, wantIssuer: self, wantResource: self + "/mcp"},
		{name: "pinned issuer mismatch", resource: self + "/mcp", authorizationServers: []string{self}, pin: api.IDJAGConfig{Issuer: "https://other.test"}, wantErr: "is not among the backend's RFC 9728 authorization_servers"},
		{name: "pinned resource mismatch", resource: self + "/mcp", authorizationServers: []string{self}, pin: api.IDJAGConfig{Resource: self + "/other"}, wantErr: "does not match the backend's RFC 9728 metadata resource"},
		{name: "several authorization servers without pin", resource: self + "/mcp", authorizationServers: []string{self, "https://second.test"}, wantErr: "lists 2 authorization servers; pin one with idJAG.issuer"},
		{name: "several authorization servers with pin", resource: self + "/mcp", authorizationServers: []string{self, "https://second.test"}, pin: api.IDJAGConfig{Issuer: "https://second.test"}, wantIssuer: "https://second.test", wantResource: self + "/mcp"},
		{name: "cross-origin discovered issuer refused", resource: self + "/mcp", authorizationServers: []string{"https://as.other.test"}, wantErr: "pin it with idJAG.issuer"},
		{name: "cross-origin pinned issuer accepted", resource: self + "/mcp", authorizationServers: []string{"https://as.other.test"}, pin: api.IDJAGConfig{Issuer: "https://as.other.test"}, wantIssuer: "https://as.other.test", wantResource: self + "/mcp"},
		{name: "empty metadata resource with unset resource", authorizationServers: []string{self}, wantErr: "names no resource"},
		{name: "discovered issuer must be a valid issuer URL", resource: self + "/mcp", authorizationServers: []string{self + "?tenant=a"}, wantErr: "invalid ID-JAG resource authorization server issuer"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var backend *httptest.Server
			expand := func(value string) string { return strings.ReplaceAll(value, self, backend.URL) }
			backend = httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				if request.URL.Path == "/mcp" {
					writer.WriteHeader(http.StatusUnauthorized)
					return
				}
				servers := make([]string, 0, len(tt.authorizationServers))
				for _, server := range tt.authorizationServers {
					servers = append(servers, expand(server))
				}
				body, err := json.Marshal(map[string]any{"resource": expand(tt.resource), "authorization_servers": servers})
				require.NoError(t, err)
				_, _ = writer.Write(body)
			}))
			t.Cleanup(backend.Close)
			trustBackend(t, backend)

			pin := &api.IDJAGConfig{Issuer: expand(tt.pin.Issuer), Resource: expand(tt.pin.Resource), ClientID: "muster"}
			resolved, err := ResolveIDJAG(t.Context(), "backend", backend.URL+"/mcp", pin)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				require.Equal(t, api.TokenExchangeFailureMetadata, api.ClassifyTokenExchangeError(err))
				return
			}
			require.NoError(t, err)
			require.Equal(t, &api.IDJAGConfig{Issuer: expand(tt.wantIssuer), Resource: expand(tt.wantResource), ClientID: "muster"}, resolved)
			require.Equal(t, expand(tt.pin.Issuer), pin.Issuer, "the configured grant is never changed")
		})
	}
}

func TestResolveIDJAGUnreachableMetadataIsEndpointFailure(t *testing.T) {
	backend := httptest.NewTLSServer(http.NotFoundHandler())
	serverURL := backend.URL + "/mcp"
	backend.Close()
	_, err := ResolveIDJAG(t.Context(), "backend", serverURL, &api.IDJAGConfig{})
	require.Error(t, err)
	require.Equal(t, api.TokenExchangeFailureEndpoint, api.ClassifyTokenExchangeError(err))
}

func TestResolveIDJAGMetadataServerErrorIsEndpointFailure(t *testing.T) {
	backend := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(backend.Close)
	_, err := ResolveIDJAG(t.Context(), "backend", backend.URL+"/mcp", &api.IDJAGConfig{})
	require.Error(t, err)
	require.Equal(t, api.TokenExchangeFailureEndpoint, api.ClassifyTokenExchangeError(err))
}
