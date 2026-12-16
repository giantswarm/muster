package mcpserver

import (
	"context"
	"fmt"
	"net/http"

	pkgoauth "github.com/giantswarm/muster/v5/pkg/oauth"
)

// NewBearerHTTPClient obtains a bearer token for the destination of each
// request: an organization principal's token, or a person's grant of a
// provider App. This also covers listener and session-close requests from
// mcp-go. Redirects end the exchange so the configured MCP endpoint owns every
// request, and no token follows a redirect. The bearer goes on the base
// transport of base (api.ServerTransport).
func NewBearerHTTPClient(serverURL string, headers, meta map[string]string, base http.RoundTripper, tokenFor func(context.Context, string) (string, error)) *StreamableHTTPClient {
	c := &StreamableHTTPClient{
		url:     serverURL,
		headers: headers,
	}
	c.setTransport(base)
	c.httpClientFunc = func(context.Context) (*http.Client, error) {
		return &http.Client{
			Transport:     newMetaTransport(&bearerTransport{base: c.baseTransport(), tokenFor: tokenFor}, meta),
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}, nil
	}
	return c
}

// bearerTransport sets Authorization: Bearer <tokenFor(destination)> on each
// request, and sends nothing when tokenFor yields no token.
type bearerTransport struct {
	base     http.RoundTripper
	tokenFor func(context.Context, string) (string, error)
}

func (t *bearerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	token, err := t.tokenFor(req.Context(), req.URL.String())
	if err != nil || token == "" {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		if err == nil {
			err = fmt.Errorf("empty bearer token for %s", req.URL.Redacted())
		}
		return nil, err
	}
	out := req.Clone(req.Context())
	out.Header.Set(pkgoauth.HeaderAuthorization, pkgoauth.SchemeBearer+" "+token)
	return t.base.RoundTrip(out)
}
