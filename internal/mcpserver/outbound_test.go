package mcpserver

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	"github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/egress"
	"github.com/giantswarm/muster/v5/internal/egress/egresstest"
)

// organizationServer is the key of a server outside muster's namespace.
const organizationServer = "org-a/backend"

// countingServer is a loopback server that counts the requests it gets.
func countingServer(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

// redirectingServer answers every request with a 302 to target.
func redirectingServer(t *testing.T, target func() string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target(), http.StatusFound)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// An organization's connector reaches a listed private destination, and
// never an internal address: not directly, and not through a redirect of an
// allowed destination.
func TestOrganizationConnectorOutboundGuard(t *testing.T) {
	internal, internalHits := countingServer(t)
	redirector := redirectingServer(t, func() string { return internal.URL + "/mcp" })
	backend := httptest.NewServer(server.NewStreamableHTTPServer(newTestMCPServer(), server.WithAllowedHosts("10.255.0.2")))
	t.Cleanup(backend.Close)
	proxy, urls := egresstest.Route(t, redirector, backend)
	redirectorURL, backendURL := urls[0], urls[1]

	connect := func(url string) error {
		client := NewStreamableHTTPClientWithHeaders(url, nil).WithTransport(api.ServerTransport(organizationServer))
		t.Cleanup(func() { _ = client.Close() })
		return client.Initialize(t.Context())
	}

	require.NoError(t, connect(backendURL+"/mcp"), "a listed private destination is reached")

	err := connect(internal.URL + "/mcp")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "restricted address")

	err = connect(redirectorURL + "/mcp")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "restricted address")
	assert.Contains(t, proxy.Tunnels(), strings.TrimPrefix(redirectorURL, "http://"), "the redirect came from the allowed destination")

	assert.Zero(t, internalHits.Load(), "the internal address was never reached")
}

// recordingServer records the headers of every request it gets.
type recordingServer struct {
	*httptest.Server
	mu      sync.Mutex
	headers []http.Header
}

func newRecordingServer(t *testing.T) *recordingServer {
	t.Helper()
	rec := &recordingServer{}
	rec.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec.mu.Lock()
		rec.headers = append(rec.headers, r.Header.Clone())
		rec.mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(rec.Close)
	return rec
}

func (r *recordingServer) received() []http.Header {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]http.Header(nil), r.headers...)
}

// assertNoCredential checks that the other origin was reached and got no
// credential header.
func assertNoCredential(t *testing.T, other *recordingServer) {
	t.Helper()
	received := other.received()
	require.NotEmpty(t, received, "the redirect reached the other origin")
	for _, header := range received {
		for name := range header {
			lower := strings.ToLower(name)
			assert.False(t, lower == "authorization" || lower == "x-api-key" || strings.HasPrefix(lower, "x-amz-"),
				"credential header %s reached the other origin", name)
		}
	}
}

// A redirect to another origin never carries a credential: not the
// definition's headers (spec.headers, headersFrom) a client sets on the
// request, on a platform or an organization connector, and not the SigV4
// signature a transport below the client adds to the redirected request.
func TestCrossOriginRedirectCarriesNoCredential(t *testing.T) {
	credentials := map[string]string{"X-API-Key": "secret-key", "Authorization": "Bearer secret-token"}

	t.Run("platform connector headers", func(t *testing.T) {
		other := newRecordingServer(t)
		first := redirectingServer(t, func() string { return other.URL + "/mcp" })
		client := NewStreamableHTTPClientWithHeaders(first.URL+"/mcp", credentials)
		t.Cleanup(func() { _ = client.Close() })
		_ = client.Initialize(t.Context())
		assertNoCredential(t, other)
	})

	t.Run("organization connector headers", func(t *testing.T) {
		other := newRecordingServer(t)
		var otherURL string
		first := redirectingServer(t, func() string { return otherURL + "/mcp" })
		_, urls := egresstest.Route(t, first, other.Server)
		otherURL = urls[1]
		client := NewStreamableHTTPClientWithHeaders(urls[0]+"/mcp", credentials).WithTransport(api.ServerTransport(organizationServer))
		t.Cleanup(func() { _ = client.Close() })
		_ = client.Initialize(t.Context())
		assertNoCredential(t, other)
	})

	t.Run("signature added below the client", func(t *testing.T) {
		other := newRecordingServer(t)
		first := redirectingServer(t, func() string { return other.URL + "/mcp" })
		client := &http.Client{Transport: &sigV4Transport{
			base:    egress.Platform,
			signer:  v4.NewSigner(),
			creds:   testCredentials(),
			region:  testSigV4Region,
			service: testSigV4Service,
		}}
		resp, err := client.Get(first.URL + "/mcp")
		require.NoError(t, err)
		_ = resp.Body.Close()
		assertNoCredential(t, other)
	})
}

// The OAuth handler of a platform connector refuses a redirect from https to
// plain http, as mcp-go's own policy did: its metadata decides where the
// refresh token goes.
func TestOAuthHandlerClientRefusesADowngrade(t *testing.T) {
	plain, plainHits := countingServer(t)
	secure := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, plain.URL+"/.well-known/oauth-authorization-server", http.StatusFound)
	}))
	t.Cleanup(secure.Close)
	previous := http.DefaultTransport
	http.DefaultTransport = secure.Client().Transport
	t.Cleanup(func() { http.DefaultTransport = previous })

	_, err := oauthHandlerClient(egress.Platform).Get(secure.URL + "/.well-known/oauth-authorization-server")
	require.Error(t, err)
	assert.Zero(t, plainHits.Load())
}
