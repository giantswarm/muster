package mcpserver

import (
	"context"
	"fmt"
	"net/http"

	pkgoauth "github.com/giantswarm/muster/v5/pkg/oauth"
)

// NewPrincipalHTTPClient obtains a bearer token for the destination of each
// request. This also covers listener and session-close requests from mcp-go.
// Redirects end the exchange so the configured MCP endpoint owns every request.
func NewPrincipalHTTPClient(serverURL string, headers, meta map[string]string, tokenFor func(context.Context, string) (string, error)) *StreamableHTTPClient {
	return &StreamableHTTPClient{
		url:     serverURL,
		headers: headers,
		httpClientFunc: func(context.Context) (*http.Client, error) {
			return &http.Client{
				Transport:     newMetaTransport(&principalTransport{tokenFor: tokenFor}, meta),
				CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
			}, nil
		},
	}
}

type principalTransport struct {
	tokenFor func(context.Context, string) (string, error)
}

func (t *principalTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	token, err := t.tokenFor(req.Context(), req.URL.String())
	if err != nil || token == "" {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		if err == nil {
			err = fmt.Errorf("empty organization principal token")
		}
		return nil, err
	}
	out := req.Clone(req.Context())
	out.Header.Set(pkgoauth.HeaderAuthorization, pkgoauth.SchemeBearer+" "+token)
	return http.DefaultTransport.RoundTrip(out)
}
