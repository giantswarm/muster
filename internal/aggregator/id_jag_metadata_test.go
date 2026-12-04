package aggregator

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/giantswarm/muster/v5/internal/api"
)

func TestIDJAGRequiresAdvertisedResourceAndIssuer(t *testing.T) {
	for _, mode := range []string{"valid", "second issuer", "wrong issuer", "wrong resource", "missing resource", "missing metadata", "self-consistent wrong resource", "cross-origin", "root fallback", "root slash fallback", "challenge valid", "challenge alias"} {
		t.Run(mode, func(t *testing.T) {
			var backend *httptest.Server
			backend = httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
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
			err := validateIDJAGResourceMetadata(t.Context(), info)
			if mode == "valid" || mode == "second issuer" || mode == "root fallback" || mode == "root slash fallback" || mode == "challenge valid" {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
		})
	}
}
