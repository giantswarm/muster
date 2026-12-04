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
	for _, mode := range []string{"valid", "second issuer", "wrong issuer", "wrong resource", "missing resource", "missing metadata"} {
		t.Run(mode, func(t *testing.T) {
			var backend *httptest.Server
			backend = httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				if request.URL.Path == "/mcp" || mode == "missing metadata" {
					writer.WriteHeader(http.StatusUnauthorized)
					return
				}
				resource := backend.URL + "/mcp"
				switch mode {
				case "wrong resource":
					resource += "/other"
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
			err := validateIDJAGResourceMetadata(t.Context(), info)
			if mode == "valid" || mode == "second issuer" {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
		})
	}
}
